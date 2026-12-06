// Package queue serialises calls to a rate-limited upstream.
//
// The problem it solves: a burst of clients must not be forwarded as a burst,
// because the upstream rejects everything past its per-minute budget. Instead
// every request joins a FIFO queue, a fixed pool of workers drains it, and each
// worker asks the shared limiter for permission before calling the upstream.
//
// A rejection that is worth retrying (429, 5xx, a dropped connection) is retried
// inside the worker with exponential backoff. Backoff is applied to the limiter
// rather than to the worker alone, so one rejection pauses the whole pool and
// the retry storm that would follow a naive per-request retry never happens.
//
// There is no overall deadline: a caller waits until it succeeds or its own
// context ends, which is what Open WebUI needs because it holds the connection
// open while a document is being ingested.
package queue

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"
)

// Limiter is the rate budget the workers share. It is satisfied by
// ratelimit.Limiter; the interface keeps this package testable.
type Limiter interface {
	// Acquire blocks until one call costing tokens may proceed.
	Acquire(ctx context.Context, tokens int) error
	// Penalize pauses every caller for d.
	Penalize(d time.Duration)
}

// Options configures a Dispatcher.
type Options struct {
	// Workers is how many upstream calls may be in flight at once.
	Workers int
	// Depth is how many requests may wait in the queue. Submit blocks once the
	// queue is full, which bounds memory without dropping work.
	Depth int
	// MaxAttempts caps how often one request is tried. Zero means unlimited,
	// which is the documented behaviour: retry until the caller gives up.
	MaxAttempts int
	// BaseBackoff is the first retry delay; it doubles per attempt.
	BaseBackoff time.Duration
	// MaxBackoff caps the retry delay.
	MaxBackoff time.Duration
	// Log receives queue and retry events.
	Log *slog.Logger
}

// Defaults for Options fields left at zero.
const (
	defaultWorkers     = 8
	defaultDepth       = 512
	defaultBaseBackoff = time.Second
	defaultMaxBackoff  = 30 * time.Second
)

// RetryAfter extracts an upstream-requested delay from err, or reports false.
type RetryAfter func(err error) (time.Duration, bool)

// Dispatcher is a FIFO queue with a fixed worker pool.
type Dispatcher struct {
	opts  Options
	limit Limiter
	log   *slog.Logger

	jobs chan *job
	wg   sync.WaitGroup

	// retryAfter optionally extracts an upstream delay hint from an error.
	retryAfter RetryAfter

	// now and sleep are fields so tests can drive time instead of waiting.
	now   func() time.Time
	sleep func(context.Context, time.Duration) error

	// mu guards closed and the jobs channel lifecycle. Submit holds it for
	// reading across its send, so Close cannot close jobs underneath a sender;
	// that is what keeps a shutdown from panicking on a send to a closed
	// channel.
	mu      sync.RWMutex
	closed  bool
	closeCh chan struct{}
	once    sync.Once
}

// SetRetryAfter installs a hint extractor, so an upstream Retry-After header is
// honoured instead of the computed backoff.
func (d *Dispatcher) SetRetryAfter(fn RetryAfter) { d.retryAfter = fn }

// SetSleep replaces the wait function. It is intended for tests and must be
// called before the dispatcher is shared.
func (d *Dispatcher) SetSleep(fn func(context.Context, time.Duration) error) { d.sleep = fn }

// job is one queued request.
type job struct {
	ctx    context.Context
	tokens int
	run    func(context.Context) error
	done   chan error
}

// New starts a dispatcher. It must be closed to release the workers.
func New(limit Limiter, opts Options) *Dispatcher {
	if opts.Workers <= 0 {
		opts.Workers = defaultWorkers
	}
	if opts.Depth <= 0 {
		opts.Depth = defaultDepth
	}
	if opts.BaseBackoff <= 0 {
		opts.BaseBackoff = defaultBaseBackoff
	}
	if opts.MaxBackoff <= 0 {
		opts.MaxBackoff = defaultMaxBackoff
	}
	if opts.MaxBackoff < opts.BaseBackoff {
		opts.MaxBackoff = opts.BaseBackoff
	}
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}

	d := &Dispatcher{
		opts:    opts,
		limit:   limit,
		log:     log,
		jobs:    make(chan *job, opts.Depth),
		now:     time.Now,
		sleep:   sleepCtx,
		closeCh: make(chan struct{}),
	}
	d.wg.Add(opts.Workers)
	for i := 0; i < opts.Workers; i++ {
		go d.worker(i)
	}
	return d
}

// Submit queues one call and waits for it to finish. tokens is the limiter
// charge for the call.
//
// It blocks while the queue is full and returns ctx.Err() when the caller gives
// up. After Close it returns ErrClosed.
func (d *Dispatcher) Submit(ctx context.Context, tokens int, run func(context.Context) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if run == nil {
		return errors.New("queue: nil call")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	j := &job{ctx: ctx, tokens: tokens, run: run, done: make(chan error, 1)}

	if err := d.enqueue(ctx, j); err != nil {
		return err
	}

	select {
	case err := <-j.done:
		return err
	case <-ctx.Done():
		// The worker may still finish the call; the buffered channel keeps it
		// from blocking forever.
		return ctx.Err()
	}
}

// enqueue hands j to a worker, or reports why it could not.
//
// The read lock is held across the send, so a concurrent Close either waits for
// this send or is observed first; either way jobs is never closed under a
// sender.
func (d *Dispatcher) enqueue(ctx context.Context, j *job) error {
	d.mu.RLock()
	if d.closed {
		d.mu.RUnlock()
		return ErrClosed
	}
	select {
	case d.jobs <- j:
		d.mu.RUnlock()
		return nil
	case <-ctx.Done():
		d.mu.RUnlock()
		return ctx.Err()
	case <-d.closeCh:
		d.mu.RUnlock()
		return ErrClosed
	}
}

// Close stops accepting work and waits for the queued and in-flight calls to
// finish. It is safe to call more than once.
func (d *Dispatcher) Close() {
	d.once.Do(func() {
		// The write lock waits for every in-flight enqueue to finish, so no
		// sender can be using jobs when it is closed.
		d.mu.Lock()
		d.closed = true
		close(d.closeCh)
		close(d.jobs)
		d.mu.Unlock()
	})
	d.wg.Wait()
}

// ErrClosed reports that the dispatcher no longer accepts work.
var ErrClosed = errors.New("queue: dispatcher is closed")

// worker drains the queue until it is closed.
func (d *Dispatcher) worker(id int) {
	defer d.wg.Done()
	for j := range d.jobs {
		d.runJob(id, j)
	}
}

// runJob performs one call, retrying while the failure is retryable.
func (d *Dispatcher) runJob(id int, j *job) {
	defer close(j.done)

	attempts := 0
	for {
		attempts++
		if err := j.ctx.Err(); err != nil {
			j.done <- err
			return
		}

		if err := d.limit.Acquire(j.ctx, j.tokens); err != nil {
			j.done <- err
			return
		}

		err := j.run(j.ctx)
		if err == nil {
			j.done <- nil
			return
		}

		wait, retry := d.retryDelay(err, attempts)
		if !retry {
			j.done <- err
			return
		}
		if d.opts.MaxAttempts > 0 && attempts >= d.opts.MaxAttempts {
			j.done <- err
			return
		}

		d.log.Warn("retrying upstream call",
			"worker", id,
			"attempt", attempts,
			"wait", wait.Round(time.Millisecond),
			"error", err,
		)

		// Pause the whole pool, not just this worker: the rejection is usually
		// a shared budget, so letting other workers keep calling would only
		// extend the outage.
		d.limit.Penalize(wait)

		if err := d.sleepFn(j.ctx, wait); err != nil {
			j.done <- err
			return
		}
	}
}

// retryDelay decides whether err is worth retrying and how long to wait.
//
// An upstream Retry-After wins over the computed backoff, because only the
// upstream knows when its own window reopens.
func (d *Dispatcher) retryDelay(err error, attempts int) (time.Duration, bool) {
	if !Retryable(err) {
		return 0, false
	}
	if d.retryAfter != nil {
		if hint, ok := d.retryAfter(err); ok {
			return clamp(hint, d.opts.BaseBackoff, d.opts.MaxBackoff), true
		}
	}
	return d.backoff(attempts), true
}

// backoff returns the exponential delay for attempt, with jitter.
//
// Jitter matters because every worker is paused by the same rejection; without
// it they would all wake on the same instant and produce a second burst.
func (d *Dispatcher) backoff(attempt int) time.Duration {
	delay := d.opts.BaseBackoff
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= d.opts.MaxBackoff {
			delay = d.opts.MaxBackoff
			break
		}
	}
	if delay > d.opts.MaxBackoff {
		delay = d.opts.MaxBackoff
	}
	// Jitter in [-20%, +20%] keeps the average delay unchanged.
	jitter := 0.8 + rand.Float64()*0.4
	jittered := time.Duration(float64(delay) * jitter)
	return clamp(jittered, d.opts.BaseBackoff/2, d.opts.MaxBackoff)
}

// sleepFn reads the configured sleep under a lock-free copy; the field is only
// written before the dispatcher is shared.
func (d *Dispatcher) sleepFn(ctx context.Context, wait time.Duration) error {
	return d.sleep(ctx, wait)
}

func clamp(v, lo, hi time.Duration) time.Duration {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// sleepCtx waits for d or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// String renders the queue for a log line.
func (d *Dispatcher) String() string {
	return fmt.Sprintf("queue(workers=%d depth=%d queued=%d)", d.opts.Workers, d.opts.Depth, len(d.jobs))
}
