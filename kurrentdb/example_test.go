// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

// The example in this file mirrors the KurrentDB parts of the README quick
// start. When you change one, change the other so the README keeps compiling;
// core/command/readme_test.go fails if a README snippet no longer appears
// verbatim here or in core/command/example_test.go, or if code between
// README:begin and README:end markers no longer appears in the README.
// It has no Output comment, so `go test` compiles it but does not run it: it
// needs a live KurrentDB server.

package kurrentdb_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/kurrent-io/KurrentDB-Client-Go/kurrentdb"

	"github.com/eventuous/eventuous-go/core/codec"
	"github.com/eventuous/eventuous-go/core/command"
	"github.com/eventuous/eventuous-go/core/subscription"
	kdb "github.com/eventuous/eventuous-go/kurrentdb"
)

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

// README:end

func Example_quickStart() {
	// README: Register event types
	// README:begin
	types := codec.NewTypeMap()
	if err := errors.Join(
		codec.Register[RoomBooked](types, "RoomBooked"),
		codec.Register[BookingCancelled](types, "BookingCancelled"),
	); err != nil {
		panic(err)
	}
	jsonCodec := codec.NewJSON(types)
	// README:end

	// README: Create a command service
	// README:begin
	ctx := context.Background()

	// Connect to KurrentDB
	settings, err := kurrentdb.ParseConnectionString("kurrentdb://localhost:2113?tls=false")
	if err != nil {
		panic(err)
	}
	client, err := kurrentdb.NewClient(settings)
	if err != nil {
		panic(err)
	}
	eventStore := kdb.NewStore(client, jsonCodec)
	// README:end

	svc := command.New[BookingState](eventStore, eventStore, types, bookingFold, BookingState{})
	_ = svc

	// README: Subscribe to events
	// README:begin
	sub := kdb.NewCatchUp(client, jsonCodec, "MyProjection",
		kdb.FromAll(),
		kdb.WithHandler(subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
			fmt.Printf("Event: %s on stream %s\n", msg.EventType, msg.Stream)
			return nil
		})),
	)

	// Blocks until context is cancelled
	if err := sub.Start(ctx); err != nil {
		panic(err)
	}
	// README:end
}
