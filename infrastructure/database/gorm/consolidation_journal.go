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
	"time"

	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// consolidationJournalTable is the table behind the consolidation journal. The
// account purger deletes an erased account's rows from it by resource_id —
// plans in flight and completion markers alike.
const consolidationJournalTable = "consolidation_pending_episodes"

// ConsolidationPendingEpisode is one episode's journal row: its plan while the
// planned fact writes are in flight, then a completion marker with no plan
// until the consolidation checkpoint is durably past Position. The plan holds
// statements distilled from a person's notes, so it is dropped as soon as the
// episode's writes land, and account erasure removes the row with the
// account's resources.
type ConsolidationPendingEpisode struct {
	EpisodeKey string    `gorm:"primaryKey;column:episode_key"`
	ResourceID string    `gorm:"column:resource_id;index"`
	Position   int64     `gorm:"column:position;not null;default:0"`
	Completed  bool      `gorm:"column:completed;not null;default:false;index"`
	Plan       string    `gorm:"column:plan;not null"`
	CreatedAt  time.Time `gorm:"column:created_at"`
}

// TableName returns the journal's table name.
func (ConsolidationPendingEpisode) TableName() string { return consolidationJournalTable }

// ConsolidationJournal is the gorm implementation of
// repositories.ConsolidationJournal. Each call is one short statement; none
// is held across a model call. Inside a subscriber batch transaction (the
// Postgres path, where the consolidation group keeps the batch transaction)
// every call joins it, so a failed attempt's rollback undoes its journal
// writes together with its fact writes.
type ConsolidationJournal struct {
	db *gorm.DB
}

var _ repositories.ConsolidationJournal = (*ConsolidationJournal)(nil)

// NewConsolidationJournal creates the journal, auto-migrating its table.
func NewConsolidationJournal(db *gorm.DB) (*ConsolidationJournal, error) {
	if db == nil {
		return nil, fmt.Errorf("consolidation journal: nil database")
	}
	if err := db.AutoMigrate(&ConsolidationPendingEpisode{}); err != nil {
		return nil, fmt.Errorf("consolidation journal: migrate %s: %w", consolidationJournalTable, err)
	}
	return &ConsolidationJournal{db: db}, nil
}

// ProvideConsolidationJournal is the Fx provider for the journal.
func ProvideConsolidationJournal(db *gorm.DB) (repositories.ConsolidationJournal, error) {
	return NewConsolidationJournal(db)
}

// conn returns the handle a journal call must use: the subscriber's batch
// transaction when the context carries one, so the journal commits and rolls
// back with the fact writes made through it (and, on SQLite, does not wait on
// the write gate the batch already holds); the pooled handle otherwise. Same
// contract as ResourceRepository.writeDB.
func (j *ConsolidationJournal) conn(ctx context.Context) *gorm.DB {
	if tx := subscriptions.TxFromContext(ctx); tx != nil {
		return tx.WithContext(ctx)
	}
	return j.db.WithContext(ctx)
}

// Begin records the plan unless the episode is already on record, then
// returns the entry on record.
func (j *ConsolidationJournal) Begin(
	ctx context.Context, episodeKey, resourceID string, position int64, plan []byte,
) (repositories.ConsolidationEpisode, error) {
	err := j.conn(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "episode_key"}},
		DoNothing: true,
	}).Create(&ConsolidationPendingEpisode{
		EpisodeKey: episodeKey,
		ResourceID: resourceID,
		Position:   position,
		Plan:       string(plan),
		CreatedAt:  time.Now().UTC(),
	}).Error
	if err != nil {
		return repositories.ConsolidationEpisode{}, fmt.Errorf(
			"consolidation journal: record plan for %s: %w", episodeKey, err)
	}
	stored, ok, err := j.Lookup(ctx, episodeKey)
	if err != nil {
		return repositories.ConsolidationEpisode{}, err
	}
	if !ok {
		return repositories.ConsolidationEpisode{}, fmt.Errorf(
			"consolidation journal: plan for %s vanished after it was recorded", episodeKey)
	}
	return stored, nil
}

// Lookup returns the episode's entry, if one is recorded.
func (j *ConsolidationJournal) Lookup(
	ctx context.Context, episodeKey string,
) (repositories.ConsolidationEpisode, bool, error) {
	var rows []ConsolidationPendingEpisode
	if err := j.conn(ctx).Where("episode_key = ?", episodeKey).Limit(1).Find(&rows).Error; err != nil {
		return repositories.ConsolidationEpisode{}, false, fmt.Errorf(
			"consolidation journal: read plan for %s: %w", episodeKey, err)
	}
	if len(rows) == 0 {
		return repositories.ConsolidationEpisode{}, false, nil
	}
	if rows[0].Completed {
		return repositories.ConsolidationEpisode{Complete: true}, true, nil
	}
	return repositories.ConsolidationEpisode{Plan: []byte(rows[0].Plan)}, true, nil
}

// Advance replaces the episode's plan with one that marks the writes landed so
// far. Updating a plan that is not there, or no longer in flight, is not an
// error and changes nothing.
func (j *ConsolidationJournal) Advance(ctx context.Context, episodeKey string, plan []byte) error {
	err := j.conn(ctx).Model(&ConsolidationPendingEpisode{}).
		Where("episode_key = ? AND completed = ?", episodeKey, false).Update("plan", string(plan)).Error
	if err != nil {
		return fmt.Errorf("consolidation journal: advance plan for %s: %w", episodeKey, err)
	}
	return nil
}

// Complete marks the episode complete and drops its plan's text. Completing
// an episode that is not there, or already complete, is not an error: a
// retried Complete after a lost reply must succeed.
func (j *ConsolidationJournal) Complete(ctx context.Context, episodeKey string) error {
	err := j.conn(ctx).Model(&ConsolidationPendingEpisode{}).
		Where("episode_key = ?", episodeKey).
		Updates(map[string]any{"completed": true, "plan": ""}).Error
	if err != nil {
		return fmt.Errorf("consolidation journal: complete plan for %s: %w", episodeKey, err)
	}
	return nil
}

// Discard removes the episode's row, in flight or complete. Removing a row
// that is not there is not an error.
func (j *ConsolidationJournal) Discard(ctx context.Context, episodeKey string) error {
	err := j.conn(ctx).Where("episode_key = ?", episodeKey).Delete(&ConsolidationPendingEpisode{}).Error
	if err != nil {
		return fmt.Errorf("consolidation journal: discard %s: %w", episodeKey, err)
	}
	return nil
}

// Collect removes the completion markers at or before position. Rows still in
// flight are kept whatever their position.
func (j *ConsolidationJournal) Collect(ctx context.Context, position int64) error {
	err := j.conn(ctx).Where("completed = ? AND position <= ?", true, position).
		Delete(&ConsolidationPendingEpisode{}).Error
	if err != nil {
		return fmt.Errorf("consolidation journal: collect completed episodes up to %d: %w", position, err)
	}
	return nil
}
