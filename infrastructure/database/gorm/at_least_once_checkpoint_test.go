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
	"strings"
	"testing"
	"time"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
	"gorm.io/gorm"
)

func newAtLeastOnceStore(t *testing.T) (*AtLeastOnceCheckpointStore, *gorm.DB) {
	t.Helper()
	db := openGatedTestDB(t)
	store, err := NewAtLeastOnceCheckpointStore(db)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	return store, db
}

// TestAtLeastOnceCheckpoint_BatchHoldsNoWriter is the point of the store: while
// a batch is open, another writer on the same SQLite file is not queued at the
// write gate behind it, and the handler context carries no batch transaction.
func TestAtLeastOnceCheckpoint_BatchHoldsNoWriter(t *testing.T) {
	store, db := newAtLeastOnceStore(t)
	ctx := context.Background()

	batch, ok, err := store.Acquire(ctx, "consolidation")
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%v err=%v", ok, err)
	}
	if tx := subscriptions.TxFromContext(batch.HandlerContext(ctx)); tx != nil {
		t.Fatal("handler context carries a batch transaction; the at-least-once batch must hold none")
	}

	done := make(chan error, 1)
	go func() {
		done <- db.Transaction(func(tx *gorm.DB) error {
			return tx.Create(&gateTestRow{Name: "written during the batch"}).Error
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("write during the batch failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a write queued behind an open at-least-once batch; the batch is holding the writer")
	}

	if err := batch.Commit(ctx, 7); err != nil {
		t.Fatalf("commit: %v", err)
	}
	pos, err := store.Position(ctx, "consolidation")
	if err != nil || pos != 7 {
		t.Fatalf("position = %d, %v; want 7", pos, err)
	}
}

// TestAtLeastOnceCheckpoint_OneBatchPerSubscriber: a second Acquire for the
// same subscriber is refused while one is in flight, and allowed after it ends.
func TestAtLeastOnceCheckpoint_OneBatchPerSubscriber(t *testing.T) {
	store, _ := newAtLeastOnceStore(t)
	ctx := context.Background()

	first, ok, err := store.Acquire(ctx, "consolidation")
	if err != nil || !ok {
		t.Fatalf("first acquire: ok=%v err=%v", ok, err)
	}
	if _, ok, err := store.Acquire(ctx, "consolidation"); err != nil || ok {
		t.Fatalf("second acquire while held: ok=%v err=%v; want refused", ok, err)
	}
	if _, ok, err := store.Acquire(ctx, "other"); err != nil || !ok {
		t.Fatalf("other subscriber acquire: ok=%v err=%v; want acquired", ok, err)
	}
	if err := first.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	again, ok, err := store.Acquire(ctx, "consolidation")
	if err != nil || !ok {
		t.Fatalf("acquire after rollback: ok=%v err=%v", ok, err)
	}
	if again.Position() != 0 {
		t.Fatalf("rolled-back batch moved the checkpoint to %d", again.Position())
	}
	if err := again.Commit(ctx, 3); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := again.Commit(ctx, 4); err == nil {
		t.Fatal("a second commit of the same batch succeeded")
	}
}

// TestAtLeastOnceCheckpoint_ResetWinsOverInFlightBatch: an operator reset while
// a batch runs is not overwritten by that batch's advance.
func TestAtLeastOnceCheckpoint_ResetWinsOverInFlightBatch(t *testing.T) {
	store, _ := newAtLeastOnceStore(t)
	ctx := context.Background()
	if err := store.Reset(ctx, "consolidation", 10); err != nil {
		t.Fatalf("seed: %v", err)
	}

	batch, ok, err := store.Acquire(ctx, "consolidation")
	if err != nil || !ok || batch.Position() != 10 {
		t.Fatalf("acquire: ok=%v err=%v pos=%v", ok, err, batch)
	}
	if err := store.Reset(ctx, "consolidation", 0); err != nil {
		t.Fatalf("reset: %v", err)
	}
	err = batch.Commit(ctx, 20)
	if err == nil || !strings.Contains(err.Error(), "moved during the batch") {
		t.Fatalf("commit after reset = %v; want the moved-checkpoint error", err)
	}
	if pos, err := store.Position(ctx, "consolidation"); err != nil || pos != 0 {
		t.Fatalf("position = %d (err=%v); the reset to 0 was overwritten", pos, err)
	}
	if _, ok, err := store.Acquire(ctx, "consolidation"); err != nil || !ok {
		t.Fatalf("a failed commit left the subscriber held: ok=%v err=%v", ok, err)
	}
}

// TestAtLeastOnceCheckpoint_ResetToTheAcquiredPositionWins is wm-2tzgl3: a
// reset to the very position an in-flight batch acquired (a batch at 0 and
// `worker checkpoint reset consolidation 0`) must still win — by this store's
// Reset or by pericarp's, which the CLI may use — and back-to-back cycles with
// no reset must still commit.
func TestAtLeastOnceCheckpoint_ResetToTheAcquiredPositionWins(t *testing.T) {
	store, db := newAtLeastOnceStore(t)
	ctx := context.Background()
	pericarpStore, err := subscriptions.NewGormCheckpointStore(db)
	if err != nil {
		t.Fatalf("pericarp store: %v", err)
	}
	for _, c := range []struct {
		name  string
		reset func() error
	}{
		{"this store's reset", func() error { return store.Reset(ctx, "consolidation", 0) }},
		{"pericarp's reset", func() error { return pericarpStore.Reset(ctx, "consolidation", 0) }},
	} {
		batch, ok, err := store.Acquire(ctx, "consolidation")
		if err != nil || !ok || batch.Position() != 0 {
			t.Fatalf("%s: acquire: ok=%v err=%v", c.name, ok, err)
		}
		if err := c.reset(); err != nil {
			t.Fatalf("%s: reset: %v", c.name, err)
		}
		if err := batch.Commit(ctx, 20); err == nil || !strings.Contains(err.Error(), "moved during the batch") {
			t.Fatalf("%s: commit after a reset to the acquired position = %v; want it abandoned", c.name, err)
		}
		if pos, err := store.Position(ctx, "consolidation"); err != nil || pos != 0 {
			t.Fatalf("%s: position = %d (err=%v); the reset to 0 was overwritten", c.name, pos, err)
		}
	}
	for i, want := range []int64{5, 9, 12} {
		batch, ok, err := store.Acquire(ctx, "consolidation")
		if err != nil || !ok {
			t.Fatalf("cycle %d: acquire: ok=%v err=%v", i, ok, err)
		}
		if err := batch.Commit(ctx, want); err != nil {
			t.Fatalf("cycle %d: commit with no reset: %v", i, err)
		}
		if pos, err := store.Position(ctx, "consolidation"); err != nil || pos != want {
			t.Fatalf("cycle %d: position = %d (err=%v); want %d", i, pos, err, want)
		}
	}
}

// TestAtLeastOnceCheckpoint_SharesTableWithGormStore: both stores read and
// write the same row, so a group can move between them and the operator CLI
// sees one checkpoint.
func TestAtLeastOnceCheckpoint_SharesTableWithGormStore(t *testing.T) {
	store, db := newAtLeastOnceStore(t)
	ctx := context.Background()
	inBatch, err := subscriptions.NewGormCheckpointStore(db)
	if err != nil {
		t.Fatalf("gorm store: %v", err)
	}
	if err := inBatch.Reset(ctx, "consolidation", 42); err != nil {
		t.Fatalf("reset via gorm store: %v", err)
	}
	batch, ok, err := store.Acquire(ctx, "consolidation")
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%v err=%v", ok, err)
	}
	if batch.Position() != 42 {
		t.Fatalf("position = %d; want the row the gorm store wrote (42)", batch.Position())
	}
	if err := batch.Commit(ctx, 50); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if pos, err := inBatch.Position(ctx, "consolidation"); err != nil || pos != 50 {
		t.Fatalf("gorm store position = %d, %v; want 50", pos, err)
	}
}

// TestAtLeastOnceCheckpoint_NeverMovesASeededRow: the create-if-missing on first
// Acquire leaves a row StartAtHead seeded at the feed head where it is.
func TestAtLeastOnceCheckpoint_NeverMovesASeededRow(t *testing.T) {
	store, _ := newAtLeastOnceStore(t)
	ctx := context.Background()
	if err := store.Reset(ctx, "consolidation", 99); err != nil {
		t.Fatalf("seed: %v", err)
	}
	batch, ok, err := store.Acquire(ctx, "consolidation")
	if err != nil || !ok {
		t.Fatalf("acquire: ok=%v err=%v", ok, err)
	}
	defer func() { _ = batch.Rollback() }() // test cleanup; Rollback cannot fail
	if batch.Position() != 99 {
		t.Fatalf("position = %d; want the seeded 99", batch.Position())
	}
}
