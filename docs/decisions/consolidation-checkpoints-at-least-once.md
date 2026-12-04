---
title: "ADR: Memory Consolidation Checkpoints At-Least-Once, So Its Model Call Does Not Hold the SQLite Writer"
parent: Architecture Decision Records
layout: default
nav_order: 18
---

# ADR: Memory Consolidation Checkpoints At-Least-Once, So Its Model Call Does Not Hold the SQLite Writer

**Status:** Accepted — Implemented
**Date:** 2026-12-04
**Story:** wm-56nzax.5 (folds wm-hgjrgp). The decision was approved in the mini-me epic's design
record, `projection-write-outlasts-the-wait.md`, decision point 4, option 4A. This record is core's
copy of the part that changes core.

## Problem

pericarp's `GormCheckpointStore` runs each subscriber batch inside one database transaction, from
`Acquire` to `Commit`. On SQLite that transaction holds core's in-process write gate
(`infrastructure/database/gorm/sqlite_write_gate.go`) for the whole batch. The consolidation
handler calls `FactExtractor.ExtractFacts` — a model call, seconds at best, with no time limit — inside
that batch. Every other writer in the process waits at the gate until the batch ends: a request's
event append, and the synchronous projection behind it. A projection that waits past
`EVENT_DISPATCH_TIMEOUT_SECONDS` is cut off and logged, and the read model is behind the event store
until the next write or a reproject
([A Synchronous Projection Runs Detached …]({% link decisions/synchronous-projection-detached-and-bounded.md %})).

## Options Evaluated

Copied from decision point 4 of the approved design record.

- **4A. Consolidation commits its checkpoint at-least-once, outside a long transaction (SQLite).** The
  group's batch opens no transaction around the handlers; the handler's fact writes take their own
  short transactions, and the checkpoint advance is one short write at the end. A crash between the
  two replays the episode, which the handler already skips when a fact records its source events.
  Postgres keeps the batch store. *Good:* the writer is never held across a model call; core-only, no
  pericarp tag. *Bad:* an episode replayed after a crash may call the model twice; this group's mode
  differs from every other group's.
- **4B. pericarp: a "prepare" phase outside the batch.** Read the batch, call a prepare hook (the
  model) before `Acquire`, then apply inside the transaction, discarding the preparation if the
  checkpoint moved. *Good:* generic for any slow subscriber. *Bad:* a pericarp feature, tag and bump,
  for one handler today.
- **4C. Measure and show it safe.** Batch size 1 for the group and a time limit on `ExtractFacts`
  below the dispatch timeout. *Good:* the smallest change. *Bad:* every write still stalls for up to
  one model call while one runs.

**Chosen: 4A**, with 4C's time limit kept as item 4 below.

## Decision

1. **A per-group checkpoint mode.** `SubscriberGroup.Checkpoint` is `CheckpointInBatch` (the zero value,
   every group's default — unchanged) or `CheckpointAtLeastOnce`. The Manager runs a
   `CheckpointAtLeastOnce` group on `AtLeastOnceCheckpointStore`
   (`infrastructure/database/gorm/at_least_once_checkpoint.go`) **on SQLite only**. On Postgres, which
   has no one-writer gate and whose row-locked store coordinates replicas, every group keeps the
   batch store.
2. **The at-least-once store opens no transaction around the handlers.** A handler's writes take their
   own short transactions through the gate; the checkpoint advance is one short conditional write at
   `Commit` (it fails if the checkpoint moved, so an operator reset wins). Savepoints are no-ops. It
   shares the `subscriber_checkpoints` table with pericarp's store, so position, lag and
   `worker checkpoint reset` read and move one row whichever store a group runs on. Batches for one
   subscriber are serialized in-process; one process per SQLite file is assumed, as it already is.
3. **Consolidation chooses `CheckpointAtLeastOnce`.** Its handler is idempotent on its own: it skips an
   episode a fact already records as `prov:wasDerivedFrom`. A batch replayed after a crash records no
   second fact.
4. **`ExtractFacts` has a time limit.** `LLMConfig.FactExtractionTimeout`
   (`CONSOLIDATION_EXTRACTION_TIMEOUT_SECONDS`, default 2 minutes — below the 5-minute dispatch
   timeout). A call that outruns it is abandoned (a call that ignores its context is not waited for),
   logged against the episode's resource, and fails the episode with `ErrFactExtractionTimeout`; the
   subscriber retries it and then parks it for `worker parked replay`, like any failing event.

No pericarp change.

## Consequences

- No healthy write waits at the gate behind a model call, so `EVENT_DISPATCH_TIMEOUT_SECONDS` goes back
  to bounding only a truly hung handler.
- The consolidation group's delivery is at-least-once, not exactly-once. The cost is a second model
  call for an episode whose model call answered but whose fact write never committed (a crash or a
  failed write in between). An episode whose fact did commit is skipped on replay without a model call.
- A failed handler attempt's earlier writes are not rolled back. Consolidation tolerates that: a
  superseded fact is invalidated before its successor is written, and the second attempt's
  invalidation is a no-op.
- A group that is not idempotent on its own must not choose `CheckpointAtLeastOnce`.
