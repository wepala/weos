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
	"fmt"
	"sync"
	"time"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AtLeastOnceCheckpointStore is a subscriptions.CheckpointStore whose batch
// opens NO database transaction around the handlers. pericarp's
// GormCheckpointStore holds one transaction from Acquire to Commit, and on
// SQLite that transaction holds the in-process write gate (see
// sqlite_write_gate.go) for the whole batch — so a handler that waits on
// something slow, such as an LLM call, makes every other writer in the
// process queue behind it, and a synchronous projection queued there can be
// cut off at EVENT_DISPATCH_TIMEOUT_SECONDS (wm-hgjrgp, wm-56nzax.5).
//
// Here a handler's writes go through their own short transactions, and the
// checkpoint advance is one short write at Commit. The price is the delivery
// guarantee: a crash between a handler's writes and the advance replays the
// batch, so a group may use this store only when its handler is idempotent on
// its own (consolidation's recorded plan and prov:wasDerivedFrom check). Savepoints are no-ops:
// a failed attempt's earlier writes are not undone, so a retried handler must
// tolerate them too.
//
// It shares the subscriber_checkpoints table with the GormCheckpointStore, so
// Position, Lag and an operator's `worker checkpoint reset` read and move the
// same row whichever store a group runs on.
//
// One process per database file is assumed, as for SQLite generally: batches
// for one subscriber are serialized in-process, and Commit only advances a
// checkpoint that has not been written since Acquire, so a concurrent Reset
// wins — even a reset to the very position the batch acquired. The row's
// updated_at is the revision: every Reset (this store's and pericarp's) and
// every Commit sets it.
// Postgres groups keep the GormCheckpointStore, whose row lock coordinates
// replicas; this store does not.
type AtLeastOnceCheckpointStore struct {
	db *gorm.DB

	mu   sync.Mutex
	held map[string]bool
	// ensured memoizes subscribers whose checkpoint row is known to exist, so
	// the create-if-missing insert runs once per subscriber per store.
	ensured map[string]bool
}

var _ subscriptions.CheckpointStore = (*AtLeastOnceCheckpointStore)(nil)

// NewAtLeastOnceCheckpointStore creates the store, auto-migrating the shared
// subscriber_checkpoints table (a no-op when pericarp's store already has).
func NewAtLeastOnceCheckpointStore(db *gorm.DB) (*AtLeastOnceCheckpointStore, error) {
	if db == nil {
		return nil, fmt.Errorf("at-least-once checkpoint store: nil database")
	}
	if err := db.AutoMigrate(&subscriptions.GormCheckpointModel{}); err != nil {
		return nil, fmt.Errorf("at-least-once checkpoint store: migrate subscriber_checkpoints: %w", err)
	}
	return &AtLeastOnceCheckpointStore{
		db:      db,
		held:    map[string]bool{},
		ensured: map[string]bool{},
	}, nil
}

// Acquire begins a cycle: it creates the checkpoint row at 0 if it does not
// exist and reads the committed position. acquired is false while another
// batch for the same subscriber is in flight in this process.
func (s *AtLeastOnceCheckpointStore) Acquire(
	ctx context.Context, subscriber string,
) (subscriptions.Batch, bool, error) {
	s.mu.Lock()
	if s.held[subscriber] {
		s.mu.Unlock()
		return nil, false, nil
	}
	s.held[subscriber] = true
	ensured := s.ensured[subscriber]
	s.mu.Unlock()

	release := func() {
		s.mu.Lock()
		delete(s.held, subscriber)
		s.mu.Unlock()
	}
	if !ensured {
		if err := s.ensure(ctx, subscriber); err != nil {
			release()
			return nil, false, err
		}
		s.mu.Lock()
		s.ensured[subscriber] = true
		s.mu.Unlock()
	}
	row, err := s.row(s.db.WithContext(ctx), subscriber)
	if err != nil {
		release()
		return nil, false, err
	}
	return &atLeastOnceBatch{store: s, subscriber: subscriber, position: row.Position, revision: row.UpdatedAt}, true, nil
}

// row reads the subscriber's checkpoint row; a missing row reads as position 0
// with a zero revision.
func (s *AtLeastOnceCheckpointStore) row(db *gorm.DB, subscriber string) (subscriptions.GormCheckpointModel, error) {
	var rows []subscriptions.GormCheckpointModel
	if err := db.Where("subscriber = ?", subscriber).Find(&rows).Error; err != nil {
		return subscriptions.GormCheckpointModel{}, fmt.Errorf("failed to read checkpoint: %w", err)
	}
	if len(rows) == 0 {
		return subscriptions.GormCheckpointModel{Subscriber: subscriber}, nil
	}
	return rows[0], nil
}

// Position returns the subscriber's committed checkpoint (0 if unknown).
func (s *AtLeastOnceCheckpointStore) Position(ctx context.Context, subscriber string) (int64, error) {
	var rows []subscriptions.GormCheckpointModel
	if err := s.db.WithContext(ctx).Where("subscriber = ?", subscriber).Find(&rows).Error; err != nil {
		return 0, fmt.Errorf("failed to read checkpoint: %w", err)
	}
	if len(rows) == 0 {
		return 0, nil
	}
	return rows[0].Position, nil
}

// Reset sets the subscriber's checkpoint, creating the row if needed. A batch
// in flight is not blocked: its Commit sees that the checkpoint moved and
// abandons the advance, so the reset always wins.
func (s *AtLeastOnceCheckpointStore) Reset(ctx context.Context, subscriber string, position int64) error {
	now := time.Now()
	err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "subscriber"}},
		DoUpdates: clause.Assignments(map[string]any{"position": position, "updated_at": now}),
	}).Create(&subscriptions.GormCheckpointModel{Subscriber: subscriber, Position: position, UpdatedAt: now}).Error
	if err != nil {
		return fmt.Errorf("failed to reset checkpoint for %q: %w", subscriber, err)
	}
	return nil
}

// ensure creates the checkpoint row at 0 when it does not exist; an existing
// row — including one StartAtHead seeded at the feed head — is never moved.
func (s *AtLeastOnceCheckpointStore) ensure(ctx context.Context, subscriber string) error {
	err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "subscriber"}},
		DoNothing: true,
	}).Create(&subscriptions.GormCheckpointModel{Subscriber: subscriber, Position: 0, UpdatedAt: time.Now()}).Error
	if err != nil {
		return fmt.Errorf("failed to ensure checkpoint row for %q: %w", subscriber, err)
	}
	return nil
}

// atLeastOnceBatch is one cycle of an AtLeastOnceCheckpointStore. It holds no
// transaction, so handlers run with their own context unchanged.
type atLeastOnceBatch struct {
	store      *AtLeastOnceCheckpointStore
	subscriber string
	position   int64
	// revision is the row's updated_at at Acquire. A Reset rewrites it even
	// when it writes the same position, so Commit can tell a reset happened.
	revision time.Time

	mu   sync.Mutex
	done bool
}

func (b *atLeastOnceBatch) Position() int64 { return b.position }

// HandlerContext returns ctx unchanged: no batch transaction is attached, so
// subscriptions.TxFromContext is nil in the handler and every write it makes
// takes its own short transaction through the write gate.
func (b *atLeastOnceBatch) HandlerContext(ctx context.Context) context.Context { return ctx }

// Commit advances the checkpoint in one short transaction, only if the row has
// not been written since Acquire — neither moved nor reset, even to the same
// position (a concurrent Reset wins; the batch then replays from it). The read
// and the update share one transaction, which on SQLite (_txlock=immediate)
// holds the write lock from BEGIN, so a Reset from another process lands
// wholly before or wholly after it.
func (b *atLeastOnceBatch) Commit(ctx context.Context, position int64) error {
	if !b.markDone() {
		return fmt.Errorf("batch for subscriber %q already finished", b.subscriber)
	}
	// Release the hold only after the advance, so the next cycle never reads
	// the position this one is still writing.
	defer b.release()
	moved := fmt.Errorf("checkpoint for subscriber %q moved during the batch "+
		"(a concurrent reset, possibly to the same position); advance abandoned", b.subscriber)
	return b.store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row, err := b.store.row(tx, b.subscriber)
		if err != nil {
			return err
		}
		if row.Position != b.position || !row.UpdatedAt.Equal(b.revision) {
			return moved
		}
		res := tx.Model(&subscriptions.GormCheckpointModel{}).
			Where("subscriber = ? AND position = ?", b.subscriber, b.position).
			Updates(map[string]any{"position": position, "updated_at": time.Now()})
		if res.Error != nil {
			return fmt.Errorf("failed to advance checkpoint: %w", res.Error)
		}
		if res.RowsAffected != 1 {
			return moved
		}
		return nil
	})
}

// Rollback abandons the cycle. The checkpoint stays where it was; writes the
// handlers already made stay too — that is the at-least-once contract.
func (b *atLeastOnceBatch) Rollback() error {
	if b.markDone() {
		b.release()
	}
	return nil
}

// Savepoint is a no-op: there is no batch transaction to mark.
func (b *atLeastOnceBatch) Savepoint(context.Context, string) error { return nil }

// RollbackToSavepoint is a no-op: there is no batch transaction to roll back.
func (b *atLeastOnceBatch) RollbackToSavepoint(context.Context, string) error { return nil }

// markDone marks the batch finished, reporting false when it already was.
func (b *atLeastOnceBatch) markDone() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		return false
	}
	b.done = true
	return true
}

// release drops the subscriber's in-process hold so the next cycle can begin.
func (b *atLeastOnceBatch) release() {
	b.store.mu.Lock()
	delete(b.store.held, b.subscriber)
	b.store.mu.Unlock()
}
