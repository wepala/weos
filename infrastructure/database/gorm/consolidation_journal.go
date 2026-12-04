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

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// consolidationJournalTable is the table behind the consolidation journal. The
// account purger deletes an erased account's rows from it by resource_id.
const consolidationJournalTable = "consolidation_pending_episodes"

// ConsolidationPendingEpisode is one episode whose planned fact writes are in
// flight. The plan holds statements distilled from a person's notes, so the
// row is removed as soon as the episode's writes land, and account erasure
// removes it with the account's resources.
type ConsolidationPendingEpisode struct {
	EpisodeKey string    `gorm:"primaryKey;column:episode_key"`
	ResourceID string    `gorm:"column:resource_id;index"`
	Plan       string    `gorm:"column:plan;not null"`
	CreatedAt  time.Time `gorm:"column:created_at"`
}

// TableName returns the journal's table name.
func (ConsolidationPendingEpisode) TableName() string { return consolidationJournalTable }

// ConsolidationJournal is the gorm implementation of
// repositories.ConsolidationJournal. Each call is one short statement; none
// is held across a model call.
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

// Begin records the plan unless the episode already has one, then returns the
// plan on record.
func (j *ConsolidationJournal) Begin(ctx context.Context, episodeKey, resourceID string, plan []byte) ([]byte, error) {
	err := j.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "episode_key"}},
		DoNothing: true,
	}).Create(&ConsolidationPendingEpisode{
		EpisodeKey: episodeKey,
		ResourceID: resourceID,
		Plan:       string(plan),
		CreatedAt:  time.Now().UTC(),
	}).Error
	if err != nil {
		return nil, fmt.Errorf("consolidation journal: record plan for %s: %w", episodeKey, err)
	}
	stored, ok, err := j.Pending(ctx, episodeKey)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("consolidation journal: plan for %s vanished after it was recorded", episodeKey)
	}
	return stored, nil
}

// Pending returns the episode's plan, if one is recorded.
func (j *ConsolidationJournal) Pending(ctx context.Context, episodeKey string) ([]byte, bool, error) {
	var rows []ConsolidationPendingEpisode
	if err := j.db.WithContext(ctx).Where("episode_key = ?", episodeKey).Limit(1).Find(&rows).Error; err != nil {
		return nil, false, fmt.Errorf("consolidation journal: read plan for %s: %w", episodeKey, err)
	}
	if len(rows) == 0 {
		return nil, false, nil
	}
	return []byte(rows[0].Plan), true, nil
}

// Advance replaces the episode's plan with one that marks the writes landed so
// far. Updating a plan that is not there is not an error.
func (j *ConsolidationJournal) Advance(ctx context.Context, episodeKey string, plan []byte) error {
	err := j.db.WithContext(ctx).Model(&ConsolidationPendingEpisode{}).
		Where("episode_key = ?", episodeKey).Update("plan", string(plan)).Error
	if err != nil {
		return fmt.Errorf("consolidation journal: advance plan for %s: %w", episodeKey, err)
	}
	return nil
}

// Finish removes the episode's plan. Removing a plan that is not there is not
// an error: a retried Finish after a lost reply must succeed.
func (j *ConsolidationJournal) Finish(ctx context.Context, episodeKey string) error {
	err := j.db.WithContext(ctx).Where("episode_key = ?", episodeKey).
		Delete(&ConsolidationPendingEpisode{}).Error
	if err != nil {
		return fmt.Errorf("consolidation journal: clear plan for %s: %w", episodeKey, err)
	}
	return nil
}
