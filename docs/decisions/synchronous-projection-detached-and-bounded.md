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
- **No unbounded wait on the write path.** A request must always finish.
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
the request longer behind the same cause. The repair for a projection that failed is a replay:
`weos worker reproject`.

### 4. Detach, bound each event, and log through weos — chosen

## Decision

1. **weos builds against pericarp v1.0.0**, so every synchronous projection runs detached from the
   request's cancellation and deadline.
2. **Each event's synchronous dispatch is bounded** by `config.Config.EventDispatchTimeout`, set from
   `EVENT_DISPATCH_TIMEOUT_SECONDS`, default 30 seconds. On SQLite one healthy write can wait at the
   in-process write gate (which warns at 10 seconds) and then for `busy_timeout` (15 seconds); 30
   seconds holds both. `0` in the variable turns the bound off. Any value that is not a positive whole
   number or `0` is ignored and keeps the default, so a typo cannot remove the bound.
3. **A failed dispatch logs one ERROR line through weos's logger**: ``event stored but its projection
   failed; the read model is behind the event store until `worker reproject` runs``, with `event_id`,
   `event_type`, `aggregate_id`, `sequence_no`, `transaction_id` and `error`. `Commit` still returns
   nil.
4. **The setting is process-wide.** `application.Module` installs it with an `fx.Invoke` that runs
   before any invoke that can commit an event (`application/dispatch_defaults.go`). pericarp reads it
   at every `Commit`, so it reaches every unit of work in the process with no change at a call site.

## Consequences

- **The "dispatch errors are discarded" premise of the two older records no longer holds.** A dispatch
  error is still non-fatal, but it is now logged. Those records stay as written, as history.
- **A slow but healthy projection can be cut off.** The known case is a SQLite subscriber batch that
  holds the writer across an LLM call (wm-hgjrgp). The cut-off is logged, and the read model for that
  resource is behind until `worker reproject` runs.
- **The bound is per event, not per commit.** A commit of many events can take longer than the bound
  in total.
- **The setting is global state.** A test that changes it must not run in parallel, and must restore
  the previous defaults (`InstallDispatchDefaults` returns them).
- **Commands that do not build `Module` do not get the setting.** None of them commits through a
  `SimpleUnitOfWork`: `worker reproject` calls the dispatcher directly and handles its own errors,
  `worker normalize-edge-keys` rewrites in place, and `worker count-iri-edge-keys` only reads.

## Further Reading

- pericarp v1.0.0, `pkg/eventsourcing/application/unitofwork.go` — `DispatchDefaults`,
  `SetDispatchDefaults`, and `dispatchCommitted`.
- pericarp ADR 0008, "Background subscribers checkpoint in the handler's transaction" — the
  asynchronous runtime, which this record does not change.
- `docs/_reference/environment-variables.md` — `EVENT_DISPATCH_TIMEOUT_SECONDS`.
