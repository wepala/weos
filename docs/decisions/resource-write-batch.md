---
title: "ADR: A Batch of Resource Writes Shares One Transaction per Chunk, With Its Projections"
parent: Architecture Decision Records
layout: default
nav_order: 19
---

# ADR: A Batch of Resource Writes Shares One Transaction per Chunk, With Its Projections

**Status:** Accepted — Implemented
**Date:** 2026-12-05
**Work item:** wm-l8jtn8. The decision was approved in a downstream application's design record
(decision point 3, option 3A-revised). This record is core's copy of the part that changes core.

## Problem

A downstream application expands one record into many derived resources — several hundred leaf
resources for one user action — and writes each through `ResourceWriter`. Each write is a pipeline of
its own: an event append in one transaction, then the synchronous projection of its events, where the
resource row, each projection row and **each triple** commit in a transaction of their own. A leaf
resource with four references is about seven transactions.

Measured on a small shared-core host, such a write takes 0.17 s, 88–91% of it inside the synchronous
projection dispatch, and it is CPU-bound: moving the database to WAL cut the disk work per write five
to eight times and did not move the time. A fill of a few hundred resources then outlasts the wait of
the request that started it.

## What was measured before building

`application/batch_scope_bench_test.go` writes 500 child resources (four references each: six events
per write) and deletes them, on a file SQLite database opened the way the server opens it, through the
real resource service and the real synchronous handlers. It records CPU-seconds per resource
(user+sys). The numbers below are a development machine's; the host that matters is slower by a large
factor, so read the ratios, not the milliseconds.

| CPU ms per resource (mean of 3 runs, info logging) | one by one | batched (chunks of 100) | less |
|---|---|---|---|
| fill, synchronous projections only | 2.14 | 1.10 | 49% |
| delete, synchronous projections only | 1.55 | 0.56 | 64% |
| fill, with the background subscribers running | 4.76 | 2.30 | 52% |
| delete, with the background subscribers running | 3.74 | 1.52 | 59% |

The profile says where the difference is. One by one, 29–38% of the fill's CPU and 48–51% of the
delete's is spent in `COMMIT` — the WAL frame writes, the file locks and the sync of seven
transactions per resource. A batch makes one commit per chunk. What a batch does not remove is the
work per event: preparing and running each statement, building the resource graph, validating against
the schema, the dispatcher's goroutine per handler, and logging.

The background subscribers (display values, event references, the lexical index) cost about as much
CPU as the request path itself, and a batch halves that too, although it does not touch them: they wake
on every committed write and take a short batch with its own checkpoint commit, so a chunk that lands
100 writes at once lets them work in full batches.

A prototype that removed less than 40% of CPU-seconds per resource was the agreed point to stop. It
removed 50% and 63%; the implementation measures 49% and 64%.

## Options Evaluated

Copied from decision point 3 of the approved design record.

- **3A. A batch scope over the event appends only.** N writes share one store transaction for their
  event appends; each write still projects on its own. *Measured outcome:* the unit-of-work commit is
  at most ~10% of a write, so this saves about 10%. **Rejected.**
- **3A-revised. The batch scope covers the synchronous projection dispatch too.** The chunk's writes
  share one store transaction, the chunk's events are dispatched once, and the handlers' writes join
  the same transaction. **Chosen.**
- **3B. Write fewer resources** (one resource for many occurrences). No framework change, and a
  redesign of every reader of those resources for a speed problem. Rejected.
- **3C. Write concurrently.** SQLite has one writer, and the bottleneck is CPU, which concurrency only
  contends for. Rejected.

## Decision

1. **`ResourceBatchWriter`, an optional capability of `ResourceWriter`.**
   `WriteBatch(ctx, n, write, opts...)` calls `write` for items `0..n-1` in order, in chunks
   (`DefaultBatchChunkSize` = 100, or `WithBatchChunkSize`). The resource service implements it, and so
   does the writer a behavior is handed (`BehaviorServices.Writer`). The package function
   `application.WriteBatch(ctx, writer, …)` is what a preset calls: it uses the capability when the
   writer offers it and writes one by one when it does not, and `BatchResult.Batched` says which.
2. **One store transaction per chunk** (`repositories.WriteTransactor`, implemented in
   `infrastructure/database/gorm`). It is begun on the shared `*gorm.DB` and attached to the context
   with pericarp's `subscriptions.ContextWithTx` (v1.0.1). Every write in the chunk still runs the whole
   pipeline — type lookup, access check, Before hooks, schema validation, graph and triple extraction —
   and commits its own unit of work, **with no dispatcher**: the append joins the chunk's transaction
   and the events are recorded for the chunk.
3. **One dispatch pass per chunk.** When the chunk's last item is written, its events are dispatched in
   append order to the same synchronous handlers a single write uses, under the chunk's context, so
   the resource row, the projection rows and the triples join the transaction through the `writeDB`
   seam. `TripleRepository` gains that seam; it wrote on the pooled handle before, which on SQLite
   would wait for the chunk's own lock. Then one commit.
4. **The handler that reads its transaction back is answered by the chunk.** `Resource.Published`
   builds the row from the events of the write's transaction, read from the event store. A store read
   does not see uncommitted appends, so inside a chunk the handler takes them from the chunk, in the
   shape the store returns them (payloads through the same JSON round trip). The row it writes is
   byte-for-byte what a single write produces.
5. **A chunk is all or nothing; a batch is not.** A failed write, Before hook, validation, projection
   handler or commit rolls back the whole chunk — events, resource rows, projection rows, triples. No
   background subscriber sees an event of a rolled-back chunk, because it was never committed. Earlier
   chunks stay committed. The error is a `*BatchError` naming the chunk, its item range, the item, and
   how many items are written. One by one, a failed projection is logged and the write stands; in a
   batch it fails the chunk, on purpose.
6. **After hooks run after the commit.** A chunk's `AfterCreate` / `AfterUpdate` / `AfterDelete` hooks
   run once the chunk has committed, in write order, under a context without the transaction. They
   never run for a rolled-back write, and they can read the row they follow.
7. **Subscribers are woken once per chunk.** Inside a chunk the appends go underneath the notifying
   event store, which would wake the subscribers at every append for events they cannot see yet; the
   transactor wakes them after the commit.
8. **Where the store cannot batch, the same call writes one by one.** That is so when the service has
   no transactor, on an in-memory SQLite database and on a SQLite file that is not in WAL mode (there a
   read on another connection can wait for the chunk's own write lock), on a database handle opened
   with `PrepareStmt` (pericarp would not join its transaction, so a rolled-back chunk would leave its
   events behind), and when the context already carries a transaction — a subscriber's batch, or an
   enclosing chunk, which the writes then join.

## Consequences

- **A read inside a batch does not see the batch's own writes.** Reads do not join the chunk's
  transaction, and the read models of the chunk's writes do not exist until its dispatch pass. Only
  *leaf* writes may join a batch: writes whose behaviors and projection read nothing the same chunk
  writes. A resource is written at most once per batch; a reference to a resource the same chunk
  creates gets no display value; a Before hook that checks uniqueness against its own type's rows does
  not see the chunk's earlier items. The API documentation states this; core cannot enforce it.
- **SQLite: the chunk holds the one writer.** It goes through the write gate once and holds it until
  its commit, so other writers queue between chunks and none sees "database is locked"; readers are
  not blocked (WAL). The chunk size is the bound on that wait. The transaction is immediate because
  core's DSN sets `_txlock=immediate`, and pericarp joins it because core opens its handle without
  `PrepareStmt` and hands the same handle to the event store — a `PrepareStmt` session would not be
  joined.
- **PostgreSQL** is correct by construction and not what this is for: a failed statement aborts the
  chunk's transaction, which is the outcome a chunk wants anyway. pericarp's notes on a grouped write
  apply. Each write's append is one subtransaction, and past 64 in one transaction PostgreSQL's
  per-session subtransaction cache overflows, which slows other sessions' snapshots; a default chunk of
  100 writes is already past that mark, inside pericarp's guidance of a few hundred appends per
  transaction. An open transaction also holds back every subscriber's feed until it ends. So on
  PostgreSQL keep chunks at the default or below it, never in the thousands.
- **One writer per event type.** The dispatcher runs one event's handlers in parallel, and the
  transaction takes one writer at a time. The chunk dispatches one event at a time; that is safe while
  no more than one synchronous handler of an event type writes to the database, which holds for the
  handlers core registers.
- **A triple write joins any transaction on the context**, not only a chunk's. A subscriber handler
  that writes a triple inside its batch now commits or rolls it back with the batch, as its resource
  rows already did.
- **An entity returned by a write of a failed chunk is spent** — its events were cleared when it was
  appended, and the append was rolled back. Load it again before another write.
- The measurement stays in the tree (`WEOS_BATCH_BENCH=1`), and the comparison of the two paths' end
  state runs as an ordinary test.
- The gain on the small host is predicted by CPU-seconds, not yet measured there.
