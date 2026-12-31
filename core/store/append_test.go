// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package store_test

import (
	"context"
	"reflect"
	"testing"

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
			name: "append amendment can change the stream",
			opts: []store.AppendOption{
				store.WithAmendAppend(func(p store.ProposedAppend) store.ProposedAppend {
					p.Stream = "counter-redirected"
					return p
				}),
			},
			wantStream: "counter-redirected",
			wantMeta:   []eventuous.Metadata{nil, nil},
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
	events, _ := s.ReadEvents(ctx, stream, 0, 10)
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

	events, _ := s.ReadEvents(ctx, stream, 0, 10)
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if got := events[0].Metadata.CausationID(); got != "cmd-1" {
		t.Errorf("CausationID = %q, want %q", got, "cmd-1")
	}
}
