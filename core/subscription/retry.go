// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package subscription

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// BackoffFunc returns the delay before the next attempt. attempt is the
// 1-based number of the attempt that just failed.
type BackoffFunc func(attempt int) time.Duration

// ConstantBackoff waits the same delay between every attempt.
func ConstantBackoff(delay time.Duration) BackoffFunc {
	return func(int) time.Duration {
		return delay
	}
}

// ExponentialBackoff doubles the delay after every failed attempt, starting
// at initial and never exceeding maxDelay.
func ExponentialBackoff(initial, maxDelay time.Duration) BackoffFunc {
	return func(attempt int) time.Duration {
		delay := initial
		for i := 1; i < attempt; i++ {
			if delay > maxDelay/2 {
				return maxDelay
			}
			delay *= 2
		}
		return min(delay, maxDelay)
	}
}

type retryConfig struct {
	backoff     BackoffFunc
	shouldRetry func(error) bool
}

// RetryOption configures WithRetry.
type RetryOption func(*retryConfig)

// RetryBackoff sets the delay between attempts. The default is
// ExponentialBackoff(100ms, 10s).
func RetryBackoff(backoff BackoffFunc) RetryOption {
	return func(c *retryConfig) {
		c.backoff = backoff
	}
}

// RetryIf sets the predicate choosing which handler errors are retried. The
// default retries every error except context.Canceled. A handler's own
// timeout (context.DeadlineExceeded) is retried; the subscription context
// ending stops retrying anyway.
func RetryIf(shouldRetry func(error) bool) RetryOption {
	return func(c *retryConfig) {
		c.shouldRetry = shouldRetry
	}
}

func retryAnyButCanceled(err error) bool {
	return !errors.Is(err, context.Canceled)
}

// WithRetry calls the next handler up to maxAttempts times until it succeeds,
// waiting between attempts as the backoff function says. An error the
// predicate rejects is returned at once. When all attempts fail, the last
// error is returned wrapped. When ctx is cancelled while waiting, the wait is
// abandoned and the returned error matches both ctx.Err() and the last
// handler error. A maxAttempts below 1 is treated as 1.
//
// WithRetry runs synchronously in the caller's goroutine: it returns only
// after the handler succeeded or retrying stopped, so it should sit inside
// WithConcurrency or WithPartitioning to retry a single event without
// blocking the others.
func WithRetry(maxAttempts int, opts ...RetryOption) Middleware {
	cfg := retryConfig{
		backoff:     ExponentialBackoff(100*time.Millisecond, 10*time.Second),
		shouldRetry: retryAnyButCanceled,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	maxAttempts = max(maxAttempts, 1)

	return func(next EventHandler) EventHandler {
		return HandlerFunc(func(ctx context.Context, msg *ConsumeContext) error {
			for attempt := 1; ; attempt++ {
				err := next.HandleEvent(ctx, msg)
				if err == nil || !cfg.shouldRetry(err) {
					return err
				}
				if attempt == maxAttempts {
					return fmt.Errorf("handler failed after %d attempts: %w", attempt, err)
				}
				if waitErr := sleepCtx(ctx, cfg.backoff(attempt)); waitErr != nil {
					return errors.Join(waitErr, err)
				}
			}
		})
	}
}

// sleepCtx waits for d or until ctx is done, whichever comes first. It
// returns ctx.Err() even when the timer fired, as both can be ready at once.
func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
	return ctx.Err()
}
