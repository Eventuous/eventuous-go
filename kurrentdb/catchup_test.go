// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package kurrentdb_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/store"
	"github.com/eventuous/eventuous-go/core/subscription"
	"github.com/eventuous/eventuous-go/core/test/testdomain"
	kdb "github.com/eventuous/eventuous-go/kurrentdb"
)

// collectingHandler collects ConsumeContext values until the desired count is reached.
type collectingHandler struct {
	mu     sync.Mutex
	events []*subscription.ConsumeContext
	done   chan struct{}
	want   int
}

func newCollectingHandler(want int) *collectingHandler {
	return &collectingHandler{
		events: make([]*subscription.ConsumeContext, 0, want),
		done:   make(chan struct{}),
		want:   want,
	}
}

func (h *collectingHandler) HandleEvent(_ context.Context, msg *subscription.ConsumeContext) error {
	h.mu.Lock()
	h.events = append(h.events, msg)
	if len(h.events) >= h.want {
		select {
		case <-h.done:
		default:
			close(h.done)
		}
	}
	h.mu.Unlock()
	return nil
}

func (h *collectingHandler) wait(timeout time.Duration) []*subscription.ConsumeContext {
	select {
	case <-h.done:
	case <-time.After(timeout):
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	cp := make([]*subscription.ConsumeContext, len(h.events))
	copy(cp, h.events)
	return cp
}

// memCheckpointStore is an in-memory CheckpointStore for testing.
type memCheckpointStore struct {
	mu          sync.Mutex
	checkpoints map[string]subscription.Checkpoint
}

func newMemCheckpointStore() *memCheckpointStore {
	return &memCheckpointStore{
		checkpoints: make(map[string]subscription.Checkpoint),
	}
}

func (m *memCheckpointStore) GetCheckpoint(_ context.Context, id string) (subscription.Checkpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cp, ok := m.checkpoints[id]; ok {
		return cp, nil
	}
	return subscription.Checkpoint{ID: id}, nil
}

func (m *memCheckpointStore) StoreCheckpoint(_ context.Context, cp subscription.Checkpoint) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.checkpoints[cp.ID] = cp
	return nil
}

// appendTestEvents appends n RoomBooked events to the given stream.
func appendTestEvents(t *testing.T, s *kdb.Store, stream eventuous.StreamName, n int) {
	t.Helper()
	events := make([]store.NewStreamEvent, n)
	for i := range events {
		events[i] = store.NewStreamEvent{
			ID:      uuid.New(),
			Payload: testdomain.RoomBooked{BookingID: stream.ID(), RoomID: fmt.Sprintf("room-%d", i), Price: 100},
		}
	}
	_, err := s.AppendEvents(context.Background(), stream, eventuous.VersionNoStream, events)
	if err != nil {
		t.Fatal(err)
	}
}

func TestCatchUp_Stream_ConsumesEvents(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)

	stream := eventuous.NewStreamName("CatchUpTest", uuid.New().String())
	appendTestEvents(t, s, stream, 5)

	handler := newCollectingHandler(5)
	sub := kdb.NewCatchUp(client, c, "test-stream-sub",
		kdb.FromStream(stream),
		kdb.WithHandler(handler),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()

	events := handler.wait(10 * time.Second)
	cancel()

	if len(events) != 5 {
		t.Fatalf("expected 5 events, got %d", len(events))
	}

	// Verify order: Position should be 0, 1, 2, 3, 4.
	for i, e := range events {
		if e.Position != uint64(i) {
			t.Errorf("event %d: expected Position %d, got %d", i, i, e.Position)
		}
		if e.EventType != "RoomBooked" {
			t.Errorf("event %d: expected EventType RoomBooked, got %s", i, e.EventType)
		}
		if e.Payload == nil {
			t.Errorf("event %d: expected non-nil Payload", i)
		}
		if e.Stream != stream {
			t.Errorf("event %d: expected Stream %s, got %s", i, stream, e.Stream)
		}
		if e.SubscriptionID != "test-stream-sub" {
			t.Errorf("event %d: expected SubscriptionID test-stream-sub, got %s", i, e.SubscriptionID)
		}
		if e.Sequence != uint64(i+1) {
			t.Errorf("event %d: expected Sequence %d, got %d", i, i+1, e.Sequence)
		}
	}

	// Ensure Start returns cleanly after cancellation.
	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("Start returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Start did not return after context cancellation")
	}
}

func TestCatchUp_All_ConsumesEvents(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)

	stream1 := eventuous.NewStreamName("CatchUpAll", uuid.New().String())
	stream2 := eventuous.NewStreamName("CatchUpAll", uuid.New().String())
	appendTestEvents(t, s, stream1, 3)
	appendTestEvents(t, s, stream2, 2)

	// We want at least 5 events (the ones we just appended). There may be more from $all.
	handler := newCollectingHandler(5)
	sub := kdb.NewCatchUp(client, c, "test-all-sub",
		kdb.FromAll(),
		kdb.WithHandler(handler),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()

	events := handler.wait(10 * time.Second)
	cancel()

	if len(events) < 5 {
		t.Fatalf("expected at least 5 events, got %d", len(events))
	}

	// Verify that events from both streams are present.
	foundStream1 := false
	foundStream2 := false
	for _, e := range events {
		if e.Stream == stream1 {
			foundStream1 = true
		}
		if e.Stream == stream2 {
			foundStream2 = true
		}
	}
	if !foundStream1 {
		t.Errorf("no events found from stream %s", stream1)
	}
	if !foundStream2 {
		t.Errorf("no events found from stream %s", stream2)
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("Start returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Start did not return after context cancellation")
	}
}

func TestCatchUp_Stream_ResumesFromCheckpoint(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)

	stream := eventuous.NewStreamName("CatchUpResume", uuid.New().String())
	appendTestEvents(t, s, stream, 5)

	// Pre-set checkpoint at position 2 (meaning events 0, 1, 2 have been processed).
	// The subscription should start AFTER position 2, so we expect events at positions 3 and 4.
	cpStore := newMemCheckpointStore()
	pos := uint64(2)
	if err := cpStore.StoreCheckpoint(context.Background(), subscription.Checkpoint{
		ID:       "test-resume-sub",
		Position: &pos,
	}); err != nil {
		t.Fatal(err)
	}

	handler := newCollectingHandler(2)
	sub := kdb.NewCatchUp(client, c, "test-resume-sub",
		kdb.FromStream(stream),
		kdb.WithHandler(handler),
		kdb.WithCheckpointStore(cpStore),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()

	events := handler.wait(10 * time.Second)
	cancel()

	if len(events) != 2 {
		t.Fatalf("expected 2 events, got %d", len(events))
	}

	// Verify positions are 3 and 4.
	if events[0].Position != 3 {
		t.Errorf("first event: expected Position 3, got %d", events[0].Position)
	}
	if events[1].Position != 4 {
		t.Errorf("second event: expected Position 4, got %d", events[1].Position)
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("Start returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Start did not return after context cancellation")
	}
}

// TestCatchUp_Concurrent_CommitsLastPosition runs the handler through WithConcurrency and
// WithPartitioning, so events complete out of order, and checks that stopping stores the
// last position once every event is handled.
func TestCatchUp_Concurrent_CommitsLastPosition(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)

	const total = 20
	stream := eventuous.NewStreamName("CatchUpConcurrent", uuid.New().String())
	appendTestEvents(t, s, stream, total)

	var handled sync.WaitGroup
	handled.Add(total)
	slow := subscription.HandlerFunc(func(_ context.Context, msg *subscription.ConsumeContext) error {
		// Earlier events take longer, so later ones finish first.
		time.Sleep(time.Duration(total-msg.Position) * time.Millisecond)
		handled.Done()
		return nil
	})

	cpStore := newMemCheckpointStore()
	sub := kdb.NewCatchUp(client, c, "test-concurrent-sub",
		kdb.FromStream(stream),
		kdb.WithHandler(slow),
		kdb.WithCheckpointStore(cpStore),
		kdb.WithMiddleware(
			subscription.WithPartitioning(4, func(msg *subscription.ConsumeContext) string {
				return fmt.Sprint(msg.Position)
			}),
			subscription.WithConcurrency(4),
		),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()

	allHandled := make(chan struct{})
	go func() {
		handled.Wait()
		close(allHandled)
	}()
	select {
	case <-allHandled:
	case <-time.After(10 * time.Second):
		t.Fatal("events were not handled")
	}
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Start returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after context cancellation")
	}

	cp, _ := cpStore.GetCheckpoint(context.Background(), "test-concurrent-sub")
	if cp.Position == nil || *cp.Position != total-1 {
		t.Fatalf("checkpoint = %v, want %d", cp.Position, total-1)
	}
}

// TestCatchUp_HandlerError_Stops checks that a handler error stops the subscription with
// that error, and the checkpoint stays before the failed event.
func TestCatchUp_HandlerError_Stops(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)

	stream := eventuous.NewStreamName("CatchUpFail", uuid.New().String())
	appendTestEvents(t, s, stream, 5)

	wantErr := errors.New("projection failed")
	failing := subscription.HandlerFunc(func(_ context.Context, msg *subscription.ConsumeContext) error {
		if msg.Position == 3 {
			return wantErr
		}
		return nil
	})

	cpStore := newMemCheckpointStore()
	sub := kdb.NewCatchUp(client, c, "test-fail-sub",
		kdb.FromStream(stream),
		kdb.WithHandler(failing),
		kdb.WithCheckpointStore(cpStore),
		kdb.WithMiddleware(subscription.WithConcurrency(2)),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()

	select {
	case err := <-errCh:
		if !errors.Is(err, wantErr) {
			t.Fatalf("Start returned %v, want %v", err, wantErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return after the handler failed")
	}

	cp, _ := cpStore.GetCheckpoint(context.Background(), "test-fail-sub")
	if cp.Position != nil && *cp.Position >= 3 {
		t.Fatalf("checkpoint = %d, want before the failed event at 3", *cp.Position)
	}
}

// failingCheckpointStore loads no checkpoint and rejects every write.
type failingCheckpointStore struct{ err error }

func (f failingCheckpointStore) GetCheckpoint(_ context.Context, id string) (subscription.Checkpoint, error) {
	return subscription.Checkpoint{ID: id}, nil
}

func (f failingCheckpointStore) StoreCheckpoint(context.Context, subscription.Checkpoint) error {
	return f.err
}

// TestCatchUp_CheckpointStoreError_Stops checks that a failing checkpoint store stops the
// subscription with a checkpoint error, not a handler error.
func TestCatchUp_CheckpointStoreError_Stops(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)

	stream := eventuous.NewStreamName("CatchUpStoreFail", uuid.New().String())
	appendTestEvents(t, s, stream, 3)

	storeErr := errors.New("checkpoint store down")
	sub := kdb.NewCatchUp(client, c, "test-store-fail-sub",
		kdb.FromStream(stream),
		kdb.WithHandler(newCollectingHandler(3)),
		kdb.WithCheckpointStore(failingCheckpointStore{err: storeErr}),
		kdb.WithCheckpointCommit(1, 0),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()

	select {
	case err := <-errCh:
		if !errors.Is(err, storeErr) {
			t.Fatalf("Start returned %v, want %v", err, storeErr)
		}
		if !strings.Contains(err.Error(), "store checkpoint") || strings.Contains(err.Error(), "handler error") {
			t.Fatalf("Start returned %q, want a checkpoint error", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return after the checkpoint store failed")
	}
}

// timerOnlyFailingStore rejects only checkpoint writes started by the interval timer,
// told apart by their deadline: acks write with the run's context, which has none, and
// the final flush, which has one too, runs only once Start is stopping.
type timerOnlyFailingStore struct {
	*memCheckpointStore
	err error
}

func (f timerOnlyFailingStore) StoreCheckpoint(ctx context.Context, cp subscription.Checkpoint) error {
	if _, ok := ctx.Deadline(); ok {
		return f.err
	}
	return f.memCheckpointStore.StoreCheckpoint(ctx, cp)
}

// TestCatchUp_TimerCheckpointError_Stops checks that on a quiet stream, where only the
// interval timer writes the checkpoint, a failing store still stops the subscription.
func TestCatchUp_TimerCheckpointError_Stops(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)

	stream := eventuous.NewStreamName("CatchUpTimerStoreFail", uuid.New().String())
	appendTestEvents(t, s, stream, 3)

	storeErr := errors.New("checkpoint store down")
	sub := kdb.NewCatchUp(client, c, "test-timer-store-fail-sub",
		kdb.FromStream(stream),
		kdb.WithHandler(newCollectingHandler(3)),
		kdb.WithCheckpointStore(timerOnlyFailingStore{memCheckpointStore: newMemCheckpointStore(), err: storeErr}),
		// Long enough that the acks normally leave the write to the timer.
		kdb.WithCheckpointCommit(100, time.Second),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()

	select {
	case err := <-errCh:
		if !errors.Is(err, storeErr) || !strings.Contains(err.Error(), "store checkpoint") {
			t.Fatalf("Start returned %v, want a store checkpoint error", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start kept running after the timer's checkpoint write failed")
	}
}

// TestCatchUp_FailureBeatsLateCancel checks that Start returns a handler failure that
// stopped the run even when the caller cancels right after it, also when the failure
// wraps a cancellation of its own.
func TestCatchUp_FailureBeatsLateCancel(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)

	stream := eventuous.NewStreamName("CatchUpLateCancel", uuid.New().String())
	appendTestEvents(t, s, stream, 1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wantErr := fmt.Errorf("projection failed: %w", context.Canceled)
	failing := subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
		done := msg.Defer(ctx)
		done(wantErr)
		cancel()
		return nil
	})

	sub := kdb.NewCatchUp(client, c, "test-late-cancel-sub",
		kdb.FromStream(stream),
		kdb.WithHandler(failing),
	)
	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()

	select {
	case err := <-errCh:
		if !errors.Is(err, wantErr) {
			t.Fatalf("Start returned %v, want %v", err, wantErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return")
	}
}

// TestCatchUp_CheckpointIgnoresHandlerChanges checks that the stored checkpoint is the
// position the subscription received, not one a handler wrote into the message.
func TestCatchUp_CheckpointIgnoresHandlerChanges(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)

	stream := eventuous.NewStreamName("CatchUpMutate", uuid.New().String())
	appendTestEvents(t, s, stream, 3)

	collector := newCollectingHandler(3)
	rewrite := func(next subscription.EventHandler) subscription.EventHandler {
		return subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
			msg.Position += 1000
			msg.Sequence += 1000
			return next.HandleEvent(ctx, msg)
		})
	}

	cpStore := newMemCheckpointStore()
	sub := kdb.NewCatchUp(client, c, "test-mutate-sub",
		kdb.FromStream(stream),
		kdb.WithHandler(collector),
		kdb.WithCheckpointStore(cpStore),
		kdb.WithMiddleware(rewrite),
	)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()

	if got := collector.wait(10 * time.Second); len(got) != 3 {
		cancel()
		t.Fatalf("handled %d events, want 3", len(got))
	}
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("Start returned %v", err)
	}

	cp, _ := cpStore.GetCheckpoint(context.Background(), "test-mutate-sub")
	if cp.Position == nil || *cp.Position != 2 {
		t.Fatalf("checkpoint = %v, want 2", cp.Position)
	}
}

// TestCatchUp_NackReportsReceivedPosition checks that a handler failure reports the
// position the subscription received, not one middleware wrote into the message.
func TestCatchUp_NackReportsReceivedPosition(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)

	stream := eventuous.NewStreamName("CatchUpNackPosition", uuid.New().String())
	appendTestEvents(t, s, stream, 1)

	wantErr := errors.New("projection failed")
	rewrite := func(next subscription.EventHandler) subscription.EventHandler {
		return subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
			msg.Position += 1000
			return next.HandleEvent(ctx, msg)
		})
	}
	sub := kdb.NewCatchUp(client, c, "test-nack-position-sub",
		kdb.FromStream(stream),
		kdb.WithHandler(subscription.HandlerFunc(func(context.Context, *subscription.ConsumeContext) error {
			return wantErr
		})),
		kdb.WithMiddleware(rewrite),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()

	select {
	case err := <-errCh:
		if !errors.Is(err, wantErr) || !strings.Contains(err.Error(), "at position 0:") {
			t.Fatalf("Start returned %v, want the handler error at position 0", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return")
	}
}

func TestCatchUp_CancelDuringRetry_StopsCleanly(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)

	stream := eventuous.NewStreamName("CatchUpRetryTest", uuid.New().String())
	appendTestEvents(t, s, stream, 1)

	called := make(chan struct{}, 1)
	failing := subscription.HandlerFunc(func(_ context.Context, _ *subscription.ConsumeContext) error {
		select {
		case called <- struct{}{}:
		default:
		}
		return errors.New("transient")
	})

	sub := kdb.NewCatchUp(client, c, "test-retry-sub",
		kdb.FromStream(stream),
		kdb.WithHandler(failing),
		kdb.WithMiddleware(subscription.WithRetry(5, subscription.RetryBackoff(subscription.ConstantBackoff(time.Hour)))),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()

	select {
	case <-called:
	case <-time.After(10 * time.Second):
		t.Fatal("handler was not called")
	}
	cancel()

	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("Start returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Start did not return after context cancellation")
	}
}
