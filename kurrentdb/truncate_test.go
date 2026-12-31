// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package kurrentdb_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kurrent-io/KurrentDB-Client-Go/kurrentdb"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/test/storetest"
	kdb "github.com/eventuous/eventuous-go/kurrentdb"
)

func TestTruncateStream_KeepsOtherMetadata(t *testing.T) {
	client := setupClient(t)
	s := kdb.NewStore(client, storetest.NewCodec())
	ctx := context.Background()

	tests := []struct {
		name     string
		metadata func() *kurrentdb.StreamMetadata
	}{
		{
			name:     "no metadata",
			metadata: func() *kurrentdb.StreamMetadata { return nil },
		},
		{
			name: "existing metadata",
			metadata: func() *kurrentdb.StreamMetadata {
				meta := &kurrentdb.StreamMetadata{}
				meta.SetMaxCount(50)
				meta.SetMaxAge(time.Hour)
				acl := kurrentdb.Acl{}
				acl.AddReadRoles("readers")
				meta.SetAcl(acl)
				meta.AddCustomProperty("tenant", "acme")
				meta.AddCustomProperty("owner", map[string]interface{}{"team": "bookings"})
				return meta
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream := eventuous.NewStreamName("Truncate", uuid.NewString())
			appendRawEvents(t, client, stream, 5)

			before := tt.metadata()
			if before != nil {
				if _, err := client.SetStreamMetadata(ctx, string(stream), kurrentdb.AppendToStreamOptions{}, *before); err != nil {
					t.Fatalf("set metadata: %v", err)
				}
			}

			if err := s.TruncateStream(ctx, stream, 3, eventuous.VersionAny); err != nil {
				t.Fatalf("truncate: %v", err)
			}

			after, err := client.GetStreamMetadata(ctx, string(stream), kurrentdb.ReadStreamOptions{
				From:      kurrentdb.End{},
				Direction: kurrentdb.Backwards,
			})
			if err != nil {
				t.Fatalf("get metadata: %v", err)
			}

			if tb := after.TruncateBefore(); tb == nil || *tb != 3 {
				t.Errorf("truncate before = %v, want 3", tb)
			}
			if before == nil {
				return
			}
			if got := after.MaxCount(); got == nil || *got != 50 {
				t.Errorf("max count = %v, want 50", got)
			}
			if got := after.MaxAge(); got == nil || *got != time.Hour {
				t.Errorf("max age = %v, want 1h", got)
			}
			if acl := after.StreamAcl(); acl == nil || !reflect.DeepEqual(acl.ReadRoles(), []string{"readers"}) {
				t.Errorf("acl = %+v, want read roles [readers]", acl)
			}
			if got := after.CustomProperty("tenant"); got != "acme" {
				t.Errorf("custom property tenant = %v, want acme", got)
			}
			want := map[string]interface{}{"team": "bookings"}
			if got := after.CustomProperty("owner"); !reflect.DeepEqual(got, want) {
				t.Errorf("custom property owner = %v, want %v", got, want)
			}
		})
	}
}

func appendRawEvents(t *testing.T, client *kurrentdb.Client, stream eventuous.StreamName, count int) {
	t.Helper()
	events := make([]kurrentdb.EventData, count)
	for i := range events {
		events[i] = kurrentdb.EventData{
			ContentType: kurrentdb.ContentTypeJson,
			EventType:   "TestEvent",
			Data:        []byte(`{}`),
		}
	}
	if _, err := client.AppendToStream(context.Background(), string(stream), kurrentdb.AppendToStreamOptions{}, events...); err != nil {
		t.Fatalf("append events: %v", err)
	}
}
