// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package command_test

import (
	"context"
	"errors"
	"testing"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/aggregate"
	"github.com/eventuous/eventuous-go/core/command"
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
