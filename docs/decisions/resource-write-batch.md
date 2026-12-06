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
   would wait for the chunk's own lock. Then one commit. The dispatch timeout
   (`EVENT_DISPATCH_TIMEOUT_SECONDS`) stays what it is documented to be, the bound on **one** event's
   projection: the pass applies it to each event in turn, never to the chunk as a whole. A handler cut
   off by it fails the chunk. So does an event whose handlers return after the bound has passed,
   whatever they return: the dispatcher waits for a handler that ignores its context, the pass checks
   the bound again once the handlers are back, and a chunk never commits on an event that outlasted it.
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
   batch it fails the chunk, on purpose. A process that dies in the middle of a batch returns no error
   at all: the chunks it had committed stay, the open one is rolled back by the database, and the
   caller must be able to find out later how far it got.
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
   events behind), on a handle whose connection pool allows one connection, and when the context is
   already inside a chunk, which the writes then join. The transactor's provider logs one line at boot
   saying whether batches are available on the configured database, and why.

   **A pool of one connection gets no chunk.** A chunk holds one connection from its begin to its
   commit, and reads do not join it (point 4 and Consequences): each write's type lookup asks the pool
   for another connection. On a pool whose limit is one, that read waits for the connection its own
   chunk holds — until the context ends, and without end under a context that has no deadline. A test
   on a WAL file with the pool set to one connection showed the first item's type lookup wait out its
   whole 20-second deadline and the chunk roll back. The pool's limit can be set at any time, so the
   transactor reads it each time it is asked (`Available`), at the start of every `WriteBatch` call,
   not once at boot: a pool narrowed later gets one-by-one writes, and the boot line is the answer at
   boot only. Core's own provider sets the pool to 10 connections on SQLite and 100 on PostgreSQL, so
   this fallback is for a handle an assembly opened or resized itself. The check is for a limit of one
   only. On SQLite that is enough: the write gate lets one chunk run at a time, and a writer queued at
   the gate holds no connection. On PostgreSQL nothing limits how many chunks are open at once, and
   this decision does not size the pool against them.

   **A transaction that is not a chunk's is refused.** A context that carries a store transaction with
   no chunk — a subscriber's batch, or one a caller attached — gets `ErrWriteBatchInTransaction` from
   `WriteBatch` before the item function is called, through any writer. A write under such a context
   joins the transaction, but only a chunk answers for its own uncommitted events (point 4): the
   `Resource.Published` handler reads them on another connection, finds none and writes no row, and the
   After hook runs before the commit. The first version of this decision listed that context among the
   one-by-one cases; a test showed three creates leave 18 events and no resource row. A single
   `Create`, `Update` or `Delete` under such a context takes the same path as before this decision and
   has the same fault; this decision does not change it.
9. **A stale read row is repaired after the chunk, not inside it.** An `Update` or `Delete` whose own
   commit conflicts may have loaded a row a lost projection left behind the event store; one by one,
   the service reprojects that resource (the stale-row heal) and the caller's retry — or, for a
   delete, the service's own restart — succeeds. A heal made inside a chunk would join the chunk's
   transaction and be rolled back with the failed item, so the row would stay stale on every retry.
   Inside a chunk the write therefore returns the conflict and claims no repair; once the chunk's
   transaction has ended, the service heals the resource in a transaction of its own, and the
   `*BatchError` lists it in `Repaired` only when a repair was made and committed. A retry of the batch
   then succeeds. So in a batch a delete of a stale row takes one retry by the caller, where one by one
   it takes none.
10. **A synchronous handler's effect outside the database waits for the commit.** Inside a chunk the
    handlers run before the commit. A handler that drops a cache or marks an in-memory registry dirty
    there does it for writes nobody can read yet: a reader that refills the cache before the commit
    keeps the old state for good, which cannot happen one by one, where an event is dispatched after
    its commit. Such an effect goes through `application.AfterWriteCommit(ctx, fn)`: it runs at once
    outside a chunk, after the commit inside one, and never for a chunk that rolls back. Core's one
    such handler, the agent-skill registry's dirty flag, uses it.
11. **A store may cap the chunk.** A transactor that implements `repositories.WriteGroupLimiter` keeps
    every chunk at or below its limit, whatever chunk size the caller asked for. The PostgreSQL
    transactor's limit is 64 writes (see Consequences).

## Consequences

- **A read inside a batch does not see the batch's own writes.** Reads do not join the chunk's
  transaction, and the read models of the chunk's writes do not exist until its dispatch pass. Only
  *leaf* writes may join a batch: writes whose behaviors and projection read nothing the same chunk
  writes. A resource is written at most once per batch; a reference to a resource the same chunk
  creates gets no display value; a Before hook that checks uniqueness against its own type's rows does
  not see the chunk's earlier items. The API documentation states this; core cannot enforce it.
- **SQLite: the chunk holds the one writer.** It goes through the write gate once and holds it until
  its commit, so other writers in the same process queue between chunks and none sees "database is
  locked"; readers are not blocked (WAL). The transaction is immediate because core's DSN sets
  `_txlock=immediate`, and pericarp joins it because core opens its handle without `PrepareStmt` and
  hands the same handle to the event store — a `PrepareStmt` session would not be joined.
- **The chunk size limits that wait; it does not bound it in time.** The writer is held for the whole
  chunk: every item's type lookup, Before hooks, schema validation and append, and then the dispatch
  pass. Only the dispatch pass has a time bound, and that bound is per event; it stops a handler that
  honors its context, and a handler that does not holds the writer until it returns (its event then
  fails the chunk). The item phase has none:
  a Before hook that is slow — one that calls a network service, say — holds the writer for its
  duration times the chunk size, and the caller of the batch does not choose the hooks, the resource
  type does. Each chunk logs one line (`write batch chunk committed`, or `rolled back` at warn) with
  its item count, event count and duration, so a long hold is visible. Where chunks run long, pass a
  smaller `WithBatchChunkSize`.
- **A second process on the same SQLite file does not queue; it times out.** The write gate is inside
  one process. Another process that writes to the file — a second server, a CLI command — waits on
  SQLite's own lock for `busy_timeout`, which core sets to 15 seconds, and then fails with "database
  is locked" if the chunk is still open. A chunk must stay well under that where two processes share
  a file: on a slow host, lower `WithBatchChunkSize`.
- **A write inside a chunk must use the chunk's transaction.** This holds for a Before hook and for a
  synchronous handler alike, not only for the item function. Core's resource, projection and triple
  writes go through a `writeDB(ctx)` seam, which takes the transaction on the context; its
  resource-type repository has no such seam, so a hook that saves a resource type cannot run inside a
  chunk. Code that opens a transaction of its own on the shared handle — `db.Transaction(...)`, or a
  write that ignores the context's transaction — asks for the writer its own chunk is holding. Under the chunk's context it waits the
  15-second busy timeout against its own chunk and then fails; under a context without the
  transaction it waits at the write gate until the chunk ends, which the chunk cannot do while it
  waits for the hook. Take the handle from `subscriptions.TxFromContext(ctx)` when it is not nil.
- **A synchronous handler must not write a resource through the resource service.** Inside a chunk
  that write's events would be appended after the dispatch pass had started and nothing would project
  them. The pass detects it and fails the chunk.
- **PostgreSQL is capped at 64 writes per chunk, and has never been run.** Each write's append runs in
  a savepoint — a subtransaction — and past 64 subtransactions in one transaction PostgreSQL's
  per-session subtransaction cache overflows, which slows other sessions' snapshots. The default chunk
  is 100, so on a PostgreSQL DSN the transactor caps a chunk at 64 items
  (`PostgresMaxGroupWrites`); a smaller `WithBatchChunkSize` is kept. The cap counts items: an item
  function that makes several writes makes several subtransactions and should ask for a smaller chunk.
  An open transaction also holds back every subscriber's feed until it ends. **All of this is from
  reading the code and PostgreSQL's documentation.** The PostgreSQL batch path has not been executed
  by any test run, on a development machine or in CI: `TestWriteBatch_Postgres` skips unless
  `TEST_POSTGRES_DSN` is set, and CI does not set it. What is expected — a failed statement aborts
  the chunk's transaction, which is the outcome a chunk wants anyway — is unverified. Run that test
  against a PostgreSQL server before relying on batches there.
- **One writer per event type.** The dispatcher runs one event's handlers in parallel, and the
  transaction takes one writer at a time. The chunk dispatches one event at a time; that is safe while
  no more than one synchronous handler of an event type writes to the database, which holds for the
  handlers core registers.
- **The transactor and the event store must share one database handle.** The transactor cannot check
  it. Core's wiring gives both the one shared handle; an assembly that builds the event store on
  another handle gets appends that commit outside the chunk.
- **A triple write joins any transaction on the context**, not only a chunk's. A subscriber handler
  that writes a triple inside its batch now commits or rolls it back with the batch, as its resource
  rows already did.
- **An entity returned by a write of a failed chunk is spent** — its events were cleared when it was
  appended, and the append was rolled back. Load it again before another write.
- The measurement stays in the tree (`WEOS_BATCH_BENCH=1`), and the comparison of the two paths' end
  state runs as an ordinary test (its two server-assembly variants are skipped under `go test -short`;
  CI does not pass `-short`).
- The gain on the small host is predicted by CPU-seconds, not yet measured there.
