// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package kurrentdb_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/eventuous/eventuous-go/core/subscription"
	kdb "github.com/eventuous/eventuous-go/kurrentdb"
)

func TestRetryThenPark(t *testing.T) {
	tests := []struct {
		name          string
		maxRetryCount int
		retryCount    int
		want          kdb.FailureAction
	}{
		{"first delivery retries", 10, 0, kdb.FailureRetry},
		{"below max retries", 10, 9, kdb.FailureRetry},
		{"at max parks", 10, 10, kdb.FailurePark},
		{"above max parks", 10, 11, kdb.FailurePark},
		{"zero max parks at once", 0, 0, kdb.FailurePark},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := kdb.RetryThenPark(tt.maxRetryCount)(errors.New("boom"), tt.retryCount)
			if got != tt.want {
				t.Errorf("RetryThenPark(%d)(err, %d) = %s, want %s", tt.maxRetryCount, tt.retryCount, got, tt.want)
			}
		})
	}
}

func TestPersistent_MessageTimeoutOutOfRange(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
	}{
		{"above int32 milliseconds", 50 * 24 * time.Hour},
		{"negative", -time.Second},
		{"negative below a millisecond", -time.Nanosecond},
		{"positive below a millisecond", 500 * time.Microsecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sub := kdb.NewPersistent(nil, nil, "group",
				kdb.PersistentWithHandler(subscription.HandlerFunc(func(context.Context, *subscription.ConsumeContext) error { return nil })),
				kdb.PersistentWithMessageTimeout(tt.timeout),
			)
			if err := sub.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "message timeout") {
				t.Fatalf("expected a message timeout error, got %v", err)
			}
		})
	}
}
