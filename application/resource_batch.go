// Copyright (C) 2026 Wepala, LLC
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/wepala/weos/v3/domain/repositories"

	esapp "github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
)

// DefaultBatchChunkSize is how many items of a batch share one store
// transaction unless WithBatchChunkSize says otherwise. A chunk holds the
// store's writer for its whole length — on SQLite that is the one writer of
// the database — so it is kept short: every other write waits for it. A store
// with a limit of its own lowers it (repositories.WriteGroupLimiter: 64 on
// PostgreSQL).
const DefaultBatchChunkSize = 100

// BatchItemFunc writes one item of a batch. It is called once per item, in
// order, with the item's index (0-based). It makes the item's writes through w
// under ctx — usually one Create, Update or Delete — and returns the first
// error, which fails the batch.
//
// Inside a batched chunk ctx carries the chunk's transaction. Make the writes
// under THAT ctx, on the calling goroutine only, and do not keep it: it is
// dead once the chunk ends. A write made under another context does not join
// the chunk, and on SQLite it waits for the chunk's own write lock, which the
// chunk cannot release to it.
type BatchItemFunc func(ctx context.Context, w ResourceWriter, item int) error

// BatchOption tunes one WriteBatch call.
type BatchOption func(*batchOptions)

type batchOptions struct {
	chunkSize int
}

// WithBatchChunkSize sets how many items share one store transaction. A size
// below one keeps DefaultBatchChunkSize. A size above the store's own limit,
// where it has one, is lowered to that limit.
func WithBatchChunkSize(size int) BatchOption {
	return func(o *batchOptions) {
		if size >= 1 {
			o.chunkSize = size
		}
	}
}

// BatchResult says what a WriteBatch call wrote. It is meaningful on an error
// too: Written items are committed and stay committed.
type BatchResult struct {
	// Written is the number of items whose writes are committed: items
	// 0..Written-1.
	Written int
	// Chunks is the number of store transactions committed. It is 0 when the
	// items were written one by one.
	Chunks int
	// Batched reports that the items were written in chunks, each in one
	// store transaction together with its synchronous projections. When it is
	// false the items were written one by one, each write committing and
	// projecting on its own, exactly as a plain ResourceWriter call does.
	Batched bool
}

// BatchError is the error of a failed WriteBatch. It says where the batch
// stopped; Err (reachable through errors.Is and errors.As) says why.
type BatchError struct {
	// Chunk is the 0-based chunk that failed. Written one by one, every item
	// is a chunk of its own, so Chunk equals Item.
	Chunk int
	// First and Last are the first and last item of that chunk.
	First, Last int
	// Item is the item that failed: the one whose write returned the error,
	// or the one whose event could not be projected — a handler failed on it,
	// or it could not be encoded. It is -1 when no single item failed — the
	// chunk's transaction could not begin or commit.
	Item int
	// Committed is the number of items written and committed before the
	// failure: items 0..Committed-1. Nothing after them is written when
	// Batched is true.
	Committed int
	// Batched reports that the failed chunk ran in one store transaction and
	// was rolled back whole: no event, resource row, projection row or triple
	// of items First..Last exists. When it is false the items were written
	// one by one, and an item that makes several writes may have committed
	// some of them before it failed.
	Batched bool
	// Repaired lists the resources whose write conflicted in the failed chunk
	// because their read row was behind the event store, and whose row was
	// repaired AFTER the chunk rolled back, in a transaction of its own: the
	// repair is committed. A retry of the batch then loads the repaired row.
	// It is empty when the items were written one by one: there the write
	// itself repairs the row, and Err says so.
	Repaired []string
	// Err is the cause.
	Err error
}

func (e *BatchError) Error() string {
	where := fmt.Sprintf("at item %d", e.Item)
	if e.Item < 0 {
		where = "beginning or committing its transaction"
	}
	if !e.Batched {
		return fmt.Sprintf("batch write failed %s, written one by one: %v; items before %d are written",
			where, e.Err, e.Committed)
	}
	msg := fmt.Sprintf("batch write failed in chunk %d (items %d to %d) %s: %v; "+
		"the chunk was rolled back and items before %d are written",
		e.Chunk, e.First, e.Last, where, e.Err, e.Committed)
	if len(e.Repaired) > 0 {
		msg += fmt.Sprintf("; after the rollback the read row of %s, which was behind the event store, "+
			"was repaired: retry from item %d", strings.Join(e.Repaired, ", "), e.Committed)
	}
	return msg
}

func (e *BatchError) Unwrap() error { return e.Err }

// ResourceBatchWriter is an OPTIONAL capability of a ResourceWriter: writing
// many resources as a batch. The writer handed to a behavior
// (BehaviorServices.Writer) offers it, and so does the ResourceService. Use
// the WriteBatch function rather than asserting for the interface yourself:
// it writes one by one through a writer that does not offer it.
//
// # What a batch is
//
// WriteBatch calls write for items 0..n-1 in order, in chunks
// (DefaultBatchChunkSize items, or WithBatchChunkSize). Each chunk runs in ONE
// store transaction:
//
//   - every write still goes through the whole resource pipeline — type
//     lookup, access check, Before hooks, schema validation, graph and triple
//     extraction — and records its own events, in its own unit of work;
//   - the event appends join the chunk's transaction instead of committing
//     one by one;
//   - when the chunk's last item is written, the chunk's events are dispatched
//     once, in the order they were appended, to the synchronous projection
//     handlers, whose writes (the resource row, its projection rows, its
//     triples) join the same transaction;
//   - then the transaction commits, once, and only then do the chunk's After
//     hooks run, in write order, outside the transaction.
//
// So a batch leaves exactly what the same writes leave one by one — the same
// events in the same order, the same rows, the same hook calls — for far fewer
// transactions.
//
// # A chunk is all or nothing
//
// If anything in a chunk fails — a write, a Before hook, schema validation, a
// projection handler, the commit — the whole chunk is rolled back: its
// events, resource rows, projection rows and triples. None of those rows was
// ever visible to another connection, so a background subscriber never sees
// an event of a rolled-back chunk, and no After hook runs for it. Chunks that
// committed earlier STAY committed: WriteBatch is atomic per chunk, not per
// batch. The error is a *BatchError naming the chunk and the item, and
// BatchResult.Written says how many items are written; the caller decides
// whether to retry the rest or take the written ones back.
//
// A process that dies inside a batch returns no error to anyone: the chunks
// it committed stay, and the open one is rolled back by the database. A
// caller that must finish the batch later has to be able to tell what is
// written — skip those items on the retry, or make writes that are safe to
// repeat.
//
// This differs from a single write on purpose. One by one, a projection
// handler that fails is logged and the write stands, with its read model
// behind. In a batch it fails the chunk.
//
// An entity a failed chunk's writes returned is spent: its events were
// cleared when it was appended, and the append was rolled back. Load it again
// before another write.
//
// # A stale read row
//
// An Update or a Delete whose own commit conflicts may have loaded a read row
// that a lost projection left behind the event store. One by one the service
// repairs that row as part of the write (resource_heal.go). Inside a chunk it
// cannot: the repair would join the chunk's transaction and be rolled back
// with the failed item. So the write returns the conflict — errors.Is(err,
// domain.ErrConcurrencyConflict) holds — the chunk rolls back, and THEN the
// row is repaired, in a transaction of its own. BatchError.Repaired lists the
// resources repaired that way; build the batch again from the repaired rows
// and retry it. A conflict on a row that was not stale — another writer, or a
// second write to one resource in the chunk — repairs nothing and lists
// nothing.
//
// # A read inside a batch does not see the batch's own writes
//
// Reads — the repositories on BehaviorServices, ResourceService queries, the
// event store — do not join the chunk's transaction. Until the chunk commits
// they see the database as it was before the chunk began, and the read models
// of the chunk's writes do not exist yet. Therefore only LEAF writes may join
// a batch: writes whose behaviors, and whose projection, read nothing the same
// chunk writes. In particular:
//
//   - write a resource at most once per batch (a second write would load the
//     row from before the first, and fail);
//   - do not reference, from one item, a resource another item of the same
//     chunk creates if a hook or a reference display value needs to read it;
//   - a Before hook that reads its own type's rows to enforce uniqueness does
//     not see the chunk's earlier items.
//
// A batch that cannot keep to this must write one by one.
//
// # Concurrency
//
// A batch is written from one goroutine: write must make its writes on the
// goroutine it is called on. The chunk's projection handlers run one event at
// a time. No more than one synchronous handler of an event type may write to
// the database; the handlers this module registers keep to that.
//
// On SQLite a chunk goes through the write gate once and holds the database's
// one writer until it commits: through every item's Before hooks, validation
// and append, and then through the dispatch pass. Other writers of the same
// process queue between chunks, and readers are not blocked. Only the dispatch
// pass is bounded in time, by the dispatch timeout applied to each event in
// turn: an event whose handlers have not returned within it fails the chunk,
// and a handler that ignores its ctx is waited for first. The item phase has
// no bound, so a slow Before hook holds the writer for its duration times the
// chunk size. Another PROCESS writing to the same
// file does not queue at the gate: it waits SQLite's busy timeout (15 s as
// this module opens the file) and fails if the chunk is still open. Each
// chunk logs its size and duration; where chunks run long, lower the chunk
// size.
//
// Every write made inside a chunk must use the chunk's transaction — a Before
// hook's and a synchronous handler's too. The resource service and the
// resource, projection and triple repositories do, given the chunk's ctx. A
// write that opens a transaction of its own on the shared handle waits for
// the lock its own chunk holds: under the chunk's ctx until the busy timeout,
// then it fails.
//
// # Synchronous handlers
//
// One by one a synchronous handler runs after its event's commit. Inside a
// chunk it runs before the commit, and the chunk may still roll back. A
// handler's effect outside the database — a cache dropped, a registry marked
// dirty — must go through AfterWriteCommit, which holds it until the chunk
// has committed. A handler must not write a resource through the resource
// service: inside a chunk nothing would project that write's events, and the
// chunk is failed.
//
// # When the store cannot batch
//
// WriteBatch then writes one by one and says so (BatchResult.Batched is
// false): when the service has no repositories.WriteTransactor, when the
// store reports it cannot group writes (an in-memory SQLite database, a SQLite
// file that is not in WAL mode, a handle opened with PrepareStmt, a
// connection pool that allows one connection), and when ctx is already inside
// a WriteBatch chunk: the writes then join that chunk, and commit or roll back
// with it.
//
// A chunk holds one database connection until it commits, and every write in
// it reads through the pool beside it — its type lookup is the first read.
// On a pool of one connection that read would wait for the chunk's own
// connection for as long as ctx lives, so such a pool gets no chunk. The
// store is asked at the start of every WriteBatch call.
//
// # A transaction that is not a chunk's
//
// WriteBatch refuses a ctx that carries a store transaction which is not a
// WriteBatch chunk's — a subscriber's batch, or one a caller attached with
// subscriptions.ContextWithTx. It returns ErrWriteBatchInTransaction before
// the item function is called, through any writer, and writes nothing. A
// write made under such a context joins the transaction, but nothing answers
// for its uncommitted events the way a chunk does: the Resource.Published
// handler reads them on another connection, finds none and writes no resource
// row, and the After hook runs before the transaction commits. Call WriteBatch
// under a context without that transaction.
//
// The refusal is WriteBatch's alone. A single Create, Update or Delete under
// such a context is what it was before batches existed, and has that fault:
// do not make one there either.
//
// On PostgreSQL a chunk is capped at 64 items, and a failed statement is
// expected to abort the chunk's transaction, which is the same outcome: the
// chunk rolls back. No test run has executed a batch on PostgreSQL.
type ResourceBatchWriter interface {
	WriteBatch(ctx context.Context, n int, write BatchItemFunc, opts ...BatchOption) (BatchResult, error)
}

// WriteBatch writes n items through w as a batch when w offers
// ResourceBatchWriter, and one by one when it does not, so a caller needs no
// second code path: see ResourceBatchWriter for what a batch is and what may
// join one. The result says which of the two happened.
func WriteBatch(
	ctx context.Context, w ResourceWriter, n int, write BatchItemFunc, opts ...BatchOption,
) (BatchResult, error) {
	if isNilInterface(w) {
		return BatchResult{}, errors.New("WriteBatch: nil ResourceWriter")
	}
	if err := validateBatchCall(ctx, n, write); err != nil {
		return BatchResult{}, err
	}
	if batcher, ok := w.(ResourceBatchWriter); ok {
		return batcher.WriteBatch(ctx, n, write, opts...)
	}
	return writeOneByOne(ctx, w, n, write)
}

// ErrWriteBatchInTransaction is returned by WriteBatch when ctx carries a
// store transaction that is not a WriteBatch chunk's. Nothing is written. See
// "A transaction that is not a chunk's" on ResourceBatchWriter.
var ErrWriteBatchInTransaction = errors.New(
	"WriteBatch: the context carries a store transaction that is not a WriteBatch chunk's " +
		"(a subscriber's batch, or one the caller attached); a resource write under it " +
		"would commit its events with no resource row and run its After hooks before the commit; " +
		"call WriteBatch under a context without that transaction")

func validateBatchCall(ctx context.Context, n int, write BatchItemFunc) error {
	if write == nil {
		return errors.New("WriteBatch: nil item function")
	}
	if n < 0 {
		return fmt.Errorf("WriteBatch: negative item count %d", n)
	}
	// A chunk's ctx carries the chunk beside its transaction, and a batch made
	// under it joins that chunk. A transaction with no chunk is somebody
	// else's: refuse it here, before anything is written.
	if writeBatchFrom(ctx) == nil && subscriptions.TxFromContext(ctx) != nil {
		return ErrWriteBatchInTransaction
	}
	return nil
}

// writeOneByOne is a batch with no batch capability: each item is written on
// its own through w.
func writeOneByOne(ctx context.Context, w ResourceWriter, n int, write BatchItemFunc) (BatchResult, error) {
	for i := range n {
		if err := write(ctx, w, i); err != nil {
			return BatchResult{Written: i},
				&BatchError{Chunk: i, First: i, Last: i, Item: i, Committed: i, Err: err}
		}
	}
	return BatchResult{Written: n}, nil
}

// WriteBatch forwards to the wired ResourceService when it offers batches,
// and writes one by one through it when it does not.
func (l *lazyResourceWriter) WriteBatch(
	ctx context.Context, n int, write BatchItemFunc, opts ...BatchOption,
) (BatchResult, error) {
	svc, err := l.target("WriteBatch")
	if err != nil {
		return BatchResult{}, err
	}
	return WriteBatch(ctx, svc, n, write, opts...)
}

var (
	_ ResourceBatchWriter = (*lazyResourceWriter)(nil)
	_ ResourceBatchWriter = (*resourceService)(nil)
)

// --- the resource service's batch scope ---

// writeBatch is the state of one open chunk. It is used from one goroutine at
// a time: the writer's, and then — while the writer waits in Dispatch — the
// one projection handler that reads transactions.
type writeBatch struct {
	// item is the index of the item being written.
	item int
	// events are the events appended in this chunk, in append order, and
	// eventItem the item each one belongs to.
	events    []domain.EventEnvelope[any]
	eventItem []int
	// transactions holds the chunk's events by transaction id, in the shape
	// the event store returns them. It is built before the dispatch pass.
	transactions map[string][]domain.EventEnvelope[any]
	// afterCommit are the After hooks of the chunk's writes, run in order once
	// the chunk has committed.
	afterCommit []func()
	// effects are the in-memory effects the chunk's synchronous handlers asked
	// to run once the chunk has committed (AfterWriteCommit). One event's
	// handlers run in parallel, so effectsMu guards the slice.
	effectsMu sync.Mutex
	effects   []func()
	// conflicts are the resources whose Update or Delete conflicted on its own
	// commit in this chunk. Their read row may be stale; the chunk heals them
	// once its transaction has ended (healChunkConflicts).
	conflicts []chunkConflict
}

// chunkConflict is one write of a chunk that conflicted on its own commit:
// the resource, and the version its row held when the write loaded it.
type chunkConflict struct {
	id        string
	loadedSeq int
}

// conflicted records that the write of id conflicted on its own commit and
// returns the error the write ends with. It claims no repair: none has been
// made, and whether one is made is known only once the chunk has ended.
// errors.Is(err, domain.ErrConcurrencyConflict) holds.
func (b *writeBatch) conflicted(id string, loadedSeq int, conflict error) error {
	b.conflicts = append(b.conflicts, chunkConflict{id: id, loadedSeq: loadedSeq})
	return fmt.Errorf("resource %q: the write conflicted with the event store inside a batch chunk: %w", id, conflict)
}

type writeBatchKey struct{}

// writeBatchFrom returns the chunk open on ctx, or nil.
func writeBatchFrom(ctx context.Context) *writeBatch {
	b, _ := ctx.Value(writeBatchKey{}).(*writeBatch)
	return b
}

// outsideWriteBatch returns ctx without the chunk and without its
// transaction, keeping every other value: the context a chunk's After hooks
// run under once the transaction is gone.
func outsideWriteBatch(ctx context.Context) context.Context {
	return subscriptions.ContextWithTx(context.WithValue(ctx, writeBatchKey{}, (*writeBatch)(nil)), nil)
}

// batchEventStore appends through the wrapped store — the append joins the
// chunk's transaction, which is on the context — and records what was
// appended so the chunk can project it.
type batchEventStore struct {
	domain.EventStore
	batch *writeBatch
}

func (s batchEventStore) Append(
	ctx context.Context, aggregateID string, expectedVersion int, events ...domain.EventEnvelope[any],
) error {
	if err := s.EventStore.Append(ctx, aggregateID, expectedVersion, events...); err != nil {
		return err
	}
	for i := range events {
		s.batch.events = append(s.batch.events, events[i])
		s.batch.eventItem = append(s.batch.eventItem, s.batch.item)
	}
	return nil
}

// unwrapNotifyingStore returns the store under a NotifyingEventStore. The
// notifying wrapper wakes the background subscribers on every append; inside
// a chunk nothing is visible to them until the commit, so the chunk appends
// underneath it and the transactor wakes them once, after the commit.
func unwrapNotifyingStore(store domain.EventStore) domain.EventStore {
	if notifying, ok := store.(*subscriptions.NotifyingEventStore); ok && notifying.EventStore != nil {
		return notifying.EventStore
	}
	return store
}

// commitTargets returns the event store and the dispatcher a write's unit of
// work commits through. Outside a batch they are the service's own. Inside a
// chunk the store records the events for the chunk's one dispatch pass, and
// there is no dispatcher: nothing is projected until the chunk's writes are
// all appended.
func (s *resourceService) commitTargets(ctx context.Context) (domain.EventStore, *domain.EventDispatcher) {
	if b := writeBatchFrom(ctx); b != nil {
		return batchEventStore{EventStore: unwrapNotifyingStore(s.eventStore), batch: b}, nil
	}
	return s.eventStore, s.dispatcher
}

// afterCommit runs fn once the write is committed: at once outside a batch,
// and inside a chunk when the chunk has committed — never, if it rolls back.
// A deferred fn gets a context without the chunk's transaction.
func (s *resourceService) afterCommit(ctx context.Context, fn func(ctx context.Context)) {
	if b := writeBatchFrom(ctx); b != nil {
		after := outsideWriteBatch(ctx)
		b.afterCommit = append(b.afterCommit, func() { fn(after) })
		return
	}
	fn(ctx)
}

// AfterWriteCommit runs fn once the write whose event a synchronous handler
// is handling is committed. It is for a handler's effects OUTSIDE the
// database: dropping a cache, marking an in-memory registry dirty.
//
// Outside a WriteBatch chunk an event is dispatched after its commit, so fn
// runs at once. Inside a chunk the events are dispatched BEFORE the commit, in
// the chunk's transaction: an effect made there would be made for writes no
// other connection can see yet — a cache dropped then and filled again before
// the commit holds the old state for good — and for a chunk that rolls back.
// So fn is kept and run after the chunk's commit, before the chunk's After
// hooks, and never if the chunk rolls back. Pass the handler's own ctx.
//
// A handler's database writes need none of this: made through a repository
// under the handler's ctx they join the chunk's transaction, and commit or
// roll back with it.
func AfterWriteCommit(ctx context.Context, fn func()) {
	if b := writeBatchFrom(ctx); b != nil {
		b.effectsMu.Lock()
		b.effects = append(b.effects, fn)
		b.effectsMu.Unlock()
		return
	}
	fn()
}

// batchTransactionEvents returns the events of transactionID when the chunk
// open on ctx appended them. The Resource.Published handler reads a write's
// events by transaction id; a store read does not see a chunk's uncommitted
// appends, so the chunk answers for its own.
func batchTransactionEvents(ctx context.Context, transactionID string) ([]domain.EventEnvelope[any], bool) {
	b := writeBatchFrom(ctx)
	if b == nil {
		return nil, false
	}
	events, ok := b.transactions[transactionID]
	return events, ok
}

// indexTransactions groups the chunk's events by transaction id with each
// payload as the event store returns it — decoded from its JSON into
// map[string]any — so a handler builds the same state from them as it builds
// from a store read. On a payload that cannot be encoded it returns the item
// whose event it is.
func (b *writeBatch) indexTransactions() (int, error) {
	b.transactions = make(map[string][]domain.EventEnvelope[any])
	for i, env := range b.events {
		raw, err := json.Marshal(env.Payload)
		if err != nil {
			return b.eventItem[i], fmt.Errorf("encode the %s payload of %s: %w", env.EventType, env.AggregateID, err)
		}
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err != nil {
			return b.eventItem[i], fmt.Errorf("decode the %s payload of %s: %w", env.EventType, env.AggregateID, err)
		}
		env.Payload = payload
		b.transactions[env.TransactionID] = append(b.transactions[env.TransactionID], env)
	}
	return -1, nil
}

// canBatch reports whether a batch on ctx can run in chunked transactions. A
// ctx inside a chunk cannot: its batch joins that chunk. (A transaction that
// is not a chunk's never gets here; validateBatchCall refuses it.)
func (s *resourceService) canBatch(ctx context.Context) bool {
	return !isNilInterface(s.batches) && s.batches.Available() &&
		writeBatchFrom(ctx) == nil && subscriptions.TxFromContext(ctx) == nil
}

// chunkSizeFor returns the chunk size a batch runs with: the size asked for,
// lowered to the store's own limit when it has one
// (repositories.WriteGroupLimiter — 64 on PostgreSQL).
func (s *resourceService) chunkSizeFor(asked int) int {
	limiter, ok := s.batches.(repositories.WriteGroupLimiter)
	if !ok {
		return asked
	}
	if limit := limiter.MaxGroupWrites(); limit > 0 && asked > limit {
		return limit
	}
	return asked
}

// WriteBatch implements ResourceBatchWriter.
func (s *resourceService) WriteBatch(
	ctx context.Context, n int, write BatchItemFunc, opts ...BatchOption,
) (BatchResult, error) {
	if err := validateBatchCall(ctx, n, write); err != nil {
		return BatchResult{}, err
	}
	if !s.canBatch(ctx) {
		return writeOneByOne(ctx, s, n, write)
	}
	o := batchOptions{chunkSize: DefaultBatchChunkSize}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	o.chunkSize = s.chunkSizeFor(o.chunkSize)
	result := BatchResult{Batched: true}
	for first := 0; first < n; first += o.chunkSize {
		last := min(first+o.chunkSize, n) - 1
		if err := s.writeChunk(ctx, result.Chunks, first, last, write); err != nil {
			return result, err
		}
		result.Chunks++
		result.Written = last + 1
	}
	return result, nil
}

// writeChunk writes items first..last in one store transaction, projects
// their events in it, commits, and then runs what waited for the commit: the
// handlers' in-memory effects, then the writes' After hooks.
func (s *resourceService) writeChunk(ctx context.Context, chunk, first, last int, write BatchItemFunc) error {
	b := &writeBatch{}
	failed := -1
	started := time.Now()
	err := s.batches.InTransaction(ctx, func(txCtx context.Context) error {
		chunkCtx := context.WithValue(txCtx, writeBatchKey{}, b)
		for i := first; i <= last; i++ {
			b.item = i
			if err := write(chunkCtx, s, i); err != nil {
				failed = i
				return err
			}
		}
		item, err := s.projectChunk(chunkCtx, b)
		failed = item
		return err
	})
	// The transaction has ended. A write that conflicted in it may have met a
	// stale row; the repair runs now, outside the transaction, so it commits
	// whether the chunk did or not (resource_heal.go).
	repaired, healErr := s.healChunkConflicts(ctx, b)
	// One line per chunk: a chunk holds the store's writer for its whole
	// length, so its size and duration are what an operator needs to see when
	// other writes wait (and to choose a smaller WithBatchChunkSize).
	fields := []any{
		"chunk", chunk, "items", last - first + 1, "events", len(b.events),
		"durationMs", time.Since(started).Milliseconds(),
	}
	if err != nil {
		if healErr != nil {
			err = errors.Join(err, healErr)
		}
		s.logger.Warn(ctx, "write batch chunk rolled back", append(fields, "item", failed, "error", err)...)
		return &BatchError{
			Chunk: chunk, First: first, Last: last, Item: failed, Committed: first, Batched: true,
			Repaired: repaired, Err: err,
		}
	}
	s.logger.Info(ctx, "write batch chunk committed", fields...)
	if healErr != nil {
		// The item function did not return the conflict, so the chunk
		// committed without that write; there is no error to carry this.
		s.logger.Warn(ctx, "a write conflicted inside a committed batch chunk", "chunk", chunk, "error", healErr)
	}
	for _, effect := range b.effects {
		effect()
	}
	for _, after := range b.afterCommit {
		after()
	}
	return nil
}

// errWriteDuringProjection is the cause of a chunk failed because a
// synchronous handler wrote through the resource service during the chunk's
// dispatch pass.
var errWriteDuringProjection = errors.New(
	"a synchronous handler wrote a resource during the chunk's projection pass; " +
		"the events of that write would be stored and never projected")

// projectChunk dispatches the chunk's events once, in append order, to the
// synchronous projection handlers, under the chunk's context so their writes
// join its transaction. Events are dispatched one at a time: the dispatcher
// runs one event's handlers in parallel, and the transaction takes one writer.
// The first failure stops the pass and is returned with the item whose event
// it was.
//
// Each event's dispatch is bounded by the dispatch timeout the server sets
// for a single event's projection (EVENT_DISPATCH_TIMEOUT_SECONDS) — the same
// bound, per event, that a single write's dispatch has: a handler that hangs
// must not hold the writer for ever, and a chunk of many events is not cut off
// by a bound sized for one. So the pass as a whole may take up to that timeout
// times the chunk's event count. It runs under the caller's context — unlike a
// single write's dispatch, it is inside the transaction, so a caller that goes
// away rolls the chunk back instead of leaving a stored event unprojected.
//
// The bound reaches a handler through its context, so it stops only a handler
// that honors its ctx; the dispatcher waits for one that does not, and the
// writer is held until it returns. An event whose handlers return after the
// bound has passed fails the chunk all the same, whatever they returned
// (dispatchChunkEvent): a chunk never commits on an event that outlasted it.
//
// A handler must not write through the resource service here: that write's
// events would join the transaction after the pass had sized itself, and
// nothing would project them. Such a chunk is failed.
func (s *resourceService) projectChunk(ctx context.Context, b *writeBatch) (int, error) {
	if s.dispatcher == nil || len(b.events) == 0 {
		return -1, nil
	}
	if item, err := b.indexTransactions(); err != nil {
		return item, err
	}
	timeout := esapp.CurrentDispatchDefaults().Timeout
	total := len(b.events)
	for i := range total {
		env := b.events[i]
		err := s.dispatchChunkEvent(ctx, env, timeout)
		if err != nil {
			return b.eventItem[i], fmt.Errorf("project %s of %s: %w", env.EventType, env.AggregateID, err)
		}
		if grown := len(b.events) - total; grown > 0 {
			return b.eventItem[i], fmt.Errorf("project %s of %s (%d more event(s) appended): %w",
				env.EventType, env.AggregateID, grown, errWriteDuringProjection)
		}
	}
	return -1, nil
}

// dispatchChunkEvent dispatches one event of a chunk, bounded by timeout when
// it is positive.
//
// The dispatcher waits for every handler, and a handler that does not stop
// when its context ends can still return nil afterwards. That is not a
// projection made within the bound, so the context is checked once the
// handlers have returned: an event that outlasted its timeout, or whose caller
// went away while it was projected, is an error, and the chunk rolls back.
func (s *resourceService) dispatchChunkEvent(
	ctx context.Context, env domain.EventEnvelope[any], timeout time.Duration,
) error {
	dispatchCtx := ctx
	if timeout > 0 {
		var cancel context.CancelFunc
		dispatchCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if err := s.dispatcher.Dispatch(dispatchCtx, env); err != nil {
		return err
	}
	if err := dispatchCtx.Err(); err != nil {
		if ctx.Err() == nil {
			return fmt.Errorf("its handlers returned after the dispatch timeout of %s had passed: %w", timeout, err)
		}
		return fmt.Errorf("the caller's context ended while its handlers ran: %w", err)
	}
	return nil
}
