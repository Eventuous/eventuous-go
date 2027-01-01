// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package subscription

import (
	"context"
	"errors"
	"hash/fnv"
	"log/slog"
	"sync"
)

// Middleware wraps a handler with additional behavior.
//
// Middleware must pass on a context derived from the one it received for the event, as
// with net/http: the pipe and WithPartitioning keep their state for the event in it, and
// only then are settlement and ordering guaranteed. As a fallback, an event passed on with
// a context that carries no other delivery still in progress (one not derived from a
// handler context, or kept from a delivery already settled) is still acknowledged or
// failed correctly, through the message, as long as the message is the one the pipe
// received. Even then, WithPartitioning before the replacement no longer waits for
// hand-offs after it, and WithPartitioning after it cannot tell that order was lost.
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
// Workers start on the first event of a subscription run and stop when the context
// given to Pipe.Send is cancelled (the event's own context when called without a Pipe),
// so the same handler chain can be started again.
// Middleware before this one in Chain sees HandleEvent return at hand-off; put logging
// and tracing after it.
//
// With a limit above 1, events reach the next handler out of receive order, so
// WithPartitioning cannot come after it (see ErrUnorderedPartitioning). Put
// WithPartitioning first instead.
func WithConcurrency(limit int) Middleware {
	return func(next EventHandler) EventHandler {
		w := newAsyncWorker(next, limit, limit*asyncBufferPerWorker)
		w.unordered = limit > 1
		return HandlerFunc(w.send)
	}
}

// ErrUnorderedPartitioning fails an event that reaches WithPartitioning after receive
// order was lost: from a WithConcurrency with a limit above 1, or from an outer
// WithPartitioning with more than one partition whose key for the event differs, which
// keeps order only per its own key. Nesting partitions on the same key is allowed.
var ErrUnorderedPartitioning = errors.New("subscription: WithPartitioning cannot keep per-key order after a hand-off that lost it")

// WithPartitioning distributes events across count goroutines by partition key and
// returns without waiting for them, like WithConcurrency. keyFunc extracts the partition
// key from a ConsumeContext; nil defaults to stream name. Events with the same key always
// go to the same partition, which handles them one at a time, so ordering is preserved
// per key. HandleEvent blocks while the partition has 10 events queued.
//
// A partition takes its next event only once the previous one is fully handled, including
// work that asynchronous middleware after it handed off, so same-key events never run at
// the same time. An event that passes through several asynchronous middleware is settled
// once, when the last of them is done with it.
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
			partitions[i].serial = true
		}

		return HandlerFunc(func(ctx context.Context, msg *ConsumeContext) error {
			if unordered, _ := ctx.Value(unorderedKey{}).(bool); unordered {
				return ErrUnorderedPartitioning
			}
			key := keyFunc(msg)
			// An outer partition keeps order per its own key only: merging its partitions
			// by another key would interleave them in completion order.
			if outer, ok := ctx.Value(partitionKeyKey{}).(string); ok && outer != key {
				return ErrUnorderedPartitioning
			}
			if count > 1 {
				ctx = context.WithValue(ctx, partitionKeyKey{}, key)
			}
			return partitions[hashKey(key, count)].send(ctx, msg)
		})
	}
}

// asyncBufferPerWorker is how many events can wait for each worker goroutine.
const asyncBufferPerWorker = 10

// partitionKeyKey carries, in the context of a handler call, the key of the outer
// partition the event went through; order is kept only per that key.
type partitionKeyKey struct{}

// unorderedKey marks, in the context of a handler call, that the event was handed off by
// a worker that does not keep receive order.
type unorderedKey struct{}

// asyncWork is an event queued for an asyncWorker.
type asyncWork struct {
	ctx  context.Context
	msg  *ConsumeContext
	done func(error)
}

// asyncWorker runs the next handler on a fixed number of goroutines fed by a bounded
// queue, after AsyncHandlingFilter in .NET Eventuous. Each subscription run gets its own
// goroutines and queue, so a handler chain can be reused across runs.
type asyncWorker struct {
	next        EventHandler
	concurrency int
	buffer      int
	serial      bool // wait for work handed off downstream before taking the next event
	unordered   bool // events reach next out of receive order

	mu   sync.Mutex
	runs map[*Pipe]*workerRun // keyed by the pipe of the run; nil for direct calls
}

// workerRun is the goroutines and queue of an asyncWorker for one subscription run.
type workerRun struct {
	pipe  *Pipe
	life  context.Context
	queue chan asyncWork

	// mu guards closing the queue: senders hold it for reading, so the queue is never
	// closed under a send.
	mu     sync.RWMutex
	closed bool
}

func newAsyncWorker(next EventHandler, concurrency, buffer int) *asyncWorker {
	return &asyncWorker{
		next:        next,
		concurrency: concurrency,
		buffer:      buffer,
		runs:        make(map[*Pipe]*workerRun),
	}
}

// send queues msg and returns. It blocks while the queue is full.
func (w *asyncWorker) send(ctx context.Context, msg *ConsumeContext) error {
	// Workers live as long as the subscription run, not a handler call's context. Without
	// a Pipe, the first call's context stands for the run.
	var pipe *Pipe
	life := ctx
	if s := settlementOf(ctx, msg); s != nil {
		pipe, life = s.pipe, s.ctx
		// Found through msg or past a stale value: hand the delivery on in the context.
		ctx = withSettlement(ctx, s)
	}

	// Before queueing, as a worker can be done with the message before the send returns.
	done := msg.Defer(ctx)

	for {
		if err := stopErr(ctx, life); err != nil {
			done(err)
			return err
		}
		r := w.runFor(pipe, life)
		r.mu.RLock()
		if r.closed {
			// Its run ended and it left the map: the next one starts a new run.
			r.mu.RUnlock()
			continue
		}
		err := r.enqueue(ctx, asyncWork{ctx: ctx, msg: msg, done: done})
		r.mu.RUnlock()
		return err
	}
}

// enqueue queues work, or ends it if the call or the run ends first. Call it holding
// r.mu for reading, with r open.
func (r *workerRun) enqueue(ctx context.Context, work asyncWork) error {
	select {
	case r.queue <- work:
		return nil
	case <-ctx.Done():
	case <-r.life.Done():
	}
	err := stopErr(ctx, r.life)
	work.done(err)
	return err
}

// runFor returns the run of pipe, starting one that lasts as long as life if there is
// none or its run has ended.
func (w *asyncWorker) runFor(pipe *Pipe, life context.Context) *workerRun {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r, ok := w.runs[pipe]; ok && r.life.Err() == nil {
		return r
	}
	r := &workerRun{pipe: pipe, life: life, queue: make(chan asyncWork, w.buffer)}
	w.runs[pipe] = r
	w.start(r)
	return r
}

// start starts the goroutines of r, which stop once its context is cancelled and the
// queue is drained.
func (w *asyncWorker) start(r *workerRun) {
	for range w.concurrency {
		go func() {
			for work := range r.queue {
				// Queued before the stop: drop it without handling, it was never decided.
				if err := stopErr(work.ctx, r.life); err != nil {
					work.done(err)
					continue
				}
				ctx := work.ctx
				if w.unordered {
					ctx = context.WithValue(ctx, unorderedKey{}, true)
				}
				if w.serial {
					work.done(handleInScope(ctx, w.next, work.msg))
				} else {
					work.done(w.next.HandleEvent(ctx, work.msg))
				}
			}
		}()
	}
	go func() {
		<-r.life.Done()
		// Out of the map first, so a sender that finds it closed starts a new run, unless
		// one has already replaced it.
		w.mu.Lock()
		if w.runs[r.pipe] == r {
			delete(w.runs, r.pipe)
		}
		w.mu.Unlock()

		r.mu.Lock()
		r.closed = true
		close(r.queue)
		r.mu.Unlock()
	}()
}

// stopErr returns the error of whichever of the handler call's context and the run's
// context has ended, preferring the run's, or nil if neither has.
func stopErr(ctx, life context.Context) error {
	if err := life.Err(); err != nil {
		return err
	}
	return ctx.Err()
}

// hashKey returns a partition index in [0, count) for the given key using FNV-1a.
func hashKey(key string, count int) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum32()) % count
}
