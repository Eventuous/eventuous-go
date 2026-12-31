// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package kurrentdb_test

import (
	"errors"
	"testing"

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
