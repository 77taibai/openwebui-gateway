package ratelimit

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeClock is a manually advanced clock so tests never sleep.
type fakeClock struct{ t time.Time }

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time { return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.t = c.t.Add(d)
}

// instantSleep records the requested wait and advances the fake clock instead
// of blocking, so Acquire makes progress deterministically.
func (c *fakeClock) instantSleep() func(context.Context, time.Duration) error {
	return func(ctx context.Context, d time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.Advance(d)
		return nil
	}
}

func newTestLimiter(rpm, tpm int) (*Limiter, *fakeClock) {
	clock := newFakeClock()
	l := New(rpm, tpm)
	l.SetClock(clock.Now)
	l.SetSleep(clock.instantSleep())
	return l, clock
}

func TestAcquireChargesRequestAndTokenBudgets(t *testing.T) {
	l, _ := newTestLimiter(60, 1000)
	ctx := context.Background()

	// The burst equals one minute's budget, so the first call is free.
	if err := l.Acquire(ctx, 100); err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	s := l.Snapshot()
	if s.Requests != 59 {
		t.Fatalf("requests = %v, want 59", s.Requests)
	}
	if s.Tokens != 900 {
		t.Fatalf("tokens = %v, want 900", s.Tokens)
	}
}

func TestAcquireWaitsForRequestRefill(t *testing.T) {
	l, clock := newTestLimiter(60, 1_000_000)
	ctx := context.Background()

	for i := 0; i < 60; i++ {
		if err := l.Acquire(ctx, 0); err != nil {
			t.Fatalf("Acquire %d: %v", i, err)
		}
	}
	before := clock.Now()
	if err := l.Acquire(ctx, 0); err != nil {
		t.Fatalf("Acquire after burst: %v", err)
	}
	// 60 RPM means one slot per second.
	if got := clock.Now().Sub(before); got != time.Second {
		t.Fatalf("waited %v, want 1s", got)
	}
}

func TestAcquireWaitsForTokenRefill(t *testing.T) {
	l, clock := newTestLimiter(1_000_000, 600)
	ctx := context.Background()

	if err := l.Acquire(ctx, 600); err != nil {
		t.Fatalf("first Acquire: %v", err)
	}
	before := clock.Now()
	if err := l.Acquire(ctx, 60); err != nil {
		t.Fatalf("second Acquire: %v", err)
	}
	// 600 TPM means 10 tokens per second, so 60 tokens need 6s.
	if got := clock.Now().Sub(before); got != 6*time.Second {
		t.Fatalf("waited %v, want 6s", got)
	}
}

func TestAcquireCapsOversizedTokenCharge(t *testing.T) {
	l, clock := newTestLimiter(1_000_000, 100)
	ctx := context.Background()

	// One call larger than the whole per-minute budget must not block forever.
	before := clock.Now()
	if err := l.Acquire(ctx, 10_000); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if got := clock.Now().Sub(before); got != 0 {
		t.Fatalf("waited %v, want 0", got)
	}
}

func TestAcquireHonoursContextCancellation(t *testing.T) {
	l, _ := newTestLimiter(60, 1_000_000)
	// Real sleep, so cancellation can interrupt it.
	l.SetSleep(sleep)

	ctx, cancel := context.WithCancel(context.Background())
	for i := 0; i < 60; i++ {
		if err := l.Acquire(ctx, 0); err != nil {
			t.Fatalf("Acquire %d: %v", i, err)
		}
	}
	cancel()
	if err := l.Acquire(ctx, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestPenalizeBlocksEveryCaller(t *testing.T) {
	l, clock := newTestLimiter(1_000_000, 1_000_000)
	ctx := context.Background()

	l.Penalize(5 * time.Second)
	before := clock.Now()
	if err := l.Acquire(ctx, 0); err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if got := clock.Now().Sub(before); got < 5*time.Second {
		t.Fatalf("waited %v, want at least 5s", got)
	}
}

func TestPenalizeKeepsTheLongestPause(t *testing.T) {
	l, _ := newTestLimiter(60, 60)

	l.Penalize(10 * time.Second)
	l.Penalize(time.Second)

	if got := l.Snapshot().Paused; got != 10*time.Second {
		t.Fatalf("paused = %v, want 10s", got)
	}
}

func TestDisabledBudgetIsIgnored(t *testing.T) {
	l, _ := newTestLimiter(0, 0)
	ctx := context.Background()
	for i := 0; i < 100; i++ {
		if err := l.Acquire(ctx, 1_000_000); err != nil {
			t.Fatalf("Acquire %d: %v", i, err)
		}
	}
}

func TestSnapshotReportsPause(t *testing.T) {
	l, _ := newTestLimiter(60, 60)
	l.Penalize(2 * time.Second)
	if got := l.Snapshot().Paused; got != 2*time.Second {
		t.Fatalf("paused = %v, want 2s", got)
	}
}
