// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package kurrentdb_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kurrent-io/KurrentDB-Client-Go/kurrentdb"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/subscription"
	"github.com/eventuous/eventuous-go/core/test/testdomain"
	kdb "github.com/eventuous/eventuous-go/kurrentdb"
)

// appendToCategory appends one event to each of n streams in a new category
// and returns the category stream name and the streams in append order.
func appendToCategory(t *testing.T, s *kdb.Store, n int) (eventuous.StreamName, []eventuous.StreamName) {
	t.Helper()
	category := "Link" + strings.ReplaceAll(uuid.New().String(), "-", "")
	streams := make([]eventuous.StreamName, n)
	for i := range streams {
		streams[i] = eventuous.NewStreamName(category, uuid.New().String())
		appendTestEvents(t, s, streams[i], 1)
	}
	return eventuous.StreamName("$ce-" + category), streams
}

// linkTo returns a link to the first event of the target stream.
func linkTo(target eventuous.StreamName) kurrentdb.EventData {
	return kurrentdb.EventData{
		EventID:     uuid.New(),
		EventType:   "$>",
		ContentType: kurrentdb.ContentTypeBinary,
		Data:        []byte(fmt.Sprintf("0@%s", target)),
	}
}

// assertLinkedEvents checks that each event is the linked event from the
// matching stream, positioned in the category stream.
func assertLinkedEvents(t *testing.T, events []*subscription.ConsumeContext, streams []eventuous.StreamName) {
	t.Helper()
	if len(events) != len(streams) {
		t.Fatalf("expected %d events, got %d", len(streams), len(events))
	}
	for i, e := range events {
		if e.EventType != "RoomBooked" {
			t.Errorf("event %d: expected EventType RoomBooked, got %s", i, e.EventType)
		}
		if _, ok := e.Payload.(testdomain.RoomBooked); !ok {
			t.Errorf("event %d: expected RoomBooked payload, got %T", i, e.Payload)
		}
		if e.Stream != streams[i] {
			t.Errorf("event %d: expected Stream %s, got %s", i, streams[i], e.Stream)
		}
		if e.Position != uint64(i) {
			t.Errorf("event %d: expected Position %d, got %d", i, i, e.Position)
		}
	}
}

func TestCatchUp_CategoryStream_ResolvesLinks(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)

	ceStream, streams := appendToCategory(t, s, 3)

	handler := newCollectingHandler(3)
	checkpoints := newMemCheckpointStore()
	sub := kdb.NewCatchUp(client, c, "test-ce-sub",
		kdb.FromStream(ceStream),
		kdb.WithResolveLinkTos(true),
		kdb.WithHandler(handler),
		kdb.WithCheckpointStore(checkpoints),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()

	events := handler.wait(30 * time.Second)
	cancel()

	assertLinkedEvents(t, events, streams)

	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("Start returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Start did not return after context cancellation")
	}

	// The checkpoint is the position of the last link in the category stream.
	cp, err := checkpoints.GetCheckpoint(context.Background(), "test-ce-sub")
	if err != nil {
		t.Fatal(err)
	}
	if cp.Position == nil || *cp.Position != 2 {
		t.Errorf("expected checkpoint 2, got %v", cp.Position)
	}
}

func TestPersistent_CategoryStream_ResolvesLinks(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)

	ceStream, streams := appendToCategory(t, s, 3)

	groupName := "group-" + uuid.New().String()
	handler := newPersistentCollectingHandler(3)
	sub := kdb.NewPersistent(client, c, groupName,
		kdb.PersistentFromStream(ceStream),
		kdb.PersistentWithResolveLinkTos(true),
		kdb.PersistentWithHandler(handler),
		kdb.PersistentWithBufferSize(10),
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()

	events := handler.wait(30 * time.Second)
	cancel()

	assertLinkedEvents(t, events, streams)

	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("Start returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("Start did not return after context cancellation")
	}
}

func TestStore_ReadEvents_ResolvesLinks(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)
	ctx := context.Background()

	ceStream, streams := appendToCategory(t, s, 3)

	// The category stream is written by a projection, so wait for it.
	deadline := time.Now().Add(30 * time.Second)
	for {
		events, err := s.ReadEvents(ctx, ceStream, 0, 100)
		if err != nil && !errors.Is(err, eventuous.ErrStreamNotFound) {
			t.Fatalf("read %s: %v", ceStream, err)
		}
		if len(events) == len(streams) {
			for i, e := range events {
				if _, ok := e.Payload.(testdomain.RoomBooked); !ok {
					t.Errorf("event %d: expected RoomBooked payload, got %T", i, e.Payload)
				}
				if e.Position != int64(i) {
					t.Errorf("event %d: expected Position %d, got %d", i, i, e.Position)
				}
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %d events in %s, got %d", len(streams), ceStream, len(events))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestStore_ReadEvents_SkipsLinkToDeletedEvent(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)
	ctx := context.Background()

	kept := eventuous.NewStreamName("LinkTarget", uuid.New().String())
	deleted := eventuous.NewStreamName("LinkTarget", uuid.New().String())
	appendTestEvents(t, s, kept, 1)
	appendTestEvents(t, s, deleted, 1)
	if err := s.DeleteStream(ctx, deleted, eventuous.ExpectedVersion(0)); err != nil {
		t.Fatal(err)
	}

	links := eventuous.NewStreamName("Links", uuid.New().String())
	_, err := client.AppendToStream(ctx, string(links), kurrentdb.AppendToStreamOptions{},
		linkTo(deleted), linkTo(kept))
	if err != nil {
		t.Fatal(err)
	}

	events, err := s.ReadEvents(ctx, links, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	if _, ok := events[0].Payload.(testdomain.RoomBooked); !ok {
		t.Errorf("expected RoomBooked payload, got %T", events[0].Payload)
	}
	if events[0].Position != 1 {
		t.Errorf("expected Position 1, got %d", events[0].Position)
	}

	// A page of one reads past the dead link to the next live one.
	events, err = s.ReadEvents(ctx, links, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Position != 1 {
		t.Fatalf("expected one event at Position 1, got %+v", events)
	}

	// Reading past the end after a full page returns what was found.
	events, err = s.ReadEvents(ctx, links, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Position != 1 {
		t.Fatalf("expected one event at Position 1, got %+v", events)
	}

	// Backwards from the end, the dead link at 0 is skipped.
	events, err = s.ReadEventsBackwards(ctx, links, ^uint64(0), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Position != 1 {
		t.Fatalf("expected one event at Position 1, got %+v", events)
	}
}

func TestStore_ReadEventsBackwards_ReadsPastLinkToDeletedEvent(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)
	ctx := context.Background()

	kept := eventuous.NewStreamName("LinkTarget", uuid.New().String())
	deleted := eventuous.NewStreamName("LinkTarget", uuid.New().String())
	appendTestEvents(t, s, kept, 1)
	appendTestEvents(t, s, deleted, 1)
	if err := s.DeleteStream(ctx, deleted, eventuous.ExpectedVersion(0)); err != nil {
		t.Fatal(err)
	}

	links := eventuous.NewStreamName("Links", uuid.New().String())
	_, err := client.AppendToStream(ctx, string(links), kurrentdb.AppendToStreamOptions{},
		linkTo(kept), linkTo(deleted))
	if err != nil {
		t.Fatal(err)
	}

	// The last link is dead, so a page of one continues to the link at 0.
	events, err := s.ReadEventsBackwards(ctx, links, ^uint64(0), 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Position != 0 {
		t.Fatalf("expected one event at Position 0, got %+v", events)
	}
}
