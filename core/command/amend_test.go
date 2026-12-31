// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package command_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/aggregate"
	"github.com/eventuous/eventuous-go/core/command"
	"github.com/eventuous/eventuous-go/core/store"
	"github.com/eventuous/eventuous-go/core/test/memstore"
	"github.com/eventuous/eventuous-go/core/test/testdomain"
)

// handleBookRoom registers a BookRoom handler with the given options on a new
// service, handles cmd and returns the stream the service writes to.
type handleBookRoom func(t *testing.T, s *memstore.Store, svcOpts []command.ServiceOption, opts []command.HandlerOption[testdomain.BookRoom], cmd testdomain.BookRoom) (eventuous.StreamName, error)

func handleFunctional(t *testing.T, s *memstore.Store, svcOpts []command.ServiceOption, opts []command.HandlerOption[testdomain.BookRoom], cmd testdomain.BookRoom) (eventuous.StreamName, error) {
	t.Helper()
	svc := command.New[testdomain.BookingState](s, s, testdomain.NewTypeMap(), testdomain.BookingFold, testdomain.BookingState{}, svcOpts...)
	command.On(svc, command.Handler[testdomain.BookRoom, testdomain.BookingState]{
		Expected: eventuous.IsNew,
		Stream:   func(cmd testdomain.BookRoom) eventuous.StreamName { return testdomain.BookingStream(cmd.BookingID) },
		Act: func(ctx context.Context, state testdomain.BookingState, cmd testdomain.BookRoom) ([]any, error) {
			return []any{testdomain.RoomBooked{BookingID: cmd.BookingID, RoomID: cmd.RoomID, Price: cmd.Price}}, nil
		},
	}, opts...)
	_, err := svc.Handle(context.Background(), cmd)
	return testdomain.BookingStream(cmd.BookingID), err
}

func handleAggregate(t *testing.T, s *memstore.Store, svcOpts []command.ServiceOption, opts []command.HandlerOption[testdomain.BookRoom], cmd testdomain.BookRoom) (eventuous.StreamName, error) {
	t.Helper()
	svc := command.NewAggregateService[testdomain.BookingState](s, s, testdomain.NewTypeMap(), testdomain.BookingFold, testdomain.BookingState{}, svcOpts...)
	command.OnAggregate(svc, command.AggregateHandler[testdomain.BookRoom, testdomain.BookingState]{
		Expected: eventuous.IsNew,
		ID:       func(cmd testdomain.BookRoom) string { return cmd.BookingID },
		Act: func(ctx context.Context, agg *aggregate.Aggregate[testdomain.BookingState], cmd testdomain.BookRoom) error {
			agg.Apply(testdomain.RoomBooked{BookingID: cmd.BookingID, RoomID: cmd.RoomID, Price: cmd.Price})
			return nil
		},
	}, opts...)
	_, err := svc.Handle(context.Background(), cmd)
	return aggStreamName(cmd.BookingID), err
}

func TestServices_Amendments(t *testing.T) {
	services := []struct {
		name   string
		handle handleBookRoom
	}{
		{"functional", handleFunctional},
		{"aggregate", handleAggregate},
	}

	correlateWithRoom := command.WithAmendEvent(func(e store.NewStreamEvent, cmd testdomain.BookRoom) store.NewStreamEvent {
		e.Metadata = e.Metadata.WithCorrelationID(cmd.RoomID)
		return e
	})

	tests := []struct {
		name     string
		svcOpts  []command.ServiceOption
		opts     []command.HandlerOption[testdomain.BookRoom]
		wantMeta eventuous.Metadata
	}{
		{
			name:     "no amendments",
			wantMeta: nil,
		},
		{
			name:     "handler event amendment uses the command",
			opts:     []command.HandlerOption[testdomain.BookRoom]{correlateWithRoom},
			wantMeta: eventuous.Metadata{eventuous.MetaCorrelationID: "room-1"},
		},
		{
			name: "handler append amendment",
			opts: []command.HandlerOption[testdomain.BookRoom]{
				command.WithAmendAppend(func(p store.ProposedAppend, cmd testdomain.BookRoom) store.ProposedAppend {
					for i := range p.Events {
						p.Events[i].Metadata[eventuous.MetaCausationID] = cmd.BookingID
					}
					return p
				}),
			},
			wantMeta: eventuous.Metadata{eventuous.MetaCausationID: "booking-1"},
		},
		{
			name: "service default amendment",
			svcOpts: []command.ServiceOption{
				command.WithDefaultAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent {
					e.Metadata = e.Metadata.WithTraceID("trace-1")
					return e
				}),
			},
			wantMeta: eventuous.Metadata{eventuous.MetaTraceID: "trace-1"},
		},
		{
			name: "service default runs after handler amendments",
			svcOpts: []command.ServiceOption{
				command.WithDefaultAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent {
					e.Metadata = e.Metadata.WithCausationID("default:" + e.Metadata.CorrelationID())
					return e
				}),
			},
			opts: []command.HandlerOption[testdomain.BookRoom]{correlateWithRoom},
			wantMeta: eventuous.Metadata{
				eventuous.MetaCorrelationID: "room-1",
				eventuous.MetaCausationID:   "default:room-1",
			},
		},
	}

	for _, svc := range services {
		for _, tt := range tests {
			t.Run(svc.name+"/"+tt.name, func(t *testing.T) {
				s := memstore.New()
				cmd := testdomain.BookRoom{BookingID: "booking-1", RoomID: "room-1", Price: 100}

				stream, err := svc.handle(t, s, tt.svcOpts, tt.opts, cmd)
				if err != nil {
					t.Fatalf("Handle: %v", err)
				}

				events, err := s.ReadEvents(context.Background(), stream, 0, 10)
				if err != nil {
					t.Fatalf("ReadEvents: %v", err)
				}
				if len(events) != 1 {
					t.Fatalf("got %d events, want 1", len(events))
				}
				if !reflect.DeepEqual(events[0].Metadata, tt.wantMeta) {
					t.Errorf("metadata = %v, want %v", events[0].Metadata, tt.wantMeta)
				}
			})
		}
	}
}

func TestServices_RejectNonMetadataAmendment(t *testing.T) {
	services := []struct {
		name   string
		handle handleBookRoom
	}{
		{"functional", handleFunctional},
		{"aggregate", handleAggregate},
	}
	redirect := command.WithAmendAppend(func(p store.ProposedAppend, cmd testdomain.BookRoom) store.ProposedAppend {
		p.Stream = testdomain.BookingStream("elsewhere")
		return p
	})

	for _, svc := range services {
		t.Run(svc.name, func(t *testing.T) {
			s := memstore.New()
			cmd := testdomain.BookRoom{BookingID: "booking-1", RoomID: "room-1", Price: 100}

			stream, err := svc.handle(t, s, nil, []command.HandlerOption[testdomain.BookRoom]{redirect}, cmd)
			if !errors.Is(err, store.ErrInvalidAmendment) {
				t.Fatalf("err = %v, want ErrInvalidAmendment", err)
			}
			for _, st := range []eventuous.StreamName{stream, testdomain.BookingStream("elsewhere")} {
				if exists, _ := s.StreamExists(context.Background(), st); exists {
					t.Errorf("stream %s was written", st)
				}
			}
		})
	}
}
