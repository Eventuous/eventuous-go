// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

// The example in this file mirrors the KurrentDB parts of the README quick
// start. When you change one, change the other so the README keeps compiling.
// It has no Output comment, so `go test` compiles it but does not run it.

package kurrentdb_test

import (
	"context"
	"fmt"

	"github.com/kurrent-io/KurrentDB-Client-Go/kurrentdb"

	"github.com/eventuous/eventuous-go/core/codec"
	"github.com/eventuous/eventuous-go/core/command"
	"github.com/eventuous/eventuous-go/core/subscription"
	kdb "github.com/eventuous/eventuous-go/kurrentdb"
)

type RoomBooked struct {
	BookingID string `json:"bookingId"`
	RoomID    string `json:"roomId"`
}

type BookingState struct {
	ID     string
	RoomID string
}

func bookingFold(state BookingState, event any) BookingState {
	if e, ok := event.(RoomBooked); ok {
		return BookingState{ID: e.BookingID, RoomID: e.RoomID}
	}
	return state
}

func Example_quickStart() {
	ctx := context.Background()
	types := codec.NewTypeMap()
	codec.Register[RoomBooked](types, "RoomBooked")
	jsonCodec := codec.NewJSON(types)

	// README: Create a command service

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

	svc := command.New[BookingState](eventStore, eventStore, types, bookingFold, BookingState{})
	_ = svc

	// README: Subscribe to events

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
}
