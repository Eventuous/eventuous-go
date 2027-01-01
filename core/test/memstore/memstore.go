// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package memstore

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/store"
)

// Compile-time interface check.
var _ store.EventStore = (*Store)(nil)

// Store is a thread-safe in-memory EventStore for testing.
type Store struct {
	mu             sync.Mutex
	streams        map[eventuous.StreamName]*memStream
	globalPosition uint64
}

// memStream holds the events of one stream. Version is the position of the
// last event ever appended, which survives truncation.
type memStream struct {
	events  []store.StreamEvent
	version int64
}

// checkVersion validates expected against the current stream version.
func checkVersion(stream eventuous.StreamName, ms *memStream, expected eventuous.ExpectedVersion) error {
	switch expected {
	case eventuous.VersionNoStream:
		if ms.exists() {
			return fmt.Errorf("%w: stream %q already exists", eventuous.ErrOptimisticConcurrency, stream)
		}
	case eventuous.VersionAny:
		// No check.
	default:
		currentVersion := int64(-1)
		if ms != nil {
			currentVersion = ms.version
		}
		if currentVersion != int64(expected) {
			return fmt.Errorf("%w: expected version %d but stream %q is at version %d", eventuous.ErrOptimisticConcurrency, expected, stream, currentVersion)
		}
	}
	return nil
}

// exists reports whether at least one event was ever appended to the stream.
func (ms *memStream) exists() bool {
	return ms != nil && ms.version >= 0
}

// eventsFrom returns the events of ms with Position >= start, as a slice of
// the underlying array.
func (ms *memStream) eventsFrom(start uint64) []store.StreamEvent {
	if len(ms.events) == 0 {
		return nil
	}
	first := uint64(ms.events[0].Position)
	if start <= first {
		return ms.events
	}
	if start-first >= uint64(len(ms.events)) {
		return nil
	}
	return ms.events[start-first:]
}

// New creates a new in-memory Store.
func New() *Store {
	return &Store{
		streams: make(map[eventuous.StreamName]*memStream),
	}
}

// AppendEvents appends events to a stream, performing optimistic concurrency
// checks based on the expected version.
func (s *Store) AppendEvents(ctx context.Context, stream eventuous.StreamName, expected eventuous.ExpectedVersion, events []store.NewStreamEvent) (store.AppendResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ms := s.streams[stream]
	if err := checkVersion(stream, ms, expected); err != nil {
		return store.AppendResult{}, err
	}
	if ms == nil {
		ms = &memStream{version: -1}
		s.streams[stream] = ms
	}

	now := time.Now()
	for i, e := range events {
		id := e.ID
		if id == uuid.Nil {
			id = uuid.New()
		}

		streamEvent := store.StreamEvent{
			ID:             id,
			EventType:      fmt.Sprintf("%T", e.Payload),
			Payload:        e.Payload,
			Metadata:       e.Metadata,
			Position:       ms.version + 1 + int64(i),
			GlobalPosition: s.globalPosition,
			Created:        now,
		}
		s.globalPosition++
		ms.events = append(ms.events, streamEvent)
	}
	ms.version += int64(len(events))

	lastGlobalPos := uint64(0)
	if len(ms.events) > 0 {
		lastGlobalPos = ms.events[len(ms.events)-1].GlobalPosition
	}

	return store.AppendResult{
		GlobalPosition:      lastGlobalPos,
		NextExpectedVersion: ms.version,
	}, nil
}

// ReadEvents reads up to count events from the stream starting at the given
// stream position.
func (s *Store) ReadEvents(ctx context.Context, stream eventuous.StreamName, start uint64, count int) ([]store.StreamEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ms := s.streams[stream]
	if !ms.exists() {
		return nil, fmt.Errorf("%w: %q", eventuous.ErrStreamNotFound, stream)
	}

	events := ms.eventsFrom(start)
	if count < len(events) {
		events = events[:count]
	}

	result := make([]store.StreamEvent, len(events))
	copy(result, events)
	return result, nil
}

// ReadEventsBackwards reads up to count events from the stream in reverse
// order, starting from position start (inclusive). If start is past the last
// event, reading begins from the last event.
func (s *Store) ReadEventsBackwards(ctx context.Context, stream eventuous.StreamName, start uint64, count int) ([]store.StreamEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	ms := s.streams[stream]
	if !ms.exists() {
		return nil, fmt.Errorf("%w: %q", eventuous.ErrStreamNotFound, stream)
	}

	// Collect up to count events going backwards from start.
	result := make([]store.StreamEvent, 0, count)
	for i := len(ms.events) - 1; i >= 0 && len(result) < count; i-- {
		if uint64(ms.events[i].Position) <= start {
			result = append(result, ms.events[i])
		}
	}
	return result, nil
}

// StreamExists returns true if at least one event was appended to the stream
// and it has not been deleted.
func (s *Store) StreamExists(ctx context.Context, stream eventuous.StreamName) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.streams[stream].exists(), nil
}

// DeleteStream removes a stream entirely. The expected version is validated
// using the same rules as AppendEvents.
func (s *Store) DeleteStream(ctx context.Context, stream eventuous.StreamName, expected eventuous.ExpectedVersion) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := checkVersion(stream, s.streams[stream], expected); err != nil {
		return err
	}

	delete(s.streams, stream)
	return nil
}

// TruncateStream removes all events with Position < truncatePosition from the
// stream. The expected version is validated before truncation. The stream
// version is unchanged, so the next append continues from the last position.
func (s *Store) TruncateStream(ctx context.Context, stream eventuous.StreamName, position uint64, expected eventuous.ExpectedVersion) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	ms := s.streams[stream]
	if err := checkVersion(stream, ms, expected); err != nil {
		return err
	}
	if ms == nil {
		return nil
	}

	// Keep only events with Position >= truncatePosition.
	ms.events = append([]store.StreamEvent(nil), ms.eventsFrom(position)...)
	return nil
}
