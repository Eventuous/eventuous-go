// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package storetest

import (
	"context"
	"testing"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/store"
)

// TestLoadState verifies that store.LoadState returns a version the store
// accepts for the next append.
func TestLoadState(t *testing.T, s store.EventStore) {
	t.Helper()

	countFold := func(n int, _ any) int { return n + 1 }

	t.Run("ShouldAppendAfterTruncate", func(t *testing.T) {
		stream := uniqueStream()
		ctx := context.Background()

		result, err := s.AppendEvents(ctx, stream, eventuous.VersionNoStream, makeEvents(5))
		if err != nil {
			t.Fatalf("append failed: %v", err)
		}

		err = s.TruncateStream(ctx, stream, 2, eventuous.ExpectedVersion(result.NextExpectedVersion))
		if err != nil {
			t.Fatalf("truncate failed: %v", err)
		}

		count, _, version, err := store.LoadState(ctx, s, stream, countFold, 0, eventuous.IsExisting)
		if err != nil {
			t.Fatalf("load failed: %v", err)
		}
		if count != 3 {
			t.Errorf("expected 3 events folded, got %d", count)
		}
		if version != 4 {
			t.Errorf("expected version 4, got %d", version)
		}

		result, err = s.AppendEvents(ctx, stream, version, makeEvents(1))
		if err != nil {
			t.Fatalf("append after load failed: %v", err)
		}
		if result.NextExpectedVersion != 5 {
			t.Errorf("expected NextExpectedVersion 5, got %d", result.NextExpectedVersion)
		}
	})
}
