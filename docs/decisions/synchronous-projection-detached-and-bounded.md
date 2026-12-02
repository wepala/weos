---
title: "ADR: A Synchronous Projection Runs Detached From the Request, Under a Time Bound, and Logs Its Failure"
parent: Architecture Decision Records
layout: default
nav_order: 17
---

# ADR: A Synchronous Projection Runs Detached From the Request, Under a Time Bound, and Logs Its Failure

**Status:** Accepted — Implemented
**Date:** 2026-12-01
**Story:** wm-j1r4nc — bump the pericarp pin to the tag that carries wm-q3ukwb

## Problem

`SimpleUnitOfWork.Commit` stores a commit's events first, then dispatches them one at a time to the
synchronous handlers (the projection tables, the triples). Up to pericarp v1.0.0-beta.6 two facts held,
and two older records in this directory state them as part of the contract:

- The dispatch ran under the caller's context. A client that hung up, or a gateway that timed out,
  cancelled the projection after the events were stored. The event store then held a write that the
  read model never received.
- A dispatch error was discarded (`_ = err`). Nothing logged it, so a read model behind the event store
  was invisible ([Event Handler Data Availability]({% link decisions/event-handler-data-availability.md %}),
  "Current Dispatch Mechanics", point 3; [Transaction ID and Projection Consolidation]({% link decisions/transaction-id-and-projection-consolidation.md %}),
  "Mitigation").

pericarp v1.0.0 (wm-q3ukwb) changes both. `Commit` now dispatches under `context.WithoutCancel(ctx)`, so
the caller's values (the transaction, the identity) still reach a handler but its cancellation and its
deadline do not. A dispatch error now goes to a handler: the unit's own, else the process-wide
`DispatchDefaults.ErrorHandler`, else `slog.Default()` at ERROR. `DispatchDefaults.Timeout` can bound
each event's dispatch; a handler cut off by it is reported as an error that matches
`context.DeadlineExceeded`.

Taking v1.0.0 with no other change leaves two gaps. With the request deadline gone, nothing bounds a
projection that waits for ever (a lock that is never released), so the request and its goroutine are
held for ever. And the failures go to `slog.Default()`, a second log stream that nothing else in weos
writes to.

pericarp's own records do not cover this. Its ADR 0008 (subscriber runtime) states that the synchronous
`EventDispatcher` "was to stay untouched", and no later pericarp record describes the change to it.

## Decision Drivers

- **A stored event must reach the read model.** A client that hangs up must not leave the read model
  behind the event store.
- **No unbounded wait on the write path.** A request must always finish, even behind a handler that
  is truly hung.
- **A healthy write must not be cut off.** A projection cut off after its event is stored leaves a
  saved write missing from reads, which is worse than a slow request. The bound is for a hung
  handler, not for a slow one.
- **No silent failures** (Article XI of `CONSTITUTION.md`). A read model behind the store must be
  visible in the log that operators read.
- **The write is kept.** The events are already stored, so `Commit` must not report the write as
  failed.
- **One setting for every entrypoint.** `serve`, the MCP stdio server, the worker commands and every
  one-shot CLI command commit events, and so do pericarp's own auth services.

## Options Considered

### 1. Stay on pericarp v1.0.0-beta.6 — rejected

The projection stays cancellable by the client, and its failures stay silent. Both are the defects
this change exists to end.

### 2. Take v1.0.0 and configure nothing — rejected

The projection is detached, but nothing bounds it, and its failures go to `slog.Default()` instead of
weos's structured log.

### 3. Return the dispatch error from `Commit`, or retry inside it — rejected

The events are stored before dispatch. An error from `Commit` would tell the caller that the write
failed when it was kept, and a caller that retries would write it twice. A retry inside `Commit` holds
the request longer behind the same cause. The repair for a projection that failed is a replay
(`weos worker reproject`, with the server stopped). Where the stale-row heal is present, the next
write to a resource also repairs its row, but only a row that exists and is stale: a cut-off
`Created` leaves no row, and the next write finds nothing to heal.

### 4. Detach, bound each event, and log through weos — chosen

## Decision

1. **weos builds against pericarp v1.0.0**, so every synchronous projection runs detached from the
   request's cancellation and deadline.
2. **Each event's synchronous dispatch is bounded** by `config.Config.EventDispatchTimeout`, set from
   `EVENT_DISPATCH_TIMEOUT_SECONDS` in whole seconds, default 300 seconds (5 minutes). The bound
   exists to free a handler that is truly hung (a lock that is never released), not to bound a healthy
   wait. No finite value bounds every healthy wait: on SQLite the in-process write gate only warns
   after 10 seconds, then waits as long as the queue holds the writer, and a healthy projection can
   queue behind a subscriber batch that holds the writer across an LLM call. The fix for that wait is
   wm-hgjrgp, which takes the LLM call out of the batch's write; until then 5 minutes sits far past
   it. The bound works through the handler's context, so it cuts off only a handler that honors its
   `ctx`; a handler that ignores it runs to its end. `0` in the variable turns the bound off. Any other
   value that is not a whole number of seconds (`5m`, `-5`) is ignored, keeps the default, and logs one
   WARN at boot naming the value and the kept bound, so a typo cannot remove the bound and does not
   pass unseen. In Go a zero field means the default, so a `Config` built without `Default()` is still
   bounded; `config.DispatchTimeoutDisabled` turns the bound off.
3. **A failed dispatch logs one ERROR line through weos's logger**: ``event stored but its projection
   failed; a missing row needs `worker reproject` with the server stopped; an existing stale row
   heals on its next write where the stale-row heal is present``, with `event_id`, `event_type`,
   `aggregate_id`, `sequence_no`, `transaction_id` and `error`. `Commit` still returns nil. The line
   says "server stopped" because `worker reproject` replays the whole history into the tables a live
   server is writing (its help in `internal/cli/worker.go`). It offers the next write only for an
   existing stale row, and only where the stale-row heal (weos PR #589) is present, so it stays true
   whichever of the two lands first. The heal runs when a write's commit hits a concurrency conflict
   on a row that exists; a cut-off `Created` leaves no row, the next write finds nothing to update,
   and nothing heals.
4. **The setting is process-wide.** `application.Module` installs it with an `fx.Invoke` that runs
   before any invoke that can commit an event (`application/dispatch_defaults.go`). pericarp reads it
   at every `Commit`, so it reaches every unit of work in the process with no change at a call site.
   When the app stops, an `OnStop` hook takes its install back out, so a stopped app's logger does not
   stay installed.

## Consequences

- **The "dispatch errors are discarded" premise of the two older records no longer holds.** A dispatch
  error is still non-fatal, but it is now logged. Those records stay as written, as history.
- **A healthy projection can still wait longer than any bound.** The known case is a SQLite subscriber
  batch that holds the writer across an LLM call. The 300-second default sits far past that wait
  today, but it is not a guarantee; wm-hgjrgp is the fix for the wait itself. A projection cut off by
  the bound is logged. A row it left missing stays missing until `worker reproject` runs with the
  server stopped; a row it left stale is also repaired by its next write where the stale-row heal is
  present.
- **The bound cuts off only a handler that honors its context.** A handler that blocks without
  watching `ctx` (a call with no context, a busy loop) is not freed by it.
- **The bound is per event, not per commit.** A commit of many events can take longer than the bound
  in total, and a cascade under a wedged writer waits up to the bound once per event.
- **A cut-off in the middle of a commit leaves that commit half-projected.** The events are dispatched
  one at a time, and an event after the one that was cut off is still dispatched and can still
  project. So the read model can show part of one operation (for example, some of a cascade's
  deletes). Each failed event logs its own ERROR line, and the remedy is the same: `worker reproject`
  with the server stopped for a missing row; for an existing stale row, also its next write where the
  stale-row heal is present.
- **The setting is global state.** A test that changes it must not run in parallel, and must restore
  the previous defaults (`InstallDispatchDefaults` returns them). With several fx apps in one process
  the last one to start is in effect; one that stops hands the defaults back to the app before it.
- **Failures that were silent are now logged.** A projection that already failed before this release,
  for a cause that is still there (a missing table or column, a bad payload), now logs one ERROR line
  for each write it fails. The cause pre-dates the release; the release only makes it visible.
- **Commands that do not build `Module` do not get the setting.** None of them commits through a
  `SimpleUnitOfWork`: `worker reproject` calls the dispatcher directly and handles its own errors,
  `worker normalize-edge-keys` rewrites in place, and `worker count-iri-edge-keys` only reads.

## Further Reading

- pericarp v1.0.0, `pkg/eventsourcing/application/unitofwork.go` — `DispatchDefaults`,
  `SetDispatchDefaults`, and `dispatchCommitted`.
- pericarp ADR 0008, "Background subscribers checkpoint in the handler's transaction" — the
  asynchronous runtime, which this record does not change.
- `docs/_reference/environment-variables.md` — `EVENT_DISPATCH_TIMEOUT_SECONDS`.
