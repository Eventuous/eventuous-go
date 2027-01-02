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

	// Wait for the interval timer to flush. Poll with a deadline rather than
	// sleeping a fixed time: under -race and load the timer can fire late.
	var pos *uint64
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if pos = store.getPosition("sub-2"); pos != nil {
			break
		}
	}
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

// TestCommitter_WaitForCapacity verifies that WaitForCapacity blocks an event too far
// past the frontier, also while the events before it are still being handled and none was
// committed, gives up when its context ends, and returns once the frontier moves, while
// Commit itself never blocks.
func TestCommitter_WaitForCapacity(t *testing.T) {
	store := newMemCheckpointStore()
	committer := subscription.NewCheckpointCommitter(store, "sub-window", 1, 0)
	ctx := context.Background()

	// Nothing handled yet: the window holds sequences 1 to 1000.
	if err := committer.WaitForCapacity(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- committer.WaitForCapacity(ctx, 1001) }()
	select {
	case err := <-waited:
		t.Fatalf("WaitForCapacity returned %v past the window with nothing committed", err)
	case <-time.After(50 * time.Millisecond):
	}

	// Sequence 1 is missing: positions past the window are still taken.
	for seq := uint64(2); seq <= 1002; seq++ {
		if err := committer.Commit(ctx, seq, seq); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-waited:
		t.Fatalf("WaitForCapacity returned %v behind a gap", err)
	case <-time.After(50 * time.Millisecond):
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := committer.WaitForCapacity(cancelled, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitForCapacity with a cancelled context returned %v", err)
	}

	if err := committer.Commit(ctx, 1, 1); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-waited:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitForCapacity stayed blocked after the gap was filled")
	}
	if pos := store.getPosition("sub-window"); pos == nil || *pos != 1002 {
		t.Fatalf("checkpoint = %v, want 1002", pos)
	}
}

// heldStore blocks every write until release is closed, and signals when one starts.
type heldStore struct {
	*memCheckpointStore
	writing chan struct{}
	release chan struct{}
}

func (s *heldStore) StoreCheckpoint(ctx context.Context, cp subscription.Checkpoint) error {
	s.writing <- struct{}{}
	<-s.release
	return s.memCheckpointStore.StoreCheckpoint(ctx, cp)
}

// TestCommitter_WaitForCapacityCancelledOnLock verifies that WaitForCapacity returns the
// context's error when the context is cancelled while it waits for a write to let go of
// the lock, although the sequence fits the window.
func TestCommitter_WaitForCapacityCancelledOnLock(t *testing.T) {
	store := &heldStore{
		memCheckpointStore: newMemCheckpointStore(),
		writing:            make(chan struct{}),
		release:            make(chan struct{}),
	}
	committer := subscription.NewCheckpointCommitter(store, "sub-lock", 1, 0)
	committed := make(chan error, 1)
	go func() { committed <- committer.Commit(context.Background(), 1, 1) }()
	<-store.writing // the write holds the lock

	ctx, cancel := context.WithCancel(context.Background())
	waited := make(chan error, 1)
	go func() { waited <- committer.WaitForCapacity(ctx, 2) }()
	time.Sleep(50 * time.Millisecond) // let it pass the first check and wait for the lock
	cancel()
	close(store.release)

	if err := <-waited; !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitForCapacity returned %v, want context.Canceled", err)
	}
	if err := <-committed; err != nil {
		t.Fatal(err)
	}
}

// syncWriteKey marks the context of a write the test starts through Commit.
type syncWriteKey struct{}

// stuckStore blocks every write until its context ends, counts writes, and signals timer
// writes separately from writes the test started.
type stuckStore struct {
	*memCheckpointStore
	writes       atomic.Int32
	timerWriting chan struct{}
}

func (s *stuckStore) StoreCheckpoint(ctx context.Context, _ subscription.Checkpoint) error {
	s.writes.Add(1)
	if ctx.Value(syncWriteKey{}) == nil {
		select {
		case s.timerWriting <- struct{}{}:
		default:
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

// TestCommitter_CloseCancelsTimerWrite verifies that Close is not held by a stuck write
// the interval timer started, and that the cancelled write is not reported as an error.
func TestCommitter_CloseCancelsTimerWrite(t *testing.T) {
	store := &stuckStore{memCheckpointStore: newMemCheckpointStore(), timerWriting: make(chan struct{}, 1)}
	var reported atomic.Int32
	committer := subscription.NewCheckpointCommitter(store, "sub-stuck", 1000, 20*time.Millisecond,
		subscription.OnCommitError(func(error) { reported.Add(1) }),
	)

	// If the interval has already passed, Commit writes at once; bound that write so the
	// position stays pending for the timer either way.
	commitCtx, cancelCommit := context.WithTimeout(context.WithValue(context.Background(), syncWriteKey{}, true), 10*time.Millisecond)
	defer cancelCommit()
	_ = committer.Commit(commitCtx, 7, 1)

	select {
	case <-store.timerWriting:
	case <-time.After(time.Second):
		t.Fatal("timer did not start a write")
	}

	closeCtx, cancel := context.WithTimeout(context.WithValue(context.Background(), syncWriteKey{}, true), 100*time.Millisecond)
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
	if n := reported.Load(); n != 0 {
		t.Errorf("%d errors reported for writes Close cancelled", n)
	}
}

// TestCommitter_ReportsTimerWriteError verifies that a failed timer write reaches
// OnCommitError, as no caller receives it.
func TestCommitter_ReportsTimerWriteError(t *testing.T) {
	storeErr := errors.New("store unavailable")
	store := &failingStore{memCheckpointStore: newMemCheckpointStore(), err: storeErr}
	reported := make(chan error, 10)
	committer := subscription.NewCheckpointCommitter(store, "sub-report", 1000, 10*time.Millisecond,
		subscription.OnCommitError(func(err error) { reported <- err }),
	)
	defer func() { _ = committer.Close(context.Background()) }()

	// Before the interval passes, so the write is left to the timer.
	if err := committer.Commit(context.Background(), 7, 1); err != nil && !errors.Is(err, storeErr) {
		t.Fatal(err)
	}
	select {
	case err := <-reported:
		if !errors.Is(err, storeErr) {
			t.Fatalf("reported %v, want %v", err, storeErr)
		}
	case <-time.After(time.Second):
		t.Fatal("timer write error was not reported")
	}
}

// failingStore rejects every write.
type failingStore struct {
	*memCheckpointStore
	err error
}

func (s *failingStore) StoreCheckpoint(context.Context, subscription.Checkpoint) error {
	return s.err
}

// gatedStore blocks its first write until that write's context ends, and counts writes
// that start with their context already done.
type gatedStore struct {
	*memCheckpointStore
	first      atomic.Bool
	lateWrites atomic.Int32
}

func (s *gatedStore) StoreCheckpoint(ctx context.Context, cp subscription.Checkpoint) error {
	if ctx.Err() != nil {
		s.lateWrites.Add(1)
		return ctx.Err()
	}
	if s.first.CompareAndSwap(false, true) {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.memCheckpointStore.StoreCheckpoint(ctx, cp)
}

// TestCommitter_NoTimerWriteAfterClose verifies that a timer callback that was waiting
// for the lock when Close started does not start a write.
func TestCommitter_NoTimerWriteAfterClose(t *testing.T) {
	store := &gatedStore{memCheckpointStore: newMemCheckpointStore()}
	committer := subscription.NewCheckpointCommitter(store, "sub-closed", 1, 5*time.Millisecond)

	// Commit's write holds the lock until commitCtx ends.
	commitCtx, releaseCommit := context.WithCancel(context.Background())
	committed := make(chan struct{})
	go func() {
		_ = committer.Commit(commitCtx, 7, 1)
		close(committed)
	}()
	time.Sleep(20 * time.Millisecond) // the timer fires and waits for the lock

	closed := make(chan error, 1)
	go func() { closed <- committer.Close(context.Background()) }()
	time.Sleep(20 * time.Millisecond) // Close has cancelled timer writes and waits for the lock

	releaseCommit()
	<-committed
	if err := <-closed; err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := store.lateWrites.Load(); n != 0 {
		t.Fatalf("%d timer writes started after Close began", n)
	}
	if pos := store.getPosition("sub-closed"); pos == nil || *pos != 7 {
		t.Fatalf("checkpoint = %v, want 7 from Close's flush", pos)
	}
}

// errUntenanted rejects a write without a tenant, such as a Commit that finds the
// interval already elapsed, so the position is left for the timer to write.
var errUntenanted = errors.New("no tenant")

// ctxStore records the contexts of writes that carry a tenant and waits for each to end
// before returning its error. Other writes fail with errUntenanted.
type ctxStore struct {
	calls chan context.Context
}

func (s *ctxStore) GetCheckpoint(context.Context, string) (subscription.Checkpoint, error) {
	return subscription.Checkpoint{}, nil
}

func (s *ctxStore) StoreCheckpoint(ctx context.Context, _ subscription.Checkpoint) error {
	if ctx.Value(tenantKey{}) == nil {
		return errUntenanted
	}
	s.calls <- ctx
	<-ctx.Done()
	return ctx.Err()
}

type tenantKey struct{}

// TestCommitter_TimerContext verifies that timer writes keep the values of the context
// given with TimerContext and are cancelled with it, without reporting an error.
func TestCommitter_TimerContext(t *testing.T) {
	store := &ctxStore{calls: make(chan context.Context, 1)}
	var reported atomic.Int32
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), tenantKey{}, "t-1"))
	defer cancel()
	committer := subscription.NewCheckpointCommitter(store, "sub-timer-ctx", 100, 10*time.Millisecond,
		subscription.TimerContext(ctx),
		subscription.OnCommitError(func(error) { reported.Add(1) }),
	)
	if err := committer.Commit(context.Background(), 1, 1); err != nil && !errors.Is(err, errUntenanted) {
		t.Fatal(err)
	}

	var writeCtx context.Context
	select {
	case writeCtx = <-store.calls:
	case <-time.After(time.Second):
		t.Fatal("no timer write")
	}
	if v := writeCtx.Value(tenantKey{}); v != "t-1" {
		t.Fatalf("timer write context value = %v, want t-1", v)
	}

	cancel()
	select {
	case <-writeCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("timer write not cancelled with the context")
	}
	// The lock is free again once the cancelled write returns.
	flushCtx, cancelFlush := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancelFlush()
	_ = committer.Close(flushCtx)
	if n := reported.Load(); n != 0 {
		t.Fatalf("reported %d errors for a cancelled timer write", n)
	}
}
