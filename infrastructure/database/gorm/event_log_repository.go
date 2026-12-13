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
	"strings"
	"time"

	"github.com/wepala/weos/v3/domain/repositories"

	pericarpdomain "github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/infrastructure"
	"go.uber.org/fx"
	"gorm.io/gorm"
)

// eventLogIndexes are the read-model indexes the episodic query surface needs.
// CREATE INDEX IF NOT EXISTS is supported by both SQLite and Postgres, and the
// events table itself is owned (and migrated) by pericarp, so plain idempotent
// DDL mirrors how pericarp manages that table's own indexes.
var eventLogIndexes = []string{
	"CREATE INDEX IF NOT EXISTS idx_events_created_at ON events (created_at)",
	"CREATE INDEX IF NOT EXISTS idx_events_event_type ON events (event_type)",
}

// EventLogRepository queries the pericarp events table read-only.
type EventLogRepository struct {
	db *gorm.DB
	// resources is the account fence's reader (story wm-lj4hjr.4). Nil, or
	// with the fence unarmed, the log reads as it did before the fence.
	resources *ResourceRepository
}

// SetResourceRepository gives the event log the resource repository whose
// account fence its reads apply (application wires it once at start). A
// repository that is not this package's leaves the log unfenced, which
// Fenced reports.
func (r *EventLogRepository) SetResourceRepository(repo repositories.ResourceRepository) {
	if rr, ok := repo.(*ResourceRepository); ok {
		r.resources = rr
	}
}

// Fenced reports whether the log holds a resource repository whose account
// fence its reads apply. A log that is not fenced reads every account's
// events even when the fence is armed; the application refuses to start in
// ACCOUNT_MODE=shared in that state (finding wm-8p9qjt).
func (r *EventLogRepository) Fenced() bool {
	return r.resources != nil
}

// fence narrows q to the events of the caller's own account's records when
// the account fence is armed (see ResourceRepository.accountRecordIDs).
func (r *EventLogRepository) fence(ctx context.Context, q *gorm.DB) (*gorm.DB, error) {
	if r.resources == nil {
		return q, nil
	}
	sub, ok, err := r.resources.accountRecordIDs(ctx)
	if err != nil || !ok {
		return q, err
	}
	return q.Where("aggregate_id IN (?)", sub), nil
}

// EventLogRepositoryResult holds the repository for Fx injection.
type EventLogRepositoryResult struct {
	fx.Out
	Repository repositories.EventLogRepository
}

// ProvideEventLogRepository builds the read-only event-log repository and
// ensures its read-model indexes exist. It must construct after the event
// store so the events table is already migrated.
func ProvideEventLogRepository(params struct {
	fx.In
	DB *gorm.DB
	// EventStore is unused directly; depending on it orders construction
	// after pericarp has migrated the events table the indexes target.
	EventStore pericarpdomain.EventStore
}) (EventLogRepositoryResult, error) {
	for _, ddl := range eventLogIndexes {
		if err := params.DB.Exec(ddl).Error; err != nil {
			return EventLogRepositoryResult{}, fmt.Errorf("failed to create event log index: %w", err)
		}
	}
	return EventLogRepositoryResult{Repository: &EventLogRepository{db: params.DB}}, nil
}

// Query returns events matching the filter in ascending (created_at, id)
// order with cursor pagination.
func (r *EventLogRepository) Query(
	ctx context.Context, filter repositories.EventLogFilter,
) (*repositories.PaginatedResponse[repositories.EventLogEntry], error) {
	limit := filter.Limit
	if limit <= 0 {
		return nil, fmt.Errorf("event log query limit must be positive, got %d", limit)
	}

	q, err := r.fence(ctx, r.db.WithContext(ctx).Model(&infrastructure.GormEventModel{}))
	if err != nil {
		return nil, err
	}
	q = applyEventLogFilter(q, filter)
	if filter.Cursor != "" {
		cd, err := decodeCursor(filter.Cursor)
		if err != nil {
			return nil, fmt.Errorf("validation error: invalid cursor: %w", err)
		}
		after, err := time.Parse(time.RFC3339Nano, cd.Value)
		if err != nil {
			return nil, fmt.Errorf("validation error: invalid cursor: %w", err)
		}
		q = q.Where("created_at > ? OR (created_at = ? AND id > ?)", after, after, cd.ID)
	}

	var rows []infrastructure.GormEventModel
	if err := q.Order("created_at ASC, id ASC").Limit(limit + 1).Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("event log query failed: %w", err)
	}

	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	resp := &repositories.PaginatedResponse[repositories.EventLogEntry]{
		Data:    make([]repositories.EventLogEntry, 0, len(rows)),
		Limit:   limit,
		HasMore: hasMore,
	}
	for _, m := range rows {
		resp.Data = append(resp.Data, repositories.EventLogEntry{
			ID:          m.ID,
			AggregateID: m.AggregateID,
			EventType:   m.EventType,
			CreatedAt:   m.CreatedAt,
			Payload:     m.Payload,
		})
	}
	if hasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		resp.Cursor = encodeCursor(last.CreatedAt.UTC().Format(time.RFC3339Nano), last.ID)
	}
	return resp, nil
}

// GetByID returns one event row by its raw store ID, nil when absent.
func (r *EventLogRepository) GetByID(
	ctx context.Context, id string,
) (*repositories.EventLogEntry, error) {
	var rows []infrastructure.GormEventModel
	q, err := r.fence(ctx, r.db.WithContext(ctx).Model(&infrastructure.GormEventModel{}))
	if err != nil {
		return nil, err
	}
	err = q.Where("id = ?", id).Limit(1).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("event lookup failed: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	entry := entryFromModel(rows[0])
	return &entry, nil
}

// Recent returns up to max events, newest first with an id tie-break, as the
// similarity ranking's deterministic candidate window.
func (r *EventLogRepository) Recent(
	ctx context.Context, max int,
) ([]repositories.EventLogEntry, error) {
	if max <= 0 {
		return nil, fmt.Errorf("recent events window must be positive, got %d", max)
	}
	var rows []infrastructure.GormEventModel
	q, err := r.fence(ctx, r.db.WithContext(ctx).Model(&infrastructure.GormEventModel{}))
	if err != nil {
		return nil, err
	}
	err = q.Order("created_at DESC, id DESC").Limit(max).Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("recent events query failed: %w", err)
	}
	entries := make([]repositories.EventLogEntry, 0, len(rows))
	for _, m := range rows {
		entries = append(entries, entryFromModel(m))
	}
	return entries, nil
}

func entryFromModel(m infrastructure.GormEventModel) repositories.EventLogEntry {
	return repositories.EventLogEntry{
		ID:          m.ID,
		AggregateID: m.AggregateID,
		EventType:   m.EventType,
		CreatedAt:   m.CreatedAt,
		Payload:     m.Payload,
	}
}

// applyEventLogFilter adds the combinable WHERE clauses. The resource-type
// filter leans only on the urn:<typeSlug>:<ksuid> URN shape — no payload
// indexing, which diverges between SQLite and Postgres.
func applyEventLogFilter(q *gorm.DB, filter repositories.EventLogFilter) *gorm.DB {
	if !filter.From.IsZero() {
		q = q.Where("created_at >= ?", filter.From)
	}
	if !filter.Until.IsZero() {
		q = q.Where("created_at < ?", filter.Until)
	}
	if len(filter.Anchors) > 0 {
		// An anchor matches as the aggregate directly (synchronous — no
		// projection lag for an aggregate's own events) or through the
		// event-reference projection for payload references.
		q = q.Where(
			"aggregate_id IN ? OR id IN (SELECT event_id FROM event_references WHERE resource_urn IN ?)",
			filter.Anchors, filter.Anchors)
	}
	if filter.EventType != "" {
		q = q.Where("event_type = ?", filter.EventType)
	}
	if filter.TypeSlug != "" {
		q = q.Where(`aggregate_id LIKE ? ESCAPE '\'`, "urn:"+escapeLike(filter.TypeSlug)+":%")
	}
	return q
}

// escapeLike escapes LIKE wildcards in a user-supplied slug so slugs like
// blog_post match literally. The explicit ESCAPE '\' clause in the query
// makes the escaping portable across SQLite and Postgres.
func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "%", `\%`)
	return strings.ReplaceAll(s, "_", `\_`)
}
