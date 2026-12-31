// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package commandtest

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/eventuous/eventuous-go/core/command"
	"github.com/eventuous/eventuous-go/core/test/testdomain"
)

func TestDiffEvents(t *testing.T) {
	booked := testdomain.RoomBooked{BookingID: "1", RoomID: "r1", Price: 100}
	paid := testdomain.PaymentRecorded{BookingID: "1", Amount: 40}

	tests := []struct {
		name     string
		want     []any
		got      []any
		contains []string
	}{
		{name: "equal", want: []any{booked, paid}, got: []any{booked, paid}},
		{name: "nil and empty are equal", want: nil, got: []any{}},
		{
			name:     "field differs",
			want:     []any{booked, paid},
			got:      []any{booked, testdomain.PaymentRecorded{BookingID: "1", Amount: 50}},
			contains: []string{"[0] ok:", "[1] differs:", "testdomain.PaymentRecorded:", "Amount: want 40, got 50"},
		},
		{
			name:     "missing event",
			want:     []any{booked, paid},
			got:      []any{booked},
			contains: []string{"want 2 event(s), got 1", "[1] missing:    testdomain.PaymentRecorded{"},
		},
		{
			name:     "unexpected event",
			want:     nil,
			got:      []any{booked},
			contains: []string{"[0] unexpected: testdomain.RoomBooked{"},
		},
		{
			name:     "type differs",
			want:     []any{booked},
			got:      []any{paid},
			contains: []string{"want: testdomain.RoomBooked{", "got:  testdomain.PaymentRecorded{"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			diff := DiffEvents(tt.want, tt.got)
			if len(tt.contains) == 0 {
				if diff != "" {
					t.Fatalf("expected no diff, got:\n%s", diff)
				}
				return
			}
			for _, s := range tt.contains {
				if !strings.Contains(diff, s) {
					t.Errorf("diff does not contain %q:\n%s", s, diff)
				}
			}
		})
	}
}

// recorder captures failures instead of failing the real test.
type recorder struct {
	testing.TB
	errors []string
}

func (r *recorder) Helper() {}

func (r *recorder) Errorf(format string, args ...any) {
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

func TestOutcome_ReportsFailures(t *testing.T) {
	failed := errors.New("boom")

	tests := []struct {
		name    string
		outcome Outcome[testdomain.BookingState]
		check   func(o *Outcome[testdomain.BookingState])
		want    string
	}{
		{
			name:    "events on error",
			outcome: Outcome[testdomain.BookingState]{Err: failed},
			check:   func(o *Outcome[testdomain.BookingState]) { o.ThenEvents() },
			want:    "unexpected error: boom",
		},
		{
			name:    "error on success",
			outcome: Outcome[testdomain.BookingState]{Result: &command.Result[testdomain.BookingState]{}},
			check:   func(o *Outcome[testdomain.BookingState]) { o.ThenError(failed) },
			want:    "expected error boom, command succeeded",
		},
		{
			name:    "wrong error",
			outcome: Outcome[testdomain.BookingState]{Err: errors.New("other")},
			check:   func(o *Outcome[testdomain.BookingState]) { o.ThenError(failed) },
			want:    "expected error boom, got other",
		},
		{
			name:    "state differs",
			outcome: Outcome[testdomain.BookingState]{Result: &command.Result[testdomain.BookingState]{State: testdomain.BookingState{AmountPaid: 10}}},
			check:   func(o *Outcome[testdomain.BookingState]) { o.ThenState(testdomain.BookingState{AmountPaid: 20}) },
			want:    "AmountPaid: want 20, got 10",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &recorder{TB: t}
			o := tt.outcome
			o.t = r
			tt.check(&o)
			if len(r.errors) != 1 || !strings.Contains(r.errors[0], tt.want) {
				t.Fatalf("expected one failure containing %q, got %q", tt.want, r.errors)
			}
		})
	}
}
