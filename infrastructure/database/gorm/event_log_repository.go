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

	"github.com/wepala/weos/v3/domain/entities"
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

// deletedAccountIndex is the partial index the deleted-record rule finds a
// caller's deletions by (EventLogRepository.deletedRecordsCreatedBy): the
// Resource.Deleted rows alone, keyed by the account stamped on each. The
// expression differs per dialect and must be the one the rule's query reads
// (payloadFieldOf), or the planner cannot use it. It holds one entry per
// deletion, so it costs writes nothing but a delete's.
func deletedAccountIndex(db *gorm.DB) string {
	return "CREATE INDEX IF NOT EXISTS idx_events_deleted_account ON events ((" +
		payloadFieldOf(db, "", "AccountID") + ")) WHERE event_type = '" + resourceDeletedEventType + "'"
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

// fence narrows q to the events the caller recalls when the account fence is
// armed. It is the one place every episodic read is fenced: Query (episodic
// recall), GetByID (episodic_event_get, and the seed of episodic_similar) and
// Recent (episodic_similar's candidates) all read through it.
//
// An event is recalled when its aggregate's record is in the caller's own
// account (ResourceRepository.accountRecordIDs). A deleted record has no row
// there, so its history would leave its owner's recall with it. Finding
// wm-u3jhal ruled that it stays for the person who created it: the whole
// history of a record she created and that was deleted in her account
// (deletedRecordsCreatedBy) is recalled, as the live record's whole history
// was, adopted and pre-stamp events included (finding wm-qqpww7). Everyone
// else — another member, an admin, a read grant, work done for the whole
// account, another account — still gets nothing about it.
func (r *EventLogRepository) fence(ctx context.Context, q *gorm.DB) (*gorm.DB, error) {
	if r.resources == nil {
		return q, nil
	}
	sub, scope, ok, err := r.resources.accountRecordIDs(ctx)
	if err != nil || !ok {
		return q, err
	}
	created := r.deletedRecordsCreatedBy(ctx, scope)
	if created == nil {
		return q.Where("aggregate_id IN (?)", sub), nil
	}
	// One IN over both sets, at the top level, so PostgreSQL semi-joins it
	// and reads events through the aggregate_id index; an IN inside an OR it
	// can only test row by row, over the whole log (finding wm-6caw6j).
	return q.Where("aggregate_id IN (? UNION ALL ?)", sub, created), nil
}

// The stored names of the resource events the deleted-record rule reads.
var (
	resourceCreatedEventType   = entities.ResourceCreated{}.EventType()
	resourceDeletedEventType   = entities.ResourceDeleted{}.EventType()
	resourcePublishedEventType = entities.ResourcePublished{}.EventType()
	tripleDeletedEventType     = entities.TripleDeleted{}.EventType()
)

// deletedRecordsCreatedBy is the subquery of the deleted records whose
// creator is the person scope names. An aggregate is one when all of these
// hold:
//
//   - it has a Resource.Deleted stamped with the scope's account, and every
//     event after it is that deletion's own: the record was in her account
//     when it was deleted, which is where its live row showed her its whole
//     history;
//   - it has no row in resources (a live row is the account rule's to judge);
//   - its event 1 is a Resource.Created naming that person as the creator,
//     and it has no other Resource.Created: an id created a second time could
//     carry another person's history under her creation, so it stays hidden.
//
// A deletion's own events are the ones the resource service's delete
// (stageDelete, the one writer of Resource.Deleted) commits with it: a
// Triple.Deleted per triple the record held, then Resource.Published. They
// are tied to it exactly — the same non-empty transaction id, one of those
// two types, and the same account stamp (finding wm-uwretl). Any other event
// after the deletion — a Resource.Created or Resource.Updated, an event of a
// later transaction, an event stamped by another account, or an event with
// no transaction to tie it — hides the record whole.
//
// It is nil when the scope names no person, or is work done for the whole
// account: the rule is the creator's alone. A record whose first event is
// gone or is not its Resource.Created has no creator it can read, and stays
// hidden.
//
// Its cost is bounded by the caller's own account's deletions, not by the
// log or the instance (finding wm-6caw6j). The deletions are found through
// the partial index on their stamped account (deletedAccountIndex), each
// one's row through the resources key, and its creation through the unique
// (aggregate_id, sequence_no) index — Resource.Created is always an
// aggregate's event 1 — so one creator is parsed per deletion in the account.
// pericarp's events table has no account column, so the stamp (story
// wm-lj4hjr.1) and the creator are read from the payload.
func (r *EventLogRepository) deletedRecordsCreatedBy(
	ctx context.Context, scope *repositories.VisibilityScope,
) *gorm.DB {
	if scope.AgentID == "" || scope.AccountWide {
		return nil
	}
	return r.db.WithContext(ctx).Table("events AS d").Select("d.aggregate_id").
		Where("d.event_type = ? AND "+payloadFieldOf(r.db, "d", "AccountID")+" = ?",
			resourceDeletedEventType, scope.AccountID).
		Where("NOT EXISTS (SELECT 1 FROM resources WHERE resources.id = d.aggregate_id)").
		Where("NOT EXISTS (SELECT 1 FROM events AS l WHERE l.aggregate_id = d.aggregate_id"+
			" AND l.sequence_no > d.sequence_no AND NOT (COALESCE(d.transaction_id, '') <> ''"+
			" AND COALESCE(l.transaction_id, '') = d.transaction_id AND l.event_type IN (?, ?)"+
			" AND COALESCE("+payloadFieldOf(r.db, "l", "AccountID")+", '') = ?))",
			tripleDeletedEventType, resourcePublishedEventType, scope.AccountID).
		Where("EXISTS (SELECT 1 FROM events AS c WHERE c.aggregate_id = d.aggregate_id AND c.sequence_no = 1"+
			" AND c.event_type = ? AND "+payloadFieldOf(r.db, "c", "CreatedBy")+" = ?)",
			resourceCreatedEventType, scope.AgentID).
		Where("NOT EXISTS (SELECT 1 FROM events AS again WHERE again.aggregate_id = d.aggregate_id"+
			" AND again.sequence_no > 1 AND again.event_type = ?)", resourceCreatedEventType)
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
	for _, ddl := range append(append([]string(nil), eventLogIndexes...), deletedAccountIndex(params.DB)) {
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
