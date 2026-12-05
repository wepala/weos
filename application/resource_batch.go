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

	esapp "github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
)

// DefaultBatchChunkSize is how many items of a batch share one store
// transaction unless WithBatchChunkSize says otherwise. A chunk holds the
// store's writer for its whole length — on SQLite that is the one writer of
// the database — so it is kept short: every other write waits for it.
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
// below one keeps DefaultBatchChunkSize.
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
	// or the one whose event a projection handler failed on. It is -1 when no
	// single item failed — the chunk's transaction could not begin or commit.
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
	return fmt.Sprintf("batch write failed in chunk %d (items %d to %d) %s: %v; "+
		"the chunk was rolled back and items before %d are written",
		e.Chunk, e.First, e.Last, where, e.Err, e.Committed)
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
// events, resource rows, projection rows and triples. None of it was ever
// visible to another connection, so a background subscriber never sees an
// event of a rolled-back chunk, and no After hook runs for it. Chunks that
// committed earlier STAY committed: WriteBatch is atomic per chunk, not per
// batch. The error is a *BatchError naming the chunk and the item, and
// BatchResult.Written says how many items are written; the caller decides
// whether to retry the rest or take the written ones back.
//
// This differs from a single write on purpose. One by one, a projection
// handler that fails is logged and the write stands, with its read model
// behind. In a batch it fails the chunk.
//
// An entity a failed chunk's writes returned is spent: its events were
// cleared when it was appended, and the append was rolled back. Load it again
// before another write.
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
// one writer until it commits. Other writers queue between chunks, and readers
// are not blocked. On PostgreSQL a failed statement aborts the chunk's
// transaction, which is the same outcome: the chunk rolls back.
//
// # When the store cannot batch
//
// WriteBatch then writes one by one and says so (BatchResult.Batched is
// false): when the service has no repositories.WriteTransactor, when the
// store reports it cannot group writes (an in-memory SQLite database, a SQLite
// file that is not in WAL mode), and when ctx already carries a transaction —
// a subscriber's batch, or an enclosing WriteBatch chunk, which the writes
// then join and commit or roll back with.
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
	if err := validateBatchCall(n, write); err != nil {
		return BatchResult{}, err
	}
	if batcher, ok := w.(ResourceBatchWriter); ok {
		return batcher.WriteBatch(ctx, n, write, opts...)
	}
	return writeOneByOne(ctx, w, n, write)
}

func validateBatchCall(n int, write BatchItemFunc) error {
	if write == nil {
		return errors.New("WriteBatch: nil item function")
	}
	if n < 0 {
		return fmt.Errorf("WriteBatch: negative item count %d", n)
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
// from a store read.
func (b *writeBatch) indexTransactions() error {
	b.transactions = make(map[string][]domain.EventEnvelope[any])
	for _, env := range b.events {
		raw, err := json.Marshal(env.Payload)
		if err != nil {
			return fmt.Errorf("encode the %s payload of %s: %w", env.EventType, env.AggregateID, err)
		}
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err != nil {
			return fmt.Errorf("decode the %s payload of %s: %w", env.EventType, env.AggregateID, err)
		}
		env.Payload = payload
		b.transactions[env.TransactionID] = append(b.transactions[env.TransactionID], env)
	}
	return nil
}

// canBatch reports whether a batch on ctx can run in chunked transactions.
func (s *resourceService) canBatch(ctx context.Context) bool {
	return !isNilInterface(s.batches) && s.batches.Available() &&
		writeBatchFrom(ctx) == nil && subscriptions.TxFromContext(ctx) == nil
}

// WriteBatch implements ResourceBatchWriter.
func (s *resourceService) WriteBatch(
	ctx context.Context, n int, write BatchItemFunc, opts ...BatchOption,
) (BatchResult, error) {
	if err := validateBatchCall(n, write); err != nil {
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
// their events in it, commits, and then runs their After hooks.
func (s *resourceService) writeChunk(ctx context.Context, chunk, first, last int, write BatchItemFunc) error {
	b := &writeBatch{}
	failed := -1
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
	if err != nil {
		return &BatchError{
			Chunk: chunk, First: first, Last: last, Item: failed, Committed: first, Batched: true, Err: err,
		}
	}
	for _, after := range b.afterCommit {
		after()
	}
	return nil
}

// projectChunk dispatches the chunk's events once, in append order, to the
// synchronous projection handlers, under the chunk's context so their writes
// join its transaction. Events are dispatched one at a time: the dispatcher
// runs one event's handlers in parallel, and the transaction takes one writer.
// The first failure stops the pass and is returned with the item whose event
// it was.
//
// The pass is bounded by the dispatch timeout the server sets for a single
// event's projection (EVENT_DISPATCH_TIMEOUT_SECONDS), applied here to the
// whole chunk: a handler that hangs must not hold the writer for ever. It
// runs under the caller's context — unlike a single write's dispatch, it is
// inside the transaction, so a caller that goes away rolls the chunk back
// instead of leaving a stored event unprojected.
func (s *resourceService) projectChunk(ctx context.Context, b *writeBatch) (int, error) {
	if s.dispatcher == nil || len(b.events) == 0 {
		return -1, nil
	}
	if err := b.indexTransactions(); err != nil {
		return -1, err
	}
	if timeout := esapp.CurrentDispatchDefaults().Timeout; timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	for i := range b.events {
		env := b.events[i]
		if err := s.dispatcher.Dispatch(ctx, env); err != nil {
			return b.eventItem[i], fmt.Errorf("project %s of %s: %w", env.EventType, env.AggregateID, err)
		}
	}
	return -1, nil
}
