// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package store

import (
	"context"

	"github.com/google/uuid"

	eventuous "github.com/eventuous/eventuous-go/core"
)

// ProposedEvent is an event about to be appended, before it is given an ID.
type ProposedEvent struct {
	Payload  any
	Metadata eventuous.Metadata
}

// ProposedAppend is an append about to be sent to the event writer.
type ProposedAppend struct {
	Stream   eventuous.StreamName
	Expected eventuous.ExpectedVersion
	Events   []ProposedEvent
}

// AmendEvent adds information, such as metadata, to an event before it is stored.
type AmendEvent func(NewStreamEvent) NewStreamEvent

// AmendAppend changes a proposed append (stream, expected version or events)
// before it is stored.
type AmendAppend func(ProposedAppend) ProposedAppend

// AppendOption configures Append and StoreAggregate.
type AppendOption func(*appendOptions)

type appendOptions struct {
	metadata    eventuous.Metadata
	amendAppend []AmendAppend
	amendEvent  []AmendEvent
}

// WithMetadata adds the given metadata to every appended event.
func WithMetadata(md eventuous.Metadata) AppendOption {
	return func(o *appendOptions) {
		for k, v := range md {
			if o.metadata == nil {
				o.metadata = make(eventuous.Metadata, len(md))
			}
			o.metadata[k] = v
		}
	}
}

// WithAmendAppend adds an amendment applied to the whole append. Append
// amendments run in the order given, before any event amendment.
func WithAmendAppend(fn AmendAppend) AppendOption {
	return func(o *appendOptions) { o.amendAppend = append(o.amendAppend, fn) }
}

// WithAmendEvent adds an amendment applied to each event after it is given an
// ID. Event amendments run in the order given.
func WithAmendEvent(fn AmendEvent) AppendOption {
	return func(o *appendOptions) { o.amendEvent = append(o.amendEvent, fn) }
}

// Append appends events to a stream, applying the amendments from opts.
// Each event starts with a non-nil copy of the WithMetadata metadata, so
// amendments can set keys on it directly. Events whose metadata is still empty
// after the amendments are stored with nil metadata.
func Append(
	ctx context.Context,
	writer EventWriter,
	stream eventuous.StreamName,
	expected eventuous.ExpectedVersion,
	events []any,
	opts ...AppendOption,
) (AppendResult, error) {
	var o appendOptions
	for _, opt := range opts {
		opt(&o)
	}

	proposed := ProposedAppend{
		Stream:   stream,
		Expected: expected,
		Events:   make([]ProposedEvent, len(events)),
	}
	for i, e := range events {
		md := make(eventuous.Metadata, len(o.metadata))
		for k, v := range o.metadata {
			md[k] = v
		}
		proposed.Events[i] = ProposedEvent{Payload: e, Metadata: md}
	}
	for _, amend := range o.amendAppend {
		proposed = amend(proposed)
	}

	streamEvents := make([]NewStreamEvent, len(proposed.Events))
	for i, e := range proposed.Events {
		evt := NewStreamEvent{ID: uuid.New(), Payload: e.Payload, Metadata: e.Metadata}
		for _, amend := range o.amendEvent {
			evt = amend(evt)
		}
		if len(evt.Metadata) == 0 {
			evt.Metadata = nil
		}
		streamEvents[i] = evt
	}

	return writer.AppendEvents(ctx, proposed.Stream, proposed.Expected, streamEvents)
}
