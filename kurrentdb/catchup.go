// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package kurrentdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kurrent-io/KurrentDB-Client-Go/kurrentdb"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/codec"
	"github.com/eventuous/eventuous-go/core/subscription"
)

// checkpointFlushTimeout bounds storing the last checkpoint when a catch-up subscription stops.
const checkpointFlushTimeout = 10 * time.Second

// Compile-time interface check.
var _ subscription.Subscription = (*CatchUp)(nil)

// CatchUp is a catch-up subscription that reads events from KurrentDB
// either from a single stream or from $all.
type CatchUp struct {
	client *kurrentdb.Client
	codec  codec.Codec
	id     string
	config catchUpConfig
	logger *slog.Logger
}

// NewCatchUp creates a new catch-up subscription.
func NewCatchUp(client *kurrentdb.Client, codec codec.Codec, id string, opts ...CatchUpOption) *CatchUp {
	cfg := catchUpConfig{
		commitBatchSize: defaultCommitBatchSize,
		commitInterval:  defaultCommitInterval,
	}
	for _, o := range opts {
		o(&cfg)
	}
	return &CatchUp{
		client: client,
		codec:  codec,
		id:     id,
		config: cfg,
		logger: slog.Default().With("subscription", id),
	}
}

// Start begins consuming events and blocks until the context is cancelled
// or a fatal error occurs. A handler error is fatal: Start returns it.
//
// Handled events are committed to the checkpoint store through a
// subscription.CheckpointCommitter, which stores the highest position with no
// unhandled event before it. On return, Start waits for events still being handled
// and stores the last such position.
func (s *CatchUp) Start(ctx context.Context) (err error) {
	if s.config.handler == nil {
		return fmt.Errorf("kurrentdb: catch-up subscription %q: handler is required", s.id)
	}

	// Build handler chain with middleware.
	handler := subscription.Chain(s.config.handler, s.config.middleware...)

	// Load checkpoint.
	var checkpointPos *uint64
	if s.config.checkpointStore != nil {
		cp, err := s.config.checkpointStore.GetCheckpoint(ctx, s.id)
		if err != nil {
			return fmt.Errorf("kurrentdb: catch-up subscription %q: load checkpoint: %w", s.id, err)
		}
		checkpointPos = cp.Position
	}

	// A handler failure cancels the run with the error as its cause.
	runCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	// Subscribe to KurrentDB.
	var sub *kurrentdb.Subscription
	if s.config.stream != nil {
		sub, err = s.subscribeToStream(runCtx, *s.config.stream, checkpointPos)
	} else {
		sub, err = s.subscribeToAll(runCtx, checkpointPos)
	}
	if err != nil {
		return fmt.Errorf("kurrentdb: catch-up subscription %q: subscribe: %w", s.id, err)
	}
	defer sub.Close()

	ack, nack := s.settlement(stop)
	var committer *subscription.CheckpointCommitter
	storeFailed := func(err error) {
		stop(fmt.Errorf("kurrentdb: catch-up subscription %q: store checkpoint: %w", s.id, err))
	}
	if s.config.checkpointStore != nil {
		committer = subscription.NewCheckpointCommitter(
			s.config.checkpointStore, s.id, s.config.commitBatchSize, s.config.commitInterval,
			subscription.OnCommitError(storeFailed),
			subscription.TimerContext(runCtx),
		)
	}
	// commitAt acknowledges into the committer with the coordinates the receive loop
	// assigned, which handlers cannot change.
	commitAt := func(position, sequence uint64) subscription.AckFunc {
		return func(ctx context.Context, _ *subscription.ConsumeContext) error {
			err := committer.Commit(ctx, position, sequence)
			if err != nil {
				// Stop with the store as the cause before the nack blames the handler;
				// the first cause wins.
				storeFailed(err)
			}
			return err
		}
	}

	pipe := subscription.NewPipe(handler)
	defer func() {
		// Stop the workers, wait for what they hold, then store the last gap-free position.
		stop(nil)
		pipe.Wait()
		if committer == nil {
			return
		}
		// Not cancelled with the run, but bounded, so a stuck store cannot hold Start.
		flushCtx, cancelFlush := context.WithTimeout(context.WithoutCancel(ctx), checkpointFlushTimeout)
		defer cancelFlush()
		if closeErr := committer.Close(flushCtx); closeErr != nil && err == nil {
			err = fmt.Errorf("kurrentdb: catch-up subscription %q: store checkpoint: %w", s.id, closeErr)
		}
	}()

	s.logger.Info("subscription started",
		"stream", s.streamName(),
		"checkpoint", checkpointPos,
	)

	// Event loop.
	var sequence atomic.Uint64
	for {
		event := sub.Recv()

		// Checked before dispatching: the client can still return buffered events after
		// the run is cancelled.
		if runCtx.Err() != nil || event.SubscriptionDropped != nil {
			// A failure stopped the run, unless the caller's cancellation got there first.
			if cause := s.failure(ctx, runCtx); cause != nil && (cause != context.Canceled || event.SubscriptionDropped == nil) {
				return cause
			}
			// If context was cancelled, treat as clean shutdown.
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("kurrentdb: catch-up subscription %q: dropped: %w", s.id, event.SubscriptionDropped.Error)
		}

		if event.EventAppeared == nil {
			// Ignore CheckPointReached, CaughtUp, FellBehind.
			continue
		}

		resolved := event.EventAppeared
		recorded := resolved.OriginalEvent()

		// Skip system events (event types starting with $).
		if strings.HasPrefix(recorded.EventType, "$") {
			continue
		}

		// Decode the event payload.
		payload, decodeErr := s.codec.Decode(recorded.Data, recorded.EventType)
		if decodeErr != nil {
			// Unknown type: set payload to nil, don't skip the event.
			s.logger.Debug("failed to decode event, setting payload to nil",
				"eventType", recorded.EventType,
				"error", decodeErr,
			)
			payload = nil
		}

		// Parse user metadata.
		var meta eventuous.Metadata
		if len(recorded.UserMetadata) > 0 {
			if err := json.Unmarshal(recorded.UserMetadata, &meta); err != nil {
				s.logger.Debug("failed to unmarshal metadata",
					"eventType", recorded.EventType,
					"error", err,
				)
			}
		}

		// Determine position and global position.
		var position, globalPosition uint64
		if s.config.stream != nil {
			position = recorded.EventNumber
			if resolved.Commit != nil {
				globalPosition = *resolved.Commit
			} else {
				globalPosition = recorded.Position.Commit
			}
		} else {
			position = recorded.EventNumber
			globalPosition = recorded.Position.Commit
		}

		seq := sequence.Add(1)

		consumeCtx := &subscription.ConsumeContext{
			EventID:        recorded.EventID,
			EventType:      recorded.EventType,
			Stream:         eventuous.StreamName(recorded.StreamID),
			Payload:        payload,
			Metadata:       meta,
			ContentType:    recorded.ContentType,
			Position:       position,
			GlobalPosition: globalPosition,
			Sequence:       seq,
			Created:        recorded.CreatedDate,
			SubscriptionID: s.id,
		}

		eventAck := ack
		if committer != nil {
			// Back-pressure: don't take more events while too many wait behind a gap.
			if err := committer.WaitForCapacity(runCtx, seq); err != nil {
				continue // the run is stopping; the next Recv returns
			}
			eventAck = commitAt(s.checkpointPosition(consumeCtx), seq)
		}
		pipe.Send(runCtx, consumeCtx, eventAck, nack)
	}
}

// settlement returns the ack and nack used without a checkpoint store. A failed event
// stops the run with the handler error.
func (s *CatchUp) settlement(stop context.CancelCauseFunc) (subscription.AckFunc, subscription.NackFunc) {
	ack := func(context.Context, *subscription.ConsumeContext) error { return nil }
	nack := func(_ context.Context, msg *subscription.ConsumeContext, err error) {
		stop(fmt.Errorf("kurrentdb: catch-up subscription %q: handler error at position %d: %w", s.id, msg.Position, err))
	}
	return ack, nack
}

// failure returns the cause that stopped the run, or nil if the run is still going or the
// caller's cancellation stopped it before anything failed.
func (s *CatchUp) failure(ctx, runCtx context.Context) error {
	if runCtx.Err() == nil {
		return nil
	}
	cause := context.Cause(runCtx)
	if ctx.Err() != nil && errors.Is(cause, context.Cause(ctx)) {
		return nil
	}
	return cause
}

// checkpointPosition is the position stored for a handled event: the event number for
// a stream subscription, the commit position for $all.
func (s *CatchUp) checkpointPosition(msg *subscription.ConsumeContext) uint64 {
	if s.config.stream != nil {
		return msg.Position
	}
	return msg.GlobalPosition
}

// subscribeToStream creates a stream subscription starting after the checkpoint position.
// The KurrentDB subscription API's From field means "start after this position",
// so we pass the checkpoint position directly (not checkpoint+1).
func (s *CatchUp) subscribeToStream(ctx context.Context, stream eventuous.StreamName, checkpoint *uint64) (*kurrentdb.Subscription, error) {
	opts := kurrentdb.SubscribeToStreamOptions{
		ResolveLinkTos: s.config.resolveLinkTos,
	}

	if checkpoint != nil {
		opts.From = kurrentdb.Revision(*checkpoint)
	} else {
		opts.From = kurrentdb.Start{}
	}

	return s.client.SubscribeToStream(ctx, string(stream), opts)
}

// subscribeToAll creates an $all subscription starting after the checkpoint position.
// The KurrentDB subscription API's From field means "start after this position",
// so we pass the checkpoint position directly (not checkpoint+1).
func (s *CatchUp) subscribeToAll(ctx context.Context, checkpoint *uint64) (*kurrentdb.Subscription, error) {
	opts := kurrentdb.SubscribeToAllOptions{
		ResolveLinkTos: s.config.resolveLinkTos,
		Filter:         s.config.filter,
	}

	if checkpoint != nil {
		opts.From = kurrentdb.Position{
			Commit:  *checkpoint,
			Prepare: *checkpoint,
		}
	} else {
		opts.From = kurrentdb.Start{}
	}

	return s.client.SubscribeToAll(ctx, opts)
}

// streamName returns a display name for logging purposes.
func (s *CatchUp) streamName() string {
	if s.config.stream != nil {
		return s.config.stream.String()
	}
	return "$all"
}
