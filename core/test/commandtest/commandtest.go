// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

// Package commandtest provides a given/when/then fixture for testing command
// services against an in-memory store.
//
// It works with any [command.CommandHandler], so both the functional
// [command.Service] and the [command.AggregateService] are supported:
//
//	commandtest.New(t, func(s store.EventStore) command.CommandHandler[BookingState] {
//		svc := command.New[BookingState](s, s, typeMap, BookingFold, BookingState{})
//		command.On(svc, recordPaymentHandler)
//		return svc
//	}).
//		Given(stream, RoomBooked{BookingID: "1", Price: 100}).
//		When(RecordPayment{BookingID: "1", Amount: 40}).
//		ThenEvents(PaymentRecorded{BookingID: "1", Amount: 40}).
//		ThenState(BookingState{ID: "1", Price: 100, AmountPaid: 40, Active: true})
package commandtest

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/command"
	"github.com/eventuous/eventuous-go/core/store"
	"github.com/eventuous/eventuous-go/core/test/memstore"
)

// Fixture holds the store and the service under test. Use [Fixture.Given] to
// seed streams and [Fixture.When] to handle a command.
type Fixture[S any] struct {
	t     testing.TB
	store *memstore.Store
	svc   command.CommandHandler[S]
}

// New creates a fixture backed by a fresh in-memory store. newService builds
// the service under test on top of that store and registers its handlers.
func New[S any](t testing.TB, newService func(s store.EventStore) command.CommandHandler[S]) *Fixture[S] {
	t.Helper()
	s := memstore.New()
	return &Fixture[S]{t: t, store: s, svc: newService(s)}
}

// Store returns the in-memory store, for checks the fixture does not cover.
func (f *Fixture[S]) Store() *memstore.Store {
	return f.store
}

// Given appends events to a stream before the command is handled. It can be
// called several times, for the same or different streams.
func (f *Fixture[S]) Given(stream eventuous.StreamName, events ...any) *Fixture[S] {
	f.t.Helper()
	if len(events) == 0 {
		return f
	}
	newEvents := make([]store.NewStreamEvent, len(events))
	for i, e := range events {
		newEvents[i] = store.NewStreamEvent{ID: uuid.New(), Payload: e}
	}
	if _, err := f.store.AppendEvents(context.Background(), stream, eventuous.VersionAny, newEvents); err != nil {
		f.t.Fatalf("commandtest: seeding stream %q: %v", stream, err)
	}
	return f
}

// When handles the command and returns the outcome for assertions.
func (f *Fixture[S]) When(cmd any) *Outcome[S] {
	return f.WhenContext(context.Background(), cmd)
}

// WhenContext is like [Fixture.When] but uses the given context.
func (f *Fixture[S]) WhenContext(ctx context.Context, cmd any) *Outcome[S] {
	f.t.Helper()
	result, err := f.svc.Handle(ctx, cmd)
	return &Outcome[S]{t: f.t, store: f.store, Result: result, Err: err}
}

// Outcome is the result of handling a command. Its Then methods report
// failures with t.Errorf and return the outcome, so checks can be chained.
type Outcome[S any] struct {
	t     testing.TB
	store *memstore.Store

	// Result returned by the service; nil when Err is set.
	Result *command.Result[S]
	// Err returned by the service.
	Err error
}

// ThenEvents checks that the command succeeded and produced exactly the given
// events, in order. Pass no events to check for a no-op.
func (o *Outcome[S]) ThenEvents(want ...any) *Outcome[S] {
	o.t.Helper()
	if !o.succeeded() {
		return o
	}
	got := make([]any, len(o.Result.Changes))
	for i, c := range o.Result.Changes {
		got[i] = c.Event
	}
	if diff := DiffEvents(want, got); diff != "" {
		o.t.Errorf("commandtest: new events mismatch:\n%s", diff)
	}
	return o
}

// ThenState checks that the command succeeded and the resulting state equals want.
func (o *Outcome[S]) ThenState(want S) *Outcome[S] {
	o.t.Helper()
	if !o.succeeded() {
		return o
	}
	if diff := diffValues(want, o.Result.State); diff != "" {
		o.t.Errorf("commandtest: state mismatch:\n%s", diff)
	}
	return o
}

// ThenStream checks that the stream holds exactly the given events after the
// command, including the ones seeded with [Fixture.Given].
func (o *Outcome[S]) ThenStream(stream eventuous.StreamName, want ...any) *Outcome[S] {
	o.t.Helper()
	read, err := o.store.ReadEvents(context.Background(), stream, 0, math.MaxInt)
	if err != nil && !errors.Is(err, eventuous.ErrStreamNotFound) {
		o.t.Errorf("commandtest: reading stream %q: %v", stream, err)
		return o
	}
	got := make([]any, len(read))
	for i, e := range read {
		got[i] = e.Payload
	}
	if diff := DiffEvents(want, got); diff != "" {
		o.t.Errorf("commandtest: stream %q mismatch:\n%s", stream, diff)
	}
	return o
}

// ThenError checks that the command failed with an error matching target
// according to errors.Is.
func (o *Outcome[S]) ThenError(target error) *Outcome[S] {
	o.t.Helper()
	switch {
	case o.Err == nil:
		o.t.Errorf("commandtest: expected error %v, command succeeded", target)
	case !errors.Is(o.Err, target):
		o.t.Errorf("commandtest: expected error %v, got %v", target, o.Err)
	}
	return o
}

// ThenNoError checks that the command succeeded.
func (o *Outcome[S]) ThenNoError() *Outcome[S] {
	o.t.Helper()
	o.succeeded()
	return o
}

func (o *Outcome[S]) succeeded() bool {
	o.t.Helper()
	if o.Err != nil {
		o.t.Errorf("commandtest: unexpected error: %v", o.Err)
		return false
	}
	if o.Result == nil {
		o.t.Errorf("commandtest: service returned nil result and nil error")
		return false
	}
	return true
}

// DiffEvents compares two event lists and returns a readable, line-per-event
// report of the differences, or "" when they are equal.
func DiffEvents(want, got []any) string {
	if eventsEqual(want, got) {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "  want %d event(s), got %d\n", len(want), len(got))
	for i := 0; i < max(len(want), len(got)); i++ {
		switch {
		case i >= len(got):
			fmt.Fprintf(&b, "  [%d] missing:    %#v\n", i, want[i])
		case i >= len(want):
			fmt.Fprintf(&b, "  [%d] unexpected: %#v\n", i, got[i])
		case reflect.DeepEqual(want[i], got[i]):
			fmt.Fprintf(&b, "  [%d] ok:         %#v\n", i, got[i])
		default:
			fmt.Fprintf(&b, "  [%d] differs:\n", i)
			b.WriteString(indent(diffValues(want[i], got[i]), "    "))
		}
	}
	return b.String()
}

func eventsEqual(want, got []any) bool {
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		if !reflect.DeepEqual(want[i], got[i]) {
			return false
		}
	}
	return true
}

// diffValues describes how got differs from want. For two structs of the same
// type it lists only the fields that differ.
func diffValues(want, got any) string {
	if reflect.DeepEqual(want, got) {
		return ""
	}
	wv, gv := reflect.ValueOf(want), reflect.ValueOf(got)
	if !wv.IsValid() || !gv.IsValid() || wv.Type() != gv.Type() || wv.Kind() != reflect.Struct {
		return fmt.Sprintf("  want: %#v\n  got:  %#v\n", want, got)
	}
	var fields strings.Builder
	for i := 0; i < wv.NumField(); i++ {
		field := wv.Type().Field(i)
		if !field.IsExported() {
			continue
		}
		w, g := wv.Field(i).Interface(), gv.Field(i).Interface()
		if !reflect.DeepEqual(w, g) {
			fmt.Fprintf(&fields, "    %s: want %#v, got %#v\n", field.Name, w, g)
		}
	}
	if fields.Len() == 0 {
		// Only unexported fields differ.
		return fmt.Sprintf("  want: %#v\n  got:  %#v\n", want, got)
	}
	return fmt.Sprintf("  %s:\n%s", wv.Type(), fields.String())
}

func indent(s, prefix string) string {
	lines := strings.SplitAfter(strings.TrimSuffix(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = prefix + l
	}
	return strings.Join(lines, "") + "\n"
}
