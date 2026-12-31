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

func (m *memCheckpointStore) getPosition(id string) *uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cp, ok := m.checkpoints[id]; ok {
		return cp.Position
	}
	return nil
}

// TestCommitter_CommitsAfterBatchSize verifies that after batchSize events the checkpoint is stored.
func TestCommitter_CommitsAfterBatchSize(t *testing.T) {
	store := newMemCheckpointStore()
	committer := subscription.NewCheckpointCommitter(store, "sub-1", 3, 0)
	ctx := context.Background()

	// positions are arbitrary; sequences are 1, 2, 3
	if err := committer.Commit(ctx, 100, 1); err != nil {
		t.Fatalf("Commit(100,1) error: %v", err)
	}
	if pos := store.getPosition("sub-1"); pos != nil {
		t.Errorf("after seq 1: expected no checkpoint, got %d", *pos)
	}

	if err := committer.Commit(ctx, 200, 2); err != nil {
		t.Fatalf("Commit(200,2) error: %v", err)
	}
	if pos := store.getPosition("sub-1"); pos != nil {
		t.Errorf("after seq 2: expected no checkpoint, got %d", *pos)
	}

	if err := committer.Commit(ctx, 300, 3); err != nil {
		t.Fatalf("Commit(300,3) error: %v", err)
	}
	pos := store.getPosition("sub-1")
	if pos == nil {
		t.Fatal("after seq 3: expected checkpoint, got nil")
	}
	if *pos != 300 {
		t.Errorf("after seq 3: expected position 300, got %d", *pos)
	}
}

// TestCommitter_CommitsOnInterval verifies that a time-based flush commits the checkpoint.
func TestCommitter_CommitsOnInterval(t *testing.T) {
	store := newMemCheckpointStore()
	// batchSize=0 means no batch limit; interval=50ms triggers commit by time
	committer := subscription.NewCheckpointCommitter(store, "sub-2", 0, 50*time.Millisecond)
	ctx := context.Background()

	if err := committer.Commit(ctx, 42, 1); err != nil {
		t.Fatalf("Commit(42,1) error: %v", err)
	}

	// No commit yet (interval not elapsed)
	if pos := store.getPosition("sub-2"); pos != nil {
		t.Errorf("immediate after commit: expected no checkpoint, got %d", *pos)
	}

	// Wait for interval to fire
	time.Sleep(100 * time.Millisecond)

	pos := store.getPosition("sub-2")
	if pos == nil {
		t.Fatal("after interval: expected checkpoint, got nil")
	}
	if *pos != 42 {
		t.Errorf("after interval: expected position 42, got %d", *pos)
	}
}

// TestCommitter_GapDetection verifies that gaps in sequence prevent premature checkpointing.
func TestCommitter_GapDetection(t *testing.T) {
	store := newMemCheckpointStore()
	// batchSize=1 so every advance triggers a commit attempt
	committer := subscription.NewCheckpointCommitter(store, "sub-3", 1, 0)
	ctx := context.Background()

	// seq 1 → position 10
	if err := committer.Commit(ctx, 10, 1); err != nil {
		t.Fatalf("Commit(10,1) error: %v", err)
	}
	pos := store.getPosition("sub-3")
	if pos == nil || *pos != 10 {
		t.Errorf("after seq 1: expected position 10, got %v", pos)
	}

	// seq 2 → position 20
	if err := committer.Commit(ctx, 20, 2); err != nil {
		t.Fatalf("Commit(20,2) error: %v", err)
	}
	pos = store.getPosition("sub-3")
	if pos == nil || *pos != 20 {
		t.Errorf("after seq 2: expected position 20, got %v", pos)
	}

	// seq 4 → position 40 (gap at seq 3)
	if err := committer.Commit(ctx, 40, 4); err != nil {
		t.Fatalf("Commit(40,4) error: %v", err)
	}
	pos = store.getPosition("sub-3")
	// Checkpoint should still be at 20 because seq 3 hasn't arrived yet
	if pos == nil || *pos != 20 {
		t.Errorf("after seq 4 (gap at 3): expected position still 20, got %v", pos)
	}

	// seq 3 → position 30: fills the gap, so we can advance to seq 4's position
	if err := committer.Commit(ctx, 30, 3); err != nil {
		t.Fatalf("Commit(30,3) error: %v", err)
	}
	pos = store.getPosition("sub-3")
	if pos == nil || *pos != 40 {
		t.Errorf("after seq 3 fills gap: expected position 40 (seq 4's position), got %v", pos)
	}
}

// TestCommitter_Flush verifies that Flush() commits immediately regardless of batch/interval.
func TestCommitter_Flush(t *testing.T) {
	store := newMemCheckpointStore()
	// Large batchSize and no interval — normally would never commit
	committer := subscription.NewCheckpointCommitter(store, "sub-4", 1000, 0)
	ctx := context.Background()

	if err := committer.Commit(ctx, 55, 1); err != nil {
		t.Fatalf("Commit(55,1) error: %v", err)
	}
	if err := committer.Commit(ctx, 66, 2); err != nil {
		t.Fatalf("Commit(66,2) error: %v", err)
	}

	// Not yet committed (batch not full)
	if pos := store.getPosition("sub-4"); pos != nil {
		t.Errorf("before Flush: expected no checkpoint, got %d", *pos)
	}

	if err := committer.Flush(ctx); err != nil {
		t.Fatalf("Flush error: %v", err)
	}

	pos := store.getPosition("sub-4")
	if pos == nil {
		t.Fatal("after Flush: expected checkpoint, got nil")
	}
	if *pos != 66 {
		t.Errorf("after Flush: expected position 66, got %d", *pos)
	}
}

// TestCommitter_OutOfOrder verifies that out-of-order sequences are handled correctly.
func TestCommitter_OutOfOrder(t *testing.T) {
	store := newMemCheckpointStore()
	// batchSize=1 so every advance triggers a commit
	committer := subscription.NewCheckpointCommitter(store, "sub-5", 1, 0)
	ctx := context.Background()

	// seq 3 arrives first
	if err := committer.Commit(ctx, 300, 3); err != nil {
		t.Fatalf("Commit(300,3) error: %v", err)
	}
	// No commit: gap at 1 and 2
	if pos := store.getPosition("sub-5"); pos != nil {
		t.Errorf("after seq 3 (out of order): expected no checkpoint, got %d", *pos)
	}

	// seq 1 arrives
	if err := committer.Commit(ctx, 100, 1); err != nil {
		t.Fatalf("Commit(100,1) error: %v", err)
	}
	// Can now commit seq 1's position (seq 2 still missing)
	pos := store.getPosition("sub-5")
	if pos == nil || *pos != 100 {
		t.Errorf("after seq 1: expected position 100, got %v", pos)
	}

	// seq 2 arrives — now 1, 2, 3 are all present
	if err := committer.Commit(ctx, 200, 2); err != nil {
		t.Fatalf("Commit(200,2) error: %v", err)
	}
	// Should advance to seq 3's position
	pos = store.getPosition("sub-5")
	if pos == nil || *pos != 300 {
		t.Errorf("after seq 2 fills gap: expected position 300, got %v", pos)
	}
}

// failingOnceStore rejects its first write.
type failingOnceStore struct {
	*memCheckpointStore
	failed atomic.Bool
}

func (s *failingOnceStore) StoreCheckpoint(ctx context.Context, cp subscription.Checkpoint) error {
	if s.failed.CompareAndSwap(false, true) {
		return errors.New("store unavailable")
	}
	return s.memCheckpointStore.StoreCheckpoint(ctx, cp)
}

// TestCommitter_IntervalKeepsTicking verifies that the interval flush keeps running after
// a tick with nothing to store: the only write that can succeed here is a timer retry.
func TestCommitter_IntervalKeepsTicking(t *testing.T) {
	store := &failingOnceStore{memCheckpointStore: newMemCheckpointStore()}
	committer := subscription.NewCheckpointCommitter(store, "sub-tick", 1000, 20*time.Millisecond)

	// Let a tick pass with nothing to store.
	time.Sleep(50 * time.Millisecond)

	// The interval has elapsed, so this writes at once, and the write fails.
	ctx := context.Background()
	if err := committer.Commit(ctx, 7, 1); err == nil {
		t.Fatal("expected the first write to fail")
	}
	deadline := time.Now().Add(time.Second)
	for {
		if pos := store.getPosition("sub-tick"); pos != nil && *pos == 7 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("interval flush did not retry the position")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := committer.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestCommitter_BatchCountsEveryEvent verifies that the batch size counts events, also
// when one commit fills a gap and moves the frontier past several of them.
func TestCommitter_BatchCountsEveryEvent(t *testing.T) {
	store := newMemCheckpointStore()
	committer := subscription.NewCheckpointCommitter(store, "sub-batch", 3, 0)
	ctx := context.Background()

	for _, seq := range []uint64{2, 3, 1} {
		if err := committer.Commit(ctx, seq*10, seq); err != nil {
			t.Fatal(err)
		}
	}
	pos := store.getPosition("sub-batch")
	if pos == nil || *pos != 30 {
		t.Fatalf("checkpoint = %v, want 30 after a batch of 3 events", pos)
	}
}

// TestCommitter_BlocksBehindLargeGap verifies that Commit back-pressures once too many
// positions wait behind a gap, lets the gap-filling position through, and gives up when
// its context ends.
func TestCommitter_BlocksBehindLargeGap(t *testing.T) {
	store := newMemCheckpointStore()
	committer := subscription.NewCheckpointCommitter(store, "sub-window", 1, 0)
	ctx := context.Background()

	// Sequence 1 is missing: 1000 positions fill the window.
	for seq := uint64(2); seq <= 1001; seq++ {
		if err := committer.Commit(ctx, seq, seq); err != nil {
			t.Fatal(err)
		}
	}

	blocked := make(chan error, 1)
	go func() { blocked <- committer.Commit(ctx, 1002, 1002) }()
	select {
	case err := <-blocked:
		t.Fatalf("Commit returned %v with a full window", err)
	case <-time.After(50 * time.Millisecond):
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancelledErr := make(chan error, 1)
	go func() { cancelledErr <- committer.Commit(cancelled, 1003, 1003) }()
	cancel()
	select {
	case err := <-cancelledErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Commit with a cancelled context returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Commit did not return when its context was cancelled")
	}

	// The gap-filling position is never blocked, and it frees the window.
	if err := committer.Commit(ctx, 1, 1); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-blocked:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Commit stayed blocked after the gap was filled")
	}
	if pos := store.getPosition("sub-window"); pos == nil || *pos != 1002 {
		t.Fatalf("checkpoint = %v, want 1002", pos)
	}
}

// stuckStore blocks every write until its context ends.
type stuckStore struct {
	*memCheckpointStore
	writing chan struct{}
}

func (s *stuckStore) StoreCheckpoint(ctx context.Context, _ subscription.Checkpoint) error {
	select {
	case s.writing <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return ctx.Err()
}

// TestCommitter_CloseCancelsTimerWrite verifies that Close is not held by a stuck write
// the interval timer started.
func TestCommitter_CloseCancelsTimerWrite(t *testing.T) {
	store := &stuckStore{memCheckpointStore: newMemCheckpointStore(), writing: make(chan struct{}, 1)}
	committer := subscription.NewCheckpointCommitter(store, "sub-stuck", 1000, 20*time.Millisecond)
	if err := committer.Commit(context.Background(), 7, 1); err != nil {
		t.Fatal(err)
	}
	select {
	case <-store.writing:
	case <-time.After(time.Second):
		t.Fatal("timer did not start a write")
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	closed := make(chan error, 1)
	go func() { closed <- committer.Close(closeCtx) }()
	select {
	case err := <-closed:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Close returned %v, want its own deadline from the stuck final write", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close was held by the stuck timer write")
	}
}
