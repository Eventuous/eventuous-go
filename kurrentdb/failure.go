// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package kurrentdb

import "github.com/kurrent-io/KurrentDB-Client-Go/kurrentdb"

// FailureAction is what a persistent subscription does with an event it
// failed to process.
type FailureAction int

const (
	// FailureRetry asks the server to deliver the event again.
	FailureRetry FailureAction = iota
	// FailurePark moves the event to the group's parked stream, from where it
	// can be replayed.
	FailurePark
	// FailureSkip drops the event: it is neither retried nor parked.
	FailureSkip
	// FailureStop stops the subscription: Start returns the error. The event is
	// neither acked nor nacked, so the server delivers it again.
	FailureStop
)

// String returns the action name.
func (a FailureAction) String() string {
	switch a {
	case FailureRetry:
		return "retry"
	case FailurePark:
		return "park"
	case FailureSkip:
		return "skip"
	case FailureStop:
		return "stop"
	default:
		return "unknown"
	}
}

func (a FailureAction) nackAction() kurrentdb.NackAction {
	switch a {
	case FailurePark:
		return kurrentdb.NackActionPark
	case FailureSkip:
		return kurrentdb.NackActionSkip
	default:
		return kurrentdb.NackActionRetry
	}
}

// FailureStrategy decides what to do with an event the handler failed to
// process, or that could not be decoded. retryCount is the number of times the
// server delivered the event before this delivery: zero on the first one.
type FailureStrategy func(err error, retryCount int) FailureAction

// RetryThenPark retries an event until it has been retried maxRetryCount
// times, then parks it.
func RetryThenPark(maxRetryCount int) FailureStrategy {
	return func(_ error, retryCount int) FailureAction {
		if retryCount >= maxRetryCount {
			return FailurePark
		}
		return FailureRetry
	}
}
