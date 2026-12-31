// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package subtest

import (
	"context"
	"testing"
	"time"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/subscription"
)

// deferringHandler finishes every event after HandleEvent returns, when the test says so.
// Events it still holds when the context is cancelled end with the context error.
type deferringHandler struct {
	received chan deferredEvent
}

type deferredEvent struct {
	msg  *subscription.ConsumeContext
	done func(error)
}

func newDeferringHandler(bufSize int) *deferringHandler {
	return &deferringHandler{received: make(chan deferredEvent, bufSize)}
}

func (h *deferringHandler) HandleEvent(ctx context.Context, msg *subscription.ConsumeContext) error {
	done := msg.Defer(ctx)
	// Ignored if the test completed the event first.
	go func() {
		<-ctx.Done()
		done(ctx.Err())
	}()
	select {
	case h.received <- deferredEvent{msg: msg, done: done}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// waitFor waits for n events with a timeout, in delivery order.
func (h *deferringHandler) waitFor(t *testing.T, n int, timeout time.Duration) []deferredEvent {
	t.Helper()
	collected := make([]deferredEvent, 0, n)
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for len(collected) < n {
		select {
		case e := <-h.received:
			collected = append(collected, e)
		case <-deadline.C:
			t.Fatalf("timeout waiting for events: got %d of %d", len(collected), n)
		}
	}
	return collected
}

// startSub starts sub and returns a function that cancels it and returns Start's error.
func startSub(t *testing.T, sub subscription.Subscription) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()
	return func() error {
		cancel()
		select {
		case err := <-errCh:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("subscription did not stop after cancellation")
			return nil
		}
	}
}

func appendTestEvents(t *testing.T, cfg Config, n int) eventuous.StreamName {
	t.Helper()
	stream := uniqueStream()
	if _, err := cfg.Store.AppendEvents(context.Background(), stream, eventuous.VersionNoStream, makeEvents(n)); err != nil {
		t.Fatalf("failed to append events: %v", err)
	}
	return stream
}

func checkpointOf(t *testing.T, cs subscription.CheckpointStore, id string) *uint64 {
	t.Helper()
	cp, err := cs.GetCheckpoint(context.Background(), id)
	if err != nil {
		t.Fatalf("failed to read checkpoint: %v", err)
	}
	return cp.Position
}

// TestOutOfOrderCompletion verifies that a subscription settles events as their handling
// completes, not as the handler returns, and stores the checkpoint once every event before
// it is done, whatever the completion order.
//
//  1. Append 5 events; the handler defers every one of them
//  2. Wait until all 5 are delivered, so the receive loop did not wait for completion
//  3. Complete them in reverse order, then stop the subscription
//  4. Verify: the stored checkpoint is the last position (4)
func TestOutOfOrderCompletion(t *testing.T, cfg Config) {
	t.Helper()

	const eventCount = 5

	stream := appendTestEvents(t, cfg, eventCount)
	handler := newDeferringHandler(eventCount)
	cs := newMemCheckpointStore()
	stop := startSub(t, cfg.NewStreamSub(stream, handler, cs))

	received := handler.waitFor(t, eventCount, 5*time.Second)
	for i := len(received) - 1; i >= 0; i-- {
		received[i].done(nil)
	}

	if err := stop(); err != nil {
		t.Fatalf("subscription error: %v", err)
	}

	pos := checkpointOf(t, cs, stream.String())
	if pos == nil || *pos != eventCount-1 {
		t.Fatalf("checkpoint = %v, want %d", pos, eventCount-1)
	}
}

// TestCheckpointStopsAtGap verifies that the checkpoint never passes an event that is not
// done, and that the next run delivers that event again.
//
//  1. Append 5 events; the handler defers every one of them
//  2. Complete all of them except position 2, then stop the subscription, which drops it
//  3. Verify: the stored checkpoint is position 1
//  4. Start a new subscription with the same checkpoint store
//  5. Verify: it delivers positions 2, 3 and 4
func TestCheckpointStopsAtGap(t *testing.T, cfg Config) {
	t.Helper()

	const eventCount = 5
	const unfinished = 2

	stream := appendTestEvents(t, cfg, eventCount)
	cs := newMemCheckpointStore()

	handler := newDeferringHandler(eventCount)
	stop := startSub(t, cfg.NewStreamSub(stream, handler, cs))

	// The unfinished event ends with the cancellation when the subscription stops.
	for _, e := range handler.waitFor(t, eventCount, 5*time.Second) {
		if e.msg.Position != unfinished {
			e.done(nil)
		}
	}
	if err := stop(); err != nil {
		t.Fatalf("subscription error: %v", err)
	}

	pos := checkpointOf(t, cs, stream.String())
	if pos == nil || *pos != unfinished-1 {
		t.Fatalf("checkpoint = %v, want %d", pos, unfinished-1)
	}

	resumed := newCollectingHandler(eventCount)
	stop = startSub(t, cfg.NewStreamSub(stream, resumed, cs))
	again, err := resumed.waitForEvents(eventCount-unfinished, 5*time.Second)
	if stopErr := stop(); stopErr != nil {
		t.Errorf("resumed subscription error: %v", stopErr)
	}
	if err != nil {
		t.Fatalf("resumed subscription: %v", err)
	}
	for i, msg := range again {
		if want := uint64(unfinished + i); msg.Position != want {
			t.Errorf("resumed event[%d]: Position = %d, want %d", i, msg.Position, want)
		}
	}
}
