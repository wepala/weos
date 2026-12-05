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
	"testing"

	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/models"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
)

// prototypeBatchWriter is a PROTOTYPE of a batch scope, built in the test tree
// only, to measure what such a scope would save before anything is built for
// real (wm-l8jtn8). It writes the children in chunks:
//
//  1. one store transaction per chunk, begun on the server's own handle (so
//     it takes the SQLite write gate once) and attached to the context with
//     subscriptions.ContextWithTx;
//  2. every write goes through the real resource service — type lookup,
//     behaviors, schema validation, events — with a unit of work that has no
//     dispatcher, so the event append joins the chunk's transaction and
//     nothing is projected yet;
//  3. the chunk's events are then dispatched once, in order, to the real
//     synchronous projection handlers under the same context, so the resource
//     row, the projection row and the triples join the transaction too;
//  4. one commit.
//
// Two things in the server do not yet work inside such a transaction, and the
// prototype stands in for both without changing what is written:
//
//   - the triple repository writes on the pooled handle, which on SQLite
//     would wait for the chunk's own write lock; txTripleRepository makes the
//     same two statements on the attached transaction;
//   - the Resource.Published handler reads its transaction's events back from
//     the event store, and a store read does not see the chunk's uncommitted
//     appends; chunkEventStore answers that read from the events the chunk
//     just appended, in the shape the store would return them.
type prototypeBatchWriter struct {
	chunk int
}

func newBatchedBenchWriter(chunk int) batchBenchWriter {
	return prototypeBatchWriter{chunk: chunk}
}

// collectingStore records every event appended through it, in append order.
type collectingStore struct {
	domain.EventStore
	appended []domain.EventEnvelope[any]
}

func (s *collectingStore) Append(
	ctx context.Context, aggregateID string, expectedVersion int, events ...domain.EventEnvelope[any],
) error {
	if err := s.EventStore.Append(ctx, aggregateID, expectedVersion, events...); err != nil {
		return err
	}
	s.appended = append(s.appended, events...)
	return nil
}

type chunkEventsKey struct{}

// chunkEventStore answers GetEventsByTransactionID from the chunk's own
// events when the context carries them.
type chunkEventStore struct {
	domain.EventStore
}

func (s chunkEventStore) GetEventsByTransactionID(
	ctx context.Context, transactionID string,
) ([]domain.EventEnvelope[any], error) {
	if byTx, ok := ctx.Value(chunkEventsKey{}).(map[string][]domain.EventEnvelope[any]); ok {
		if events, found := byTx[transactionID]; found {
			return events, nil
		}
	}
	return s.EventStore.GetEventsByTransactionID(ctx, transactionID)
}

// storeShaped groups events by transaction with each payload as the event
// store returns it: decoded from its JSON into map[string]any.
func storeShaped(tb testing.TB, events []domain.EventEnvelope[any]) map[string][]domain.EventEnvelope[any] {
	tb.Helper()
	byTx := make(map[string][]domain.EventEnvelope[any])
	for _, env := range events {
		raw, err := json.Marshal(env.Payload)
		if err != nil {
			tb.Fatalf("marshal %s payload: %v", env.EventType, err)
		}
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err != nil {
			tb.Fatalf("decode %s payload: %v", env.EventType, err)
		}
		env.Payload = payload
		byTx[env.TransactionID] = append(byTx[env.TransactionID], env)
	}
	return byTx
}

// txTripleRepository makes the triple writes on the transaction attached to
// the context, with the statements the real repository uses.
type txTripleRepository struct {
	repositories.TripleRepository
}

func (r txTripleRepository) SaveTriple(ctx context.Context, subject, predicate, object string) error {
	tx := subscriptions.TxFromContext(ctx)
	if tx == nil {
		return r.TripleRepository.SaveTriple(ctx, subject, predicate, object)
	}
	t := models.Triple{Subject: subject, Predicate: predicate, Object: object}
	return tx.WithContext(ctx).
		Where("subject = ? AND predicate = ? AND object = ?", subject, predicate, object).
		FirstOrCreate(&t).Error
}

func (r txTripleRepository) DeleteTriple(ctx context.Context, subject, predicate, object string) error {
	tx := subscriptions.TxFromContext(ctx)
	if tx == nil {
		return r.TripleRepository.DeleteTriple(ctx, subject, predicate, object)
	}
	return tx.WithContext(ctx).
		Where("subject = ? AND predicate = ? AND object = ?", subject, predicate, object).
		Delete(&models.Triple{}).Error
}

// chunkDispatcher is a dispatcher with the real synchronous resource and
// triple handlers, wired to the two stand-ins above.
func (w prototypeBatchWriter) chunkDispatcher(tb testing.TB, e *batchBenchEnv) *domain.EventDispatcher {
	tb.Helper()
	d := domain.NewEventDispatcher()
	if err := subscribeResourceHandlers(d, chunkEventStore{e.store}, e.repo, e.logger); err != nil {
		tb.Fatalf("subscribe resource handlers: %v", err)
	}
	if err := subscribeTripleHandlers(d, txTripleRepository{e.tripleRepo}, e.logger); err != nil {
		tb.Fatalf("subscribe triple handlers: %v", err)
	}
	return d
}

// runChunk runs write for one chunk inside one transaction, then dispatches
// the chunk's events once and commits.
func (w prototypeBatchWriter) runChunk(
	tb testing.TB, e *batchBenchEnv, d *domain.EventDispatcher,
	write func(ctx context.Context, svc ResourceService),
) {
	tb.Helper()
	ctx := context.Background()
	tx := e.db.WithContext(ctx).Begin()
	if tx.Error != nil {
		tb.Fatalf("begin chunk transaction: %v", tx.Error)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	txCtx := subscriptions.ContextWithTx(ctx, tx)

	collector := &collectingStore{EventStore: e.store}
	svc := NewResourceServiceForTest(e.repo, e.typeRepo, e.tripleRepo, collector, nil,
		e.logger, ResourceBehaviorRegistry{benchChildSlug: e.hooks})
	write(txCtx, svc)

	dispatchCtx := context.WithValue(txCtx, chunkEventsKey{}, storeShaped(tb, collector.appended))
	for _, env := range collector.appended {
		if err := d.Dispatch(dispatchCtx, env); err != nil {
			tb.Fatalf("dispatch %s for %s: %v", env.EventType, env.AggregateID, err)
		}
	}
	if err := tx.Commit().Error; err != nil {
		tb.Fatalf("commit chunk: %v", err)
	}
	committed = true
}

func (w prototypeBatchWriter) fill(tb testing.TB, e *batchBenchEnv, n int) []string {
	tb.Helper()
	d := w.chunkDispatcher(tb, e)
	ids := make([]string, 0, n)
	for start := 0; start < n; start += w.chunk {
		end := min(start+w.chunk, n)
		w.runChunk(tb, e, d, func(ctx context.Context, svc ResourceService) {
			for i := start; i < end; i++ {
				res, err := svc.Create(ctx, e.childCommand(i))
				if err != nil {
					tb.Fatalf("create child %d: %v", i, err)
				}
				ids = append(ids, res.GetID())
			}
		})
	}
	return ids
}

func (w prototypeBatchWriter) remove(tb testing.TB, e *batchBenchEnv, ids []string) {
	tb.Helper()
	d := w.chunkDispatcher(tb, e)
	for start := 0; start < len(ids); start += w.chunk {
		end := min(start+w.chunk, len(ids))
		w.runChunk(tb, e, d, func(ctx context.Context, svc ResourceService) {
			for i := start; i < end; i++ {
				if err := svc.Delete(ctx, DeleteResourceCommand{ID: ids[i]}); err != nil {
					tb.Fatalf("delete child %d: %v", i, err)
				}
			}
		})
	}
}
