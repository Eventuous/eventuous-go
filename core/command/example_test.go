// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

// The examples in this file mirror the README quick start. When you change
// one, change the other so the README keeps compiling; readme_test.go fails if
// a README snippet no longer appears verbatim here or in
// kurrentdb/example_test.go, or if code between README:begin and README:end
// markers no longer appears in the README.

package command_test

import (
	"context"
	"errors"
	"fmt"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/aggregate"
	"github.com/eventuous/eventuous-go/core/codec"
	"github.com/eventuous/eventuous-go/core/command"
	"github.com/eventuous/eventuous-go/core/test/memstore"
)

// README: Define events, state and commands
// README:begin
type RoomBooked struct {
	BookingID string `json:"bookingId"`
	RoomID    string `json:"roomId"`
}

type BookingCancelled struct {
	BookingID string `json:"bookingId"`
	Reason    string `json:"reason"`
}

type BookingState struct {
	ID     string
	RoomID string
	Active bool
}

func bookingFold(state BookingState, event any) BookingState {
	switch e := event.(type) {
	case RoomBooked:
		return BookingState{ID: e.BookingID, RoomID: e.RoomID, Active: true}
	case BookingCancelled:
		state.Active = false
		return state
	default:
		return state
	}
}

type BookRoom struct {
	BookingID string
	RoomID    string
}

// README:end

// The README registers the same types in its "Register event types" snippet,
// mirrored in kurrentdb/example_test.go.

func newTypes() *codec.TypeMap {
	types := codec.NewTypeMap()
	if err := errors.Join(
		codec.Register[RoomBooked](types, "RoomBooked"),
		codec.Register[BookingCancelled](types, "BookingCancelled"),
	); err != nil {
		panic(err)
	}
	return types
}

// README: Create a command service (memstore stands in for the KurrentDB store)
func Example_functionalService() {
	ctx := context.Background()
	types := newTypes()
	eventStore := memstore.New()

	// README:begin
	// Functional command service — state in, events out
	svc := command.New[BookingState](eventStore, eventStore, types, bookingFold, BookingState{})

	command.On(svc, command.Handler[BookRoom, BookingState]{
		Expected: eventuous.IsNew,
		Stream:   func(cmd BookRoom) eventuous.StreamName { return eventuous.NewStreamName("Booking", cmd.BookingID) },
		Act: func(ctx context.Context, state BookingState, cmd BookRoom) ([]any, error) {
			return []any{RoomBooked{BookingID: cmd.BookingID, RoomID: cmd.RoomID}}, nil
		},
	})

	// Handle a command
	result, err := svc.Handle(ctx, BookRoom{BookingID: "123", RoomID: "room-42"})
	if err != nil {
		panic(err)
	}
	for _, change := range result.Changes {
		fmt.Println("Recorded", change.EventType) // Recorded RoomBooked
	}
	fmt.Printf("%+v\n", result.State) // {ID:123 RoomID:room-42 Active:true}
	// README:end

	// Output:
	// Recorded RoomBooked
	// {ID:123 RoomID:room-42 Active:true}
}

// README: Aggregate style (optional)
// README:begin
func bookRoom(agg *aggregate.Aggregate[BookingState], bookingID, roomID string) error {
	if err := agg.EnsureNew(); err != nil {
		return err
	}
	agg.Apply(RoomBooked{BookingID: bookingID, RoomID: roomID})
	return nil
}

// README:end

func Example_aggregateService() {
	ctx := context.Background()
	types := newTypes()
	eventStore := memstore.New()

	// README:begin
	svc := command.NewAggregateService[BookingState](eventStore, eventStore, types, bookingFold, BookingState{})

	command.OnAggregate(svc, command.AggregateHandler[BookRoom, BookingState]{
		Expected: eventuous.IsNew,
		ID:       func(cmd BookRoom) string { return cmd.BookingID },
		Act: func(ctx context.Context, agg *aggregate.Aggregate[BookingState], cmd BookRoom) error {
			return bookRoom(agg, cmd.BookingID, cmd.RoomID)
		},
	})
	// README:end

	result, err := svc.Handle(ctx, BookRoom{BookingID: "123", RoomID: "room-42"})
	if err != nil {
		panic(err)
	}
	fmt.Printf("%+v\n", result.State)
	// Output:
	// {ID:123 RoomID:room-42 Active:true}
}
