// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package httpapi_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/aggregate"
	"github.com/eventuous/eventuous-go/core/command"
	"github.com/eventuous/eventuous-go/samples/booking/domain"
	"github.com/eventuous/eventuous-go/samples/booking/httpapi"
	"github.com/eventuous/eventuous-go/samples/booking/readmodel"
)

// failingHandler is a command handler that always returns err.
type failingHandler struct {
	err error
}

func (h failingHandler) Handle(context.Context, any) (*command.Result[domain.BookingState], error) {
	return nil, h.err
}

func TestCommandErrorStatus(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{"stream exists", fmt.Errorf("%w: %q", eventuous.ErrStreamExists, "Booking-1"), http.StatusConflict},
		{"aggregate exists", aggregate.ErrAggregateExists, http.StatusConflict},
		{"stream not found", fmt.Errorf("%w: %q", eventuous.ErrStreamNotFound, "Booking-1"), http.StatusNotFound},
		{"aggregate not exists", aggregate.ErrAggregateNotExists, http.StatusNotFound},
		{"optimistic concurrency", eventuous.ErrOptimisticConcurrency, http.StatusConflict},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mux := http.NewServeMux()
			httpapi.Register(mux, failingHandler{err: tt.err}, readmodel.New())

			body := `{"guestId":"g1","roomId":"r1","checkIn":"2026-04-01","checkOut":"2026-04-05","price":500,"currency":"USD"}`
			req := httptest.NewRequest(http.MethodPost, "/bookings", bytes.NewBufferString(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)

			if w.Code != tt.want {
				t.Errorf("expected %d, got %d: %s", tt.want, w.Code, w.Body.String())
			}
		})
	}
}
