// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package subscription_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/subscription"
)

// helpers

func makeMsg(stream eventuous.StreamName) *subscription.ConsumeContext {
	return &subscription.ConsumeContext{
		EventID:   uuid.New(),
		EventType: "TestEvent",
		Stream:    stream,
		Created:   time.Now(),
	}
}

func noopHandler() subscription.EventHandler {
	return subscription.HandlerFunc(func(_ context.Context, _ *subscription.ConsumeContext) error {
		return nil
	})
}

// TestHandlerFunc_ImplementsInterface is a compile-time check.
func TestHandlerFunc_ImplementsInterface(t *testing.T) {
	var _ subscription.EventHandler = subscription.HandlerFunc(nil)
}

// TestChain_ExecutesInOrder verifies that middleware wraps handlers in the correct order.
func TestChain_ExecutesInOrder(t *testing.T) {
	var mu sync.Mutex
	var calls []string

	record := func(s string) {
		mu.Lock()
		calls = append(calls, s)
		mu.Unlock()
	}

	makeMW := func(name string) subscription.Middleware {
		return func(next subscription.EventHandler) subscription.EventHandler {
			return subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
				record(name + "-before")
				err := next.HandleEvent(ctx, msg)
				record(name + "-after")
				return err
			})
		}
	}

	inner := subscription.HandlerFunc(func(_ context.Context, _ *subscription.ConsumeContext) error {
		record("handler")
		return nil
	})

	chained := subscription.Chain(inner, makeMW("A"), makeMW("B"), makeMW("C"))

	if err := chained.HandleEvent(context.Background(), makeMsg("test-1")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := []string{"A-before", "B-before", "C-before", "handler", "C-after", "B-after", "A-after"}
	if len(calls) != len(want) {
		t.Fatalf("got calls %v, want %v", calls, want)
	}
	for i, c := range calls {
		if c != want[i] {
			t.Errorf("calls[%d] = %q, want %q", i, c, want[i])
		}
	}
}

// TestWithLogging_LogsEvents verifies that WithLogging emits slog records.
func TestWithLogging_LogsEvents(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	handler := subscription.Chain(noopHandler(), subscription.WithLogging(logger))

	msg := makeMsg("order-1")
	msg.EventType = "OrderPlaced"

	if err := handler.HandleEvent(context.Background(), msg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "OrderPlaced") {
		t.Errorf("log output %q does not contain event type %q", out, "OrderPlaced")
	}
}

// TestWithConcurrency_LimitsConcurrency verifies that no more than `limit` handlers run at once.
func TestWithConcurrency_LimitsConcurrency(t *testing.T) {
	const limit = 2
	const total = 5

	var (
		active  atomic.Int64
		maxSeen atomic.Int64
	)

	slow := subscription.HandlerFunc(func(_ context.Context, _ *subscription.ConsumeContext) error {
		cur := active.Add(1)
		// track max
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		active.Add(-1)
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pipe := subscription.NewPipe(subscription.Chain(slow, subscription.WithConcurrency(limit)))
	acks := newSettlements()
	for i := range total {
		pipe.Send(ctx, makeMsg(eventuous.StreamName("stream-"+string(rune('A'+i)))), acks.ack, acks.nack)
	}
	acks.waitAcked(t, total)

	if got := maxSeen.Load(); got > limit {
		t.Errorf("max concurrent = %d, want <= %d", got, limit)
	}
	if got := maxSeen.Load(); got < limit {
		t.Errorf("max concurrent = %d, want %d: events were not handled concurrently", got, limit)
	}
	cancel()
	pipe.Wait()
}

// TestWithConcurrency_FailsMessage verifies that an error from the inner handler fails
// the message instead of acknowledging it. This is critical for correct checkpointing
// and ack/nack: a silently-dropped error means the subscription would ack an event that
// actually failed processing.
func TestWithConcurrency_FailsMessage(t *testing.T) {
	wantErr := errors.New("handler failed")

	failing := subscription.HandlerFunc(func(_ context.Context, _ *subscription.ConsumeContext) error {
		return wantErr
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pipe := subscription.NewPipe(subscription.Chain(failing, subscription.WithConcurrency(2)))
	acks := newSettlements()
	pipe.Send(ctx, makeMsg("test-1"), acks.ack, acks.nack)
	pipe.Wait()

	if acks.ackCount() != 0 {
		t.Errorf("failed message was acknowledged")
	}
	if errs := acks.nackErrors(); len(errs) != 1 || !errors.Is(errs[0], wantErr) {
		t.Errorf("expected one nack with %q, got %v", wantErr, errs)
	}
}

// TestWithConcurrency_ReturnsBeforeHandlerCompletes verifies that Send returns at
// hand-off, and that the message is acknowledged only once the handler is done.
func TestWithConcurrency_ReturnsBeforeHandlerCompletes(t *testing.T) {
	release := make(chan struct{})
	var handlerDone atomic.Bool

	slow := subscription.HandlerFunc(func(_ context.Context, _ *subscription.ConsumeContext) error {
		<-release
		handlerDone.Store(true)
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pipe := subscription.NewPipe(subscription.Chain(slow, subscription.WithConcurrency(1)))
	var ackedAfterHandler atomic.Bool
	acked := make(chan struct{})
	pipe.Send(ctx, makeMsg("test-1"), func(context.Context, *subscription.ConsumeContext) error {
		ackedAfterHandler.Store(handlerDone.Load())
		close(acked)
		return nil
	}, nil)

	// Send returned while the handler is still blocked.
	close(release)
	<-acked
	if !ackedAfterHandler.Load() {
		t.Error("message was acknowledged before the handler completed")
	}
	cancel()
	pipe.Wait()
}

// TestWithConcurrency_BackPressure verifies that Send blocks once the buffer is full.
func TestWithConcurrency_BackPressure(t *testing.T) {
	release := make(chan struct{})
	blocked := subscription.HandlerFunc(func(_ context.Context, _ *subscription.ConsumeContext) error {
		<-release
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pipe := subscription.NewPipe(subscription.Chain(blocked, subscription.WithConcurrency(1)))
	acks := newSettlements()

	// One in the handler, ten in the buffer.
	sent := make(chan int, 20)
	go func() {
		for i := range 12 {
			pipe.Send(ctx, makeMsg("test-1"), acks.ack, acks.nack)
			sent <- i
		}
	}()

	deadline := time.After(time.Second)
	for range 11 {
		select {
		case <-sent:
		case <-deadline:
			t.Fatal("Send blocked before the buffer was full")
		}
	}
	select {
	case <-sent:
		t.Fatal("Send did not block with a full buffer")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Fatal("Send stayed blocked after the handler was released")
	}
	acks.waitAcked(t, 12)
	cancel()
	pipe.Wait()
}

// TestWithPartitioning_SameKeySamePartition verifies that events for the same stream
// arrive at the inner handler in order, while different streams are handled concurrently.
func TestWithPartitioning_SameKeySamePartition(t *testing.T) {
	const numPartitions = 4
	const eventsPerStream = 5

	var (
		mu       sync.Mutex
		arrivals = map[eventuous.StreamName][]uint64{}
	)

	inner := subscription.HandlerFunc(func(_ context.Context, msg *subscription.ConsumeContext) error {
		time.Sleep(time.Millisecond)
		mu.Lock()
		arrivals[msg.Stream] = append(arrivals[msg.Stream], msg.Sequence)
		mu.Unlock()
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pipe := subscription.NewPipe(subscription.Chain(inner, subscription.WithPartitioning(numPartitions, nil)))
	acks := newSettlements()

	streams := []eventuous.StreamName{"booking-123", "booking-456"}
	seq := uint64(0)
	for range eventsPerStream {
		for _, s := range streams {
			seq++
			msg := makeMsg(s)
			msg.Sequence = seq
			pipe.Send(ctx, msg, acks.ack, acks.nack)
		}
	}
	acks.waitAcked(t, eventsPerStream*len(streams))
	cancel()
	pipe.Wait()

	mu.Lock()
	defer mu.Unlock()
	for _, s := range streams {
		seqs := arrivals[s]
		if len(seqs) != eventsPerStream {
			t.Errorf("stream %s: got %d events, want %d", s, len(seqs), eventsPerStream)
			continue
		}
		for i := 1; i < len(seqs); i++ {
			if seqs[i] < seqs[i-1] {
				t.Errorf("stream %s: events out of order: %v", s, seqs)
				break
			}
		}
	}
}
