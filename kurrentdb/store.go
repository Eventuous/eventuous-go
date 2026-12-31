// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package kurrentdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/google/uuid"
	"github.com/kurrent-io/KurrentDB-Client-Go/kurrentdb"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/codec"
	"github.com/eventuous/eventuous-go/core/store"
)

// Store is an EventStore implementation backed by KurrentDB.
type Store struct {
	client *kurrentdb.Client
	codec  codec.Codec
}

// Compile-time interface check.
var _ store.EventStore = (*Store)(nil)

// NewStore creates a new KurrentDB-backed event store.
func NewStore(client *kurrentdb.Client, codec codec.Codec) *Store {
	return &Store{
		client: client,
		codec:  codec,
	}
}

// AppendEvents appends events to a stream with optimistic concurrency control.
func (s *Store) AppendEvents(
	ctx context.Context,
	stream eventuous.StreamName,
	expected eventuous.ExpectedVersion,
	events []store.NewStreamEvent,
) (store.AppendResult, error) {
	proposed := make([]kurrentdb.EventData, len(events))

	for i, e := range events {
		data, eventType, _, err := s.codec.Encode(e.Payload)
		if err != nil {
			return store.AppendResult{}, fmt.Errorf("kurrentdb: encode event %d: %w", i, err)
		}

		var metaBytes []byte
		if e.Metadata != nil {
			metaBytes, err = json.Marshal(e.Metadata)
			if err != nil {
				return store.AppendResult{}, fmt.Errorf("kurrentdb: marshal metadata %d: %w", i, err)
			}
		}

		id := e.ID
		if id == uuid.Nil {
			id = uuid.New()
		}

		proposed[i] = kurrentdb.EventData{
			EventID:     id,
			EventType:   eventType,
			ContentType: kurrentdb.ContentTypeJson,
			Data:        data,
			Metadata:    metaBytes,
		}
	}

	opts := kurrentdb.AppendToStreamOptions{
		StreamState: mapExpectedVersion(expected),
	}

	result, err := s.client.AppendToStream(ctx, string(stream), opts, proposed...)
	if err != nil {
		if isWrongExpectedVersion(err) {
			return store.AppendResult{}, fmt.Errorf("%w: %s", eventuous.ErrOptimisticConcurrency, err)
		}
		return store.AppendResult{}, fmt.Errorf("kurrentdb: append to stream %q: %w", stream, err)
	}

	return store.AppendResult{
		GlobalPosition:      result.CommitPosition,
		NextExpectedVersion: int64(result.NextExpectedVersion),
	}, nil
}

// ReadEvents reads up to count events from the stream starting at the given
// stream position, in forward order.
//
// Links are resolved to the events they point to, and links to deleted
// events are skipped. The number of events returned from a stream of links
// therefore does not match its revision, so a stream of links should not be
// loaded with store.LoadState or store.LoadAggregate to append to it.
func (s *Store) ReadEvents(
	ctx context.Context,
	stream eventuous.StreamName,
	start uint64,
	count int,
) ([]store.StreamEvent, error) {
	opts := kurrentdb.ReadStreamOptions{
		Direction: kurrentdb.Forwards,
		From:      kurrentdb.Revision(start),
	}

	return s.readStream(ctx, stream, opts, uint64(count))
}

// ReadEventsBackwards reads up to count events from the stream in reverse
// order, starting from the given position (inclusive).
func (s *Store) ReadEventsBackwards(
	ctx context.Context,
	stream eventuous.StreamName,
	start uint64,
	count int,
) ([]store.StreamEvent, error) {
	// When start is the sentinel max-uint64 value, read from the end.
	var from kurrentdb.StreamPosition
	if start == ^uint64(0) {
		from = kurrentdb.End{}
	} else {
		from = kurrentdb.Revision(start)
	}

	opts := kurrentdb.ReadStreamOptions{
		Direction: kurrentdb.Backwards,
		From:      from,
	}

	return s.readStream(ctx, stream, opts, uint64(count))
}

// readStream is the shared implementation for forward and backward reads.
// Links are resolved: a link to a deleted event is skipped, and reading
// continues past it so that up to count events are still returned. Positions
// of returned events can therefore have gaps.
func (s *Store) readStream(
	ctx context.Context,
	stream eventuous.StreamName,
	opts kurrentdb.ReadStreamOptions,
	count uint64,
) ([]store.StreamEvent, error) {
	opts.ResolveLinkTos = true

	var result []store.StreamEvent

	for {
		want := count - uint64(len(result))
		page, read, last, err := s.readPage(ctx, stream, opts, want)
		if err != nil {
			return nil, err
		}
		result = append(result, page...)

		// Done when the stream ended or nothing was skipped.
		if read < want || uint64(len(page)) == read {
			return result, nil
		}

		if opts.Direction == kurrentdb.Backwards {
			if last == 0 {
				return result, nil
			}
			opts.From = kurrentdb.Revision(last - 1)
		} else {
			opts.From = kurrentdb.Revision(last + 1)
		}
	}
}

// readPage reads up to count records and decodes them. It returns the
// decoded events, the number of records read and the stream position of the
// last record read.
func (s *Store) readPage(
	ctx context.Context,
	stream eventuous.StreamName,
	opts kurrentdb.ReadStreamOptions,
	count uint64,
) (result []store.StreamEvent, read uint64, last uint64, err error) {
	rs, err := s.client.ReadStream(ctx, string(stream), opts, count)
	if err != nil {
		if isStreamNotFound(err) {
			return nil, 0, 0, fmt.Errorf("%w: %q", eventuous.ErrStreamNotFound, stream)
		}
		return nil, 0, 0, fmt.Errorf("kurrentdb: read stream %q: %w", stream, err)
	}
	defer rs.Close()

	for {
		resolved, err := rs.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if isStreamNotFound(err) {
				return nil, 0, 0, fmt.Errorf("%w: %q", eventuous.ErrStreamNotFound, stream)
			}
			return nil, 0, 0, fmt.Errorf("kurrentdb: recv from stream %q: %w", stream, err)
		}

		// For a link, decode the linked event and keep the link's position in
		// the stream being read. Skip a link whose target was deleted.
		original := resolved.OriginalEvent()
		read++
		last = original.EventNumber
		recorded := resolved.Event
		if recorded == nil {
			continue
		}

		payload, err := s.codec.Decode(recorded.Data, recorded.EventType)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("kurrentdb: decode event %q at position %d: %w", recorded.EventType, recorded.EventNumber, err)
		}

		var meta eventuous.Metadata
		if len(recorded.UserMetadata) > 0 {
			if err := json.Unmarshal(recorded.UserMetadata, &meta); err != nil {
				return nil, 0, 0, fmt.Errorf("kurrentdb: unmarshal metadata at position %d: %w", recorded.EventNumber, err)
			}
		}

		se := store.StreamEvent{
			ID:          recorded.EventID,
			EventType:   recorded.EventType,
			Payload:     payload,
			Metadata:    meta,
			ContentType: recorded.ContentType,
			Position:    int64(original.EventNumber),
			Created:     recorded.CreatedDate,
		}
		if resolved.Commit != nil {
			se.GlobalPosition = *resolved.Commit
		} else {
			se.GlobalPosition = original.Position.Commit
		}

		result = append(result, se)
	}

	return result, read, last, nil
}

// StreamExists returns true if the stream exists and has at least one event.
func (s *Store) StreamExists(ctx context.Context, stream eventuous.StreamName) (bool, error) {
	opts := kurrentdb.ReadStreamOptions{
		Direction: kurrentdb.Forwards,
		From:      kurrentdb.Start{},
	}

	rs, err := s.client.ReadStream(ctx, string(stream), opts, 1)
	if err != nil {
		if isStreamNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("kurrentdb: check stream %q: %w", stream, err)
	}
	defer rs.Close()

	_, err = rs.Recv()
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	if err != nil {
		if isStreamNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("kurrentdb: check stream %q: %w", stream, err)
	}

	return true, nil
}

// DeleteStream soft-deletes a stream with optimistic concurrency control.
func (s *Store) DeleteStream(ctx context.Context, stream eventuous.StreamName, expected eventuous.ExpectedVersion) error {
	opts := kurrentdb.DeleteStreamOptions{
		StreamState: mapExpectedVersion(expected),
	}

	_, err := s.client.DeleteStream(ctx, string(stream), opts)
	if err != nil {
		if isWrongExpectedVersion(err) {
			return fmt.Errorf("%w: %s", eventuous.ErrOptimisticConcurrency, err)
		}
		return fmt.Errorf("kurrentdb: delete stream %q: %w", stream, err)
	}

	return nil
}

// TruncateStream sets the TruncateBefore metadata on the stream so that events
// before the given position are no longer returned. KurrentDB does not have a
// dedicated truncate API, so we use stream metadata with $tb.
//
// The expected version is validated against the data stream first to honor
// optimistic concurrency — if the stream version doesn't match, the truncation
// is rejected before touching metadata.
//
// The other metadata of the stream (max age, max count, ACL, custom values) is
// kept: only $tb changes.
func (s *Store) TruncateStream(
	ctx context.Context,
	stream eventuous.StreamName,
	position uint64,
	expected eventuous.ExpectedVersion,
) error {
	// Validate expected version against the data stream by attempting a
	// no-op read. We read 1 event backwards to get the current stream
	// version and compare.
	if expected != eventuous.VersionAny {
		rs, err := s.client.ReadStream(ctx, string(stream), kurrentdb.ReadStreamOptions{
			From:      kurrentdb.End{},
			Direction: kurrentdb.Backwards,
		}, 1)
		if err != nil {
			if isStreamNotFound(err) {
				if expected != eventuous.VersionNoStream {
					return fmt.Errorf("kurrentdb: truncate stream %q: %w", stream, eventuous.ErrOptimisticConcurrency)
				}
			} else {
				return fmt.Errorf("kurrentdb: truncate stream %q: %w", stream, err)
			}
		} else {
			defer rs.Close()
			event, err := rs.Recv()
			if err != nil && !errors.Is(err, io.EOF) {
				if isStreamNotFound(err) && expected != eventuous.VersionNoStream {
					return fmt.Errorf("kurrentdb: truncate stream %q: %w", stream, eventuous.ErrOptimisticConcurrency)
				}
			}
			if event != nil {
				currentVersion := int64(event.Event.EventNumber)
				if int64(expected) != currentVersion {
					return fmt.Errorf("kurrentdb: truncate stream %q: %w", stream, eventuous.ErrOptimisticConcurrency)
				}
			}
		}
	}

	// KurrentDB can't change a single metadata value, so read the current
	// metadata, set $tb and write it all back, checking the metadata stream
	// revision. If the metadata changed in between, start again from the read.
	tb, err := json.Marshal(position)
	if err != nil {
		return fmt.Errorf("kurrentdb: truncate stream %q: %w", stream, err)
	}

	for attempt := 1; ; attempt++ {
		props, state, err := s.readStreamMetadata(ctx, stream)
		if err != nil {
			return fmt.Errorf("kurrentdb: truncate stream %q: %w", stream, err)
		}

		props["$tb"] = tb
		data, err := json.Marshal(props)
		if err != nil {
			return fmt.Errorf("kurrentdb: truncate stream %q: serialize metadata: %w", stream, err)
		}

		_, err = s.client.AppendToStream(ctx, metadataStream(stream), kurrentdb.AppendToStreamOptions{
			StreamState: state,
		}, kurrentdb.EventData{
			ContentType: kurrentdb.ContentTypeJson,
			EventType:   "$metadata",
			Data:        data,
		})
		if err == nil {
			return nil
		}
		if !isWrongExpectedVersion(err) || attempt == truncateMetadataAttempts {
			return fmt.Errorf("kurrentdb: truncate stream %q: %w", stream, err)
		}
	}
}

// truncateMetadataAttempts limits how many times TruncateStream rereads the
// metadata when it changes between the read and the write.
const truncateMetadataAttempts = 10

// metadataStream returns the name of the stream that holds the metadata of
// the given stream.
func metadataStream(stream eventuous.StreamName) string {
	return "$$" + string(stream)
}

// readStreamMetadata reads the latest metadata of a stream as raw JSON values,
// so custom values keep their exact form, and returns the state of the
// metadata stream to use as the expected state when writing it back.
func (s *Store) readStreamMetadata(
	ctx context.Context,
	stream eventuous.StreamName,
) (map[string]json.RawMessage, kurrentdb.StreamState, error) {
	props := map[string]json.RawMessage{}

	rs, err := s.client.ReadStream(ctx, metadataStream(stream), kurrentdb.ReadStreamOptions{
		From:      kurrentdb.End{},
		Direction: kurrentdb.Backwards,
	}, 1)
	if err != nil {
		if isStreamNotFound(err) {
			return props, kurrentdb.NoStream{}, nil
		}
		return nil, nil, fmt.Errorf("read metadata: %w", err)
	}
	defer rs.Close()

	event, err := rs.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) || isStreamNotFound(err) {
			return props, kurrentdb.NoStream{}, nil
		}
		return nil, nil, fmt.Errorf("read metadata: %w", err)
	}

	recorded := event.OriginalEvent()
	if err := json.Unmarshal(recorded.Data, &props); err != nil {
		return nil, nil, fmt.Errorf("parse metadata: %w", err)
	}
	if props == nil {
		props = map[string]json.RawMessage{}
	}

	return props, kurrentdb.StreamRevision{Value: recorded.EventNumber}, nil
}

// mapExpectedVersion converts an Eventuous ExpectedVersion to a KurrentDB StreamState.
func mapExpectedVersion(v eventuous.ExpectedVersion) kurrentdb.StreamState {
	switch v {
	case eventuous.VersionNoStream:
		return kurrentdb.NoStream{}
	case eventuous.VersionAny:
		return kurrentdb.Any{}
	default:
		return kurrentdb.StreamRevision{Value: uint64(v)}
	}
}

// isWrongExpectedVersion checks whether an error is a KurrentDB wrong-expected-version error.
func isWrongExpectedVersion(err error) bool {
	var kdbErr *kurrentdb.Error
	if errors.As(err, &kdbErr) {
		if kdbErr.IsErrorCode(kurrentdb.ErrorCodeWrongExpectedVersion) {
			return true
		}
	}
	// Fallback: the delete endpoint wraps the error with an ErrorCode of 0
	// (Unknown), so the typed check above misses it. Match the gRPC error
	// description instead.
	return strings.Contains(err.Error(), "WrongExpectedVersion")
}

// isStreamNotFound checks whether an error indicates that the stream was not found.
func isStreamNotFound(err error) bool {
	var kdbErr *kurrentdb.Error
	if errors.As(err, &kdbErr) {
		return kdbErr.IsErrorCode(kurrentdb.ErrorCodeResourceNotFound)
	}
	// Fallback: errors from rs.Recv() may not unwrap into *kurrentdb.Error.
	// Match the error code string that appears in the message.
	return strings.Contains(err.Error(), "ErrorCodeResourceNotFound") ||
		strings.Contains(err.Error(), "a remote resource was not found")
}
