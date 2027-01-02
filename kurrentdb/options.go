// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package kurrentdb

import (
	"time"

	"github.com/kurrent-io/KurrentDB-Client-Go/kurrentdb"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/subscription"
)

type catchUpConfig struct {
	stream          *eventuous.StreamName // nil = $all
	handler         subscription.EventHandler
	checkpointStore subscription.CheckpointStore
	commitBatchSize int
	commitInterval  time.Duration
	middleware      []subscription.Middleware
	resolveLinkTos  bool
	filter          *kurrentdb.SubscriptionFilter
}

// Checkpoint commit defaults, the same as .NET Eventuous.
const (
	defaultCommitBatchSize = 100
	defaultCommitInterval  = 5 * time.Second
)

// CatchUpOption configures a CatchUp subscription.
type CatchUpOption func(*catchUpConfig)

// FromStream configures the subscription to read from a single stream.
func FromStream(name eventuous.StreamName) CatchUpOption {
	return func(c *catchUpConfig) {
		c.stream = &name
	}
}

// FromAll configures the subscription to read from the $all stream.
func FromAll() CatchUpOption {
	return func(c *catchUpConfig) {
		c.stream = nil
	}
}

// WithHandler sets the event handler for the subscription.
func WithHandler(h subscription.EventHandler) CatchUpOption {
	return func(c *catchUpConfig) {
		c.handler = h
	}
}

// WithCheckpointStore sets the checkpoint store used to persist and resume positions.
func WithCheckpointStore(cs subscription.CheckpointStore) CatchUpOption {
	return func(c *catchUpConfig) {
		c.checkpointStore = cs
	}
}

// WithCheckpointCommit sets how often the checkpoint is stored: after batchSize events
// are handled, or after interval, whichever comes first. Zero disables that limit; both
// zero stores after every event. The default is 100 events or 5 seconds. The last
// position is always stored when the subscription stops.
func WithCheckpointCommit(batchSize int, interval time.Duration) CatchUpOption {
	return func(c *catchUpConfig) {
		c.commitBatchSize = batchSize
		c.commitInterval = interval
	}
}

// WithMiddleware adds middleware to the subscription handler chain.
func WithMiddleware(mw ...subscription.Middleware) CatchUpOption {
	return func(c *catchUpConfig) {
		c.middleware = append(c.middleware, mw...)
	}
}

// WithResolveLinkTos controls whether link events are resolved to their targets.
func WithResolveLinkTos(resolve bool) CatchUpOption {
	return func(c *catchUpConfig) {
		c.resolveLinkTos = resolve
	}
}

// WithFilter sets a server-side filter for $all subscriptions.
func WithFilter(filter *kurrentdb.SubscriptionFilter) CatchUpOption {
	return func(c *catchUpConfig) {
		c.filter = filter
	}
}

// --- Persistent subscription options ---

type persistentConfig struct {
	stream          *eventuous.StreamName // nil = $all
	handler         subscription.EventHandler
	middleware      []subscription.Middleware
	bufferSize      uint32
	filter          *kurrentdb.SubscriptionFilter // for $all only
	startFrom       kurrentdb.StreamPosition      // for a stream only
	startFromAll    kurrentdb.AllPosition         // for $all only
	maxRetryCount   int32
	messageTimeout  time.Duration
	resolveLinkTos  bool
	failureStrategy FailureStrategy
}

func defaultPersistentConfig() persistentConfig {
	defaults := kurrentdb.SubscriptionSettingsDefault()
	return persistentConfig{
		startFrom:      kurrentdb.Start{},
		startFromAll:   kurrentdb.Start{},
		maxRetryCount:  defaults.MaxRetryCount,
		messageTimeout: time.Duration(defaults.MessageTimeout) * time.Millisecond,
	}
}

// PersistentOption configures a Persistent subscription.
type PersistentOption func(*persistentConfig)

// PersistentFromStream configures the persistent subscription to read from a single stream.
func PersistentFromStream(name eventuous.StreamName) PersistentOption {
	return func(c *persistentConfig) {
		c.stream = &name
	}
}

// PersistentFromAll configures the persistent subscription to read from the $all stream.
func PersistentFromAll() PersistentOption {
	return func(c *persistentConfig) {
		c.stream = nil
	}
}

// PersistentWithHandler sets the event handler for the persistent subscription.
func PersistentWithHandler(h subscription.EventHandler) PersistentOption {
	return func(c *persistentConfig) {
		c.handler = h
	}
}

// PersistentWithMiddleware adds middleware to the persistent subscription handler chain.
func PersistentWithMiddleware(mw ...subscription.Middleware) PersistentOption {
	return func(c *persistentConfig) {
		c.middleware = append(c.middleware, mw...)
	}
}

// PersistentWithBufferSize sets the buffer size for the persistent subscription connection.
func PersistentWithBufferSize(size int) PersistentOption {
	return func(c *persistentConfig) {
		c.bufferSize = uint32(size)
	}
}

// PersistentWithResolveLinkTos controls whether link events are resolved to
// their targets. It applies when the subscription group is created; an
// existing group keeps the setting it was created with.
func PersistentWithResolveLinkTos(resolve bool) PersistentOption {
	return func(c *persistentConfig) {
		c.resolveLinkTos = resolve
	}
}

// PersistentWithFilter sets a server-side filter for $all persistent subscriptions.
func PersistentWithFilter(filter *kurrentdb.SubscriptionFilter) PersistentOption {
	return func(c *persistentConfig) {
		c.filter = filter
	}
}

// PersistentWithStartFrom sets where a new stream subscription group starts
// reading. Default: the start of the stream. It applies only when the group is
// created; an existing group keeps its settings.
func PersistentWithStartFrom(pos kurrentdb.StreamPosition) PersistentOption {
	return func(c *persistentConfig) {
		c.startFrom = pos
	}
}

// PersistentWithStartFromAll sets where a new $all subscription group starts
// reading. Default: the start of $all. It applies only when the group is
// created; an existing group keeps its settings.
func PersistentWithStartFromAll(pos kurrentdb.AllPosition) PersistentOption {
	return func(c *persistentConfig) {
		c.startFromAll = pos
	}
}

// PersistentWithMaxRetryCount sets how many times the server retries an event
// before it parks it. Default: 10. It applies only when the group is created;
// an existing group keeps its own limit.
func PersistentWithMaxRetryCount(count int32) PersistentOption {
	return func(c *persistentConfig) {
		c.maxRetryCount = count
	}
}

// PersistentWithMessageTimeout sets how long the server waits for an ack or
// nack before it retries an event. Default: 30 seconds. Zero disables the
// timeout; a timeout below one millisecond is rejected by Start. It applies
// only when the group is created.
func PersistentWithMessageTimeout(timeout time.Duration) PersistentOption {
	return func(c *persistentConfig) {
		c.messageTimeout = timeout
	}
}

// PersistentWithFailureStrategy sets what happens to an event that the handler
// fails to process or that cannot be decoded. Default: RetryThenPark with the
// max retry count when the subscription creates the group; for an existing
// group, retry, and the server parks the event when the group's retries run out.
func PersistentWithFailureStrategy(strategy FailureStrategy) PersistentOption {
	return func(c *persistentConfig) {
		c.failureStrategy = strategy
	}
}
