// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package subscription_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eventuous/eventuous-go/core/subscription"
)

// settlements records the acks and nacks a pipe makes.
type settlements struct {
	mu     sync.Mutex
	acked  []uint64 // sequences, in ack order
	nacked []error
	signal chan struct{}
}

func newSettlements() *settlements {
	return &settlements{signal: make(chan struct{}, 1000)}
}

func (s *settlements) ack(_ context.Context, msg *subscription.ConsumeContext) error {
	s.mu.Lock()
	s.acked = append(s.acked, msg.Sequence)
	s.mu.Unlock()
	s.signal <- struct{}{}
	return nil
}

func (s *settlements) nack(_ context.Context, _ *subscription.ConsumeContext, err error) {
	s.mu.Lock()
	s.nacked = append(s.nacked, err)
	s.mu.Unlock()
	s.signal <- struct{}{}
}

func (s *settlements) ackCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.acked)
}

func (s *settlements) ackOrder() []uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]uint64(nil), s.acked...)
}

func (s *settlements) nackErrors() []error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]error(nil), s.nacked...)
}

// waitAcked waits until n messages are acknowledged.
func (s *settlements) waitAcked(t *testing.T, n int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for s.ackCount() < n {
		select {
		case <-s.signal:
		case <-deadline:
			t.Fatalf("timeout: %d of %d messages acknowledged", s.ackCount(), n)
		}
	}
}

func TestPipe_SynchronousHandler(t *testing.T) {
	wantErr := errors.New("boom")

	tests := []struct {
		name      string
		err       error
		wantAcks  int
		wantNacks int
	}{
		{name: "success acks", err: nil, wantAcks: 1},
		{name: "failure nacks", err: wantErr, wantNacks: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := subscription.HandlerFunc(func(context.Context, *subscription.ConsumeContext) error {
				return tt.err
			})
			pipe := subscription.NewPipe(h)
			acks := newSettlements()
			pipe.Send(context.Background(), makeMsg("test-1"), acks.ack, acks.nack)
			pipe.Wait()

			if got := acks.ackCount(); got != tt.wantAcks {
				t.Errorf("acks = %d, want %d", got, tt.wantAcks)
			}
			if got := len(acks.nackErrors()); got != tt.wantNacks {
				t.Errorf("nacks = %d, want %d", got, tt.wantNacks)
			}
		})
	}
}

// TestPipe_AckErrorFails verifies that a failing ack fails the message.
func TestPipe_AckErrorFails(t *testing.T) {
	ackErr := errors.New("checkpoint store down")
	pipe := subscription.NewPipe(noopHandler())
	var got error
	pipe.Send(context.Background(), makeMsg("test-1"),
		func(context.Context, *subscription.ConsumeContext) error { return ackErr },
		func(_ context.Context, _ *subscription.ConsumeContext, err error) { got = err },
	)
	pipe.Wait()
	if !errors.Is(got, ackErr) {
		t.Errorf("nack error = %v, want %v", got, ackErr)
	}
}

// TestPipe_OutOfOrderCompletion verifies that each message is acknowledged once, when its
// own handler finishes, whatever the order.
func TestPipe_OutOfOrderCompletion(t *testing.T) {
	const total = 5
	gates := make([]chan struct{}, total+1)
	for i := range gates {
		gates[i] = make(chan struct{})
	}

	h := subscription.HandlerFunc(func(_ context.Context, msg *subscription.ConsumeContext) error {
		<-gates[msg.Sequence]
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pipe := subscription.NewPipe(subscription.Chain(h, subscription.WithConcurrency(total)))
	acks := newSettlements()
	for i := 1; i <= total; i++ {
		msg := makeMsg("test-1")
		msg.Sequence = uint64(i)
		pipe.Send(ctx, msg, acks.ack, acks.nack)
	}

	for i := total; i >= 1; i-- {
		close(gates[i])
		acks.waitAcked(t, total-i+1)
	}
	cancel()
	pipe.Wait()

	order := acks.ackOrder()
	for i, seq := range order {
		if want := uint64(total - i); seq != want {
			t.Fatalf("ack order = %v, want reverse", order)
		}
	}
}

// TestPipe_NestedAsyncSettlesOnce verifies that a message passing through partitioning and
// then concurrency is settled once, after the last worker is done with it.
func TestPipe_NestedAsyncSettlesOnce(t *testing.T) {
	wantErr := errors.New("boom")

	tests := []struct {
		name      string
		err       error
		wantAcks  int
		wantNacks int
	}{
		{name: "success", err: nil, wantAcks: 1},
		{name: "failure", err: wantErr, wantNacks: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			release := make(chan struct{})
			var handled atomic.Bool
			h := subscription.HandlerFunc(func(context.Context, *subscription.ConsumeContext) error {
				<-release
				handled.Store(true)
				return tt.err
			})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			chain := subscription.Chain(h,
				subscription.WithPartitioning(2, nil),
				subscription.WithConcurrency(2),
			)
			pipe := subscription.NewPipe(chain)

			var acks, nacks atomic.Int32
			var settledEarly atomic.Bool
			settled := make(chan struct{}, 2)
			pipe.Send(ctx, makeMsg("test-1"),
				func(context.Context, *subscription.ConsumeContext) error {
					settledEarly.Store(!handled.Load())
					acks.Add(1)
					settled <- struct{}{}
					return nil
				},
				func(context.Context, *subscription.ConsumeContext, error) {
					settledEarly.Store(!handled.Load())
					nacks.Add(1)
					settled <- struct{}{}
				},
			)

			// The partition worker has handed off to the concurrency worker by now or soon;
			// nothing may settle before the handler is released.
			select {
			case <-settled:
				t.Fatal("message settled before the handler finished")
			case <-time.After(50 * time.Millisecond):
			}
			close(release)
			<-settled
			cancel()
			pipe.Wait()

			if settledEarly.Load() {
				t.Error("message settled before the handler finished")
			}
			if got := int(acks.Load()); got != tt.wantAcks {
				t.Errorf("acks = %d, want %d", got, tt.wantAcks)
			}
			if got := int(nacks.Load()); got != tt.wantNacks {
				t.Errorf("nacks = %d, want %d", got, tt.wantNacks)
			}
		})
	}
}

// TestPipe_StoppingDropsMessages verifies that messages still being handled or queued when
// the context is cancelled are neither acknowledged nor failed, and that Wait returns.
func TestPipe_StoppingDropsMessages(t *testing.T) {
	var calls atomic.Int32
	h := subscription.HandlerFunc(func(ctx context.Context, _ *subscription.ConsumeContext) error {
		calls.Add(1)
		<-ctx.Done()
		return ctx.Err()
	})

	ctx, cancel := context.WithCancel(context.Background())
	pipe := subscription.NewPipe(subscription.Chain(h, subscription.WithConcurrency(1)))
	acks := newSettlements()
	for range 5 {
		pipe.Send(ctx, makeMsg("test-1"), acks.ack, acks.nack)
	}
	cancel()

	waited := make(chan struct{})
	go func() {
		pipe.Wait()
		close(waited)
	}()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after cancellation")
	}

	if n := acks.ackCount(); n != 0 {
		t.Errorf("acks = %d, want 0", n)
	}
	if errs := acks.nackErrors(); len(errs) != 0 {
		t.Errorf("nacks = %v, want none", errs)
	}
	if n := calls.Load(); n > 1 {
		t.Errorf("handler called %d times, want queued messages dropped without handling", n)
	}
}

// TestPipe_HandlerDefers verifies that a handler can finish a message after returning.
func TestPipe_HandlerDefers(t *testing.T) {
	finish := make(chan func(error), 1)
	h := subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
		finish <- msg.Defer(ctx)
		return nil
	})

	pipe := subscription.NewPipe(h)
	acks := newSettlements()
	pipe.Send(context.Background(), makeMsg("test-1"), acks.ack, acks.nack)

	if acks.ackCount() != 0 {
		t.Fatal("acknowledged before the deferred part finished")
	}
	done := <-finish
	done(nil)
	done(nil) // ignored
	pipe.Wait()

	if n := acks.ackCount(); n != 1 {
		t.Errorf("acks = %d, want 1", n)
	}
}

// TestDefer_WithoutPipe verifies that Defer is harmless when the handler is called directly.
func TestDefer_WithoutPipe(t *testing.T) {
	makeMsg("test-1").Defer(context.Background())(errors.New("ignored"))
}

// TestPipe_CommitsGapFreePosition wires a pipe to a CheckpointCommitter and completes
// messages out of order: the stored checkpoint never passes an unfinished message.
func TestPipe_CommitsGapFreePosition(t *testing.T) {
	gates := map[uint64]chan struct{}{}
	for seq := uint64(1); seq <= 4; seq++ {
		gates[seq] = make(chan struct{})
	}
	h := subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
		select {
		case <-gates[msg.Sequence]:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	store := newMemCheckpointStore()
	committer := subscription.NewCheckpointCommitter(store, "sub", 1, 0)
	ack := func(ctx context.Context, msg *subscription.ConsumeContext) error {
		return committer.Commit(ctx, msg.Position, msg.Sequence)
	}

	ctx, cancel := context.WithCancel(context.Background())
	pipe := subscription.NewPipe(subscription.Chain(h, subscription.WithConcurrency(4)))
	for seq := uint64(1); seq <= 4; seq++ {
		msg := makeMsg("test-1")
		msg.Sequence = seq
		msg.Position = seq * 10
		pipe.Send(ctx, msg, ack, nil)
	}

	waitPosition := func(want uint64) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			if pos := store.getPosition("sub"); pos != nil && *pos == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("checkpoint = %v, want %d", store.getPosition("sub"), want)
			}
			time.Sleep(time.Millisecond)
		}
	}

	close(gates[2])
	close(gates[4])
	time.Sleep(20 * time.Millisecond)
	if pos := store.getPosition("sub"); pos != nil {
		t.Fatalf("checkpoint = %d with sequence 1 unfinished", *pos)
	}
	close(gates[1])
	waitPosition(20)

	// Sequence 3 never finishes: stopping drops it and the checkpoint stays before it.
	cancel()
	pipe.Wait()
	if err := committer.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitPosition(20)
}

// TestPipe_PartitionWaitsForDownstream verifies that a partition followed by more
// asynchronous middleware still handles same-key events one at a time, in order.
func TestPipe_PartitionWaitsForDownstream(t *testing.T) {
	const total = 10

	var (
		active  atomic.Int32
		maxSeen atomic.Int32
		mu      sync.Mutex
		order   []uint64
	)
	h := subscription.HandlerFunc(func(_ context.Context, msg *subscription.ConsumeContext) error {
		recordPeak(&maxSeen, active.Add(1))
		time.Sleep(2 * time.Millisecond)
		mu.Lock()
		order = append(order, msg.Sequence)
		mu.Unlock()
		active.Add(-1)
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	chain := subscription.Chain(h,
		subscription.WithPartitioning(2, nil),
		subscription.WithConcurrency(4),
	)
	pipe := subscription.NewPipe(chain)
	acks := newSettlements()
	for i := 1; i <= total; i++ {
		msg := makeMsg("same-key")
		msg.Sequence = uint64(i)
		pipe.Send(ctx, msg, acks.ack, acks.nack)
	}
	acks.waitAcked(t, total)
	cancel()
	pipe.Wait()

	if got := maxSeen.Load(); got != 1 {
		t.Errorf("same-key handlers active at once = %d, want 1", got)
	}
	mu.Lock()
	defer mu.Unlock()
	for i, seq := range order {
		if seq != uint64(i+1) {
			t.Fatalf("handling order = %v, want receive order", order)
		}
	}
}

// TestPipe_PartitionAfterConcurrency verifies that partitioning after an unordered
// concurrency hand-off is rejected rather than silently reordering keys, and that a
// single concurrency worker, which keeps order, is allowed.
func TestPipe_PartitionAfterConcurrency(t *testing.T) {
	tests := []struct {
		name    string
		limit   int
		wantErr error
	}{
		{name: "limit above 1 is rejected", limit: 2, wantErr: subscription.ErrUnorderedPartitioning},
		{name: "limit 1 keeps order", limit: 1, wantErr: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			chain := subscription.Chain(noopHandler(),
				subscription.WithConcurrency(tt.limit),
				subscription.WithPartitioning(2, nil),
			)
			pipe := subscription.NewPipe(chain)
			acks := newSettlements()
			pipe.Send(ctx, makeMsg("test-1"), acks.ack, acks.nack)

			deadline := time.After(5 * time.Second)
			for acks.ackCount()+len(acks.nackErrors()) == 0 {
				select {
				case <-acks.signal:
				case <-deadline:
					t.Fatal("message was not settled")
				}
			}
			cancel()
			pipe.Wait()

			errs := acks.nackErrors()
			if tt.wantErr == nil {
				if len(errs) != 0 || acks.ackCount() != 1 {
					t.Errorf("acks = %d, nacks = %v, want one ack", acks.ackCount(), errs)
				}
				return
			}
			if len(errs) != 1 || !errors.Is(errs[0], tt.wantErr) {
				t.Errorf("nacks = %v, want %v", errs, tt.wantErr)
			}
		})
	}
}

// TestPipe_DeadlineDropsMessages verifies that a message sent to a worker stopped by an
// expired deadline is dropped, not failed.
func TestPipe_DeadlineDropsMessages(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	pipe := subscription.NewPipe(subscription.Chain(noopHandler(), subscription.WithConcurrency(1)))
	acks := newSettlements()
	pipe.Send(ctx, makeMsg("test-1"), acks.ack, acks.nack) // starts the workers
	acks.waitAcked(t, 1)

	<-ctx.Done()
	time.Sleep(10 * time.Millisecond) // let the worker close its queue
	pipe.Send(ctx, makeMsg("test-1"), acks.ack, acks.nack)
	pipe.Wait()

	if errs := acks.nackErrors(); len(errs) != 0 {
		t.Errorf("nacks = %v, want the message dropped", errs)
	}
	if n := acks.ackCount(); n != 1 {
		t.Errorf("acks = %d, want 1", n)
	}
}

// TestPipe_PartitionWaitsForNestedDeferredWork verifies that a partition waits for work
// deferred after several asynchronous hand-offs, including work the handler defers itself.
func TestPipe_PartitionWaitsForNestedDeferredWork(t *testing.T) {
	const total = 6

	var (
		active  atomic.Int32
		maxSeen atomic.Int32
		mu      sync.Mutex
		order   []uint64
	)
	h := subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
		recordPeak(&maxSeen, active.Add(1))
		done := msg.Defer(ctx)
		go func() {
			time.Sleep(3 * time.Millisecond)
			mu.Lock()
			order = append(order, msg.Sequence)
			mu.Unlock()
			active.Add(-1)
			done(nil)
		}()
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	chain := subscription.Chain(h,
		subscription.WithPartitioning(1, nil),
		subscription.WithConcurrency(2),
		subscription.WithConcurrency(2),
	)
	pipe := subscription.NewPipe(chain)
	acks := newSettlements()
	for i := 1; i <= total; i++ {
		msg := makeMsg("same-key")
		msg.Sequence = uint64(i)
		pipe.Send(ctx, msg, acks.ack, acks.nack)
	}
	acks.waitAcked(t, total)
	cancel()
	pipe.Wait()

	if got := maxSeen.Load(); got != 1 {
		t.Errorf("same-key events in progress at once = %d, want 1", got)
	}
	mu.Lock()
	defer mu.Unlock()
	for i, seq := range order {
		if seq != uint64(i+1) {
			t.Fatalf("completion order = %v, want receive order", order)
		}
	}
}

// TestPipe_PartitionFailsBeforeDeferredWork verifies that a partitioned handler's error
// fails the message right away, without waiting for work it deferred.
func TestPipe_PartitionFailsBeforeDeferredWork(t *testing.T) {
	wantErr := errors.New("boom")
	release := make(chan struct{})
	h := subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
		done := msg.Defer(ctx)
		go func() {
			<-release
			done(nil)
		}()
		return wantErr
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pipe := subscription.NewPipe(subscription.Chain(h, subscription.WithPartitioning(1, nil)))
	acks := newSettlements()
	pipe.Send(ctx, makeMsg("test-1"), acks.ack, acks.nack)

	select {
	case <-acks.signal:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("failure was not reported while deferred work was pending")
	}
	if errs := acks.nackErrors(); len(errs) != 1 || !errors.Is(errs[0], wantErr) {
		t.Errorf("nacks = %v, want %v", errs, wantErr)
	}
	close(release)
	cancel()
	pipe.Wait()
	if n := acks.ackCount(); n != 0 {
		t.Errorf("acks = %d, want 0", n)
	}
}

// recordPeak raises peak to cur if it is higher.
func recordPeak(peak *atomic.Int32, cur int32) {
	for {
		prev := peak.Load()
		if cur <= prev || peak.CompareAndSwap(prev, cur) {
			return
		}
	}
}

// TestPipe_NestedPartitionKeepsOuterScope verifies that work a middleware defers after
// handing the message to a nested partition still holds the outer partition.
func TestPipe_NestedPartitionKeepsOuterScope(t *testing.T) {
	const total = 6

	var (
		active  atomic.Int32
		maxSeen atomic.Int32
		mu      sync.Mutex
		order   []uint64
	)

	// Defers its own part only after the inner partition has taken the message.
	lateDefer := func(next subscription.EventHandler) subscription.EventHandler {
		return subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
			if err := next.HandleEvent(ctx, msg); err != nil {
				return err
			}
			recordPeak(&maxSeen, active.Add(1))
			done := msg.Defer(ctx)
			go func() {
				time.Sleep(3 * time.Millisecond)
				mu.Lock()
				order = append(order, msg.Sequence)
				mu.Unlock()
				active.Add(-1)
				done(nil)
			}()
			return nil
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	chain := subscription.Chain(noopHandler(),
		subscription.WithPartitioning(1, nil),
		lateDefer,
		subscription.WithPartitioning(1, nil),
	)
	pipe := subscription.NewPipe(chain)
	acks := newSettlements()
	for i := 1; i <= total; i++ {
		msg := makeMsg("same-key")
		msg.Sequence = uint64(i)
		pipe.Send(ctx, msg, acks.ack, acks.nack)
	}
	acks.waitAcked(t, total)
	cancel()
	pipe.Wait()

	if got := maxSeen.Load(); got != 1 {
		t.Errorf("same-key events in progress at once = %d, want 1", got)
	}
	mu.Lock()
	defer mu.Unlock()
	for i, seq := range order {
		if seq != uint64(i+1) {
			t.Fatalf("completion order = %v, want receive order", order)
		}
	}
}

// TestPipe_NestedPartitionKeys verifies that a partition nested in a multi-partition one
// is allowed on the same key and rejects events whose key differs, as the outer
// partitions would interleave that key in completion order.
func TestPipe_NestedPartitionKeys(t *testing.T) {
	byStream := func(msg *subscription.ConsumeContext) string { return msg.Stream.String() }
	byType := func(msg *subscription.ConsumeContext) string { return msg.EventType }

	tests := []struct {
		name    string
		inner   func(*subscription.ConsumeContext) string
		wantErr error
	}{
		{name: "same key is allowed", inner: byStream, wantErr: nil},
		{name: "different key is rejected", inner: byType, wantErr: subscription.ErrUnorderedPartitioning},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			chain := subscription.Chain(noopHandler(),
				subscription.WithPartitioning(4, byStream),
				subscription.WithPartitioning(4, tt.inner),
			)
			pipe := subscription.NewPipe(chain)
			acks := newSettlements()
			pipe.Send(ctx, makeMsg("test-1"), acks.ack, acks.nack)

			deadline := time.After(5 * time.Second)
			for acks.ackCount()+len(acks.nackErrors()) == 0 {
				select {
				case <-acks.signal:
				case <-deadline:
					t.Fatal("message was not settled")
				}
			}
			cancel()
			pipe.Wait()

			errs := acks.nackErrors()
			if tt.wantErr == nil {
				if len(errs) != 0 || acks.ackCount() != 1 {
					t.Errorf("acks = %d, nacks = %v, want one ack", acks.ackCount(), errs)
				}
				return
			}
			if len(errs) != 1 || !errors.Is(errs[0], tt.wantErr) {
				t.Errorf("nacks = %v, want %v", errs, tt.wantErr)
			}
		})
	}
}

// TestPipe_WorkersOutliveHandlerContext verifies that a middleware replacing the handler
// context with one not derived from it keeps the delivery tracked: the event is not
// acknowledged at hand-off, its failure is settled once, and Wait waits for it. The
// asynchronous workers also live as long as the pipe's context, not the replaced one.
func TestPipe_WorkersOutliveHandlerContext(t *testing.T) {
	firstCtx, cancelFirst := context.WithCancel(context.Background())
	defer cancelFirst()

	// The first event, which starts the workers, gets an unrelated context.
	replacing := func(next subscription.EventHandler) subscription.EventHandler {
		return subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
			if msg.Sequence == 1 {
				ctx = firstCtx
			}
			return next.HandleEvent(ctx, msg)
		})
	}
	release := make(chan struct{})
	handler := subscription.HandlerFunc(func(_ context.Context, msg *subscription.ConsumeContext) error {
		if msg.Sequence == 1 {
			<-release
			return errors.New("boom")
		}
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pipe := subscription.NewPipe(subscription.Chain(handler, replacing, subscription.WithConcurrency(1)))
	acks := newSettlements()
	first := makeMsg("test-1")
	first.Sequence = 1
	pipe.Send(ctx, first, acks.ack, acks.nack)

	waited := make(chan struct{})
	go func() {
		pipe.Wait()
		close(waited)
	}()
	select {
	case <-waited:
		t.Fatal("Wait returned while the worker still held the event")
	case <-time.After(20 * time.Millisecond):
	}
	if n := acks.ackCount(); n != 0 {
		t.Fatal("event acknowledged at hand-off")
	}
	close(release)
	select {
	case <-waited:
	case <-time.After(time.Second):
		t.Fatal("Wait blocked after the worker was done")
	}
	if errs := acks.nackErrors(); len(errs) != 1 || acks.ackCount() != 0 {
		t.Fatalf("acks = %d, nacks = %v, want one failure", acks.ackCount(), errs)
	}

	cancelFirst()
	time.Sleep(10 * time.Millisecond) // a worker bound to firstCtx would close its queue now
	second := makeMsg("test-1")
	second.Sequence = 2
	pipe.Send(ctx, second, acks.ack, acks.nack)
	acks.waitAcked(t, 1)
	cancel()
	pipe.Wait()

	if errs := acks.nackErrors(); len(errs) != 1 || acks.ackCount() != 1 {
		t.Errorf("acks = %d, nacks = %v, want the second acknowledged", acks.ackCount(), errs)
	}
}

// TestPipe_SingleGoroutineCompletesPastWindow verifies that one goroutine can complete
// more deferred events than the committer's window, in reverse order, without blocking
// itself on the gap it holds.
func TestPipe_SingleGoroutineCompletesPastWindow(t *testing.T) {
	const total = 1500 // window is 1000 with batch size 1

	var held []func(error)
	h := subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
		held = append(held, msg.Defer(ctx))
		return nil
	})

	store := newMemCheckpointStore()
	committer := subscription.NewCheckpointCommitter(store, "sub-reverse", 1, 0)
	ack := func(ctx context.Context, msg *subscription.ConsumeContext) error {
		return committer.Commit(ctx, msg.Position, msg.Sequence)
	}

	pipe := subscription.NewPipe(h)
	for seq := uint64(1); seq <= total; seq++ {
		msg := makeMsg("test-1")
		msg.Sequence = seq
		msg.Position = seq
		pipe.Send(context.Background(), msg, ack, nil)
	}

	finished := make(chan struct{})
	go func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i](nil)
		}
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("completing events in reverse blocked")
	}
	pipe.Wait()
	if pos := store.getPosition("sub-reverse"); pos == nil || *pos != total {
		t.Fatalf("checkpoint = %v, want %d", pos, total)
	}
}

// TestPipe_HandlerPanicReleasesWait verifies that a panicking handler drops its message,
// so Wait returns, also when it deferred a part it never ends, and that the panic still
// reaches the caller of Send. A part that ends later neither settles nor releases again.
func TestPipe_HandlerPanicReleasesWait(t *testing.T) {
	tests := []struct {
		name      string
		deferPart bool
	}{
		{name: "nothing deferred"},
		{name: "part deferred", deferPart: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSettlements()
			var part func(error)
			pipe := subscription.NewPipe(subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
				if tt.deferPart {
					part = msg.Defer(ctx)
				}
				panic("boom")
			}))

			func() {
				defer func() {
					if r := recover(); r != "boom" {
						t.Fatalf("recovered %v, want the handler's panic", r)
					}
				}()
				pipe.Send(context.Background(), &subscription.ConsumeContext{Sequence: 1}, s.ack, s.nack)
			}()

			waited := make(chan struct{})
			go func() {
				pipe.Wait()
				close(waited)
			}()
			select {
			case <-waited:
			case <-time.After(time.Second):
				t.Fatal("Wait blocked after the handler panicked")
			}
			if part != nil {
				part(nil) // would panic on a negative WaitGroup if it released again
			}
			if s.ackCount() != 0 || len(s.nackErrors()) != 0 {
				t.Fatalf("acked %v, nacked %v; want the message dropped", s.ackOrder(), s.nackErrors())
			}
		})
	}
}

// TestPipe_SendAfterCancelSkipsHandler verifies that Send drops a message without calling
// the handler once its context is cancelled.
func TestPipe_SendAfterCancelSkipsHandler(t *testing.T) {
	s := newSettlements()
	var called atomic.Bool
	pipe := subscription.NewPipe(subscription.HandlerFunc(func(context.Context, *subscription.ConsumeContext) error {
		called.Store(true)
		return nil
	}))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	pipe.Send(ctx, &subscription.ConsumeContext{Sequence: 1}, s.ack, s.nack)
	pipe.Wait()

	if called.Load() {
		t.Fatal("handler called with a cancelled context")
	}
	if s.ackCount() != 0 || len(s.nackErrors()) != 0 {
		t.Fatalf("acked %v, nacked %v; want the message dropped", s.ackOrder(), s.nackErrors())
	}
}

// TestPipe_HandlerChainRestarts verifies that a handler chain built once with
// asynchronous middleware handles events again in a new run after the first one stopped.
func TestPipe_HandlerChainRestarts(t *testing.T) {
	handler := subscription.Chain(
		subscription.HandlerFunc(func(context.Context, *subscription.ConsumeContext) error { return nil }),
		subscription.WithPartitioning(2, nil),
		subscription.WithConcurrency(2),
	)

	for run := range 2 {
		s := newSettlements()
		ctx, cancel := context.WithCancel(context.Background())
		pipe := subscription.NewPipe(handler)
		for seq := uint64(1); seq <= 5; seq++ {
			pipe.Send(ctx, &subscription.ConsumeContext{Sequence: seq, Stream: "s-1"}, s.ack, s.nack)
		}
		s.waitAcked(t, 5)
		cancel()
		pipe.Wait()
		if errs := s.nackErrors(); len(errs) != 0 {
			t.Fatalf("run %d: nacked %v", run, errs)
		}
	}
}

// TestPipe_RunStopReachesDetachedHandlerContext verifies that the run stopping releases a
// sender blocked on a full queue and drops queued events, even when middleware before the
// hand-off detached the handler's context from the run.
func TestPipe_RunStopReachesDetachedHandlerContext(t *testing.T) {
	s := newSettlements()
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	var calls atomic.Int32
	detach := func(next subscription.EventHandler) subscription.EventHandler {
		return subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
			return next.HandleEvent(context.WithoutCancel(ctx), msg)
		})
	}
	pipe := subscription.NewPipe(subscription.Chain(
		subscription.HandlerFunc(func(context.Context, *subscription.ConsumeContext) error {
			calls.Add(1)
			started <- struct{}{}
			<-release
			return nil
		}),
		detach,
		subscription.WithConcurrency(1),
	))

	ctx, cancel := context.WithCancel(context.Background())
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		// One running, ten queued, and one more blocks on the full queue.
		for seq := uint64(1); seq <= 12; seq++ {
			pipe.Send(ctx, &subscription.ConsumeContext{Sequence: seq}, s.ack, s.nack)
		}
	}()
	<-started
	time.Sleep(20 * time.Millisecond) // let the sender block on the full queue
	cancel()
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Fatal("sender stayed blocked after the run stopped")
	}
	close(release)
	pipe.Wait()

	if n := calls.Load(); n != 1 {
		t.Fatalf("handler called %d times, want only the event running when the run stopped", n)
	}
	if errs := s.nackErrors(); len(errs) != 0 {
		t.Fatalf("nacked %v; want queued events dropped", errs)
	}
}

// TestPipe_ReplacedMessageStaysTracked verifies that a message middleware builds and
// passes on to asynchronous middleware still belongs to the delivery: the delivery is not
// acknowledged before the worker is done, it fails when the worker fails, and the
// callbacks get the message the pipe received. That holds also for a copy of a message
// from an earlier, settled delivery.
func TestPipe_ReplacedMessageStaysTracked(t *testing.T) {
	var earlier subscription.ConsumeContext
	tests := []struct {
		name    string
		replace func(msg *subscription.ConsumeContext) *subscription.ConsumeContext
	}{
		{"new message", func(msg *subscription.ConsumeContext) *subscription.ConsumeContext {
			return &subscription.ConsumeContext{Sequence: msg.Sequence, Stream: msg.Stream}
		}},
		{"copy of an earlier delivery", func(msg *subscription.ConsumeContext) *subscription.ConsumeContext {
			cp := earlier
			cp.Sequence = msg.Sequence
			return &cp
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				mu     sync.Mutex
				acked  []*subscription.ConsumeContext
				failed []*subscription.ConsumeContext
			)
			ack := func(_ context.Context, msg *subscription.ConsumeContext) error {
				mu.Lock()
				acked = append(acked, msg)
				mu.Unlock()
				return nil
			}
			nacked := make(chan struct{}, 1)
			nack := func(_ context.Context, msg *subscription.ConsumeContext, _ error) {
				mu.Lock()
				failed = append(failed, msg)
				mu.Unlock()
				nacked <- struct{}{}
			}

			release := make(chan struct{})
			replace := func(next subscription.EventHandler) subscription.EventHandler {
				return subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
					if msg.Sequence == 1 {
						return next.HandleEvent(ctx, msg)
					}
					return next.HandleEvent(ctx, tt.replace(msg))
				})
			}
			pipe := subscription.NewPipe(subscription.Chain(
				subscription.HandlerFunc(func(_ context.Context, msg *subscription.ConsumeContext) error {
					if msg.Sequence == 1 {
						return nil
					}
					<-release
					return errors.New("boom")
				}),
				replace,
				subscription.WithConcurrency(1),
			))

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Sequence 1 is handled and acknowledged first, and serves as the earlier delivery.
			first := &subscription.ConsumeContext{Sequence: 1}
			pipe.Send(ctx, first, ack, nack)
			deadline := time.After(time.Second)
			for {
				mu.Lock()
				n := len(acked)
				mu.Unlock()
				if n == 1 {
					break
				}
				select {
				case <-deadline:
					t.Fatal("first delivery not acknowledged")
				case <-time.After(time.Millisecond):
				}
			}
			earlier = *first

			msg := &subscription.ConsumeContext{Sequence: 2}
			pipe.Send(ctx, msg, ack, nack)
			mu.Lock()
			early := len(acked)
			mu.Unlock()
			if early != 1 {
				t.Fatal("delivery acknowledged while the worker still held it")
			}
			close(release)
			select {
			case <-nacked:
			case <-time.After(time.Second):
				t.Fatal("delivery not failed after the worker failed")
			}
			cancel()
			pipe.Wait()

			mu.Lock()
			defer mu.Unlock()
			if len(acked) != 1 || acked[0] != first || len(failed) != 1 || failed[0] != msg {
				t.Fatalf("acked %v, failed %v; want the first acknowledged and the second failed", acked, failed)
			}
		})
	}
}

// TestPartitioning_DirectCallsKeepKeyOrder verifies that, called without a Pipe,
// WithPartitioning still hands same-key events to one worker at a time, in order, also
// when asynchronous middleware after it hands them off again.
func TestPartitioning_DirectCallsKeepKeyOrder(t *testing.T) {
	tests := []struct {
		name string
		mw   []subscription.Middleware
	}{
		{"partitioning", []subscription.Middleware{subscription.WithPartitioning(2, nil)}},
		{"partitioning then concurrency", []subscription.Middleware{
			subscription.WithPartitioning(2, nil),
			subscription.WithConcurrency(2),
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				mu    sync.Mutex
				order []uint64
			)
			var running, peak atomic.Int32
			handled := make(chan struct{}, 20)
			handler := subscription.Chain(
				subscription.HandlerFunc(func(_ context.Context, msg *subscription.ConsumeContext) error {
					recordPeak(&peak, running.Add(1))
					time.Sleep(time.Millisecond)
					mu.Lock()
					order = append(order, msg.Sequence)
					mu.Unlock()
					running.Add(-1)
					handled <- struct{}{}
					return nil
				}),
				tt.mw...,
			)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			for seq := uint64(1); seq <= 20; seq++ {
				if err := handler.HandleEvent(ctx, &subscription.ConsumeContext{Sequence: seq, Stream: "s-1"}); err != nil {
					t.Fatal(err)
				}
			}
			for range 20 {
				select {
				case <-handled:
				case <-time.After(5 * time.Second):
					t.Fatal("timeout waiting for events")
				}
			}

			if p := peak.Load(); p != 1 {
				t.Fatalf("peak concurrency for one key = %d, want 1", p)
			}
			mu.Lock()
			defer mu.Unlock()
			for i, seq := range order {
				if seq != uint64(i+1) {
					t.Fatalf("order = %v, want receive order", order)
				}
			}
		})
	}
}

// TestConcurrency_DirectCallAfterCancel verifies that, called without a Pipe, an event
// sent right after the context of the previous call was cancelled is still handled.
func TestConcurrency_DirectCallAfterCancel(t *testing.T) {
	handled := make(chan uint64, 1)
	handler := subscription.Chain(
		subscription.HandlerFunc(func(_ context.Context, msg *subscription.ConsumeContext) error {
			handled <- msg.Sequence
			return nil
		}),
		subscription.WithConcurrency(1),
	)

	for seq := uint64(1); seq <= 50; seq++ {
		ctx, cancel := context.WithCancel(context.Background())
		if err := handler.HandleEvent(ctx, &subscription.ConsumeContext{Sequence: seq}); err != nil {
			t.Fatalf("event %d: %v", seq, err)
		}
		select {
		case got := <-handled:
			if got != seq {
				t.Fatalf("handled %d, want %d", got, seq)
			}
		case <-time.After(time.Second):
			t.Fatalf("event %d not handled after the previous call's context was cancelled", seq)
		}
		cancel()
	}
}

// listCtx is a valid context that is not comparable.
type listCtx struct {
	context.Context
	tags []string
}

// TestPipe_UncomparableContext verifies that asynchronous middleware accepts a run
// context that cannot be a map key.
func TestPipe_UncomparableContext(t *testing.T) {
	s := newSettlements()
	pipe := subscription.NewPipe(subscription.Chain(
		subscription.HandlerFunc(func(context.Context, *subscription.ConsumeContext) error { return nil }),
		subscription.WithConcurrency(2),
	))
	inner, cancel := context.WithCancel(context.Background())
	ctx := listCtx{Context: inner, tags: []string{"a"}}
	pipe.Send(ctx, &subscription.ConsumeContext{Sequence: 1}, s.ack, s.nack)
	s.waitAcked(t, 1)
	cancel()
	pipe.Wait()
}

// TestPipe_ReplacedContextStaysTracked verifies that the delivery stays tracked when
// middleware passes on a context kept from an earlier delivery, and across a second
// hand-off after middleware replaced first the context and then the message: a blocked,
// failing handler is not acknowledged at hand-off and is failed once.
func TestPipe_ReplacedContextStaysTracked(t *testing.T) {
	replaceMessage := func(next subscription.EventHandler) subscription.EventHandler {
		return subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
			return next.HandleEvent(ctx, &subscription.ConsumeContext{Sequence: msg.Sequence})
		})
	}

	tests := []struct {
		name  string
		chain func(h subscription.EventHandler) subscription.EventHandler
	}{
		{"context of an earlier delivery", func(h subscription.EventHandler) subscription.EventHandler {
			var saved context.Context
			keep := func(next subscription.EventHandler) subscription.EventHandler {
				return subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
					if saved == nil {
						saved = ctx
					} else {
						ctx = saved
					}
					return next.HandleEvent(ctx, msg)
				})
			}
			return subscription.Chain(h, keep, subscription.WithConcurrency(1))
		}},
		{"unrelated context, then a new message", func(h subscription.EventHandler) subscription.EventHandler {
			unrelated := func(next subscription.EventHandler) subscription.EventHandler {
				return subscription.HandlerFunc(func(_ context.Context, msg *subscription.ConsumeContext) error {
					return next.HandleEvent(context.Background(), msg)
				})
			}
			return subscription.Chain(h,
				unrelated, subscription.WithConcurrency(1),
				replaceMessage, subscription.WithConcurrency(1),
			)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			release := make(chan struct{})
			handler := tt.chain(subscription.HandlerFunc(func(_ context.Context, msg *subscription.ConsumeContext) error {
				if msg.Sequence == 1 {
					return nil
				}
				<-release
				return errors.New("boom")
			}))

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			pipe := subscription.NewPipe(handler)
			acks := newSettlements()
			pipe.Send(ctx, &subscription.ConsumeContext{Sequence: 1}, acks.ack, acks.nack)
			acks.waitAcked(t, 1)

			pipe.Send(ctx, &subscription.ConsumeContext{Sequence: 2}, acks.ack, acks.nack)
			time.Sleep(20 * time.Millisecond) // a hand-off that lost the delivery acks now
			if n := acks.ackCount(); n != 1 {
				t.Fatalf("acks = %d while the worker still held the second event, want 1", n)
			}
			close(release)
			deadline := time.After(time.Second)
			for len(acks.nackErrors()) == 0 {
				select {
				case <-acks.signal:
				case <-deadline:
					t.Fatal("second event not failed")
				}
			}
			cancel()
			pipe.Wait()
			if errs := acks.nackErrors(); len(errs) != 1 || acks.ackCount() != 1 {
				t.Fatalf("acks = %v, nacks = %v, want the first acknowledged and the second failed", acks.ackOrder(), errs)
			}
		})
	}
}
