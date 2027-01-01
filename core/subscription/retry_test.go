// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package subscription_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eventuous/eventuous-go/core/subscription"
)

var (
	errTransient = errors.New("transient")
	errPermanent = errors.New("permanent")
)

// failingHandler fails with the errors in order, then succeeds.
func failingHandler(calls *atomic.Int32, errs ...error) subscription.EventHandler {
	return subscription.HandlerFunc(func(_ context.Context, _ *subscription.ConsumeContext) error {
		n := int(calls.Add(1))
		if n <= len(errs) {
			return errs[n-1]
		}
		return nil
	})
}

func TestWithRetry(t *testing.T) {
	noWait := subscription.RetryBackoff(subscription.ConstantBackoff(0))
	onlyTransient := subscription.RetryIf(func(err error) bool { return errors.Is(err, errTransient) })

	tests := []struct {
		name        string
		maxAttempts int
		opts        []subscription.RetryOption
		errs        []error
		wantCalls   int32
		wantErr     error
	}{
		{
			name:        "success on first attempt",
			maxAttempts: 3,
			opts:        []subscription.RetryOption{noWait},
			wantCalls:   1,
		},
		{
			name:        "succeeds after transient failures",
			maxAttempts: 3,
			opts:        []subscription.RetryOption{noWait},
			errs:        []error{errTransient, errTransient},
			wantCalls:   3,
		},
		{
			name:        "gives up after max attempts",
			maxAttempts: 3,
			opts:        []subscription.RetryOption{noWait},
			errs:        []error{errTransient, errTransient, errTransient, errTransient},
			wantCalls:   3,
			wantErr:     errTransient,
		},
		{
			name:        "predicate rejects error",
			maxAttempts: 5,
			opts:        []subscription.RetryOption{noWait, onlyTransient},
			errs:        []error{errTransient, errPermanent},
			wantCalls:   2,
			wantErr:     errPermanent,
		},
		{
			name:        "cancellation is not retried by default",
			maxAttempts: 5,
			opts:        []subscription.RetryOption{noWait},
			errs:        []error{context.Canceled},
			wantCalls:   1,
			wantErr:     context.Canceled,
		},
		{
			name:        "handler timeout is retried by default",
			maxAttempts: 5,
			opts:        []subscription.RetryOption{noWait},
			errs:        []error{context.DeadlineExceeded, context.DeadlineExceeded},
			wantCalls:   3,
		},
		{
			name:        "max attempts below one runs once",
			maxAttempts: 0,
			opts:        []subscription.RetryOption{noWait},
			errs:        []error{errTransient},
			wantCalls:   1,
			wantErr:     errTransient,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			h := subscription.Chain(failingHandler(&calls, tt.errs...), subscription.WithRetry(tt.maxAttempts, tt.opts...))

			err := h.HandleEvent(context.Background(), makeMsg("test-1"))

			if tt.wantErr == nil && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("got error %v, want %v", err, tt.wantErr)
			}
			if got := calls.Load(); got != tt.wantCalls {
				t.Fatalf("got %d calls, want %d", got, tt.wantCalls)
			}
		})
	}
}

func TestWithRetry_PassesAttemptToBackoff(t *testing.T) {
	var attempts []int
	backoff := func(attempt int) time.Duration {
		attempts = append(attempts, attempt)
		return 0
	}
	var calls atomic.Int32
	h := subscription.WithRetry(4, subscription.RetryBackoff(backoff))(
		failingHandler(&calls, errTransient, errTransient, errTransient, errTransient),
	)

	_ = h.HandleEvent(context.Background(), makeMsg("test-1"))

	want := []int{1, 2, 3}
	if len(attempts) != len(want) {
		t.Fatalf("got backoff attempts %v, want %v", attempts, want)
	}
	for i := range want {
		if attempts[i] != want[i] {
			t.Fatalf("got backoff attempts %v, want %v", attempts, want)
		}
	}
}

func TestWithRetry_Cancellation(t *testing.T) {
	tests := []struct {
		name      string
		cancel    func(context.CancelFunc) // how the context gets cancelled
		wantCalls int32
	}{
		{
			name:      "cancelled during backoff",
			cancel:    func(cancel context.CancelFunc) { time.AfterFunc(20*time.Millisecond, cancel) },
			wantCalls: 1,
		},
		{
			name:      "cancelled before first attempt",
			cancel:    func(cancel context.CancelFunc) { cancel() },
			wantCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var calls atomic.Int32
			h := subscription.WithRetry(5, subscription.RetryBackoff(subscription.ConstantBackoff(time.Hour)))(
				failingHandler(&calls, errTransient, errTransient, errTransient, errTransient, errTransient),
			)

			tt.cancel(cancel)

			done := make(chan error, 1)
			go func() { done <- h.HandleEvent(ctx, makeMsg("test-1")) }()

			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("got error %v, want context.Canceled", err)
				}
				if !errors.Is(err, errTransient) {
					t.Fatalf("got error %v, want it to carry the handler error", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("WithRetry did not return after context cancellation")
			}
			if got := calls.Load(); got != tt.wantCalls {
				t.Fatalf("got %d calls, want %d", got, tt.wantCalls)
			}
		})
	}
}

// TestWithRetry_SubscriptionDeadline checks that a handler timeout is retried
// only while the subscription context is live: once its deadline passes,
// retrying stops.
func TestWithRetry_SubscriptionDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	var calls atomic.Int32
	h := subscription.WithRetry(5, subscription.RetryBackoff(subscription.ConstantBackoff(time.Hour)))(
		failingHandler(&calls, context.DeadlineExceeded, context.DeadlineExceeded),
	)

	type result struct{ err, ctxErr error }
	done := make(chan result, 1)
	go func() {
		err := h.HandleEvent(ctx, makeMsg("test-1"))
		done <- result{err: err, ctxErr: ctx.Err()}
	}()

	select {
	case r := <-done:
		// The handler error is DeadlineExceeded too, so check separately
		// that WithRetry waited for the subscription deadline to pass.
		if !errors.Is(r.ctxErr, context.DeadlineExceeded) {
			t.Fatalf("WithRetry returned before the subscription deadline (ctx.Err() = %v)", r.ctxErr)
		}
		if !errors.Is(r.err, context.DeadlineExceeded) {
			t.Fatalf("got error %v, want context.DeadlineExceeded", r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WithRetry did not return after the subscription deadline")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("got %d calls, want 1", got)
	}
}

// TestWithRetry_CancelledWhenTimerFires covers the timer and ctx.Done() being
// ready at the same time: the handler must not run again.
func TestWithRetry_CancelledWhenTimerFires(t *testing.T) {
	for range 200 {
		ctx, cancel := context.WithCancel(context.Background())
		backoff := func(int) time.Duration {
			cancel()
			return time.Nanosecond
		}

		var calls atomic.Int32
		h := subscription.WithRetry(3, subscription.RetryBackoff(backoff))(failingHandler(&calls, errTransient))

		err := h.HandleEvent(ctx, makeMsg("test-1"))
		cancel()

		if !errors.Is(err, context.Canceled) || !errors.Is(err, errTransient) {
			t.Fatalf("got error %v, want context.Canceled and the handler error", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("got %d calls, want 1", got)
		}
	}
}

func TestExponentialBackoff(t *testing.T) {
	backoff := subscription.ExponentialBackoff(100*time.Millisecond, time.Second)

	tests := []struct {
		attempt int
		want    time.Duration
	}{
		{attempt: 1, want: 100 * time.Millisecond},
		{attempt: 2, want: 200 * time.Millisecond},
		{attempt: 3, want: 400 * time.Millisecond},
		{attempt: 4, want: 800 * time.Millisecond},
		{attempt: 5, want: time.Second},
		{attempt: 100, want: time.Second},
	}

	// An odd cap must not swallow an exact doubling below it.
	if got := subscription.ExponentialBackoff(2, 5)(2); got != 4 {
		t.Errorf("odd cap: got %v, want 4ns", got)
	}

	for _, tt := range tests {
		if got := backoff(tt.attempt); got != tt.want {
			t.Errorf("attempt %d: got %v, want %v", tt.attempt, got, tt.want)
		}
	}
}

func TestConstantBackoff(t *testing.T) {
	backoff := subscription.ConstantBackoff(250 * time.Millisecond)
	for _, attempt := range []int{1, 2, 10} {
		if got := backoff(attempt); got != 250*time.Millisecond {
			t.Errorf("attempt %d: got %v, want 250ms", attempt, got)
		}
	}
}
