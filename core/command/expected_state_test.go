// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package command_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/aggregate"
	"github.com/eventuous/eventuous-go/core/command"
	"github.com/eventuous/eventuous-go/core/store"
	"github.com/eventuous/eventuous-go/core/test/memstore"
	"github.com/eventuous/eventuous-go/core/test/testdomain"
)

// TestExpectedStateErrors verifies that both command services report
// expected-state violations with the same matchable sentinel errors.
func TestExpectedStateErrors(t *testing.T) {
	type setup func(s *memstore.Store) (command.CommandHandler[testdomain.BookingState], eventuous.StreamName)

	functional := func(s *memstore.Store) (command.CommandHandler[testdomain.BookingState], eventuous.StreamName) {
		svc := newService(s)
		registerBookRoom(svc)
		registerRecordPayment(svc)
		return svc, testdomain.BookingStream("booking-1")
	}
	aggregateBased := func(s *memstore.Store) (command.CommandHandler[testdomain.BookingState], eventuous.StreamName) {
		svc := newAggService(s)
		registerAggBookRoom(svc)
		registerAggRecordPayment(svc)
		return svc, aggStreamName("booking-1")
	}

	tests := []struct {
		name    string
		setup   setup
		seed    bool
		cmd     any
		want    error
		notWant error
	}{
		{
			name:    "functional/new on existing stream",
			setup:   functional,
			seed:    true,
			cmd:     testdomain.BookRoom{BookingID: "booking-1", RoomID: "room-1", Price: 100},
			want:    eventuous.ErrStreamExists,
			notWant: eventuous.ErrStreamNotFound,
		},
		{
			name:    "functional/existing on missing stream",
			setup:   functional,
			cmd:     testdomain.RecordPayment{BookingID: "booking-1", Amount: 50},
			want:    eventuous.ErrStreamNotFound,
			notWant: eventuous.ErrStreamExists,
		},
		{
			name:    "aggregate/new on existing stream",
			setup:   aggregateBased,
			seed:    true,
			cmd:     testdomain.BookRoom{BookingID: "booking-1", RoomID: "room-1", Price: 100},
			want:    eventuous.ErrStreamExists,
			notWant: eventuous.ErrStreamNotFound,
		},
		{
			name:    "aggregate/new on existing stream matches ErrAggregateExists",
			setup:   aggregateBased,
			seed:    true,
			cmd:     testdomain.BookRoom{BookingID: "booking-1", RoomID: "room-1", Price: 100},
			want:    aggregate.ErrAggregateExists,
			notWant: aggregate.ErrAggregateNotExists,
		},
		{
			name:    "aggregate/existing on missing stream",
			setup:   aggregateBased,
			cmd:     testdomain.RecordPayment{BookingID: "booking-1", Amount: 50},
			want:    eventuous.ErrStreamNotFound,
			notWant: eventuous.ErrStreamExists,
		},
		{
			name:    "aggregate/existing on missing stream matches ErrAggregateNotExists",
			setup:   aggregateBased,
			cmd:     testdomain.RecordPayment{BookingID: "booking-1", Amount: 50},
			want:    aggregate.ErrAggregateNotExists,
			notWant: aggregate.ErrAggregateExists,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := memstore.New()
			svc, stream := tt.setup(s)
			if tt.seed {
				seedEvents(t, s, stream, testdomain.RoomBooked{BookingID: "booking-1", RoomID: "room-1", Price: 100})
			}

			_, err := svc.Handle(context.Background(), tt.cmd)
			if !errors.Is(err, tt.want) {
				t.Errorf("expected errors.Is(err, %v), got %v", tt.want, err)
			}
			if errors.Is(err, tt.notWant) {
				t.Errorf("expected !errors.Is(err, %v), got %v", tt.notWant, err)
			}
		})
	}
}

// missingReader reports every stream as missing, simulating a command that
// loads a stream just before another command creates it.
type missingReader struct{}

func (missingReader) ReadEvents(_ context.Context, stream eventuous.StreamName, _ uint64, _ int) ([]store.StreamEvent, error) {
	return nil, fmt.Errorf("%w: %q", eventuous.ErrStreamNotFound, stream)
}

func (missingReader) ReadEventsBackwards(_ context.Context, stream eventuous.StreamName, _ uint64, _ int) ([]store.StreamEvent, error) {
	return nil, fmt.Errorf("%w: %q", eventuous.ErrStreamNotFound, stream)
}

// TestExpectedStateErrors_ConcurrentCreate verifies that when another command
// creates the stream between load and append, an IsNew command still reports
// that the stream exists, along with the original concurrency error.
func TestExpectedStateErrors_ConcurrentCreate(t *testing.T) {
	type setup func(s *memstore.Store) (command.CommandHandler[testdomain.BookingState], eventuous.StreamName)

	functional := func(s *memstore.Store) (command.CommandHandler[testdomain.BookingState], eventuous.StreamName) {
		svc := command.New[testdomain.BookingState](missingReader{}, s, testdomain.NewTypeMap(), testdomain.BookingFold, testdomain.BookingState{})
		registerBookRoom(svc)
		registerImportBooking(svc)
		return svc, testdomain.BookingStream("booking-1")
	}
	aggregateBased := func(s *memstore.Store) (command.CommandHandler[testdomain.BookingState], eventuous.StreamName) {
		svc := command.NewAggregateService[testdomain.BookingState](missingReader{}, s, testdomain.NewTypeMap(), testdomain.BookingFold, testdomain.BookingState{})
		registerAggBookRoom(svc)
		registerAggImportBooking(svc)
		return svc, aggStreamName("booking-1")
	}

	bookRoom := testdomain.BookRoom{BookingID: "booking-1", RoomID: "room-1", Price: 100}
	importBooking := testdomain.ImportBooking{BookingID: "booking-1", RoomID: "room-1", Price: 100}

	tests := []struct {
		name    string
		setup   setup
		cmd     any
		want    []error
		notWant error
	}{
		{
			name:  "functional/new",
			setup: functional,
			cmd:   bookRoom,
			want:  []error{eventuous.ErrStreamExists, eventuous.ErrOptimisticConcurrency},
		},
		{
			name:  "aggregate/new",
			setup: aggregateBased,
			cmd:   bookRoom,
			want:  []error{aggregate.ErrAggregateExists, eventuous.ErrStreamExists, eventuous.ErrOptimisticConcurrency},
		},
		{
			name:    "functional/any",
			setup:   functional,
			cmd:     importBooking,
			want:    []error{eventuous.ErrOptimisticConcurrency},
			notWant: eventuous.ErrStreamExists,
		},
		{
			name:    "aggregate/any",
			setup:   aggregateBased,
			cmd:     importBooking,
			want:    []error{eventuous.ErrOptimisticConcurrency},
			notWant: eventuous.ErrStreamExists,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := memstore.New()
			svc, stream := tt.setup(s)
			seedEvents(t, s, stream, testdomain.RoomBooked{BookingID: "booking-1", RoomID: "room-1", Price: 100})

			_, err := svc.Handle(context.Background(), tt.cmd)
			for _, want := range tt.want {
				if !errors.Is(err, want) {
					t.Errorf("expected errors.Is(err, %v), got %v", want, err)
				}
			}
			if tt.notWant != nil && errors.Is(err, tt.notWant) {
				t.Errorf("expected !errors.Is(err, %v), got %v", tt.notWant, err)
			}
		})
	}
}
