// Package ratelimit bounds how fast the gateway may call a rate-limited
// upstream.
//
// Two budgets are enforced at once, because SiliconFlow rejects a call as soon
// as either one is exceeded:
//
//   - RPM, the number of requests per minute;
//   - TPM, the number of input tokens per minute.
//
// Both are account-wide, not per API key, so a single Limiter is shared by
// every worker. When the upstream answers 429 anyway — the platform also
// applies dynamic limits that can be tighter than the configured budget —
// Penalize pauses every worker instead of letting each one retry on its own and
// turn one rejection into a burst.
package ratelimit

import (
	"context"
	"sync"
	"time"
)

// minPause is the shortest pause Penalize applies. A zero or negative pause
// would let a caller that always fails spin without ever yielding.
const minPause = 10 * time.Millisecond

// Stats is a point-in-time view of the limiter, for logging only.
type Stats struct {
	// Requests is the number of request slots currently available.
	Requests float64
	// Tokens is the number of token slots currently available.
	Tokens float64
	// Paused is how long the global pause still has to run.
	Paused time.Duration
}

// Limiter is a pair of token buckets plus a shared pause.
//
// It is safe for concurrent use. A Limiter with a non-positive RPM or TPM
// disables that budget, which keeps a misconfiguration from blocking every
// request forever.
type Limiter struct {
	mu sync.Mutex

	// now and sleep are fields so tests can drive time instead of sleeping.
	now   func() time.Time
	sleep func(context.Context, time.Duration) error

	rpmPerSec  float64
	rpmBurst   float64
	tpmPerSec  float64
	tpmBurst   float64
	reqTokens  float64
	textTokens float64
	last       time.Time

	notBefore time.Time
}

// New builds a limiter from per-minute budgets. Non-positive values disable the
// corresponding budget.
func New(rpm, tpm int) *Limiter {
	l := &Limiter{now: time.Now, sleep: sleep}
	l.setBudgets(rpm, tpm)
	l.last = l.now()
	return l
}

// SetClock replaces the time source. It is intended for tests and must be
// called before the limiter is shared.
func (l *Limiter) SetClock(now func() time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.now = now
	l.last = now()
}

// SetSleep replaces the wait function. It is intended for tests and must be
// called before the limiter is shared.
func (l *Limiter) SetSleep(fn func(context.Context, time.Duration) error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sleep = fn
}

// setBudgets recomputes the bucket rates. The caller must not hold the lock
// unless it is the constructor.
func (l *Limiter) setBudgets(rpm, tpm int) {
	if rpm > 0 {
		l.rpmPerSec = float64(rpm) / 60
		l.rpmBurst = float64(rpm)
		l.reqTokens = float64(rpm)
	}
	if tpm > 0 {
		l.tpmPerSec = float64(tpm) / 60
		l.tpmBurst = float64(tpm)
		l.textTokens = float64(tpm)
	}
}

// Acquire blocks until one request slot and tokens token slots are available,
// or ctx ends. It returns ctx.Err() when the caller gives up.
//
// A request needing more than a full minute's budget is charged the full
// budget instead of waiting forever for an impossible amount.
func (l *Limiter) Acquire(ctx context.Context, tokens int) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	need := float64(tokens)
	if need < 0 {
		need = 0
	}
	// A single call can never be worth more than a full minute's budget, so
	// charging more would block forever waiting for an impossible amount.
	l.mu.Lock()
	if l.tpmBurst > 0 && need > l.tpmBurst {
		need = l.tpmBurst
	}
	l.mu.Unlock()

	for {
		l.mu.Lock()
		now := l.now()
		l.refill(now)

		wait := l.notBefore.Sub(now)
		if wait <= 0 && l.canAfford(need) {
			if l.rpmBurst > 0 {
				l.reqTokens--
			}
			if l.tpmBurst > 0 {
				l.textTokens -= need
			}
			l.mu.Unlock()
			return nil
		}

		if wait <= 0 {
			wait = l.timeUntilAffordable(need)
		}
		l.mu.Unlock()

		if wait <= 0 {
			wait = time.Millisecond
		}
		if err := l.sleepFn(ctx, wait); err != nil {
			return err
		}
	}
}

// sleepFn reads the configured sleep under the lock so a test that swaps it
// concurrently cannot race.
func (l *Limiter) sleepFn(ctx context.Context, d time.Duration) error {
	l.mu.Lock()
	fn := l.sleep
	l.mu.Unlock()
	return fn(ctx, d)
}

// Penalize pauses every caller for d. The longest pause wins, so a burst of
// simultaneous 429s cannot shorten an earlier, longer backoff.
func (l *Limiter) Penalize(d time.Duration) {
	if d < minPause {
		d = minPause
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	until := l.now().Add(d)
	if until.After(l.notBefore) {
		l.notBefore = until
	}
}

// Snapshot reports the current buckets, for logging.
func (l *Limiter) Snapshot() Stats {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.refill(now)
	return Stats{
		Requests: l.reqTokens,
		Tokens:   l.textTokens,
		Paused:   max(l.notBefore.Sub(now), 0),
	}
}

// refill advances both buckets to now. The caller must hold the lock.
func (l *Limiter) refill(now time.Time) {
	elapsed := now.Sub(l.last)
	if elapsed <= 0 {
		return
	}
	l.last = now
	secs := elapsed.Seconds()
	if l.rpmBurst > 0 {
		l.reqTokens = min(l.reqTokens+l.rpmPerSec*secs, l.rpmBurst)
	}
	if l.tpmBurst > 0 {
		l.textTokens = min(l.textTokens+l.tpmPerSec*secs, l.tpmBurst)
	}
}

// canAfford reports whether the buckets hold enough for one call. The caller
// must hold the lock.
func (l *Limiter) canAfford(tokens float64) bool {
	if l.rpmBurst > 0 && l.reqTokens < 1 {
		return false
	}
	if l.tpmBurst > 0 && l.textTokens < tokens {
		return false
	}
	return true
}

// timeUntilAffordable estimates how long to wait before canAfford turns true.
// The caller must hold the lock.
func (l *Limiter) timeUntilAffordable(tokens float64) time.Duration {
	var wait time.Duration

	if l.rpmBurst > 0 && l.reqTokens < 1 {
		deficit := 1 - l.reqTokens
		wait = max(wait, time.Duration(deficit/l.rpmPerSec*float64(time.Second)))
	}
	if l.tpmBurst > 0 && l.textTokens < tokens {
		// need is already capped at the bucket size by Acquire, so the wait is
		// always reachable.
		deficit := tokens - l.textTokens
		if deficit > 0 {
			wait = max(wait, time.Duration(deficit/l.tpmPerSec*float64(time.Second)))
		}
	}
	return wait
}

// sleep waits for d or until ctx ends, whichever comes first.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
