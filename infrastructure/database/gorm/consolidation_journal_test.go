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

package gorm

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/wepala/weos/v3/internal/testpg"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
	gormlib "gorm.io/gorm"
)

func newJournalForTest(t *testing.T, db *gormlib.DB) *ConsolidationJournal {
	t.Helper()
	j, err := NewConsolidationJournal(db)
	if err != nil {
		t.Fatalf("new journal: %v", err)
	}
	return j
}

// TestConsolidationJournal_BeginKeepsTheFirstPlan: a second Begin for the same
// episode gets the plan already on record, so two writers follow one plan.
func TestConsolidationJournal_BeginKeepsTheFirstPlan(t *testing.T) {
	j := newJournalForTest(t, openGatedTestDB(t))
	ctx := context.Background()

	if _, ok, err := j.Lookup(ctx, "ev1-pub"); err != nil || ok {
		t.Fatalf("lookup before begin: ok=%v err=%v", ok, err)
	}
	got, err := j.Begin(ctx, "ev1-pub", "urn:note:1", 7, []byte(`[{"statement":"first"}]`))
	if err != nil || got.Complete || string(got.Plan) != `[{"statement":"first"}]` {
		t.Fatalf("begin = %+v, %v", got, err)
	}
	got, err = j.Begin(ctx, "ev1-pub", "urn:note:1", 7, []byte(`[{"statement":"second"}]`))
	if err != nil || string(got.Plan) != `[{"statement":"first"}]` {
		t.Fatalf("second begin = %+v, %v; want the plan already on record", got, err)
	}
	if e, ok, err := j.Lookup(ctx, "ev1-pub"); err != nil || !ok || e.Complete || string(e.Plan) != `[{"statement":"first"}]` {
		t.Fatalf("lookup = %+v, %v, %v", e, ok, err)
	}
}

// TestConsolidationJournal_CompleteLeavesAMarkerWithoutThePlan: a completed
// episode keeps a marker — so a replay before the checkpoint lands skips it —
// but not the plan's statements; Complete twice is not an error, and a later
// Begin or Advance does not bring the plan back.
func TestConsolidationJournal_CompleteLeavesAMarkerWithoutThePlan(t *testing.T) {
	db := openGatedTestDB(t)
	j := newJournalForTest(t, db)
	ctx := context.Background()
	if _, err := j.Begin(ctx, "ev1-pub", "urn:note:1", 7, []byte(`[{"statement":"first"}]`)); err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := j.Advance(ctx, "ev1-pub", []byte(`[{"statement":"first","written":true}]`)); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if e, ok, err := j.Lookup(ctx, "ev1-pub"); err != nil || !ok || string(e.Plan) != `[{"statement":"first","written":true}]` {
		t.Fatalf("lookup after advance = %+v, %v, %v", e, ok, err)
	}
	for range 2 {
		if err := j.Complete(ctx, "ev1-pub"); err != nil {
			t.Fatalf("complete: %v", err)
		}
	}
	if err := j.Advance(ctx, "ev1-pub", []byte(`[{"statement":"late"}]`)); err != nil {
		t.Fatalf("advance after complete: %v", err)
	}
	got, err := j.Begin(ctx, "ev1-pub", "urn:note:1", 7, []byte(`[{"statement":"again"}]`))
	if err != nil || !got.Complete || len(got.Plan) != 0 {
		t.Fatalf("begin after complete = %+v, %v; want the completion marker", got, err)
	}
	var row ConsolidationPendingEpisode
	if err := db.Where("episode_key = ?", "ev1-pub").First(&row).Error; err != nil {
		t.Fatalf("read marker: %v", err)
	}
	if !row.Completed || row.Plan != "" || row.ResourceID != "urn:note:1" || row.Position != 7 {
		t.Fatalf("marker = %+v; want completed, no plan text, resource and position kept", row)
	}
	if err := j.Complete(ctx, "never-begun"); err != nil {
		t.Fatalf("complete of an unknown episode: %v", err)
	}
}

// TestConsolidationJournal_DiscardRemovesPlansAndMarkers: a dropped episode's
// row goes whether its plan is in flight or complete, and discarding an
// unknown episode is not an error.
func TestConsolidationJournal_DiscardRemovesPlansAndMarkers(t *testing.T) {
	j := newJournalForTest(t, openGatedTestDB(t))
	ctx := context.Background()
	for _, key := range []string{"in-flight", "done"} {
		if _, err := j.Begin(ctx, key, "urn:note:1", 3, []byte(`[{"statement":"x"}]`)); err != nil {
			t.Fatalf("begin %s: %v", key, err)
		}
	}
	if err := j.Complete(ctx, "done"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	for _, key := range []string{"in-flight", "done", "never-begun"} {
		if err := j.Discard(ctx, key); err != nil {
			t.Fatalf("discard %s: %v", key, err)
		}
		if _, ok, err := j.Lookup(ctx, key); err != nil || ok {
			t.Fatalf("%s still on record after discard (err %v)", key, err)
		}
	}
}

// TestConsolidationJournal_CollectRemovesOnlyMarkersTheCheckpointPassed:
// Collect removes completion markers at or before the durable checkpoint, and
// keeps later markers and every plan still in flight.
func TestConsolidationJournal_CollectRemovesOnlyMarkersTheCheckpointPassed(t *testing.T) {
	j := newJournalForTest(t, openGatedTestDB(t))
	ctx := context.Background()
	for _, e := range []struct {
		key      string
		position int64
		complete bool
	}{
		{"done-before", 4, true},
		{"done-at", 5, true},
		{"done-after", 6, true},
		{"in-flight-before", 3, false},
	} {
		if _, err := j.Begin(ctx, e.key, "urn:note:1", e.position, []byte(`[]`)); err != nil {
			t.Fatalf("begin %s: %v", e.key, err)
		}
		if e.complete {
			if err := j.Complete(ctx, e.key); err != nil {
				t.Fatalf("complete %s: %v", e.key, err)
			}
		}
	}
	if err := j.Collect(ctx, 5); err != nil {
		t.Fatalf("collect: %v", err)
	}
	for key, want := range map[string]bool{
		"done-before": false, "done-at": false, "done-after": true, "in-flight-before": true,
	} {
		if _, ok, err := j.Lookup(ctx, key); err != nil || ok != want {
			t.Errorf("%s on record = %v (err %v); want %v", key, ok, err, want)
		}
	}
}

// journalRollsBackWithTheBatch is the Copilot finding on wm-56nzax.5: in a
// subscriber batch transaction, the journal must commit and roll back with the
// fact writes. A failed attempt rolls back to its savepoint; a mark recorded
// outside the transaction would survive, and the retry would skip a fact whose
// write was undone. Here the attempt's plan and its mark must be gone after
// the rollback, as the fact writes are.
func journalRollsBackWithTheBatch(t *testing.T, db *gormlib.DB) {
	t.Helper()
	j := newJournalForTest(t, db)
	store, err := subscriptions.NewGormCheckpointStore(db)
	if err != nil {
		t.Fatalf("checkpoint store: %v", err)
	}
	// Bounded: a journal call that does not join the batch transaction waits
	// on the writer the batch holds (SQLite) — it must fail, not hang.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	batch, ok, err := store.Acquire(ctx, "consolidation")
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%v err=%v", ok, err)
	}
	defer func() { _ = batch.Rollback() }() //nolint:errcheck // a finished batch's rollback is a no-op
	hctx := batch.HandlerContext(ctx)

	if err := batch.Savepoint(hctx, "attempt"); err != nil {
		t.Fatalf("savepoint: %v", err)
	}
	if _, err := j.Begin(hctx, "ev1-pub", "urn:note:1", 9,
		[]byte(`[{"statement":"first"},{"statement":"second"}]`)); err != nil {
		t.Fatalf("begin in the batch: %v", err)
	}
	if err := j.Advance(hctx, "ev1-pub",
		[]byte(`[{"statement":"first","written":true},{"statement":"second"}]`)); err != nil {
		t.Fatalf("advance in the batch: %v", err)
	}
	if e, ok, err := j.Lookup(hctx, "ev1-pub"); err != nil || !ok ||
		string(e.Plan) != `[{"statement":"first","written":true},{"statement":"second"}]` {
		t.Fatalf("the batch does not see its own mark: %+v, %v, %v", e, ok, err)
	}
	// The second fact's write fails: the attempt rolls back to its savepoint.
	if err := batch.RollbackToSavepoint(hctx, "attempt"); err != nil {
		t.Fatalf("rollback to savepoint: %v", err)
	}
	if e, ok, err := j.Lookup(hctx, "ev1-pub"); err != nil || ok {
		t.Fatalf("after the attempt rolled back, the journal still holds plan %s (err %v); "+
			"its mark would make the retry skip a fact whose write was undone", e.Plan, err)
	}
	if err := batch.Commit(hctx, 9); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if e, ok, err := j.Lookup(context.Background(), "ev1-pub"); err != nil || ok {
		t.Fatalf("after commit the rolled-back plan is on record: %+v (err %v)", e, err)
	}
}

func TestConsolidationJournal_RollsBackWithTheBatch_SQLite(t *testing.T) {
	journalRollsBackWithTheBatch(t, openGatedTestDB(t))
}

func TestConsolidationJournal_RollsBackWithTheBatch_Postgres(t *testing.T) {
	admin := os.Getenv("TEST_POSTGRES_DSN")
	if admin == "" {
		t.Skip("TEST_POSTGRES_DSN not set — the PostgreSQL batch rollback is skipped")
	}
	dsn, err := testpg.FreshDatabase(t, admin, "weos_consolidation_journal")
	if err != nil {
		t.Fatalf("fresh database: %v", err)
	}
	journalRollsBackWithTheBatch(t, openPostgresReplica(t, dsn))
}
