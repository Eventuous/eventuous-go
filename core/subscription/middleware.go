// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package subscription

import (
	"context"
	"hash/fnv"
	"log/slog"
	"sync"
)

// Middleware wraps a handler with additional behavior.
type Middleware func(EventHandler) EventHandler

// Chain applies middleware in order: first middleware is outermost.
//
// Example: Chain(h, A, B, C) produces A(B(C(h))), so execution order is
// A-before → B-before → C-before → h → C-after → B-after → A-after.
func Chain(handler EventHandler, mw ...Middleware) EventHandler {
	for i := len(mw) - 1; i >= 0; i-- {
		handler = mw[i](handler)
	}
	return handler
}

// WithLogging logs event processing at debug level.
func WithLogging(logger *slog.Logger) Middleware {
	return func(next EventHandler) EventHandler {
		return HandlerFunc(func(ctx context.Context, msg *ConsumeContext) error {
			logger.Debug("handling event",
				"type", msg.EventType,
				"stream", msg.Stream,
				"position", msg.Position,
			)
			err := next.HandleEvent(ctx, msg)
			if err != nil {
				logger.Debug("event handler error",
					"type", msg.EventType,
					"error", err,
				)
			} else {
				logger.Debug("event handled",
					"type", msg.EventType,
				)
			}
			return err
		})
	}
}

// WithConcurrency hands events off to up to limit goroutines and returns without
// waiting for them, so the subscription can receive the next event. HandleEvent blocks
// while limit*10 events are queued. Each event is settled when the handler is done with
// it (see Pipe), so events complete, and are acknowledged, out of order.
//
// Workers start on the first event and stop when that event's context is cancelled.
// Middleware before this one in Chain sees HandleEvent return at hand-off; put logging
// and tracing after it.
func WithConcurrency(limit int) Middleware {
	return func(next EventHandler) EventHandler {
		w := newAsyncWorker(next, limit, limit*asyncBufferPerWorker)
		return HandlerFunc(w.send)
	}
}

// WithPartitioning distributes events across count goroutines by partition key and
// returns without waiting for them, like WithConcurrency. keyFunc extracts the partition
// key from a ConsumeContext; nil defaults to stream name. Events with the same key always
// go to the same partition, which handles them one at a time, so ordering is preserved
// per key. HandleEvent blocks while the partition has 10 events queued.
//
// An event that passes through several asynchronous middleware is settled once, when the
// last of them is done with it.
func WithPartitioning(count int, keyFunc func(*ConsumeContext) string) Middleware {
	if keyFunc == nil {
		keyFunc = func(msg *ConsumeContext) string {
			return msg.Stream.String()
		}
	}

	return func(next EventHandler) EventHandler {
		partitions := make([]*asyncWorker, count)
		for i := range partitions {
			partitions[i] = newAsyncWorker(next, 1, asyncBufferPerWorker)
		}

		return HandlerFunc(func(ctx context.Context, msg *ConsumeContext) error {
			return partitions[hashKey(keyFunc(msg), count)].send(ctx, msg)
		})
	}
}

// asyncBufferPerWorker is how many events can wait for each worker goroutine.
const asyncBufferPerWorker = 10

// asyncWork is an event queued for an asyncWorker.
type asyncWork struct {
	ctx  context.Context
	msg  *ConsumeContext
	done func(error)
}

// asyncWorker runs the next handler on a fixed number of goroutines fed by a bounded
// queue, after AsyncHandlingFilter in .NET Eventuous.
type asyncWorker struct {
	next        EventHandler
	concurrency int
	queue       chan asyncWork
	start       sync.Once

	// mu guards closing the queue: senders hold it for reading, so the queue is never
	// closed under a send.
	mu     sync.RWMutex
	closed bool
}

func newAsyncWorker(next EventHandler, concurrency, buffer int) *asyncWorker {
	return &asyncWorker{
		next:        next,
		concurrency: concurrency,
		queue:       make(chan asyncWork, buffer),
	}
}

// send queues msg and returns. It blocks while the queue is full.
func (w *asyncWorker) send(ctx context.Context, msg *ConsumeContext) error {
	w.start.Do(func() { w.run(ctx) })

	// Before queueing, as a worker can be done with the message before the send returns.
	done := msg.Defer()

	w.mu.RLock()
	defer w.mu.RUnlock()

	if w.closed {
		done(context.Canceled)
		return context.Canceled
	}
	select {
	case w.queue <- asyncWork{ctx: ctx, msg: msg, done: done}:
		return nil
	case <-ctx.Done():
		done(ctx.Err())
		return ctx.Err()
	}
}

// run starts the goroutines, which stop once ctx is cancelled and the queue is drained.
func (w *asyncWorker) run(ctx context.Context) {
	for range w.concurrency {
		go func() {
			for work := range w.queue {
				// Queued before the stop: drop it without handling, it was never decided.
				if err := work.ctx.Err(); err != nil {
					work.done(err)
					continue
				}
				work.done(w.next.HandleEvent(work.ctx, work.msg))
			}
		}()
	}
	go func() {
		<-ctx.Done()
		w.mu.Lock()
		w.closed = true
		close(w.queue)
		w.mu.Unlock()
	}()
}

// hashKey returns a partition index in [0, count) for the given key using FNV-1a.
func hashKey(key string, count int) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum32()) % count
}
