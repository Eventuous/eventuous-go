// Copyright (C) Eventuous HQ OÜ. All rights reserved
// Licensed under the Apache License, Version 2.0.

package kurrentdb_test

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kurrent-io/KurrentDB-Client-Go/kurrentdb"

	eventuous "github.com/eventuous/eventuous-go/core"
	"github.com/eventuous/eventuous-go/core/subscription"
	"github.com/eventuous/eventuous-go/core/test/testdomain"
	kdb "github.com/eventuous/eventuous-go/kurrentdb"
)

var errPoison = errors.New("simulated poison event")

// failingHandler fails every event of the given stream and records each delivery.
type failingHandler struct {
	mu         sync.Mutex
	failStream eventuous.StreamName
	failed     int
	succeeded  []*subscription.ConsumeContext
}

func (h *failingHandler) HandleEvent(_ context.Context, msg *subscription.ConsumeContext) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if msg.Stream == h.failStream {
		h.failed++
		return errPoison
	}
	h.succeeded = append(h.succeeded, msg)
	return nil
}

func (h *failingHandler) counts() (failed, succeeded int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.failed, len(h.succeeded)
}

// parkedCount returns the number of events in the group's parked stream.
func parkedCount(t *testing.T, client *kurrentdb.Client, stream eventuous.StreamName, group string) int {
	t.Helper()
	parked := "$persistentsubscription-" + string(stream) + "::" + group + "-parked"
	rs, err := client.ReadStream(context.Background(), parked, kurrentdb.ReadStreamOptions{
		Direction: kurrentdb.Forwards,
		From:      kurrentdb.Start{},
	}, 100)
	if err != nil {
		t.Fatalf("read parked stream: %v", err)
	}
	defer rs.Close()

	n := 0
	for {
		_, err := rs.Recv()
		if errors.Is(err, io.EOF) {
			return n
		}
		if err != nil {
			var kdbErr *kurrentdb.Error
			if errors.As(err, &kdbErr) && kdbErr.IsErrorCode(kurrentdb.ErrorCodeResourceNotFound) {
				return 0
			}
			t.Fatalf("read parked stream: %v", err)
		}
		n++
	}
}

// eventually polls cond until it returns true or the timeout elapses.
func eventually(t *testing.T, timeout time.Duration, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// startPersistent runs the subscription in the background and stops it when the test ends.
func startPersistent(t *testing.T, sub *kdb.Persistent) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- sub.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-errCh:
		case <-time.After(5 * time.Second):
			t.Error("Start did not return after context cancellation")
		}
	})
}

func TestPersistent_FailureStrategy(t *testing.T) {
	client := setupClient(t)
	c := testdomain.NewCodec()
	s := kdb.NewStore(client, c)

	t.Run("default retries up to max retry count then parks", func(t *testing.T) {
		stream := eventuous.NewStreamName("PersistPark", uuid.New().String())
		appendTestEvents(t, s, stream, 1)
		group := "group-" + uuid.New().String()
		handler := &failingHandler{failStream: stream}

		sub := kdb.NewPersistent(client, c, group,
			kdb.PersistentFromStream(stream),
			kdb.PersistentWithHandler(handler),
			kdb.PersistentWithMaxRetryCount(2),
		)
		startPersistent(t, sub)

		eventually(t, 30*time.Second, "event was not parked", func() bool {
			return parkedCount(t, client, stream, group) == 1
		})
		// The first delivery and two retries.
		if failed, _ := handler.counts(); failed != 3 {
			t.Errorf("expected 3 deliveries before parking, got %d", failed)
		}
	})

	t.Run("default uses the retry limit of an existing group", func(t *testing.T) {
		stream := eventuous.NewStreamName("PersistExistingGroup", uuid.New().String())
		appendTestEvents(t, s, stream, 1)
		group := "group-" + uuid.New().String()

		settings := kurrentdb.SubscriptionSettingsDefault()
		settings.MaxRetryCount = 3
		err := client.CreatePersistentSubscription(context.Background(), string(stream), group,
			kurrentdb.PersistentStreamSubscriptionOptions{Settings: &settings, StartFrom: kurrentdb.Start{}})
		if err != nil {
			t.Fatal(err)
		}
		handler := &failingHandler{failStream: stream}

		// The option applies only when the group is created, so the group's limit wins.
		sub := kdb.NewPersistent(client, c, group,
			kdb.PersistentFromStream(stream),
			kdb.PersistentWithHandler(handler),
			kdb.PersistentWithMaxRetryCount(1),
		)
		startPersistent(t, sub)

		eventually(t, 30*time.Second, "event was not parked", func() bool {
			return parkedCount(t, client, stream, group) == 1
		})
		if failed, _ := handler.counts(); failed != 4 {
			t.Errorf("expected 4 deliveries before parking, got %d", failed)
		}
	})

	t.Run("skip drops the event without parking it", func(t *testing.T) {
		stream := eventuous.NewStreamName("PersistSkip", uuid.New().String())
		appendTestEvents(t, s, stream, 2)
		group := "group-" + uuid.New().String()

		var mu sync.Mutex
		var deliveries []uint64
		var retryCounts []int
		handler := subscription.HandlerFunc(func(_ context.Context, msg *subscription.ConsumeContext) error {
			mu.Lock()
			defer mu.Unlock()
			deliveries = append(deliveries, msg.Position)
			if msg.Position == 0 {
				return errPoison
			}
			return nil
		})

		// A short message timeout makes the server redeliver the event if it was
		// neither acked nor nacked.
		sub := kdb.NewPersistent(client, c, group,
			kdb.PersistentFromStream(stream),
			kdb.PersistentWithHandler(handler),
			kdb.PersistentWithMessageTimeout(time.Second),
			kdb.PersistentWithFailureStrategy(func(_ error, retryCount int) kdb.FailureAction {
				mu.Lock()
				retryCounts = append(retryCounts, retryCount)
				mu.Unlock()
				return kdb.FailureSkip
			}),
		)
		startPersistent(t, sub)

		eventually(t, 15*time.Second, "second event was not delivered", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(deliveries) >= 2
		})
		// Wait past the message timeout so a skipped event that wasn't nacked
		// would be delivered again.
		time.Sleep(4 * time.Second)

		mu.Lock()
		defer mu.Unlock()
		if len(deliveries) != 2 || deliveries[0] != 0 || deliveries[1] != 1 {
			t.Errorf("expected each event delivered once, got positions %v", deliveries)
		}
		if len(retryCounts) != 1 || retryCounts[0] != 0 {
			t.Errorf("expected the strategy called once with retry count 0, got %v", retryCounts)
		}
		if n := parkedCount(t, client, stream, group); n != 0 {
			t.Errorf("expected no parked events, got %d", n)
		}
	})

	t.Run("undecodable event goes through the failure strategy", func(t *testing.T) {
		stream := eventuous.NewStreamName("PersistUndecodable", uuid.New().String())
		_, err := client.AppendToStream(context.Background(), string(stream), kurrentdb.AppendToStreamOptions{},
			kurrentdb.EventData{
				EventID:     uuid.New(),
				EventType:   "RoomBooked",
				ContentType: kurrentdb.ContentTypeBinary,
				Data:        []byte("not json"),
			})
		if err != nil {
			t.Fatal(err)
		}
		group := "group-" + uuid.New().String()

		var mu sync.Mutex
		var failures []error
		handler := &failingHandler{}

		sub := kdb.NewPersistent(client, c, group,
			kdb.PersistentFromStream(stream),
			kdb.PersistentWithHandler(handler),
			kdb.PersistentWithFailureStrategy(func(err error, _ int) kdb.FailureAction {
				mu.Lock()
				failures = append(failures, err)
				mu.Unlock()
				return kdb.FailurePark
			}),
		)
		startPersistent(t, sub)

		eventually(t, 30*time.Second, "undecodable event was not parked", func() bool {
			return parkedCount(t, client, stream, group) == 1
		})

		mu.Lock()
		defer mu.Unlock()
		if len(failures) != 1 {
			t.Fatalf("expected 1 failure, got %d", len(failures))
		}
		if _, succeeded := handler.counts(); succeeded != 0 {
			t.Errorf("expected the handler not to be called, got %d calls", succeeded)
		}
	})

	// With WithConcurrency the failure is settled on a worker, which has to stop the run.
	stopTests := []struct {
		name       string
		middleware []subscription.Middleware
	}{
		{name: "stop returns the error from Start"},
		{name: "stop from a worker returns the error from Start", middleware: []subscription.Middleware{subscription.WithConcurrency(2)}},
	}
	for _, tt := range stopTests {
		t.Run(tt.name, func(t *testing.T) {
			stream := eventuous.NewStreamName("PersistStop", uuid.New().String())
			appendTestEvents(t, s, stream, 1)
			group := "group-" + uuid.New().String()

			sub := kdb.NewPersistent(client, c, group,
				kdb.PersistentFromStream(stream),
				kdb.PersistentWithHandler(&failingHandler{failStream: stream}),
				kdb.PersistentWithMiddleware(tt.middleware...),
				kdb.PersistentWithFailureStrategy(func(error, int) kdb.FailureAction { return kdb.FailureStop }),
			)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errCh := make(chan error, 1)
			go func() { errCh <- sub.Start(ctx) }()

			select {
			case err := <-errCh:
				if !errors.Is(err, errPoison) {
					t.Fatalf("expected Start to return the handler error, got %v", err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("Start did not stop")
			}
		})
	}
}
