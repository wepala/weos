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
	"sync/atomic"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
)

// These tests cover a write batch that meets a STALE resource row: a row left
// behind the event store by a lost projection (resource_heal.go, wm-9sep4a).
//
// One by one, an Update of such a row repairs it and returns the conflict, so
// the caller's retry succeeds; a Delete repairs it and restarts by itself.
// Inside a chunk the repair cannot run in line — it would join the chunk's
// transaction and be rolled back with the failed item — so the chunk fails
// with the conflict, and the row is repaired after the rollback, outside the
// transaction. The caller's retry of the batch then succeeds, and the error
// says "repaired" only when the repair is committed.

// afterCounter counts the After hooks of the child type.
type afterCounter struct {
	entities.DefaultBehavior
	afterCreate, afterUpdate, afterDelete atomic.Int64
}

func (c *afterCounter) AfterCreate(context.Context, *entities.Resource) error {
	c.afterCreate.Add(1)
	return nil
}

func (c *afterCounter) AfterUpdate(context.Context, *entities.Resource) error {
	c.afterUpdate.Add(1)
	return nil
}

func (c *afterCounter) AfterDelete(context.Context, *entities.Resource) error {
	c.afterDelete.Add(1)
	return nil
}

func (c *afterCounter) total() int64 {
	return c.afterCreate.Load() + c.afterUpdate.Load() + c.afterDelete.Load()
}

// childUpdate is an update of child i that moves its line reference and
// changes its amount.
func (e *batchBenchEnv) childUpdate(id string, i, amount int) UpdateResourceCommand {
	data := fmt.Sprintf(`{"name":"occurrence-%05d","amount":%d,"plan":%q,"line":%q}`,
		i, amount, e.plan, e.lines[(i+1)%len(e.lines)])
	return UpdateResourceCommand{ID: id, Data: json.RawMessage(data)}
}

// makeRowStale commits an update of id whose projection is lost: it goes
// through a service with no dispatcher, so the event store moves on and the
// resource row stays where it was.
func (e *batchBenchEnv) makeRowStale(t *testing.T, id string) {
	t.Helper()
	lost := NewResourceServiceForTest(e.repo, e.typeRepo, e.tripleRepo, e.store, nil, e.logger, nil)
	if _, err := lost.Update(context.Background(), e.childUpdate(id, 0, 55)); err != nil {
		t.Fatalf("commit the update whose projection is lost: %v", err)
	}
	if row, store := e.rowVersion(t, id), e.storeVersion(t, id); row >= store {
		t.Fatalf("setup: the row is not stale (row %d, store %d)", row, store)
	}
}

func (e *batchBenchEnv) rowVersion(t *testing.T, id string) int {
	t.Helper()
	res, err := e.repo.FindByID(context.Background(), id)
	if err != nil {
		t.Fatalf("read the row of %s: %v", id, err)
	}
	return res.GetSequenceNo()
}

func (e *batchBenchEnv) storeVersion(t *testing.T, id string) int {
	t.Helper()
	v, err := e.store.GetCurrentVersion(context.Background(), id)
	if err != nil {
		t.Fatalf("read the store version of %s: %v", id, err)
	}
	return v
}

// assertGateFree makes an ordinary one-by-one write, which queues at the
// SQLite write gate: it succeeds only when the failed chunk released it.
func (e *batchBenchEnv) assertGateFree(t *testing.T) {
	t.Helper()
	_, err := e.svc.Create(context.Background(), CreateResourceCommand{
		TypeSlug: "category", Data: json.RawMessage(`{"name":"written after the failed chunk"}`),
	})
	if err != nil {
		t.Errorf("a one-by-one write after the failed chunk: %v; want it to succeed (the write gate is free)", err)
	}
}

// staleBatchPaths are the two ways a caller's batch is written: through a
// writer with no batch capability (one by one) and through the service
// (chunked transactions).
var staleBatchPaths = []struct {
	name    string
	batched bool
}{
	{"one by one", false},
	{"batched", true},
}

// TestWriteBatch_UpdateOfAStaleRowSucceedsOnTheRetry: an Update of a stale row
// fails with the conflict and repairs the row, one by one and in a chunk
// alike, so the caller's retry of the same batch succeeds. In a chunk the
// first attempt leaves nothing of the chunk, releases the gate and runs no
// After hook.
func TestWriteBatch_UpdateOfAStaleRowSucceedsOnTheRetry(t *testing.T) {
	for _, tc := range staleBatchPaths {
		t.Run(tc.name, func(t *testing.T) {
			e := newBatchBenchEnv(t, "error")
			hooks := &afterCounter{}
			svc := e.serviceWithBehavior(hooks)
			w := ResourceWriter(svc)
			if !tc.batched {
				w = plainWriter{svc}
			}
			ids := oneByOneWriter{}.fill(t, e, 1)
			stale := ids[0]
			e.makeRowStale(t, stale)
			storeBefore := e.storeVersion(t, stale)

			// Item 0 creates another child, item 1 updates the stale one: in a
			// chunk, the create must go when the update fails.
			var created string
			write := func(ctx context.Context, w ResourceWriter, i int) error {
				if i == 0 {
					res, err := w.Create(ctx, e.childCommand(1))
					if err != nil {
						return err
					}
					created = res.GetID()
					return nil
				}
				_, err := w.Update(ctx, e.childUpdate(stale, 0, 7))
				return err
			}

			res, err := WriteBatch(context.Background(), w, 2, write)
			if !errors.Is(err, domain.ErrConcurrencyConflict) {
				t.Fatalf("first attempt: err %v, want a concurrency conflict", err)
			}
			var batchErr *BatchError
			if !errors.As(err, &batchErr) || batchErr.Item != 1 || batchErr.Batched != tc.batched {
				t.Fatalf("first attempt: err %v, want a *BatchError at item 1 (batched=%v)", err, tc.batched)
			}
			// The error tells the truth: it says "repaired" and the row IS at
			// the store's version, committed.
			if !strings.Contains(err.Error(), "repaired") {
				t.Errorf("first attempt: err %q, want it to say the stale row was repaired", err)
			}
			if row := e.rowVersion(t, stale); row != storeBefore {
				t.Errorf("after the first attempt the row is at version %d, want the store's %d: "+
					"the error says the row was repaired", row, storeBefore)
			}
			if tc.batched {
				if res.Written != 0 || batchErr.Committed != 0 {
					t.Errorf("first attempt: result %+v, error %+v; want nothing written", res, *batchErr)
				}
				if got := batchErr.Repaired; len(got) != 1 || got[0] != stale {
					t.Errorf("BatchError.Repaired = %v, want [%s]", got, stale)
				}
				// Nothing of the rolled-back chunk is left: the create of item 0
				// has no row and no event, and the stale resource has no new event.
				if _, findErr := e.repo.FindByID(context.Background(), created); !errors.Is(findErr, repositories.ErrNotFound) {
					t.Errorf("the create of the rolled-back chunk left a row (find: %v)", findErr)
				}
				if v := e.storeVersion(t, created); v != 0 {
					t.Errorf("the create of the rolled-back chunk left events up to version %d", v)
				}
				if v := e.storeVersion(t, stale); v != storeBefore {
					t.Errorf("the failed update left events: store version %d, want %d", v, storeBefore)
				}
				if n := hooks.total(); n != 0 {
					t.Errorf("%d After hooks ran for a rolled-back chunk, want none", n)
				}
				e.assertGateFree(t)
			}

			// The caller's retry: the same batch, rebuilt from the repaired row.
			res, err = WriteBatch(context.Background(), w, 2, write)
			if err != nil {
				t.Fatalf("the retry: %v, want it to succeed on the repaired row", err)
			}
			if res.Written != 2 || res.Batched != tc.batched {
				t.Errorf("the retry: result %+v, want 2 written (batched=%v)", res, tc.batched)
			}
			if row, store := e.rowVersion(t, stale), e.storeVersion(t, stale); row != store || store <= storeBefore {
				t.Errorf("after the retry: row %d, store %d (was %d); want the update committed and projected",
					row, store, storeBefore)
			}
			if hooks.afterUpdate.Load() != 1 {
				t.Errorf("AfterUpdate ran %d times, want 1: for the retry only", hooks.afterUpdate.Load())
			}
		})
	}
}

// TestWriteBatch_DeleteOfAStaleRowSucceeds: one by one a Delete of a stale row
// repairs it and restarts by itself. In a chunk it cannot restart — the
// restart's load would not see a repair made inside the transaction — so the
// chunk fails with the conflict, the row is repaired after the rollback, and
// the caller's retry deletes it.
func TestWriteBatch_DeleteOfAStaleRowSucceeds(t *testing.T) {
	for _, tc := range staleBatchPaths {
		t.Run(tc.name, func(t *testing.T) {
			e := newBatchBenchEnv(t, "error")
			hooks := &afterCounter{}
			svc := e.serviceWithBehavior(hooks)
			w := ResourceWriter(svc)
			if !tc.batched {
				w = plainWriter{svc}
			}
			ids := oneByOneWriter{}.fill(t, e, 1)
			stale := ids[0]
			e.makeRowStale(t, stale)
			storeBefore := e.storeVersion(t, stale)

			write := func(ctx context.Context, w ResourceWriter, _ int) error {
				return w.Delete(ctx, DeleteResourceCommand{ID: stale})
			}
			_, err := WriteBatch(context.Background(), w, 1, write)
			if tc.batched {
				if !errors.Is(err, domain.ErrConcurrencyConflict) {
					t.Fatalf("first attempt: err %v, want a concurrency conflict", err)
				}
				if !strings.Contains(err.Error(), "repaired") {
					t.Errorf("first attempt: err %q, want it to say the stale row was repaired", err)
				}
				if row := e.rowVersion(t, stale); row != storeBefore {
					t.Errorf("after the first attempt the row is at version %d, want the store's %d", row, storeBefore)
				}
				if v := e.storeVersion(t, stale); v != storeBefore {
					t.Errorf("the failed delete left events: store version %d, want %d", v, storeBefore)
				}
				if n := hooks.total(); n != 0 {
					t.Errorf("%d After hooks ran for a rolled-back chunk, want none", n)
				}
				e.assertGateFree(t)
				_, err = WriteBatch(context.Background(), w, 1, write)
			}
			if err != nil {
				t.Fatalf("the delete: %v, want it to succeed", err)
			}
			if _, findErr := e.repo.FindByID(context.Background(), stale); !errors.Is(findErr, repositories.ErrNotFound) {
				t.Errorf("the row is still there after the delete (find: %v)", findErr)
			}
			if state := e.state(t, ids); len(state.Triples) != 0 || len(state.Projections) != 0 {
				t.Errorf("the delete left %d triples and %d projection rows", len(state.Triples), len(state.Projections))
			}
			if hooks.afterDelete.Load() != 1 {
				t.Errorf("AfterDelete ran %d times, want 1", hooks.afterDelete.Load())
			}
		})
	}
}

// TestWriteBatch_AConflictOnACurrentRowClaimsNoRepair: a second write to one
// resource inside a chunk conflicts, because its load does not see the first.
// Nothing was stale, so nothing is repaired and the error does not say so.
func TestWriteBatch_AConflictOnACurrentRowClaimsNoRepair(t *testing.T) {
	e := newBatchBenchEnv(t, "error")
	ids := oneByOneWriter{}.fill(t, e, 1)
	before := e.storeVersion(t, ids[0])

	_, err := WriteBatch(context.Background(), e.svc, 2,
		func(ctx context.Context, w ResourceWriter, i int) error {
			_, err := w.Update(ctx, e.childUpdate(ids[0], 0, 7+i))
			return err
		})
	var batchErr *BatchError
	if !errors.As(err, &batchErr) || !errors.Is(err, domain.ErrConcurrencyConflict) || batchErr.Item != 1 {
		t.Fatalf("err %v, want a *BatchError with a concurrency conflict at item 1", err)
	}
	if strings.Contains(err.Error(), "repaired") || len(batchErr.Repaired) != 0 {
		t.Errorf("err %q (Repaired %v) claims a repair; nothing was stale", err, batchErr.Repaired)
	}
	if v := e.storeVersion(t, ids[0]); v != before {
		t.Errorf("store version %d after the rolled-back chunk, want %d", v, before)
	}
	e.assertGateFree(t)
}
