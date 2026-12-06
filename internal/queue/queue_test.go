package queue

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/77taibai/openwebui-gateway/internal/provider"
)

// fakeLimiter records charges and never blocks, so tests control timing.
type fakeLimiter struct {
	mu      sync.Mutex
	charges []int
	pauses  []time.Duration
	block   chan struct{}
}

func (f *fakeLimiter) Acquire(ctx context.Context, tokens int) error {
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	f.charges = append(f.charges, tokens)
	f.mu.Unlock()
	return nil
}

func (f *fakeLimiter) Penalize(d time.Duration) {
	f.mu.Lock()
	f.pauses = append(f.pauses, d)
	f.mu.Unlock()
}

func (f *fakeLimiter) chargeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.charges)
}

func (f *fakeLimiter) pauseCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pauses)
}

// noSleep makes retries instant.
func noSleep(context.Context, time.Duration) error { return nil }

func newTestDispatcher(t *testing.T, limit Limiter, opts Options) *Dispatcher {
	t.Helper()
	d := New(limit, opts)
	d.SetSleep(noSleep)
	t.Cleanup(d.Close)
	return d
}

func rateLimitError() error {
	return &provider.HTTPError{Source: "siliconflow", StatusCode: 429, Body: "TPM limit reached"}
}

func TestSubmitRunsCallOnce(t *testing.T) {
	limit := &fakeLimiter{}
	d := newTestDispatcher(t, limit, Options{Workers: 2})

	var calls atomic.Int32
	err := d.Submit(context.Background(), 10, func(context.Context) error {
		calls.Add(1)
		return nil
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1", got)
	}
	if got := limit.chargeCount(); got != 1 {
		t.Fatalf("charges = %d, want 1", got)
	}
	if got := limit.charges[0]; got != 10 {
		t.Fatalf("charged %d tokens, want 10", got)
	}
}

func TestSubmitRetriesRateLimit(t *testing.T) {
	limit := &fakeLimiter{}
	d := newTestDispatcher(t, limit, Options{Workers: 1, BaseBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond})

	var calls atomic.Int32
	err := d.Submit(context.Background(), 1, func(context.Context) error {
		if calls.Add(1) < 3 {
			return rateLimitError()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("calls = %d, want 3", got)
	}
	// Each failed attempt must pause the shared budget.
	if got := limit.pauseCount(); got != 2 {
		t.Fatalf("pauses = %d, want 2", got)
	}
}

func TestSubmitDoesNotRetryBadRequest(t *testing.T) {
	limit := &fakeLimiter{}
	d := newTestDispatcher(t, limit, Options{Workers: 1, BaseBackoff: time.Millisecond})

	want := &provider.HTTPError{Source: "siliconflow", StatusCode: 400, Body: "invalid input"}
	var calls atomic.Int32
	err := d.Submit(context.Background(), 1, func(context.Context) error {
		calls.Add(1)
		return want
	})
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want the upstream error", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("calls = %d, want 1", got)
	}
}

func TestSubmitStopsAtMaxAttempts(t *testing.T) {
	limit := &fakeLimiter{}
	d := newTestDispatcher(t, limit, Options{
		Workers:     1,
		MaxAttempts: 2,
		BaseBackoff: time.Millisecond,
		MaxBackoff:  time.Millisecond,
	})

	var calls atomic.Int32
	err := d.Submit(context.Background(), 1, func(context.Context) error {
		calls.Add(1)
		return rateLimitError()
	})
	if err == nil {
		t.Fatal("Submit succeeded, want an error")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want 2", got)
	}
}

func TestSubmitHonoursContextCancellation(t *testing.T) {
	limit := &fakeLimiter{block: make(chan struct{})}
	d := newTestDispatcher(t, limit, Options{Workers: 1})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- d.Submit(ctx, 1, func(context.Context) error { return nil })
	}()

	time.Sleep(10 * time.Millisecond)
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Submit did not return after cancellation")
	}
}

func TestSubmitBlocksWhenQueueIsFull(t *testing.T) {
	limit := &fakeLimiter{}
	d := newTestDispatcher(t, limit, Options{Workers: 1, Depth: 1})

	// One call occupies the worker, one fills the queue.
	ctx := context.Background()
	first := make(chan struct{})
	go func() {
		_ = d.Submit(ctx, 1, func(context.Context) error {
			<-first
			return nil
		})
	}()
	time.Sleep(10 * time.Millisecond)

	secondDone := make(chan struct{})
	go func() {
		_ = d.Submit(ctx, 1, func(context.Context) error { return nil })
		close(secondDone)
	}()
	time.Sleep(10 * time.Millisecond)

	select {
	case <-secondDone:
		t.Fatal("third Submit returned, want it to block on a full queue")
	default:
	}

	close(first)
	select {
	case <-secondDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Submit did not unblock")
	}
}

func TestCloseRejectsNewWork(t *testing.T) {
	limit := &fakeLimiter{}
	d := New(limit, Options{Workers: 1})
	d.SetSleep(noSleep)
	d.Close()

	if err := d.Submit(context.Background(), 1, func(context.Context) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("err = %v, want ErrClosed", err)
	}
}

func TestCloseWaitsForInFlightWork(t *testing.T) {
	limit := &fakeLimiter{}
	d := New(limit, Options{Workers: 1})
	d.SetSleep(noSleep)

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- d.Submit(context.Background(), 1, func(context.Context) error {
			close(started)
			<-release
			return nil
		})
	}()

	<-started
	closed := make(chan struct{})
	go func() {
		d.Close()
		close(closed)
	}()

	select {
	case <-closed:
		t.Fatal("Close returned while a call was in flight")
	case <-time.After(20 * time.Millisecond):
	}

	close(release)
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return")
	}
	if err := <-done; err != nil {
		t.Fatalf("Submit: %v", err)
	}
}

func TestBackoffGrowsAndIsCapped(t *testing.T) {
	d := New(&fakeLimiter{}, Options{BaseBackoff: 10 * time.Millisecond, MaxBackoff: 100 * time.Millisecond})

	for attempt, want := range map[int]time.Duration{1: 10, 2: 20, 3: 40, 4: 80, 10: 100} {
		got := d.backoff(attempt)
		// Jitter is ±20%, so compare against the range.
		lo := time.Duration(float64(want) * 0.8 * float64(time.Millisecond))
		hi := time.Duration(float64(want) * 1.2 * float64(time.Millisecond))
		if got < lo || got > hi {
			t.Fatalf("backoff(%d) = %v, want within [%v, %v]", attempt, got, lo, hi)
		}
	}
}

func TestRetryAfterHintWins(t *testing.T) {
	limit := &fakeLimiter{}
	d := newTestDispatcher(t, limit, Options{Workers: 1, BaseBackoff: time.Millisecond, MaxBackoff: time.Minute})
	d.SetRetryAfter(func(error) (time.Duration, bool) { return 5 * time.Second, true })

	wait, retry := d.retryDelay(rateLimitError(), 1)
	if !retry {
		t.Fatal("retry = false, want true")
	}
	if wait != 5*time.Second {
		t.Fatalf("wait = %v, want 5s", wait)
	}
}

func TestRetryableClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"429", rateLimitError(), true},
		{"500", &provider.HTTPError{StatusCode: 500}, true},
		{"503", &provider.HTTPError{StatusCode: 503}, true},
		{"400", &provider.HTTPError{StatusCode: 400}, false},
		{"401", &provider.HTTPError{StatusCode: 401}, false},
		{"canceled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
	}
	for _, tc := range cases {
		if got := Retryable(tc.err); got != tc.want {
			t.Errorf("%s: Retryable = %v, want %v", tc.name, got, tc.want)
		}
	}
}
