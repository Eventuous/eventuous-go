// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package subscription

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
)

// AckFunc acknowledges that a message was handled. An error from it fails the message.
type AckFunc func(ctx context.Context, msg *ConsumeContext) error

// NackFunc reports that handling a message failed.
type NackFunc func(ctx context.Context, msg *ConsumeContext, err error)

// Pipe passes messages to a handler and settles each one once, when it is fully handled,
// even if asynchronous middleware or the handler finish it after Send has returned.
// Subscriptions use it instead of calling the handler directly.
type Pipe struct {
	handler EventHandler
	pending sync.WaitGroup
}

// NewPipe creates a pipe for the given handler chain.
func NewPipe(handler EventHandler) *Pipe {
	return &Pipe{handler: handler}
}

// Send runs the handler for msg and returns once the handler has returned, which for
// asynchronous middleware means once the message is queued. It blocks while their buffers
// are full.
//
// The message is settled once: with ack when every worker that took it is done, or with
// nack as soon as one of them fails. A message whose handling ends with the cancellation
// of ctx is neither acknowledged nor failed, so it is delivered again next time; one that
// a worker still completes successfully is acknowledged. Send does not call the handler
// once ctx is cancelled. Either callback may be nil, and both receive msg, also when
// middleware passed another message on.
//
// ctx is the subscription run's context: pass the same one to every Send of a run.
// Asynchronous middleware runs its workers until it is cancelled.
//
// If the handler panics, the message is dropped, even while parts it deferred still run,
// and the panic goes on.
func (p *Pipe) Send(ctx context.Context, msg *ConsumeContext, ack AckFunc, nack NackFunc) {
	p.pending.Add(1)
	s := &settlement{pipe: p, msg: msg, ctx: ctx, ack: ack, nack: nack, release: p.pending.Done}
	// In the handler's context, so a message that middleware builds or copies and passes on
	// still belongs to this delivery, and on msg, for middleware that replaces the context.
	msg.settlement = s
	ctx = context.WithValue(ctx, settlementKey{}, s)
	s.workers.Store(1)
	done := deferPart(ctx, s)
	if err := ctx.Err(); err != nil {
		done(err)
		return
	}

	returned := false
	defer func() {
		if !returned {
			// Release Wait, which the panicking goroutine may be deferring, without settling,
			// also when a part it deferred never ends.
			s.settled.Store(true)
			s.releaseOnce()
			done(nil)
		}
	}()
	err := p.handler.HandleEvent(ctx, msg)
	returned = true
	done(err)
}

// Wait blocks until every message passed to Send is settled or dropped. Cancel the context
// given to Send first, so that asynchronous middleware stops taking new work.
func (p *Pipe) Wait() {
	p.pending.Wait()
}

// Defer tells the pipe that msg is still being handled after HandleEvent returns.
// Call it before HandleEvent returns, with the context HandleEvent received, then call
// the returned function exactly once with the outcome; the message is settled when every
// deferred part, and HandleEvent itself, are done. Later calls are ignored.
//
// The delivery is found through ctx, so the message may be one that middleware built or
// copied, or else through the message, for a context middleware replaced. Without a Pipe
// (a handler called directly) the returned function only tells an enclosing
// WithPartitioning that the part is done.
func (m *ConsumeContext) Defer(ctx context.Context) func(err error) {
	s := settlementOf(ctx, m)
	if s != nil && !s.join() {
		s = nil // a context kept from a delivery that is already settled
	}
	return deferPart(ctx, s)
}

// deferPart registers a part of the message with s, if any, and with the scope in ctx, if
// any, and returns the function that ends it.
func deferPart(ctx context.Context, s *settlement) func(err error) {
	sc, _ := ctx.Value(scopeKey{}).(*handlingScope)
	if s == nil && sc == nil {
		return func(error) {}
	}
	if sc != nil {
		sc.pending.Add(1)
	}
	var once sync.Once
	return func(err error) {
		once.Do(func() {
			if s != nil {
				s.end(err)
			}
			if sc != nil {
				sc.pending.Done()
			}
		})
	}
}

// settlementKey carries, in the context of a handler call, the settlement of the message
// the pipe received.
type settlementKey struct{}

// settlementOf returns the settlement of the delivery a handler call belongs to: the one
// in ctx, or else the one msg carries, whichever is not settled yet, or nil without a Pipe.
//
// The context comes first: a message copied from an earlier delivery carries that one. A
// settled one in ctx is a context kept from an earlier delivery.
func settlementOf(ctx context.Context, msg *ConsumeContext) *settlement {
	if s, ok := ctx.Value(settlementKey{}).(*settlement); ok && s.live() {
		return s
	}
	if s := msg.settlement; s != nil && s.live() {
		return s
	}
	return nil
}

// withSettlement returns ctx carrying s, so handlers after a hand-off find it there.
func withSettlement(ctx context.Context, s *settlement) context.Context {
	if cur, _ := ctx.Value(settlementKey{}).(*settlement); cur == s {
		return ctx
	}
	return context.WithValue(ctx, settlementKey{}, s)
}

// handlingScope collects the parts of a message deferred while one worker runs the next
// handler, so that worker can wait for them.
type handlingScope struct {
	pending sync.WaitGroup
}

// scopeKey carries the handlingScope of a handler call in its context.
type scopeKey struct{}

// handleInScope runs next for msg and waits until every part deferred under it is done,
// including parts that asynchronous workers after it defer later.
//
// The scope travels in the context given to next, so each handler call sees the scope it
// was called in, and nothing shared is mutated: a middleware that defers after a nested
// partition took the message still joins this scope, and the nested partition's worker
// waits for its own scope before its deferred part ends.
func handleInScope(ctx context.Context, next EventHandler, msg *ConsumeContext) error {
	sc := &handlingScope{}
	err := next.HandleEvent(context.WithValue(ctx, scopeKey{}, sc), msg)
	if s := settlementOf(ctx, msg); err != nil && s != nil {
		// Settle the failure now rather than after the deferred parts finish.
		s.failed(err)
	}
	sc.pending.Wait()
	return err
}

// settlement tracks the workers handling one message, after AsyncConsumeContext in .NET Eventuous.
type settlement struct {
	pipe    *Pipe
	msg     *ConsumeContext // as the pipe received it
	ctx     context.Context
	ack     AckFunc
	nack    NackFunc
	release func()

	workers  atomic.Int32
	settled  atomic.Bool
	released atomic.Bool
}

// end records that one worker is done with the message.
func (s *settlement) end(err error) {
	if err != nil {
		s.failed(err)
	}

	if s.workers.Add(-1) != 0 {
		return
	}
	defer s.releaseOnce()

	if !s.trySettle() || s.ack == nil {
		return
	}
	if ackErr := s.ack(s.ctx, s.msg); ackErr != nil && !s.stopping(ackErr) {
		s.fail(ackErr)
	}
}

// failed records that handling the message ended with err.
func (s *settlement) failed(err error) {
	if s.stopping(err) {
		// Never decided: don't ack, so it is delivered again.
		s.settled.Store(true)
	} else if s.trySettle() {
		// A failure is final, no need to wait for the other workers.
		s.fail(err)
	}
}

// live reports whether some worker still handles the message.
func (s *settlement) live() bool {
	return s.workers.Load() > 0
}

// join adds a worker, unless the last one has already ended.
func (s *settlement) join() bool {
	for {
		n := s.workers.Load()
		if n <= 0 {
			return false
		}
		if s.workers.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// releaseOnce releases Wait for the message, the first time it is called.
func (s *settlement) releaseOnce() {
	if s.released.CompareAndSwap(false, true) {
		s.release()
	}
}

func (s *settlement) trySettle() bool {
	return s.settled.CompareAndSwap(false, true)
}

func (s *settlement) fail(err error) {
	if s.nack != nil {
		s.nack(s.ctx, s.msg, err)
	}
}

// stopping reports whether err is the subscription stopping rather than the message failing.
func (s *settlement) stopping(err error) bool {
	ctxErr := s.ctx.Err()
	return ctxErr != nil && errors.Is(err, ctxErr)
}
