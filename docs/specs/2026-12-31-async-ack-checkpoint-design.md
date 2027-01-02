# Asynchronous acknowledgement and checkpoint commit pipeline

Issue: [#5](https://github.com/Eventuous/eventuous-go/issues/5).
.NET reference: `AsyncConsumeContext`, `AsyncHandlingFilter`, `PartitioningFilter`, `CheckpointCommitHandler`
in `Eventuous.Subscriptions`.

## Problem

`WithConcurrency` and `WithPartitioning` block until the handler returns, and both KurrentDB
subscriptions call the handler synchronously, so events are handled one at a time. The catch-up
subscription stores a checkpoint after every event; `CheckpointCommitter` is unused.

## Settlement

A message is *settled* once: acknowledged (handled) or failed. A message may also be *dropped*
while the subscription stops: it is neither acknowledged nor failed, and the next run (or the
broker) delivers it again.

`subscription.Pipe` is the entry point a subscription uses instead of calling the handler:

```go
pipe := subscription.NewPipe(handler)
pipe.Send(ctx, msg, ack, nack) // returns once the message is handed off; may block for back-pressure
pipe.Wait()                    // on shutdown: waits until every sent message is settled or dropped
```

`AckFunc func(ctx, msg) error` and `NackFunc func(ctx, msg, err)` are per message, so a transport
can close over its own message handle (the persistent subscription's resolved event).

Handling a message can span several *workers*. `Pipe.Send` is the first: it runs the chain
synchronously. Anything that wants to finish the message later calls `msg.Defer(ctx)` before
returning; that registers another worker and returns a `func(error)` to call exactly once with the
outcome. Asynchronous middleware uses it, and so can a handler.

When a worker ends (port of `AsyncHandlingFilter.DelayedConsume`):

- `err` is the subscription context's own cancellation: the message is marked settled without an
  ack or a nack (dropped).
- any other `err`: the first worker to fail settles the message with `nack`, without waiting for
  the others.
- the last worker to end settles it with `ack` if nobody settled it before. An `ack` error goes to
  `nack`. The last worker also releases `Pipe.Wait`.

So a message that passes through `WithPartitioning` and then `WithConcurrency` is settled once,
after the last worker is done (.NET PR 672). Worker counting uses atomics; settle-once is a
compare-and-swap.

A worker that completes successfully after cancellation still acknowledges: the message was
handled, and the checkpoint stays before any message that was dropped. `Send` does not call the
handler once its context is cancelled. If the handler panics, `Send` drops the message, so
`Pipe.Wait` (often deferred on the same goroutine) returns, also when the handler deferred a part
it will never end, and lets the panic go on. A part that still ends later neither settles the
message nor releases `Wait` again.

The settlement travels in the handler's context, so a message that middleware builds or copies
(even from an earlier delivery) and passes on still belongs to the delivery, and only to it:
`Defer` finds it there, and ack and nack always get the message the pipe received. The message
carries it too, for middleware that replaces the context with one not derived from it; the
context comes first, and either counts only while it is not settled (a context kept from an earlier
delivery carries a settled one). A settlement whose last worker has ended cannot be joined again.
An asynchronous worker puts the settlement it resolved back into the context it passes on.

Middleware must pass on a context derived from the one it received for the event, as with
`net/http`; only then are settlement and ordering guaranteed. The message fallback covers a
context that carries no other delivery still in progress (one not derived from a handler context,
or kept from a delivery already settled), when the message is the one the pipe received. A context
kept from another delivery still in progress would settle the wrong one. Even with the fallback,
the partition scope and the unordered mark are lost with the context: `WithPartitioning` before the replacement no longer waits for hand-offs after it, and one
after it cannot reject the composition. Recovering them would need per-message mutable state, the
race the context-borne scope was introduced to avoid.

A handler called directly, without a `Pipe` (as in unit tests), has no settlement: `Defer` only
registers with an enclosing partition's scope, so partition ordering holds there too.

## Asynchronous middleware

`WithConcurrency(limit)` and `WithPartitioning(count, keyFunc)` share one internal worker type: a
bounded channel and N goroutines.

- `WithConcurrency`: N = `limit`, buffer = `limit * 10` (the .NET default buffer of 10 per worker).
- `WithPartitioning`: `count` workers with N = 1 and buffer 10 each; FNV-1a of the key picks one.
  One producer (the receive loop) and one consumer per partition keep per-key order.

`HandleEvent` calls `msg.Defer(ctx)`, queues the message and returns `nil`. When the buffer is full it
blocks, which is the back-pressure on the receive loop. Workers and their queue belong to one
subscription run: they start on the run's first message and stop when the context given to
`Pipe.Send` (the run context, the same for every message of a run) is cancelled, not the context of a single handler call, which a
middleware may have narrowed or detached. A blocked sender and the workers watch the run context
as well as the call's. On cancellation the queue is closed under a lock that producers hold while
sending, and workers drain it, ending every queued message with the context error without calling
the handler. That is what lets `Pipe.Wait` return. A run is identified by its `Pipe`, so a handler
chain built once can be started again, with new workers for the next run, and shared by pipes
running at the same time. Called directly, without a pipe, the middleware keeps one run, which
lasts as long as the context of the call that started it.

Middleware placed before an asynchronous one sees `HandleEvent` return at hand-off, so logging and
tracing belong after it in `Chain` (inside). Middleware placed after it runs on the worker.

Composing them:

- `WithPartitioning` then more asynchronous middleware: a partition worker runs the next handler
  with a *scope* in its context, which collects the parts deferred under it, and waits for them
  before taking its next message. Same-key messages never run at the same time, however many
  hand-offs or nested partitions follow. The scope travels in the `context.Context` of each handler
  call rather than on the shared message, so every call sees the scope it was called in and nothing
  shared is mutated. That is why `Defer` takes the handler's context. A handler error is settled
  before the wait. `Defer` must be called before `HandleEvent` returns.
- `WithConcurrency(n > 1)` then `WithPartitioning`: the concurrency workers have already lost receive
  order, and the partition cannot restore it. Such messages fail with `ErrUnorderedPartitioning`
  rather than being silently reordered.
- `WithPartitioning(n > 1)` then another `WithPartitioning`: the outer one keeps order only per its
  own key, so the inner one rejects an event whose key differs from the outer key
  (`ErrUnorderedPartitioning`). Nesting on the same key is allowed. The concurrency worker marks this in the context it passes on. `WithConcurrency(1)` keeps order and is allowed.

## Checkpoints (catch-up)

The catch-up subscription creates a `CheckpointCommitter` when it has a checkpoint store. Each
event's ack commits the `(position, sequence)` the receive loop assigned it, captured before the
handler runs, so a handler changing the message cannot move the checkpoint; the committer stores the highest position with no unacknowledged
sequence before it. Sequences are assigned by the receive loop, starting at 1, to every message it
sends to the pipe. A dropped or failed message is never acknowledged, so the checkpoint stays
before it. The batch size counts every event the frontier passes, also when one ack fills a gap.

Batching defaults to the .NET ones (100 positions or 5 s), configurable with
`WithCheckpointCommit(batchSize, interval)`.

Failure keeps today's catch-up behaviour: the nack cancels the run with the handler error as its
cause and `Start` returns it, also when the caller cancels after the failure stopped the run
(internal causes are wrapped in a private type, so they are told apart from the caller's
cancellation whatever they wrap). The nack reports the position captured at receive, like the ack.
The receive loop checks the run context before dispatching each event, because
the client can still return buffered events after cancellation. (A configurable failure strategy is out of scope.)

Shutdown, whatever ended the loop: cancel the run context, `pipe.Wait()`, then `committer.Close`
with a context that is not cancelled with the run but times out after 10 s, which flushes the last
gap-free position without letting a stuck store hold `Start` forever.

The committer bounds how far past its frontier (the highest sequence with none missing before it)
an event may be dispatched at `batchSize*1000` (at least 1000), like the .NET commit channel. That
counts events still being handled as well as those acknowledged out of order, so a handler that
defers everything is bounded too. `Commit` never blocks; the receive loop calls
`WaitForCapacity(ctx, sequence)` before sending each event, so one stuck early event stops the loop.
Blocking in `Commit` would run inside an acknowledgement, and a goroutine completing events out of
order could then wait on a gap it holds itself.

A failed checkpoint write stops the run with a `store checkpoint` cause before the nack, so `Start`
does not report it as a handler error. A write started by the interval timer has no caller to
return to, so the committer reports it through `OnCommitError` (except writes `Close` cancelled),
and catch-up stops the run the same way. On a quiet stream that is the only write.

Committer fixes needed for this: the interval timer kept running only while there was something to
store, and a timer flush racing `Close` could re-arm it. The timer now re-arms after every tick
until `Close`. A timer write holds the committer's lock, so it is bounded (10 s) and `Close` cancels
it before taking the lock; a timer callback that runs once `Close` has started writes nothing.
`TimerContext(ctx)` derives timer writes from a context: catch-up passes the run context, so they
see the same context values as other writes and stop with the run, rather than holding up
acknowledgements until `Close`.

## Persistent subscription

It goes through the same `Pipe`, with ack and nack closing over the resolved event. The KurrentDB
client's `Ack`/`Nack` write to one gRPC stream and are not safe to call concurrently, so they are
serialised with a mutex, the receive loop's ack of system events included. On shutdown it waits for the pipe before closing the subscription; dropped
messages are redelivered by the server. The nack applies the subscription's failure strategy
(#35) under the same mutex; when the strategy stops the subscription, the nack cancels the run
with that error as its cause, as in catch-up, and `Start` returns it. The connection uses the run
context, so a stop requested from a worker ends `Recv`.

## Conformance

`subtest` gains:

- `OutOfOrderCompletion`: the handler defers every event and completes them in reverse order; after
  shutdown the checkpoint is the last position.
- `CheckpointStopsAtGap`: one event is left incomplete until shutdown; the checkpoint is the
  position before it, and a new subscription resumes from that event.
