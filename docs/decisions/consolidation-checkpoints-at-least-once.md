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
   `Commit` (it fails if the checkpoint row was written since `Acquire`, so an operator reset wins — even
   a reset to the very position the batch acquired: the row's `updated_at`, which every reset and every
   commit sets, is the revision `Commit` compares, read and updated in one transaction). Savepoints are no-ops. It
   shares the `subscriber_checkpoints` table with pericarp's store, so position, lag and
   `worker checkpoint reset` read and move one row whichever store a group runs on. Batches for one
   subscriber are serialized in-process; one process per SQLite file is assumed, as it already is.
3. **Consolidation chooses `CheckpointAtLeastOnce`, and makes an episode resumable.** Without the
   batch transaction an episode's writes (several facts, and the invalidation of a fact one of them
   supersedes) commit one at a time, and core cannot give the resource service one shared transaction
   for them: pericarp's ambient-transaction key is unexported, and only a subscriber batch or a parked
   replay can attach one. So instead of atomic, an episode is made resumable:
   - The model's answer becomes a plan, recorded in a small journal
     (`repositories.ConsolidationJournal`, table `consolidation_pending_episodes`) just before the
     first write. A retry or a replay that finds a plan finishes it from the journal, **without a
     second model call**.
   - Each planned fact is marked written on the recorded plan as soon as its write returns
     (`ConsolidationJournal.Advance`), and a resumed plan skips a marked fact without reading the read
     model, which can lag a committed write (a projection dispatch failure does not fail the commit).
     An unmarked fact is written only if no fact with its statement already derives from the episode
     (`prov:wasDerivedFrom`), read fresh just before the write — the fallback for a write that committed
     in the instant before its mark.
   - The fact a planned fact supersedes is read fresh just before it is invalidated, and invalidated
     from that fresh state; if it changed while the model was answering, it is left alone and the new
     fact is recorded without a revision link (logged).
   - Just before the plan is recorded, the episode is re-checked against a fresh read; if another writer
     consolidated it meanwhile (a second process on the same file, which the at-least-once batch does
     not exclude), this answer is discarded. The journal's insert-if-absent makes two writers of one
     episode follow one plan.
   - After the last write the plan's text is dropped and the row stays as a **completion marker**
     (`ConsolidationJournal.Complete`), carrying the episode's feed position. A replay that finds the
     marker skips the episode without a model call and without reading the read model — so an episode
     whose facts committed but whose projection did not land is not written again when the checkpoint
     advance after it fails or the process stops. The marker is removed (`ConsolidationJournal.Collect`)
     once the group's checkpoint is durably at or past its position: each completed episode first
     collects the markers the last committed checkpoint has passed and only then writes its own, so
     its own marker is never collected with them — not even on a parked replay, whose episode the
     checkpoint has already passed. After that, an episode whose facts exist is complete (`prov:wasDerivedFrom`) and a
     replay skips it without a model call.
   - When the context carries a subscriber batch transaction — on Postgres, where the group keeps the
     batch store — every journal call joins it (`subscriptions.TxFromContext`, as
     `ResourceRepository.writeDB` does). A failed attempt's savepoint rollback then undoes its plan and
     its marks with its fact writes, so the retry never skips a fact whose write was rolled back.

   The journal is subscriber bookkeeping, like the checkpoint and parked-event tables, not entity state
   (Article I): the facts themselves go through the resource service. A plan holds statements
   distilled from a person's notes, so account erasure deletes the account's rows — plans in flight and
   completion markers alike — with the account's resources, by `resource_id`.
4. **`ExtractFacts` has a time limit.** `LLMConfig.FactExtractionTimeout`
   (`CONSOLIDATION_EXTRACTION_TIMEOUT_SECONDS`, default 2 minutes — below the 5-minute dispatch
   timeout). A call that outruns it is abandoned (a call that ignores its context is not waited for),
   logged against the episode's resource, and fails the episode with `ErrFactExtractionTimeout`; the
   subscriber retries it and then parks it for `worker parked replay`, like any failing event. A
   `CONSOLIDATION_EXTRACTION_TIMEOUT_SECONDS` value that is not a positive whole number of seconds is
   ignored and named in one WARN at boot with the limit applied. The limit applies on Postgres too,
   where no writer is held; a model call past 2 minutes is treated as hung there as well. Abandoned
   calls are bounded: the group holds at most `maxOutstandingExtractions` (4) calls outstanding, a slot
   freed only when the extractor actually returns. At capacity an attempt is refused at once with
   `ErrFactExtractionBusy` (which wraps `ErrFactExtractionTimeout`) and the extractor is not called; it
   is a handler error, so the subscriber retries the episode and then parks it, never skips it.
5. **Parked episodes are reported, not replayed automatically.** At every worker start the group logs
   one WARN with how many notes are parked and how many of them timed out, and the replay command. They
   are not replayed unasked: each already failed every retry, and replaying at every boot would spend a
   full time limit per note to fail the same way while the model is slow or down. Any other group with
   parked events gets a generic WARN with its count.
6. **`worker parked replay` runs outside a transaction for this group.** pericarp's
   `GormParkingLot.Replay` runs the handler inside one write transaction with the row delete, which on
   SQLite would hold the writer for the whole model call. An at-least-once group on SQLite gets
   `AtLeastOnceParkingLot` (`infrastructure/database/gorm/at_least_once_parking.go`): pericarp's Park and
   List, and a Replay that runs the handler with no transaction around it and then deletes the row in one
   short statement. A failed replay leaves the row parked.

No pericarp change.

## Consequences

- No healthy write waits at the gate behind a model call, so `EVENT_DISPATCH_TIMEOUT_SECONDS` goes back
  to bounding only a truly hung handler.
- The consolidation group's delivery is at-least-once, not exactly-once. What that costs now: the model
  is asked a second time for an episode only when the process dies after the model answered and
  before the plan was recorded. An episode cut anywhere after that — between two fact writes, or
  between an invalidation and its successor — is finished from its plan on the retry or the replay,
  with no fact lost, none written twice, and no second model call. A complete episode is skipped on
  replay without a model call.
- On SQLite a failed handler attempt's earlier writes are not rolled back; the plan is what makes the
  next attempt finish them instead of skipping them. On Postgres they are rolled back with the attempt's
  plan and marks, so the retry starts the episode over and asks the model again — as it did before this
  decision, when the model call already ran inside the batch transaction there.
- A complete episode's marker outlives its plan until the checkpoint passes it. The marker holds no
  statement, only the episode key, the resource ID and the feed position. A marker is collected only
  when a later episode completes, so the last one stays until the next; erasure removes it with the
  account either way.
- A parked episode replayed with `worker parked replay` sits behind the checkpoint already, so its
  marker survives the replay and is collected by the next completed episode. A replay whose parked-row
  delete fails and is run again only after that falls back to the `prov:wasDerivedFrom` check against
  the read model.
- An extractor that ignores its context and never returns holds its slot forever. Once every slot is
  held, consolidation refuses every episode, and they are parked until the process restarts or the
  calls return; memory and goroutines stay bounded instead of growing with each attempt.
- On SQLite the batch no longer holds the writer through the model call, so an account can now be
  erased while one of its notes is in a model call (on Postgres, where the batch never blocked an
  erasure, this was already so). The drain waits for a group this process runs, but not for one whose
  checkpoint row another process has left unwritten past `ACCOUNT_ERASURE_DRAIN_STALE_AFTER_SECONDS` (10 minutes), and not under the
  operator's skip-drain. So the policy reads the episode back from the event store before it records
  the plan, before each fact write and before the completion marker: when the note's events are gone
  (erasure deletes them) or its account's erasure has begun (`AccountErasureLocks`), the episode is
  dropped — nothing more is written, its journal row is removed (`ConsolidationJournal.Discard`), and
  the handler succeeds. The event store is read, not the read model: a projection can lag the commit
  the episode came from and would make a live note look gone. The same holds for
  a parked replay. What is left is the moment between one read-back and the write after it; a fact
  written in it is not removed, and the plan is discarded at the next read-back.
- Facts carry no account today: consolidation writes them without an identity, so a fact distilled from
  a note survives that note's account erasure whenever it was written. That predates this decision and is
  tracked separately.
- Account erasure deletes journal rows by every aggregate it erases, not only by the resource rows it
  finds, so a plan for a note whose projection row is already gone goes with that note's events.
- A fact is written twice only if the process dies between its commit and its mark on the plan AND its
  projection did not land; closing that needs a caller-chosen resource ID on create, which the resource
  service does not take today.
- The invalidation of a superseded fact is a full-replace update from a read taken just before it; an
  edit that commits between that read and the update is overwritten. Closing that needs an expected
  version on the update command.
- Two processes on one SQLite file are still outside the design: the fresh re-check and the shared
  plan narrow the window for a duplicate fact to the moment between one writer's fresh read and its
  write, but do not close it.
- A group that is not idempotent on its own must not choose `CheckpointAtLeastOnce`.
