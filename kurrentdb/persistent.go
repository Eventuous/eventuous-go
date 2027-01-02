// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package kurrentdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kurrent-io/KurrentDB-Client-Go/kurrentdb"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/codec"
	"github.com/eventuous/eventuous-go/core/subscription"
)

// Compile-time interface check.
var _ subscription.Subscription = (*Persistent)(nil)

// Persistent is a persistent subscription that reads events from KurrentDB
// either from a single stream or from $all. The server manages checkpoints
// and supports ack/nack for at-least-once delivery.
type Persistent struct {
	client *kurrentdb.Client
	codec  codec.Codec
	id     string // used as the group name
	config persistentConfig
	logger *slog.Logger
}

// NewPersistent creates a new persistent subscription.
func NewPersistent(client *kurrentdb.Client, codec codec.Codec, id string, opts ...PersistentOption) *Persistent {
	cfg := defaultPersistentConfig()
	for _, o := range opts {
		o(&cfg)
	}
	return &Persistent{
		client: client,
		codec:  codec,
		id:     id,
		config: cfg,
		logger: slog.Default().With("subscription", id),
	}
}

// Start begins consuming events and blocks until the context is cancelled
// or a fatal error occurs.
func (s *Persistent) Start(ctx context.Context) error {
	if s.config.handler == nil {
		return fmt.Errorf("kurrentdb: persistent subscription %q: handler is required", s.id)
	}

	// Build handler chain with middleware.
	handler := subscription.Chain(s.config.handler, s.config.middleware...)

	// The server takes whole milliseconds, and 0 means no timeout.
	if timeout := s.config.messageTimeout; timeout < 0 || (timeout > 0 && timeout < time.Millisecond) || timeout.Milliseconds() > math.MaxInt32 {
		return fmt.Errorf("kurrentdb: persistent subscription %q: message timeout %s is out of range", s.id, timeout)
	}

	// Try to create the persistent subscription (auto-create if not exists).
	created, err := s.ensureSubscription(ctx)
	if err != nil {
		return fmt.Errorf("kurrentdb: persistent subscription %q: create: %w", s.id, err)
	}

	strategy := s.config.failureStrategy
	if strategy == nil {
		strategy = s.defaultFailureStrategy(created)
	}

	// The run ends when ctx is cancelled or a failure strategy stops it, which cancels
	// the connection so Recv returns.
	runCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	// Connect to the persistent subscription.
	sub, err := s.connect(runCtx)
	if err != nil {
		return fmt.Errorf("kurrentdb: persistent subscription %q: connect: %w", s.id, err)
	}
	defer sub.Close()

	// Events are settled from the workers of asynchronous middleware, and the client's
	// Ack and Nack are not safe to call concurrently.
	var settleMu sync.Mutex
	ack := func(resolved *kurrentdb.ResolvedEvent) {
		settleMu.Lock()
		defer settleMu.Unlock()
		s.ack(sub, resolved)
	}
	fail := func(resolved *kurrentdb.ResolvedEvent, retryCount int, cause error) error {
		settleMu.Lock()
		defer settleMu.Unlock()
		return s.fail(sub, strategy, resolved, retryCount, cause)
	}

	pipe := subscription.NewPipe(handler)
	defer func() {
		// Before sub.Close: events still being handled are dropped, not acked, and the
		// server delivers them again.
		stop(nil)
		pipe.Wait()
	}()

	s.logger.Info("persistent subscription started",
		"stream", s.streamName(),
		"group", s.id,
	)

	// Event loop.
	var sequence atomic.Uint64
	for {
		event := sub.Recv()

		if runCtx.Err() != nil || event.SubscriptionDropped != nil {
			// A failure strategy stopped the run, unless the caller's cancellation got
			// there first.
			if err := failure(runCtx); err != nil {
				return err
			}
			// If context was cancelled, treat as clean shutdown.
			if ctx.Err() != nil {
				return nil
			}
			if event.SubscriptionDropped == nil {
				return context.Cause(runCtx)
			}
			return fmt.Errorf("kurrentdb: persistent subscription %q: dropped: %w", s.id, event.SubscriptionDropped.Error)
		}

		if event.EventAppeared == nil {
			// Ignore CheckPointReached.
			continue
		}

		resolved := event.EventAppeared.Event
		retryCount := event.EventAppeared.RetryCount
		// The original event carries the position in the subscribed stream: it
		// is the link when links are resolved. The payload comes from the
		// linked event, which is nil when the link target was deleted.
		original := resolved.OriginalEvent()
		recorded := resolved.Event
		if recorded == nil {
			ack(resolved)
			continue
		}

		// Skip system events (event types starting with $).
		if strings.HasPrefix(recorded.EventType, "$") {
			ack(resolved)
			continue
		}

		// Decode the event payload.
		payload, decodeErr := s.codec.Decode(recorded.Data, recorded.EventType)
		if decodeErr != nil {
			if !errors.Is(decodeErr, codec.ErrTypeNotRegistered) {
				// The event can't be decoded: it fails the same way as a handler error.
				if err := fail(resolved, retryCount, fmt.Errorf("decode: %w", decodeErr)); err != nil {
					return err
				}
				continue
			}
			// Unknown type: set payload to nil, don't skip the event.
			s.logger.Debug("event type is not registered, setting payload to nil",
				"eventType", recorded.EventType,
			)
			payload = nil
		}

		// Parse user metadata.
		var meta eventuous.Metadata
		if len(recorded.UserMetadata) > 0 {
			if err := json.Unmarshal(recorded.UserMetadata, &meta); err != nil {
				if err := fail(resolved, retryCount, fmt.Errorf("decode metadata: %w", err)); err != nil {
					return err
				}
				continue
			}
		}

		// Determine position and global position.
		var position, globalPosition uint64
		if s.config.stream != nil {
			position = original.EventNumber
			if resolved.Commit != nil {
				globalPosition = *resolved.Commit
			} else {
				globalPosition = original.Position.Commit
			}
		} else {
			position = original.EventNumber
			globalPosition = original.Position.Commit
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

		// The subscription is stopping when the handler ends with the run's cancellation:
		// the pipe neither acks nor nacks, and the server delivers the event again.
		onAck := func(context.Context, *subscription.ConsumeContext) error {
			ack(resolved)
			return nil
		}
		onNack := func(_ context.Context, _ *subscription.ConsumeContext, cause error) {
			if err := fail(resolved, retryCount, cause); err != nil {
				stop(&runFailure{err: err})
			}
		}
		pipe.Send(runCtx, consumeCtx, onAck, onNack)
	}
}

// ack acknowledges an event, logging a failure.
func (s *Persistent) ack(sub *kurrentdb.PersistentSubscription, resolved *kurrentdb.ResolvedEvent) {
	if err := sub.Ack(resolved); err != nil {
		recorded := resolved.OriginalEvent()
		s.logger.Error("failed to ack event",
			"eventType", recorded.EventType,
			"stream", recorded.StreamID,
			"position", recorded.EventNumber,
			"error", err,
		)
	}
}

// fail applies the failure strategy to an event that failed to process. It
// returns an error when the strategy stops the subscription.
func (s *Persistent) fail(sub *kurrentdb.PersistentSubscription, strategy FailureStrategy, resolved *kurrentdb.ResolvedEvent, retryCount int, cause error) error {
	recorded := resolved.OriginalEvent()
	action := strategy(cause, retryCount)

	level := slog.LevelWarn
	if action != FailureRetry {
		level = slog.LevelError
	}
	s.logger.Log(context.Background(), level, "failed to process event",
		"eventType", recorded.EventType,
		"stream", recorded.StreamID,
		"position", recorded.EventNumber,
		"retryCount", retryCount,
		"action", action.String(),
		"error", cause,
	)

	if action == FailureStop {
		return fmt.Errorf("kurrentdb: persistent subscription %q: stopped on event %s@%d: %w",
			s.id, recorded.StreamID, recorded.EventNumber, cause)
	}

	if err := sub.Nack(cause.Error(), action.nackAction(), resolved); err != nil {
		s.logger.Error("failed to nack event",
			"eventType", recorded.EventType,
			"stream", recorded.StreamID,
			"position", recorded.EventNumber,
			"action", action.String(),
			"error", err,
		)
	}
	return nil
}

// ensureSubscription creates the persistent subscription group if it does not
// already exist. It reports whether it created the group.
func (s *Persistent) ensureSubscription(ctx context.Context) (bool, error) {
	if s.config.stream != nil {
		err := s.client.CreatePersistentSubscription(ctx, string(*s.config.stream), s.id,
			kurrentdb.PersistentStreamSubscriptionOptions{
				Settings:  s.groupSettings(),
				StartFrom: s.config.startFrom,
			})
		return createdGroup(err)
	}

	// $all subscription.
	opts := kurrentdb.PersistentAllSubscriptionOptions{
		Settings:  s.groupSettings(),
		StartFrom: s.config.startFromAll,
		Filter:    s.config.filter,
	}
	return createdGroup(s.client.CreatePersistentSubscriptionToAll(ctx, s.id, opts))
}

// createdGroup maps the result of creating a group: an existing group is not an error.
func createdGroup(err error) (bool, error) {
	if err == nil {
		return true, nil
	}
	if isAlreadyExists(err) {
		return false, nil
	}
	return false, err
}

// defaultFailureStrategy retries up to the group's max retry count, then parks.
// The limit is known only when this subscription created the group. For an
// existing group, which may have other settings, it always retries and the
// server parks the event when the group's retries run out.
func (s *Persistent) defaultFailureStrategy(created bool) FailureStrategy {
	if created {
		return RetryThenPark(int(s.config.maxRetryCount))
	}
	return func(error, int) FailureAction { return FailureRetry }
}

// groupSettings returns the settings used to create the subscription group.
func (s *Persistent) groupSettings() *kurrentdb.PersistentSubscriptionSettings {
	settings := kurrentdb.SubscriptionSettingsDefault()
	settings.MaxRetryCount = s.config.maxRetryCount
	settings.MessageTimeout = int32(s.config.messageTimeout.Milliseconds())
	settings.ResolveLinkTos = s.config.resolveLinkTos
	return &settings
}

// connect subscribes to the persistent subscription group.
func (s *Persistent) connect(ctx context.Context) (*kurrentdb.PersistentSubscription, error) {
	opts := kurrentdb.SubscribeToPersistentSubscriptionOptions{
		BufferSize: s.config.bufferSize,
	}

	if s.config.stream != nil {
		return s.client.SubscribeToPersistentSubscription(ctx, string(*s.config.stream), s.id, opts)
	}
	return s.client.SubscribeToPersistentSubscriptionToAll(ctx, s.id, opts)
}

// streamName returns a display name for logging purposes.
func (s *Persistent) streamName() string {
	if s.config.stream != nil {
		return s.config.stream.String()
	}
	return "$all"
}

// isAlreadyExists checks whether an error indicates the persistent subscription group already exists.
func isAlreadyExists(err error) bool {
	var kdbErr *kurrentdb.Error
	if errors.As(err, &kdbErr) {
		return kdbErr.IsErrorCode(kurrentdb.ErrorCodeResourceAlreadyExists)
	}
	return false
}
