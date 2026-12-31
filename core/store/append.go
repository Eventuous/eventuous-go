// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"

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

// ErrInvalidAmendment is returned by Append when an amendment changes anything
// other than event metadata.
var ErrInvalidAmendment = errors.New("store: amendment may only change event metadata")

// AmendEvent adds information, such as metadata, to an event before it is
// stored. It may change only the event's metadata, not its ID or payload.
// Payloads are not copied: a payload held by pointer, map or slice must not be
// mutated in place, which Append cannot detect.
type AmendEvent func(NewStreamEvent) NewStreamEvent

// AmendAppend adds information to the events of a proposed append before they
// are stored. It sees the whole append, but may change only the events'
// metadata: the stream, the expected version, the number and order of events
// and their payloads must stay as proposed, so that callers' results and
// version bookkeeping match what was stored. As with AmendEvent, payloads are
// not copied and must not be mutated in place.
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
// Each event amendment gets non-nil metadata, starting from a copy of the
// WithMetadata metadata, so amendments can set keys on it directly. Events
// whose metadata is still empty after the amendments are stored with nil
// metadata. Returns ErrInvalidAmendment if an amendment changes anything other
// than metadata.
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
		proposed.Events[i] = ProposedEvent{Payload: e, Metadata: copyMetadata(o.metadata)}
	}
	for _, amend := range o.amendAppend {
		amended := amend(proposed)
		if err := checkAppendAmendment(proposed, amended, events); err != nil {
			return AppendResult{}, err
		}
		// Each event gets its own map, so a map an amendment shares between
		// events cannot carry one event's keys to another.
		for i := range amended.Events {
			amended.Events[i].Payload = events[i]
			amended.Events[i].Metadata = copyMetadata(amended.Events[i].Metadata)
		}
		proposed = amended
	}

	streamEvents := make([]NewStreamEvent, len(proposed.Events))
	for i, e := range proposed.Events {
		evt := NewStreamEvent{ID: uuid.New(), Payload: e.Payload, Metadata: e.Metadata}
		for _, amend := range o.amendEvent {
			amended := amend(evt)
			if amended.ID != evt.ID || !samePayload(events[i], amended.Payload) {
				return AppendResult{}, fmt.Errorf("%w: event %d ID or payload changed", ErrInvalidAmendment, i)
			}
			evt = NewStreamEvent{ID: evt.ID, Payload: events[i], Metadata: copyMetadata(amended.Metadata)}
		}
		if len(evt.Metadata) == 0 {
			evt.Metadata = nil
		}
		streamEvents[i] = evt
	}

	return writer.AppendEvents(ctx, proposed.Stream, proposed.Expected, streamEvents)
}

// checkAppendAmendment verifies that an append amendment changed only metadata.
func checkAppendAmendment(before, after ProposedAppend, payloads []any) error {
	switch {
	case after.Stream != before.Stream:
		return fmt.Errorf("%w: stream changed from %s to %s", ErrInvalidAmendment, before.Stream, after.Stream)
	case after.Expected != before.Expected:
		return fmt.Errorf("%w: expected version changed", ErrInvalidAmendment)
	case len(after.Events) != len(payloads):
		return fmt.Errorf("%w: %d events proposed, %d returned", ErrInvalidAmendment, len(payloads), len(after.Events))
	}
	for i, e := range after.Events {
		if !samePayload(payloads[i], e.Payload) {
			return fmt.Errorf("%w: event %d payload changed", ErrInvalidAmendment, i)
		}
	}
	return nil
}

// samePayload reports whether an amendment left a payload unchanged. A payload
// that is not deeply equal to itself, such as one holding a NaN or a func, is
// accepted when the type is unchanged; Append then stores the original payload
// anyway, so a replacement it cannot detect is never written.
func samePayload(original, amended any) bool {
	if reflect.DeepEqual(original, amended) {
		return true
	}
	return !reflect.DeepEqual(original, original) && reflect.TypeOf(original) == reflect.TypeOf(amended)
}

// copyMetadata returns a new, non-nil copy of md.
func copyMetadata(md eventuous.Metadata) eventuous.Metadata {
	out := make(eventuous.Metadata, len(md))
	for k, v := range md {
		out[k] = v
	}
	return out
}
