// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package store_test

import (
	"context"
	"errors"
	"math"
	"reflect"
	"testing"

	"github.com/google/uuid"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/store"
	"github.com/eventuous/eventuous-go/core/test/memstore"
)

func TestAppend_Options(t *testing.T) {
	stream := eventuous.StreamName("counter-append")

	tests := []struct {
		name       string
		opts       []store.AppendOption
		wantStream eventuous.StreamName
		wantMeta   []eventuous.Metadata
	}{
		{
			name:       "no options stores nil metadata",
			wantStream: stream,
			wantMeta:   []eventuous.Metadata{nil, nil},
		},
		{
			name:       "metadata is added to every event",
			opts:       []store.AppendOption{store.WithMetadata(eventuous.Metadata{}.WithCorrelationID("corr-1"))},
			wantStream: stream,
			wantMeta: []eventuous.Metadata{
				{eventuous.MetaCorrelationID: "corr-1"},
				{eventuous.MetaCorrelationID: "corr-1"},
			},
		},
		{
			name: "event amendments run in order",
			opts: []store.AppendOption{
				store.WithAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent {
					e.Metadata["order"] = "first"
					return e
				}),
				store.WithAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent {
					e.Metadata["order"] = e.Metadata["order"].(string) + ",second"
					return e
				}),
			},
			wantStream: stream,
			wantMeta: []eventuous.Metadata{
				{"order": "first,second"},
				{"order": "first,second"},
			},
		},
		{
			name: "append amendment runs before event amendments",
			opts: []store.AppendOption{
				store.WithAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent {
					e.Metadata["seen"] = e.Metadata["index"]
					return e
				}),
				store.WithAmendAppend(func(p store.ProposedAppend) store.ProposedAppend {
					for i := range p.Events {
						p.Events[i].Metadata["index"] = i
					}
					return p
				}),
			},
			wantStream: stream,
			wantMeta: []eventuous.Metadata{
				{"index": 0, "seen": 0},
				{"index": 1, "seen": 1},
			},
		},
		{
			name: "append amendment may replace metadata maps",
			opts: []store.AppendOption{
				store.WithAmendAppend(func(p store.ProposedAppend) store.ProposedAppend {
					for i := range p.Events {
						p.Events[i].Metadata = nil
					}
					return p
				}),
				store.WithAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent {
					e.Metadata["after-nil"] = true
					return e
				}),
			},
			wantStream: stream,
			wantMeta: []eventuous.Metadata{
				{"after-nil": true},
				{"after-nil": true},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			s := memstore.New()

			_, err := store.Append(ctx, s, stream, eventuous.VersionNoStream, []any{added{}, added{}}, tt.opts...)
			if err != nil {
				t.Fatalf("Append: %v", err)
			}

			events, err := s.ReadEvents(ctx, tt.wantStream, 0, 10)
			if err != nil {
				t.Fatalf("ReadEvents(%s): %v", tt.wantStream, err)
			}
			if len(events) != len(tt.wantMeta) {
				t.Fatalf("got %d events, want %d", len(events), len(tt.wantMeta))
			}
			for i, e := range events {
				if !reflect.DeepEqual(e.Metadata, tt.wantMeta[i]) {
					t.Errorf("event %d metadata = %v, want %v", i, e.Metadata, tt.wantMeta[i])
				}
			}
		})
	}
}

func TestAppend_WithMetadataIsCopiedPerEvent(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	stream := eventuous.StreamName("counter-copy")
	md := eventuous.Metadata{"shared": "yes"}

	_, err := store.Append(ctx, s, stream, eventuous.VersionNoStream, []any{added{}, added{}},
		store.WithMetadata(md),
		store.WithAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent {
			e.Metadata["id"] = e.ID.String()
			return e
		}),
	)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}

	if _, ok := md["id"]; ok {
		t.Error("amendment mutated the metadata passed to WithMetadata")
	}
	events, err := s.ReadEvents(ctx, stream, 0, 10)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}
	for i, e := range events {
		if e.Metadata["id"] != e.ID.String() {
			t.Errorf("event %d id metadata = %v, want %s", i, e.Metadata["id"], e.ID)
		}
	}
}

func TestStoreAggregate_WithMetadata(t *testing.T) {
	ctx := context.Background()
	s := memstore.New()
	stream := eventuous.StreamName("counter-agg-meta")

	agg := newCounterAggregate()
	agg.Apply(added{})

	_, err := store.StoreAggregate(ctx, s, stream, agg, store.WithMetadata(eventuous.Metadata{}.WithCausationID("cmd-1")))
	if err != nil {
		t.Fatalf("StoreAggregate: %v", err)
	}

	events, err := s.ReadEvents(ctx, stream, 0, 10)
	if err != nil {
		t.Fatalf("ReadEvents: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if got := events[0].Metadata.CausationID(); got != "cmd-1" {
		t.Errorf("CausationID = %q, want %q", got, "cmd-1")
	}
}

func TestAppend_RejectsNonMetadataAmendments(t *testing.T) {
	tests := []struct {
		name string
		opt  store.AppendOption
	}{
		{"stream changed", store.WithAmendAppend(func(p store.ProposedAppend) store.ProposedAppend {
			p.Stream = "counter-redirected"
			return p
		})},
		{"expected version changed", store.WithAmendAppend(func(p store.ProposedAppend) store.ProposedAppend {
			p.Expected = eventuous.VersionAny
			return p
		})},
		{"event added", store.WithAmendAppend(func(p store.ProposedAppend) store.ProposedAppend {
			p.Events = append(p.Events, store.ProposedEvent{Payload: added{}})
			return p
		})},
		{"all events removed", store.WithAmendAppend(func(p store.ProposedAppend) store.ProposedAppend {
			p.Events = nil
			return p
		})},
		{"payload replaced in append", store.WithAmendAppend(func(p store.ProposedAppend) store.ProposedAppend {
			p.Events[0].Payload = "not an event"
			return p
		})},
		{"payload replaced in event", store.WithAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent {
			e.Payload = "not an event"
			return e
		})},
		{"event ID replaced", store.WithAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent {
			e.ID = uuid.New()
			return e
		})},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			s := memstore.New()
			stream := eventuous.StreamName("counter-reject")

			_, err := store.Append(ctx, s, stream, eventuous.VersionNoStream, []any{added{}}, tt.opt)
			if !errors.Is(err, store.ErrInvalidAmendment) {
				t.Fatalf("err = %v, want ErrInvalidAmendment", err)
			}
			for _, st := range []eventuous.StreamName{stream, "counter-redirected"} {
				if exists, _ := s.StreamExists(ctx, st); exists {
					t.Errorf("stream %s was written", st)
				}
			}
		})
	}
}

func TestAppend_SharedMetadataMapIsCopiedPerEvent(t *testing.T) {
	stampID := store.WithAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent {
		e.Metadata["id"] = e.ID.String()
		return e
	})
	shared := eventuous.Metadata{}

	tests := []struct {
		name string
		opts []store.AppendOption
	}{
		{"shared by append amendment", []store.AppendOption{
			store.WithAmendAppend(func(p store.ProposedAppend) store.ProposedAppend {
				for i := range p.Events {
					p.Events[i].Metadata = shared
				}
				return p
			}),
			stampID,
		}},
		{"shared by event amendment", []store.AppendOption{
			store.WithAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent {
				e.Metadata = shared
				return e
			}),
			stampID,
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			s := memstore.New()
			stream := eventuous.StreamName("counter-shared")

			if _, err := store.Append(ctx, s, stream, eventuous.VersionNoStream, []any{added{}, added{}}, tt.opts...); err != nil {
				t.Fatalf("Append: %v", err)
			}

			events, err := s.ReadEvents(ctx, stream, 0, 10)
			if err != nil {
				t.Fatalf("ReadEvents: %v", err)
			}
			if len(events) != 2 {
				t.Fatalf("got %d events, want 2", len(events))
			}
			for i, e := range events {
				if e.Metadata["id"] != e.ID.String() {
					t.Errorf("event %d id metadata = %v, want %s", i, e.Metadata["id"], e.ID)
				}
			}
			if len(shared) != 0 {
				t.Errorf("shared map was written: %v", shared)
			}
		})
	}
}

// measured is an event that is not deeply equal to itself when it holds a NaN.
type measured struct{ Value float64 }

func TestAppend_SelfUnequalPayload(t *testing.T) {
	nan := measured{Value: math.NaN()}

	tests := []struct {
		name string
		opt  store.AppendOption
	}{
		{"no-op append amendment", store.WithAmendAppend(func(p store.ProposedAppend) store.ProposedAppend { return p })},
		{"no-op event amendment", store.WithAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent { return e })},
		{"same-type replacement stores the original", store.WithAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent {
			e.Payload = measured{Value: 1}
			return e
		})},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			s := memstore.New()
			stream := eventuous.StreamName("counter-nan")

			if _, err := store.Append(ctx, s, stream, eventuous.VersionNoStream, []any{nan}, tt.opt); err != nil {
				t.Fatalf("Append: %v", err)
			}

			events, err := s.ReadEvents(ctx, stream, 0, 10)
			if err != nil {
				t.Fatalf("ReadEvents: %v", err)
			}
			if len(events) != 1 {
				t.Fatalf("got %d events, want 1", len(events))
			}
			if got, ok := events[0].Payload.(measured); !ok || !math.IsNaN(got.Value) {
				t.Errorf("payload = %v, want the original NaN event", events[0].Payload)
			}
		})
	}

	t.Run("different-type replacement is rejected", func(t *testing.T) {
		s := memstore.New()
		_, err := store.Append(context.Background(), s, "counter-nan", eventuous.VersionNoStream, []any{nan},
			store.WithAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent {
				e.Payload = added{}
				return e
			}),
		)
		if !errors.Is(err, store.ErrInvalidAmendment) {
			t.Fatalf("err = %v, want ErrInvalidAmendment", err)
		}
	})
}
