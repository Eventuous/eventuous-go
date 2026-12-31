# Eventuous for Go

[![CI](https://github.com/Eventuous/eventuous-go/actions/workflows/ci.yml/badge.svg)](https://github.com/Eventuous/eventuous-go/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)

Production-grade Event Sourcing library for Go, ported from [Eventuous](https://github.com/Eventuous/eventuous) (.NET).

- **Functional-first** — pure functions over OOP, type switch fold over handler registration
- **Idiomatic Go** — composition over inheritance, middleware chains, `context.Context` + errors
- **Multi-module** — import only what you need, no transitive dependency bloat

## Modules

| Module | Import | Description |
|--------|--------|-------------|
| **core** | `github.com/eventuous/eventuous-go/core` | Domain, persistence, command services, subscriptions — near-zero external deps |
| **kurrentdb** | `github.com/eventuous/eventuous-go/kurrentdb` | [KurrentDB](https://kurrent.io)/EventStoreDB store and subscriptions |
| **otel** | `github.com/eventuous/eventuous-go/otel` | OpenTelemetry tracing and metrics |

## Quick start

```bash
go get github.com/eventuous/eventuous-go/core
go get github.com/eventuous/eventuous-go/kurrentdb
```

The snippets below are compiled as example tests in
[`core/command/example_test.go`](core/command/example_test.go) and
[`kurrentdb/example_test.go`](kurrentdb/example_test.go), so they stay in step with the API.
`core/command/readme_test.go` fails if a snippet here no longer matches those examples.

### Imports

```go
import (
    "context"
    "errors"
    "fmt"

    "github.com/kurrent-io/KurrentDB-Client-Go/kurrentdb"

    eventuous "github.com/eventuous/eventuous-go/core"
    "github.com/eventuous/eventuous-go/core/aggregate"
    "github.com/eventuous/eventuous-go/core/codec"
    "github.com/eventuous/eventuous-go/core/command"
    "github.com/eventuous/eventuous-go/core/subscription"
    kdb "github.com/eventuous/eventuous-go/kurrentdb"
)
```

### Define events, state and commands

```go
type RoomBooked struct {
    BookingID string `json:"bookingId"`
    RoomID    string `json:"roomId"`
}

type BookingCancelled struct {
    BookingID string `json:"bookingId"`
    Reason    string `json:"reason"`
}

type BookingState struct {
    ID     string
    RoomID string
    Active bool
}

func bookingFold(state BookingState, event any) BookingState {
    switch e := event.(type) {
    case RoomBooked:
        return BookingState{ID: e.BookingID, RoomID: e.RoomID, Active: true}
    case BookingCancelled:
        state.Active = false
        return state
    default:
        return state
    }
}

type BookRoom struct {
    BookingID string
    RoomID    string
}
```

### Register event types

```go
types := codec.NewTypeMap()
if err := errors.Join(
    codec.Register[RoomBooked](types, "RoomBooked"),
    codec.Register[BookingCancelled](types, "BookingCancelled"),
); err != nil {
    panic(err)
}
jsonCodec := codec.NewJSON(types)
```

### Create a command service

```go
ctx := context.Background()

// Connect to KurrentDB
settings, err := kurrentdb.ParseConnectionString("kurrentdb://localhost:2113?tls=false")
if err != nil {
    panic(err)
}
client, err := kurrentdb.NewClient(settings)
if err != nil {
    panic(err)
}
eventStore := kdb.NewStore(client, jsonCodec)

// Functional command service — state in, events out
svc := command.New[BookingState](eventStore, eventStore, types, bookingFold, BookingState{})

command.On(svc, command.Handler[BookRoom, BookingState]{
    Expected: eventuous.IsNew,
    Stream:   func(cmd BookRoom) eventuous.StreamName { return eventuous.NewStreamName("Booking", cmd.BookingID) },
    Act: func(ctx context.Context, state BookingState, cmd BookRoom) ([]any, error) {
        return []any{RoomBooked{BookingID: cmd.BookingID, RoomID: cmd.RoomID}}, nil
    },
})

// Handle a command
result, err := svc.Handle(ctx, BookRoom{BookingID: "123", RoomID: "room-42"})
if err != nil {
    panic(err)
}
for _, change := range result.Changes {
    fmt.Println("Recorded", change.EventType) // Recorded RoomBooked
}
fmt.Printf("%+v\n", result.State) // {ID:123 RoomID:room-42 Active:true}
```

`Result` carries the new `State`, the `Changes` (each event with its registered type name),
the `StreamVersion` and the `GlobalPosition` of the append.

### Subscribe to events

```go
sub := kdb.NewCatchUp(client, jsonCodec, "MyProjection",
    kdb.FromAll(),
    kdb.WithHandler(subscription.HandlerFunc(func(ctx context.Context, msg *subscription.ConsumeContext) error {
        fmt.Printf("Event: %s on stream %s\n", msg.EventType, msg.Stream)
        return nil
    })),
)

// Blocks until context is cancelled
if err := sub.Start(ctx); err != nil {
    panic(err)
}
```

### Aggregate style (optional)

For teams that prefer the DDD aggregate pattern:

```go
func bookRoom(agg *aggregate.Aggregate[BookingState], bookingID, roomID string) error {
    if err := agg.EnsureNew(); err != nil {
        return err
    }
    agg.Apply(RoomBooked{BookingID: bookingID, RoomID: roomID})
    return nil
}

svc := command.NewAggregateService[BookingState](eventStore, eventStore, types, bookingFold, BookingState{})

command.OnAggregate(svc, command.AggregateHandler[BookRoom, BookingState]{
    Expected: eventuous.IsNew,
    ID:       func(cmd BookRoom) string { return cmd.BookingID },
    Act: func(ctx context.Context, agg *aggregate.Aggregate[BookingState], cmd BookRoom) error {
        return bookRoom(agg, cmd.BookingID, cmd.RoomID)
    },
})
```

## Architecture

```
core/
├── eventuous.go          StreamName, Metadata, errors
├── aggregate/            Aggregate[S] — domain building block
├── codec/                TypeMap + JSON codec
├── store/                EventReader/Writer/Store interfaces, LoadState, LoadAggregate
├── command/              Functional Service[S] + AggregateService[S]
└── subscription/         EventHandler, middleware, checkpoint committer

kurrentdb/                KurrentDB store + catch-up & persistent subscriptions

otel/                     OpenTelemetry tracing + metrics
```

## Development

```bash
# Build all modules
(cd core && go build ./...)
(cd kurrentdb && go build ./...)
(cd otel && go build ./...)

# Test core (no infrastructure needed). -count=1 bypasses the test cache, which
# does not notice README.md changes checked by core/command/readme_test.go
(cd core && go test -count=1 ./...)

# Test kurrentdb (uses testcontainers — Docker required)
(cd kurrentdb && go test -timeout 300s ./...)

# Test otel
(cd otel && go test ./...)
```

## Community

- [Eventuous Discord](https://discord.gg/ZrqM6vnnmf)
- [Eventuous documentation](https://eventuous.dev)

## License

Apache License 2.0 — see [LICENSE](LICENSE).
