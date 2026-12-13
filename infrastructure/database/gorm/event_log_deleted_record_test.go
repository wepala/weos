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
	"encoding/json"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/models"
	"github.com/wepala/weos/v3/internal/testpg"

	pericarpdomain "github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/infrastructure"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Finding wm-u3jhal (ruling of 2026-12-13): once the account fence is armed,
// a deleted record's events stay in episodic recall for the person who
// created the record, admitted by the account stamped on each event.
// Everyone else still gets nothing about it.

// deletedRecordLog is an event log over newFenceRepoOn's records on db, with
// the histories pericarp's store keeps for them. Each history but the
// hand-written ones is recorded by the resource aggregate itself, so the
// payloads carry the field names the real rails store.
//
//   - mara-1, jo-1, dana-1: live records (Created).
//   - mara-gone: mara's in acct-mara, updated, then deleted; jo holds a stale
//     read grant on it.
//   - jo-gone: jo's in acct-mara, deleted.
//   - dana-gone: dana's in acct-dana, deleted.
//   - nobody-gone: written with no creator in acct-mara, deleted.
//   - mara-side: mara's in acct-side (her second account), deleted.
//   - mara-legacy: mara's in acct-mara, deleted; its update was stored before
//     events carried their account, so it has no stamp.
//   - mara-orphan: an update and a deletion stamped acct-mara with no
//     Resource.Created, so no creator can be read.
func deletedRecordLog(t *testing.T, db *gorm.DB, fence repositories.ReadFence) *EventLogRepository {
	t.Helper()
	resources := newFenceRepoOn(t, db, fence)
	if err := db.AutoMigrate(&models.EventReference{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO account_members VALUES ('acct-side', 'mara', 'owner')").Error; err != nil {
		t.Fatal(err)
	}
	store, err := infrastructure.NewGormEventStore(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	appendAll := func(aggregate string, events []pericarpdomain.EventEnvelope[any]) {
		t.Helper()
		if err := store.Append(ctx, aggregate, -1, events...); err != nil {
			t.Fatalf("append %s: %v", aggregate, err)
		}
	}
	data := json.RawMessage(`{"name":"x"}`)
	record := func(id, createdBy, account string, deleted bool) {
		t.Helper()
		r, err := new(entities.Resource).With(id, "task", data, createdBy, account)
		if err != nil {
			t.Fatal(err)
		}
		if id == "urn:task:mara-gone" {
			if err := r.Update(json.RawMessage(`{"name":"y"}`)); err != nil {
				t.Fatal(err)
			}
		}
		if deleted {
			if err := r.MarkDeleted(); err != nil {
				t.Fatal(err)
			}
			// The projection: the row was written, and the deletion removed it.
			if err := resources.Save(ctx, makeTestResourceForAgent(t, id, "task", `{"name":"x"}`, createdBy, account)); err != nil {
				t.Fatal(err)
			}
			if err := resources.Delete(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		appendAll(id, r.GetUncommittedEvents())
	}
	record("urn:task:mara-1", "mara", "acct-mara", false)
	record("urn:task:jo-1", "jo", "acct-mara", false)
	record("urn:task:dana-1", "dana", "acct-dana", false)
	record("urn:task:mara-gone", "mara", "acct-mara", true)
	record("urn:task:jo-gone", "jo", "acct-mara", true)
	record("urn:task:dana-gone", "dana", "acct-dana", true)
	record("urn:task:nobody-gone", "", "acct-mara", true)
	record("urn:task:mara-side", "mara", "acct-side", true)

	grant := models.ResourcePermission{
		ID: "perm-jo-mara-gone", ResourceID: "urn:task:mara-gone", AgentID: "jo", Actions: `["read"]`, GrantedBy: "mara",
	}
	if err := db.Create(&grant).Error; err != nil {
		t.Fatal(err)
	}

	hand := func(aggregate string, payloads ...[2]any) {
		t.Helper()
		base := time.Now()
		events := make([]pericarpdomain.EventEnvelope[any], 0, len(payloads))
		for i, p := range payloads {
			events = append(events, pericarpdomain.EventEnvelope[any]{
				ID:          aggregate + "#" + p[0].(string),
				AggregateID: aggregate, EventType: p[0].(string), Payload: p[1], SequenceNo: i + 1,
				Created: base.Add(time.Duration(i) * time.Millisecond),
			})
		}
		appendAll(aggregate, events)
	}
	hand("urn:task:mara-legacy",
		[2]any{"Resource.Created", map[string]any{"TypeSlug": "task", "CreatedBy": "mara", "AccountID": "acct-mara"}},
		[2]any{"Resource.Updated", map[string]any{"Data": map[string]any{"name": "y"}}},
		[2]any{"Resource.Deleted", map[string]any{"AccountID": "acct-mara"}})
	hand("urn:task:mara-orphan",
		[2]any{"Resource.Updated", map[string]any{"Data": map[string]any{"name": "y"}, "AccountID": "acct-mara"}},
		[2]any{"Resource.Deleted", map[string]any{"AccountID": "acct-mara"}})

	log := &EventLogRepository{db: db}
	log.SetResourceRepository(resources)
	return log
}

// deletedRecordEvents is every event deletedRecordLog stores.
const deletedRecordEvents = 19

// recalledEvents names each recalled event aggregate:type, with the URN's
// "urn:task:" and the type's "Resource." trimmed, sorted.
func recalledEvents(entries []repositories.EventLogEntry) string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, strings.TrimPrefix(e.AggregateID, "urn:task:")+":"+strings.TrimPrefix(e.EventType, "Resource."))
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func recallAll(t *testing.T, log *EventLogRepository, ctx context.Context) string {
	t.Helper()
	page, err := log.Query(ctx, repositories.EventLogFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return recalledEvents(page.Data)
}

func recallCount(t *testing.T, log *EventLogRepository, ctx context.Context) int {
	t.Helper()
	page, err := log.Query(ctx, repositories.EventLogFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	return len(page.Data)
}

// deletedEventID is the id of the stored Resource.Deleted event of aggregate.
func deletedEventID(t *testing.T, db *gorm.DB, aggregate string) string {
	t.Helper()
	var id string
	if err := db.Table("events").Select("id").
		Where("aggregate_id = ? AND event_type = ?", aggregate, "Resource.Deleted").Scan(&id).Error; err != nil || id == "" {
		t.Fatalf("the deletion of %s = %q, %v", aggregate, id, err)
	}
	return id
}

// Mara's recall in acct-mara under a member-private fence: her live record,
// and every stamped event of the records she created there and deleted.
const maraRecallsInHerAccount = "mara-1:Created," +
	"mara-gone:Created,mara-gone:Deleted,mara-gone:Updated," +
	"mara-legacy:Created,mara-legacy:Deleted"

// checkCreatorRecallsTheDeletedRecord is the owner's case, the other
// member's, and the cross-account case on db, an empty database of either
// dialect.
func checkCreatorRecallsTheDeletedRecord(t *testing.T, db func() *gorm.DB) {
	t.Helper()
	private := stubReadFence{armed: true, shared: map[string]bool{}}
	mara := asAgent(t.Context(), "mara", "acct-mara")

	t.Run("the creator recalls the whole history, the deletion included", func(t *testing.T) {
		log := deletedRecordLog(t, db(), private)
		if got := recallAll(t, log, mara); got != maraRecallsInHerAccount {
			t.Errorf("mara in acct-mara = %s\nwant %s", got, maraRecallsInHerAccount)
		}
		if e, err := log.GetByID(mara, deletedEventID(t, log.db, "urn:task:mara-gone")); err != nil || e == nil {
			t.Errorf("mara, her record's deletion by id = %v, %v; want it", e, err)
		}
		recent, err := log.Recent(mara, 100)
		if err != nil {
			t.Fatal(err)
		}
		if got := recalledEvents(recent); got != maraRecallsInHerAccount {
			t.Errorf("mara, recent = %s\nwant %s", got, maraRecallsInHerAccount)
		}
		page, err := log.Query(mara, repositories.EventLogFilter{Limit: 100, Anchors: []string{"urn:task:mara-gone"}})
		if err != nil {
			t.Fatal(err)
		}
		if got := recalledEvents(page.Data); got != "mara-gone:Created,mara-gone:Deleted,mara-gone:Updated" {
			t.Errorf("mara, anchored on her deleted record = %s, want its whole history", got)
		}
	})

	t.Run("another member of the account gets nothing about it", func(t *testing.T) {
		jo := asAgent(t.Context(), "jo", "acct-mara")
		log := deletedRecordLog(t, db(), private)
		// jo-gone is jo's own; mara-gone is not, though jo holds a read grant.
		if got, want := recallAll(t, log, jo), "jo-1:Created,jo-gone:Created,jo-gone:Deleted"; got != want {
			t.Errorf("jo in acct-mara = %s, want %s", got, want)
		}
		if e, err := log.GetByID(jo, deletedEventID(t, log.db, "urn:task:mara-gone")); err != nil || e != nil {
			t.Errorf("jo, mara's deletion by id = %v, %v; want none", e, err)
		}
		recent, err := log.Recent(jo, 100)
		if err != nil {
			t.Fatal(err)
		}
		if got := recalledEvents(recent); strings.Contains(got, "mara-gone") {
			t.Errorf("jo, recent = %s, want nothing of mara's deleted record", got)
		}
	})

	t.Run("the creator in another account gets nothing about it", func(t *testing.T) {
		log := deletedRecordLog(t, db(), private)
		side := asAgent(t.Context(), "mara", "acct-side")
		if got, want := recallAll(t, log, side), "mara-side:Created,mara-side:Deleted"; got != want {
			t.Errorf("mara in acct-side = %s, want her acct-side record alone", got)
		}
		dana := asAgent(t.Context(), "dana", "acct-dana")
		if got, want := recallAll(t, log, dana), "dana-1:Created,dana-gone:Created,dana-gone:Deleted"; got != want {
			t.Errorf("dana in acct-dana = %s, want %s", got, want)
		}
	})
}

// TestEventLog_ArmedTheCreatorRecallsHerDeletedRecord pins finding wm-u3jhal
// on SQLite.
func TestEventLog_ArmedTheCreatorRecallsHerDeletedRecord(t *testing.T) {
	t.Parallel()
	checkCreatorRecallsTheDeletedRecord(t, func() *gorm.DB { return newTestDB(t) })
}

// TestEventLog_ArmedTheCreatorRecallsHerDeletedRecord_Postgres pins finding
// wm-u3jhal on PostgreSQL, where the payload is jsonb. Set TEST_POSTGRES_DSN
// to run it.
func TestEventLog_ArmedTheCreatorRecallsHerDeletedRecord_Postgres(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set — the PostgreSQL deleted-record recall is skipped")
	}
	checkCreatorRecallsTheDeletedRecord(t, func() *gorm.DB {
		fresh, err := testpg.FreshDatabase(t, dsn, "deleted_recall")
		if err != nil {
			t.Fatal(err)
		}
		db, err := gorm.Open(postgres.Open(fresh), &gorm.Config{Logger: logger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sqlDB.Close() })
		return db
	})
}

// adminReadFence is stubReadFence whose scopes are an admin's.
type adminReadFence struct{ stubReadFence }

func (f adminReadFence) ScopeFromContext(ctx context.Context) *repositories.VisibilityScope {
	s := f.stubReadFence.ScopeFromContext(ctx)
	if s != nil {
		s.IsAdmin = true
	}
	return s
}

// TestEventLog_ArmedADeletedRecordStaysHiddenFromEveryoneButItsCreator pins
// the rest of the ruling: a record shared in the account, an admin, work
// done for the whole account, and the stale read grant still get nothing
// about a deleted record they did not create.
func TestEventLog_ArmedADeletedRecordStaysHiddenFromEveryoneButItsCreator(t *testing.T) {
	t.Parallel()
	jo := asAgent(t.Context(), "jo", "acct-mara")
	shared := deletedRecordLog(t, newTestDB(t), stubReadFence{armed: true, shared: map[string]bool{"task": true, "": true}})
	if got, want := recallAll(t, shared, jo), "jo-1:Created,jo-gone:Created,jo-gone:Deleted,mara-1:Created"; got != want {
		t.Errorf("jo, tasks shared in the account = %s, want %s", got, want)
	}
	admin := deletedRecordLog(t, newTestDB(t), adminReadFence{stubReadFence{armed: true, shared: map[string]bool{}}})
	if got, want := recallAll(t, admin, jo), "jo-1:Created,jo-gone:Created,jo-gone:Deleted,mara-1:Created"; got != want {
		t.Errorf("jo as an admin = %s, want %s", got, want)
	}
	named := deletedRecordLog(t, newTestDB(t), namedReadFence{stubReadFence{armed: true, shared: map[string]bool{}}})
	if got, want := recallAll(t, named, forAccount(t.Context(), "acct-mara")), "jo-1:Created,mara-1:Created"; got != want {
		t.Errorf("work for acct-mara = %s, want its live records alone", got)
	}
}

// TestEventLog_ArmedADeletedRecordFailsClosed pins that the creator's recall
// of a deleted record fails closed: an event with no stamped account
// (mara-legacy's update) and a history whose creator cannot be read
// (mara-orphan) stay hidden, as does a record written with no creator.
func TestEventLog_ArmedADeletedRecordFailsClosed(t *testing.T) {
	t.Parallel()
	log := deletedRecordLog(t, newTestDB(t), stubReadFence{armed: true, shared: map[string]bool{}})
	got := recallAll(t, log, asAgent(t.Context(), "mara", "acct-mara"))
	for _, hidden := range []string{"mara-legacy:Updated", "mara-orphan:", "nobody-gone:"} {
		if strings.Contains(got, hidden) {
			t.Errorf("mara in acct-mara = %s, want no %s", got, hidden)
		}
	}
	if !strings.Contains(got, "mara-legacy:Deleted") {
		t.Errorf("mara in acct-mara = %s, want the stamped events of mara-legacy", got)
	}
}

// TestEventLog_DeletedRecordUnfencedReadsAsBefore pins that an unarmed fence
// (ACCOUNT_MODE=off never arms) and the true system caller read every event,
// deleted records' included, as before the ruling.
func TestEventLog_DeletedRecordUnfencedReadsAsBefore(t *testing.T) {
	t.Parallel()
	unarmed := deletedRecordLog(t, newTestDB(t), stubReadFence{armed: false})
	if n := recallCount(t, unarmed, asAgent(t.Context(), "jo", "acct-mara")); n != deletedRecordEvents {
		t.Errorf("unarmed, jo recalls %d events, want all %d", n, deletedRecordEvents)
	}
	armed := deletedRecordLog(t, newTestDB(t), stubReadFence{armed: true, shared: map[string]bool{}})
	if n := recallCount(t, armed, t.Context()); n != deletedRecordEvents {
		t.Errorf("armed, the system recalls %d events, want all %d", n, deletedRecordEvents)
	}
}

// TestFindAccessibleIDs_ADeletedRecordIsNoGraphNode pins that the ruling is
// episodic recall's alone: the graph filter, which the per-account graph
// stores read through, still finds no deleted record for its creator.
func TestFindAccessibleIDs_ADeletedRecordIsNoGraphNode(t *testing.T) {
	t.Parallel()
	log := deletedRecordLog(t, newTestDB(t), stubReadFence{armed: true, shared: map[string]bool{}})
	got, err := log.resources.FindAccessibleIDs(asAgent(t.Context(), "mara", "acct-mara"),
		[]string{"urn:task:mara-1", "urn:task:mara-gone"},
		&repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"})
	if err != nil {
		t.Fatal(err)
	}
	if s := sortedJoin(got); s != "urn:task:mara-1" {
		t.Errorf("the graph filter for mara = %s, want her live record alone", s)
	}
}

// TestEventLog_DeletedRecordRecallSearchesByIndex pins the cost of the
// creator's rule on SQLite: both halves of the fenced recall search events by
// the aggregate_id index (no scan of the log), the deletions are found by the
// event_type index, and each deleted record's creator is read from its
// event 1 through the unique (aggregate_id, sequence_no) index, so one
// payload is parsed per deleted record and not one per creation in the log.
func TestEventLog_DeletedRecordRecallSearchesByIndex(t *testing.T) {
	t.Parallel()
	log := deletedRecordLog(t, newTestDB(t), stubReadFence{armed: true, shared: map[string]bool{}})
	for _, ddl := range eventLogIndexes {
		if err := log.db.Exec(ddl).Error; err != nil {
			t.Fatal(err)
		}
	}
	ctx := asAgent(t.Context(), "mara", "acct-mara")
	stmt := log.db.ToSQL(func(tx *gorm.DB) *gorm.DB {
		q, err := log.fence(ctx, tx.WithContext(ctx).Model(&infrastructure.GormEventModel{}))
		if err != nil {
			t.Fatal(err)
		}
		var rows []infrastructure.GormEventModel
		return q.Order("created_at DESC, id DESC").Limit(50).Find(&rows)
	})
	var plan []struct{ Detail string }
	if err := log.db.Raw("EXPLAIN QUERY PLAN " + stmt).Scan(&plan).Error; err != nil {
		t.Fatal(err)
	}
	details := make([]string, 0, len(plan))
	for _, p := range plan {
		details = append(details, p.Detail)
	}
	joined := strings.Join(details, " | ")
	for _, want := range []string{
		"MULTI-INDEX OR",
		"SEARCH d USING INDEX idx_events_event_type (event_type=?)",
		"SEARCH c USING INDEX idx_aggregate_sequence (aggregate_id=? AND sequence_no=?)",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("fenced recall plan = %s\nwant %q", joined, want)
		}
	}
	if n := strings.Count(joined, "SEARCH events USING INDEX idx_events_aggregate_id (aggregate_id=?)"); n != 2 {
		t.Errorf("fenced recall plan = %s\nwant both halves to search events by aggregate_id", joined)
	}
	for _, scan := range []string{"SCAN events", "SCAN d", "SCAN c"} {
		if strings.Contains(joined, scan) {
			t.Errorf("fenced recall plan = %s\nwant no %q", joined, scan)
		}
	}
}
