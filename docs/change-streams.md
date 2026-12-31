# Change streams: resume, resync and readiness

This guide is for services built on this library that watch collections,
either directly through `StoreCollection.Watch` and `EventLogger.Start`, or
indirectly through `table.Table`, `table.CachedTable` and the `sync` tables.
It covers what the library does when a stream stops, what a consumer has to
provide, and what it should wire into its health checks.

## What happens when a stream stops

Every watch runs in a loop that classifies why its stream stopped and acts
on the class (`db/stream_classify.go`):

| Class | Typical cause | What the loop does | State |
|---|---|---|---|
| stopped | the watch's context ended | ends quietly | `StreamStopped` |
| closed | the client was closed | ends quietly | `StreamStopped` |
| transient | primary stepped down or lost, network error, server selection timeout, cleared connection pool, a read past its deadline | reopens from the last resume token, with backoff | `StreamResuming` |
| unknown | a server error not classified yet | handled as transient, logged under its own name | `StreamResuming` |
| continuity lost | resume token no longer in the oplog (`ChangeStreamHistoryLost`, 286), token rejected, stream invalidated, an event that could not be decoded (counted in `StreamHealth.Skipped`) | reopens from now and runs the resync hook; undecodable events back off between reopens, and that backoff resets only when an event is delivered. With no resync registered, a gap that is terminal (see Readiness): unless `WithOnWatchFailed` is registered, one undecodable write ends every process watching the collection | `StreamResyncing` |
| fatal | authentication or authorization failure, invalid pipeline, events without a resume token | stops and is terminal: panics unless `WithOnWatchFailed` is registered (see Readiness) | `StreamFailed` |

Bounds of the loop:

- Backoff starts at 500 ms and doubles up to 30 s. It resets once a
  reopened stream delivers an event or stays open for the stable time, so
  a stream that opens and fails at once does not reopen in a tight loop.
  The stable time is 30 s, or twice the per-read deadline
  (`MaxAwaitTime` + 5 s) when that is longer, so a stream whose every read
  hangs until its deadline never counts as recovered.
- The resume budget is 5 minutes. It restarts only on progress: an event
  delivered, the stream's resume token advancing, or a reopened stream
  staying open for the stable time. An open alone is not progress, so a
  stream that opens and fails its first read keeps using up its budget. A stream that
  has not recovered within the budget is marked `StreamFailed` and stops
  reporting ready. It keeps its token and keeps retrying, and becomes live
  again once it makes progress.
- Each read has a deadline of `MaxAwaitTime` plus 5 s, so a read on a
  connection that stopped answering ends instead of hanging.

A watch that becomes terminal (see Readiness) panics, naming its
collection, unless it was given `db.WithOnWatchFailed`: with nothing
registered to act on it, a crash and restart is safer than running on
with events missing. Every stream end that resuming or a resync can
handle is handled without a panic. The owner fence in `sync` is another
deliberate hard stop: a process whose own owner entry was deleted, or
could not be refreshed in time, exits. Another process may already have
taken over what it held.

These are not the only panics left on the watch path. The `sync` watch
callbacks still panic when a database read or delete fails while they
handle an event, so a failover that lands during a callback restarts the
process even though the stream itself would have resumed:

- `ownedEntries.handleOwnerRelease` and `ownedEntries.checkOwner`
  (`sync/owned.go`), used by the lock and ephemeral tables: a failed
  delete of a released owner's entries, or a failed read of the entry
  that changed. A failed read of its owner is dropped without a log.
- `ProviderTable.Callback` and `ProviderTable.handleOwnerRelease`
  (`sync/provider.go`): a failed provider count, read or delete.

In all four, once the table's context has ended (the process is
stopping, possibly before its graceful shutdown drains), a failure is
logged and the cleanup is left to peers that still hold the table,
instead of panicking (#197).

Replacing them with a logged, retried failure is tracked in #137 (B,
callbacks). The owner heartbeat's own panic on a failed `lastSeen` write
(`sync/owner.go`) is tracked in #137 (A) and is not changed here either.

## The resync contract

A stream that lost continuity has missed events, and resuming cannot
recover them. Register a resync hook on every watch whose consumer keeps
state derived from the events:

```go
err := col.Watch(ctx, pipeline, onEvent, db.WithResync(func(ctx context.Context) error {
    // reload from the collection: rebuild caches, re-run reconciliation;
    // return the error of a failed read
    return nil
}))

err = logger.Start(ctx, db.WithResync(func(ctx context.Context) error {
    // events in the gap were not logged; record the gap or rescan
    return nil
}))
```

- The hook must **reload**. Only logging is not enough, because the events
  between the loss and the reopen will never be delivered.
- The hook runs after the stream has been reopened from now. Changes made
  while it runs are delivered after it returns, so nothing falls between
  the reload and the stream.
- The hook returns an error when the reload did not happen, for example
  when a read failed. It must not log the error and return nil: the
  stream would then report itself recovered with nothing reloaded. On an
  error the loop closes the stream, stays `StreamResyncing`, reopens from
  now with the same backoff as a resume, and runs the hook again until
  it returns nil or `ctx` ends. Past the resume budget it reports
  `StreamFailed` and keeps retrying. `StreamHealth.Resyncs` counts only
  the runs that succeeded.
- The hook runs on the watch's goroutine and holds back delivery until it
  returns. Keep it bounded, and stop when `ctx` ends.
- Without a hook, a loss of continuity is terminal (`StreamHealth.Gaps`
  counts these): the watch panics, or runs the `WithOnWatchFailed` hook
  when one is registered.
- A hook that cannot reload, or that needs to say where the gap starts,
  can register `db.WithResyncHealth` instead. It receives the watch's
  `StreamHealth` as it was when continuity was first lost. `LastEvent`
  is when the last event before the gap was delivered (zero if none
  was), and the gap ends at the reopen, just before the hook runs.
  `LastErr` is the error that lost continuity, and `State` is
  `resyncing`. A retried hook gets the same snapshot. The other rules above still apply.
  Of `WithResync` and `WithResyncHealth`, the one given last wins.

  ```go
  err = logger.Start(ctx, db.WithResyncHealth(func(ctx context.Context, lost db.StreamHealth) error {
      // events after lost.LastEvent and before now were not logged
      return nil
  }))
  ```

### What the library's own tables do on resync

`table.CachedTable` and the `sync` ephemeral, provider and owner tables
resync by default: their resync rebuilds everything a restart would.
`table.Table` and the `sync` lock table resync only when opted in, with
`table.WithGapResync()` on `Initialize` and `sync.WithLockGapResync()` on
`LocateLockTable`. Without the option a gap in their watches is terminal
and panics (see Readiness), so the process restarts and re-lists every key,
as before resuming was added. A restart also clears what their controllers
hold in memory per key, and surviving the gap does not; the limits below
say what else an opted-in table misses.

| Table | Resync |
|---|---|
| `table.CachedTable` (eager) | Re-reads every cached and every stored key: rows changed in the gap are updated, rows deleted are evicted, rows inserted are loaded. Reconcilers are notified for each key. |
| `table.CachedTable` (read-through) | Re-reads only the keys it holds, so the cache does not fill up. Every stored key is notified to the reconcilers. |
| `table.Table`, with `WithGapResync()` | Notifies every stored key to the reconcilers again. |
| `sync` lock table, with `WithLockGapResync()`; ephemeral and provider tables | Run the orphan scan again: entries whose owner is gone are deleted. The provider table also rebuilds its observer set and notifies only what changed. |
| `sync` owner table | Reads its own entry back and stops the process if the entry is gone. |

Limits:

- A `table.Table` keeps no copy of its rows, so it cannot tell which rows
  were deleted in the gap. A reconciler that must act on deletes should
  compare against its own state when it is notified, or use a
  `CachedTable`.
- Lock releases missed in the gap are not notified to waiting reconcilers,
  because the released keys are not known. A waiter that must not stall
  should retry `TryAcquire` on a timer as well. In the acquire-and-hold
  pattern, a quiet key whose lock was released in the gap is never taken
  over without such a requeue, so set one before opting in.
- A listing that fails during resync is retried with backoff until it
  succeeds or the watch ends. Delivery is held back for that time.

## Readiness

`db.Watches()` returns a `StreamHealth` snapshot for every watch in the
process: state, time in that state, last event, and counts of resumes,
resyncs, gaps and skipped events. Export them as metrics and alert on
them to see how often streams resume and resync, and when one stays
failed. `db.WatchesReady()` returns nil when every watch is `StreamLive`
or `StreamResuming`, and otherwise an error naming those that are not;
use it to report or log, for example on a debug endpoint.

Do not wire `WatchesReady()` into a Kubernetes readiness probe unless
you accept what follows. Every replica of a service watches the same
database, so the conditions that make a watch not ready happen to all
replicas at the same moment: an outage that outlasts the resume budget
marks every replica `StreamFailed`, and a loss of continuity makes every
replica resync together. A readiness probe on it then takes every
replica out at once, the Service has no endpoints, and requests that
would have been served from in-memory state, with no database I/O, fail
too. Serving possibly stale state for the length of the outage is
usually the better choice; the library does not recommend the probe and
leaves it to the consumer to choose knowingly.

A failed or resyncing watch recovers by itself once the cluster does;
restarting does not help. Only a terminal watch (`StreamHealth.Terminal`)
does not: it stopped on an error resuming cannot fix (authorization, a
bad pipeline), or it lost continuity with no resync registered, so the
events it missed are never made up. By default a terminal watch panics,
naming its collection, so the process restarts; that is the stop, and
nothing else needs wiring for it. To act on terminal watches yourself
instead:

- `db.WithOnWatchFailed(fn)` on a watch. `fn` runs once, on the watch's
  goroutine, when that watch becomes terminal. It must not block. Use it
  to alert, or to stop the component that relies on the watch. It
  replaces the default panic: register it only when something else (this
  hook, or `WatchesLive` in a liveness probe) acts on a terminal watch.
- `db.WatchesLive()`, which returns an error naming terminal watches
  only. Use it in a liveness probe, or in an alert, when
  `WithOnWatchFailed` replaced the panic and a restart is the right
  answer. A liveness failure restarts the process, as the default panic
  does; it does not empty the Service while the cluster recovers, since
  streams that are only resuming or resyncing do not fail it. A terminal
  cause shared by every replica (bad credentials, a bad pipeline) still
  restarts them all, as the panic would.

## Client connection tuning

How fast a stream resumes after the primary is lost depends mostly on how
fast the driver notices. `NewMongoClient` sets these defaults, which are
tighter than the driver's own:

- `heartbeatFrequencyMS=2000`: the driver checks the servers every 2 s
  instead of every 10 s, so it finds the new primary sooner.
- `connectTimeoutMS=5000`: an attempt to connect to a server that is gone
  gives up after 5 s instead of 30 s.
- If you set `timeoutMS`, it must be longer than `MaxAwaitTime` (10 s by
  default), or `NewMongoClient` returns `InvalidArgument`.

Each one applies only when the URI (`MongoConfig.Uri`) does not set that
option itself, so a value in the URI always wins. To keep the driver's
defaults, set them in the URI:

```
mongodb://host-0,host-1,host-2/?replicaSet=rs0&connectTimeoutMS=30000&heartbeatFrequencyMS=10000
```

## Server version

The resync contract needs MongoDB 4.2 or later. From 4.2, a resume token
that has fallen off the oplog fails with `ChangeStreamHistoryLost` (286),
which the loop treats as a loss of continuity and resyncs. MongoDB 4.0, the
oldest server the Go driver supports, reports the same case as
`ChangeStreamFatalError` (280), which the loop cannot tell apart from other
fatal errors: the watch stops and is terminal instead of resyncing. The
library's tests run against MongoDB 8.0.

## What remains server-side

The library cannot make an election faster. In measurements on a
three-member replica set:

- A planned handover (`rs.stepDown`, or deleting the primary's pod
  gracefully, which shuts `mongod` down through a step-down) interrupted
  the stream for about 0.02 s, and no write failed.
- An unplanned loss of the primary (the process killed, the node lost, a
  network partition) took about 11 s before a new primary was elected,
  which follows from the server's default `electionTimeoutMillis` of 10 s.
  The stream then took another 0 to 10 s to catch up.

Rolling upgrades that step the primary down before restarting it should
see the short gap. One that kills `mongod` before it steps down, because
the termination grace period ran out or the process was OOM-killed, sees
the long one. The loop handles both; only `db.Watches()` shows the
difference.
