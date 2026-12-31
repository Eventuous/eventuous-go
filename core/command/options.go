// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package command

import (
	"github.com/eventuous/eventuous-go/core/store"
)

// ServiceOption configures a Service or an AggregateService.
type ServiceOption func(*serviceOptions)

type serviceOptions struct {
	append []store.AppendOption
}

// WithDefaultAmendEvent adds an amendment applied to every event the service
// stores, for every command, after the handler's own amendments.
func WithDefaultAmendEvent(fn store.AmendEvent) ServiceOption {
	return func(o *serviceOptions) { o.append = append(o.append, store.WithAmendEvent(fn)) }
}

func newServiceOptions(opts []ServiceOption) serviceOptions {
	var o serviceOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// HandlerOption configures a handler registration for command type C.
type HandlerOption[C any] func(*handlerOptions[C])

type handlerOptions[C any] struct {
	amendAppend []func(store.ProposedAppend, C) store.ProposedAppend
	amendEvent  []func(store.NewStreamEvent, C) store.NewStreamEvent
}

// WithAmendAppend adds an amendment applied to the whole append produced by
// the command, before any event amendment. Like store.AmendAppend, it may
// change only the events' metadata.
func WithAmendAppend[C any](fn func(store.ProposedAppend, C) store.ProposedAppend) HandlerOption[C] {
	return func(o *handlerOptions[C]) { o.amendAppend = append(o.amendAppend, fn) }
}

// WithAmendEvent adds an amendment applied to each event produced by the
// command, typically to add metadata taken from the command. Like
// store.AmendEvent, it may change only the event's metadata.
func WithAmendEvent[C any](fn func(store.NewStreamEvent, C) store.NewStreamEvent) HandlerOption[C] {
	return func(o *handlerOptions[C]) { o.amendEvent = append(o.amendEvent, fn) }
}

// appendOptions returns a function binding the registration's amendments to a
// command, or nil if there are none.
func appendOptions[C any](opts []HandlerOption[C]) func(cmd any) []store.AppendOption {
	var o handlerOptions[C]
	for _, opt := range opts {
		opt(&o)
	}
	if len(o.amendAppend) == 0 && len(o.amendEvent) == 0 {
		return nil
	}
	return func(cmd any) []store.AppendOption {
		c := cmd.(C)
		out := make([]store.AppendOption, 0, len(o.amendAppend)+len(o.amendEvent))
		for _, fn := range o.amendAppend {
			out = append(out, store.WithAmendAppend(func(p store.ProposedAppend) store.ProposedAppend { return fn(p, c) }))
		}
		for _, fn := range o.amendEvent {
			out = append(out, store.WithAmendEvent(func(e store.NewStreamEvent) store.NewStreamEvent { return fn(e, c) }))
		}
		return out
	}
}

// commandAppendOptions combines the handler's amendments for cmd with the
// service defaults, handler amendments first.
func commandAppendOptions(bind func(any) []store.AppendOption, cmd any, defaults []store.AppendOption) []store.AppendOption {
	if bind == nil {
		return defaults
	}
	return append(bind(cmd), defaults...)
}
