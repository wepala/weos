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
	"fmt"
	"os"
	"regexp"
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
	"go.uber.org/fx"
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
//   - mara-adopted: mara's in acct-old, adopted into acct-mara, deleted there.
//   - mara-movedout: mara's in acct-mara, adopted into acct-dana, deleted
//     there.
//   - mara-recreated: mara's in acct-mara, deleted; its id then created again
//     by dana in acct-dana and deleted there.
//   - mara-afterlife: mara's in acct-mara, deleted; an event stamped
//     acct-dana follows the deletion.
//   - mara-txdelete: deleted as the resource service deletes (finding
//     wm-uwretl): Resource.Deleted, Triple.Deleted and Resource.Published in
//     one transaction.
//   - mara-txupdated, mara-txlater, mara-txstamp, mara-txnone: a deletion
//     followed by an event that is not the deletion's own — a Resource.Updated
//     in its transaction, a Resource.Published in a later one, a
//     Triple.Deleted stamped by another account, and events with no
//     transaction to tie them to the deletion.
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

	// handTx stores events of aggregate written by hand: each is its type,
	// its payload, and the transaction it was committed in ("" for none).
	handTx := func(aggregate string, payloads ...[3]any) {
		t.Helper()
		base := time.Now()
		events := make([]pericarpdomain.EventEnvelope[any], 0, len(payloads))
		for i, p := range payloads {
			events = append(events, pericarpdomain.EventEnvelope[any]{
				ID:          fmt.Sprintf("%s#%d", aggregate, i+1),
				AggregateID: aggregate, EventType: p[0].(string), Payload: p[1], SequenceNo: i + 1,
				TransactionID: p[2].(string), Created: base.Add(time.Duration(i) * time.Millisecond),
			})
		}
		appendAll(aggregate, events)
	}
	hand := func(aggregate string, payloads ...[2]any) {
		t.Helper()
		withTx := make([][3]any, 0, len(payloads))
		for _, p := range payloads {
			withTx = append(withTx, [3]any{p[0], p[1], ""})
		}
		handTx(aggregate, withTx...)
	}
	hand("urn:task:mara-legacy",
		[2]any{"Resource.Created", map[string]any{"TypeSlug": "task", "CreatedBy": "mara", "AccountID": "acct-mara"}},
		[2]any{"Resource.Updated", map[string]any{"Data": map[string]any{"name": "y"}}},
		[2]any{"Resource.Deleted", map[string]any{"AccountID": "acct-mara"}})
	hand("urn:task:mara-orphan",
		[2]any{"Resource.Updated", map[string]any{"Data": map[string]any{"name": "y"}, "AccountID": "acct-mara"}},
		[2]any{"Resource.Deleted", map[string]any{"AccountID": "acct-mara"}})
	created := func(by, account string) map[string]any {
		return map[string]any{"TypeSlug": "task", "CreatedBy": by, "AccountID": account}
	}
	stamped := func(account string) map[string]any { return map[string]any{"AccountID": account} }
	adopted := func(from, to string) map[string]any { return map[string]any{"FromAccountID": from, "AccountID": to} }
	hand("urn:task:mara-adopted",
		[2]any{"Resource.Created", created("mara", "acct-old")},
		[2]any{"Resource.AccountAdopted", adopted("acct-old", "acct-mara")},
		[2]any{"Resource.Deleted", stamped("acct-mara")})
	hand("urn:task:mara-movedout",
		[2]any{"Resource.Created", created("mara", "acct-mara")},
		[2]any{"Resource.AccountAdopted", adopted("acct-mara", "acct-dana")},
		[2]any{"Resource.Deleted", stamped("acct-dana")})
	hand("urn:task:mara-recreated",
		[2]any{"Resource.Created", created("mara", "acct-mara")},
		[2]any{"Resource.Deleted", stamped("acct-mara")},
		[2]any{"Resource.Created", created("dana", "acct-dana")},
		[2]any{"Resource.Deleted", stamped("acct-dana")})
	hand("urn:task:mara-afterlife",
		[2]any{"Resource.Created", created("mara", "acct-mara")},
		[2]any{"Resource.Deleted", stamped("acct-mara")},
		[2]any{"Resource.Updated", stamped("acct-dana")})
	// The resource service's delete (stageDelete) commits Resource.Deleted, a
	// Triple.Deleted per triple and Resource.Published in one transaction.
	handTx("urn:task:mara-txdelete",
		[3]any{"Resource.Created", created("mara", "acct-mara"), "tx-c"},
		[3]any{"Resource.Deleted", stamped("acct-mara"), "tx-d"},
		[3]any{"Triple.Deleted", stamped("acct-mara"), "tx-d"},
		[3]any{"Resource.Published", stamped("acct-mara"), "tx-d"})
	handTx("urn:task:mara-txupdated",
		[3]any{"Resource.Created", created("mara", "acct-mara"), "tx-c"},
		[3]any{"Resource.Deleted", stamped("acct-mara"), "tx-d"},
		[3]any{"Resource.Updated", stamped("acct-mara"), "tx-d"})
	handTx("urn:task:mara-txlater",
		[3]any{"Resource.Created", created("mara", "acct-mara"), "tx-c"},
		[3]any{"Resource.Deleted", stamped("acct-mara"), "tx-d"},
		[3]any{"Resource.Published", stamped("acct-mara"), "tx-later"})
	handTx("urn:task:mara-txstamp",
		[3]any{"Resource.Created", created("mara", "acct-mara"), "tx-c"},
		[3]any{"Resource.Deleted", stamped("acct-mara"), "tx-d"},
		[3]any{"Triple.Deleted", stamped("acct-dana"), "tx-d"})
	handTx("urn:task:mara-txnone",
		[3]any{"Resource.Created", created("mara", "acct-mara"), ""},
		[3]any{"Resource.Deleted", stamped("acct-mara"), ""},
		[3]any{"Resource.Published", stamped("acct-mara"), ""})

	log := &EventLogRepository{db: db}
	log.SetResourceRepository(resources)
	return log
}

// deletedRecordEvents is every event deletedRecordLog stores.
const deletedRecordEvents = 48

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
		Where("aggregate_id = ? AND event_type = ?", aggregate, "Resource.Deleted").Limit(1).Scan(&id).Error; err != nil || id == "" {
		t.Fatalf("the deletion of %s = %q, %v", aggregate, id, err)
	}
	return id
}

// Mara's recall in acct-mara under a member-private fence: her live record,
// and the whole history of each record she created that was deleted in
// acct-mara (finding wm-qqpww7) — its creation before an adoption, and an
// event stored before events carried their account, included.
const maraRecallsInHerAccount = "mara-1:Created," +
	"mara-adopted:AccountAdopted,mara-adopted:Created,mara-adopted:Deleted," +
	"mara-gone:Created,mara-gone:Deleted,mara-gone:Updated," +
	"mara-legacy:Created,mara-legacy:Deleted,mara-legacy:Updated," +
	"mara-txdelete:Created,mara-txdelete:Deleted,mara-txdelete:Published,mara-txdelete:Triple.Deleted"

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
	checkCreatorRecallsTheDeletedRecord(t, func() *gorm.DB { return freshPostgres(t, dsn) })
}

// freshPostgres opens an empty database on dsn's server, dropped when the
// test ends.
func freshPostgres(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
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
// of a deleted record fails closed (finding wm-qqpww7): a history whose
// creator cannot be read (mara-orphan), a record written with no creator, a
// record deleted in another account (mara-movedout), an id created a second
// time (mara-recreated) and a deletion that is not the record's last event
// (mara-afterlife) stay hidden whole, so nothing another account stamped is
// recalled through the creator's rule.
func TestEventLog_ArmedADeletedRecordFailsClosed(t *testing.T) {
	t.Parallel()
	log := deletedRecordLog(t, newTestDB(t), stubReadFence{armed: true, shared: map[string]bool{}})
	got := recallAll(t, log, asAgent(t.Context(), "mara", "acct-mara"))
	for _, hidden := range []string{"mara-orphan:", "nobody-gone:", "mara-movedout:", "mara-recreated:", "mara-afterlife:",
		"mara-txupdated:", "mara-txlater:", "mara-txstamp:", "mara-txnone:"} {
		if strings.Contains(got, hidden) {
			t.Errorf("mara in acct-mara = %s, want no %s", got, hidden)
		}
	}
	dana := recallAll(t, log, asAgent(t.Context(), "dana", "acct-dana"))
	for _, hidden := range []string{"mara-movedout:", "mara-recreated:", "mara-afterlife:"} {
		if strings.Contains(dana, hidden) {
			t.Errorf("dana in acct-dana = %s, want no %s: she did not create it", dana, hidden)
		}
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
// creator's rule on SQLite: the fenced recall searches events by the
// aggregate_id index (no scan of the log), the caller's deletions are found
// by the partial index on their stamped account (finding wm-6caw6j), and each
// deleted record's creator is read from its event 1 through the unique
// (aggregate_id, sequence_no) index, so one payload is parsed per deletion in
// the caller's account.
func TestEventLog_DeletedRecordRecallSearchesByIndex(t *testing.T) {
	t.Parallel()
	log := deletedRecordLog(t, newTestDB(t), stubReadFence{armed: true, shared: map[string]bool{}})
	if _, err := ProvideEventLogRepository(struct {
		fx.In
		DB         *gorm.DB
		EventStore pericarpdomain.EventStore
	}{DB: log.db}); err != nil {
		t.Fatal(err)
	}
	stmt := fencedRecallSQL(t, log, asAgent(t.Context(), "mara", "acct-mara"))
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
		"SEARCH events USING INDEX idx_events_aggregate_id (aggregate_id=?)",
		"SEARCH d USING INDEX idx_events_deleted_account (<expr>=?)",
		"SEARCH c USING INDEX idx_aggregate_sequence (aggregate_id=? AND sequence_no=?)",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("fenced recall plan = %s\nwant %q", joined, want)
		}
	}
	for _, scan := range []string{"SCAN events", "SCAN d", "SCAN c", "SCAN l", "SCAN again"} {
		if strings.Contains(joined, scan) {
			t.Errorf("fenced recall plan = %s\nwant no %q", joined, scan)
		}
	}
}

// fencedRecallSQL is the statement a fenced Query for the caller on ctx runs.
func fencedRecallSQL(t *testing.T, log *EventLogRepository, ctx context.Context) string {
	t.Helper()
	return log.db.ToSQL(func(tx *gorm.DB) *gorm.DB {
		q, err := log.fence(ctx, tx.WithContext(ctx).Model(&infrastructure.GormEventModel{}))
		if err != nil {
			t.Fatal(err)
		}
		var rows []infrastructure.GormEventModel
		return q.Order("created_at ASC, id ASC").Limit(101).Find(&rows)
	})
}

// outerEventsScan matches a plan node that reads the recalled events table
// (no alias) by scanning it, or by walking its created_at index and
// filtering every row.
var outerEventsScan = regexp.MustCompile(
	`(Seq Scan|Index Scan(?: Backward)? using idx_events_created_at|Index Only Scan using \S+) on events +\(`)

// TestEventLog_DeletedRecordRecallSearchesByIndex_Postgres pins finding
// wm-6caw6j: on PostgreSQL a fenced recall reads events through the
// aggregate_id index — never by scanning the log or filtering each of its rows
// against the fence — and finds the caller's deletions through the partial
// index on their account, so the deleted-record rule reads only the caller's
// own account's deletions. The log holds 50,000 other events, a fifth of
// their records deleted, so the planner has a real choice. Set
// TEST_POSTGRES_DSN to run it.
func TestEventLog_DeletedRecordRecallSearchesByIndex_Postgres(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set — the PostgreSQL recall plan is skipped")
	}
	db := freshPostgres(t, dsn)
	log := deletedRecordLog(t, db, stubReadFence{armed: true, shared: map[string]bool{}})
	if _, err := ProvideEventLogRepository(struct {
		fx.In
		DB         *gorm.DB
		EventStore pericarpdomain.EventStore
	}{DB: db}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`INSERT INTO events (id, aggregate_id, event_type, sequence_no, transaction_id, position, payload, metadata, created_at)
		 SELECT 'noise-'||i||'-'||s, 'urn:task:noise'||i,
		   CASE WHEN s = 1 THEN 'Resource.Created' WHEN s = 5 AND i % 5 = 0 THEN 'Resource.Deleted' ELSE 'Resource.Updated' END,
		   s, 'noise-tx-'||i||'-'||s, 1000000 + i*5 + s,
		   CASE WHEN s = 1 THEN jsonb_build_object('TypeSlug', 'task', 'CreatedBy', 'noise-agent-'||(i % 500), 'AccountID', 'noise-acct-'||(i % 100))
		        ELSE jsonb_build_object('AccountID', 'noise-acct-'||(i % 100)) END,
		   '{}'::jsonb, timestamp '2026-01-01' + (i*5 + s) * interval '1 minute'
		 FROM generate_series(1, 10000) i, generate_series(1, 5) s`,
		`INSERT INTO resources (id, type_slug, data, status, created_by, account_id, sequence_no, created_at, updated_at)
		 SELECT 'urn:task:noise'||i, 'task', '{}', 'active', 'noise-agent-'||(i % 500), 'noise-acct-'||(i % 100), 5, now(), now()
		 FROM generate_series(1, 10000) i WHERE i % 5 <> 0`,
		"ANALYZE",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, caller := range []context.Context{
		asAgent(t.Context(), "mara", "acct-mara"),
		asAgent(t.Context(), "dana", "acct-dana"),
	} {
		var lines []string
		if err := db.Raw("EXPLAIN " + fencedRecallSQL(t, log, caller)).Scan(&lines).Error; err != nil {
			t.Fatal(err)
		}
		plan := strings.Join(lines, "\n")
		if outerEventsScan.MatchString(plan) {
			t.Errorf("fenced recall plan reads the whole log:\n%s", plan)
		}
		if !strings.Contains(plan, "idx_events_aggregate_id") {
			t.Errorf("fenced recall plan does not read events by aggregate_id:\n%s", plan)
		}
		if !strings.Contains(plan, "idx_events_deleted_account") {
			t.Errorf("fenced recall plan does not find the caller's deletions by their account:\n%s", plan)
		}
	}
}

// twinRecordLog holds each subject record twice, with the same creation: a
// live twin (urn:<type>:<subject>-live, its row in place) and a deleted twin
// (urn:<type>:<subject>-gone, deleted in the account it was created in). Mara
// holds a read grant on both of jo's task twins. A notification is written
// under its recipient's identity (application.notificationService), so its
// creator is its recipient: jo-note is jo's, whoever sent it.
func twinRecordLog(t *testing.T, fence repositories.ReadFence) *EventLogRepository {
	t.Helper()
	db := newTestDB(t)
	for _, stmt := range []string{
		"CREATE TABLE account_members (account_id TEXT, agent_id TEXT, role_id TEXT)",
		"INSERT INTO account_members VALUES ('acct-mara', 'mara', 'owner'), ('acct-mara', 'jo', 'member'), " +
			"('acct-dana', 'dana', 'owner'), ('acct-side', 'mara', 'owner')",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.AutoMigrate(&models.Resource{}, &models.ResourcePermission{}, &models.EventReference{}); err != nil {
		t.Fatal(err)
	}
	pm := &projectionManager{db: db, logger: &testLogger{}}
	for _, slug := range []string{"task", "notification"} {
		if err := pm.EnsureTable(t.Context(), slug, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	resources := &ResourceRepository{db: db, projMgr: pm, logger: &testLogger{}}
	store, err := infrastructure.NewGormEventStore(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, s := range []struct{ subject, slug, creator, account string }{
		{"mara-task", "task", "mara", "acct-mara"},
		{"jo-task", "task", "jo", "acct-mara"},
		{"jo-note", "notification", "jo", "acct-mara"},
		{"mara-note", "notification", "mara", "acct-mara"},
		{"dana-task", "task", "dana", "acct-dana"},
		{"nobody-task", "task", "", "acct-mara"},
		{"instance-task", "task", "", entities.InstanceAccountID},
		{"side-task", "task", "mara", "acct-side"},
	} {
		for _, twin := range []string{"-live", "-gone"} {
			id := "urn:" + s.slug + ":" + s.subject + twin
			r, err := new(entities.Resource).With(id, s.slug, json.RawMessage(`{"name":"x"}`), s.creator, s.account)
			if err != nil {
				t.Fatal(err)
			}
			if err := resources.Save(ctx, makeTestResourceForAgent(t, id, s.slug, `{"name":"x"}`, s.creator, s.account)); err != nil {
				t.Fatal(err)
			}
			if twin == "-gone" {
				if err := r.MarkDeleted(); err != nil {
					t.Fatal(err)
				}
				if err := resources.Delete(ctx, id); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.Append(ctx, id, -1, r.GetUncommittedEvents()...); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i, id := range []string{"urn:task:jo-task-live", "urn:task:jo-task-gone"} {
		grant := models.ResourcePermission{
			ID: fmt.Sprintf("perm-mara-%d", i), ResourceID: id, AgentID: "mara", Actions: `["read"]`, GrantedBy: "jo",
		}
		if err := db.Create(&grant).Error; err != nil {
			t.Fatal(err)
		}
	}
	resources.SetReadFence(fence)
	log := &EventLogRepository{db: db}
	log.SetResourceRepository(resources)
	return log
}

// recalledSubjects splits a caller's recall into the subjects of the live
// twins and of the deleted twins it holds.
func recalledSubjects(t *testing.T, log *EventLogRepository, ctx context.Context) (live, gone map[string]bool) {
	t.Helper()
	page, err := log.Query(ctx, repositories.EventLogFilter{Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	live, gone = map[string]bool{}, map[string]bool{}
	for _, e := range page.Data {
		id := e.AggregateID[strings.LastIndex(e.AggregateID, ":")+1:]
		if s, ok := strings.CutSuffix(id, "-gone"); ok {
			gone[s] = true
		} else {
			live[strings.TrimSuffix(id, "-live")] = true
		}
	}
	return live, gone
}

// TestEventLog_ADeleteNeverWidensWhatTheCreatorRead pins finding wm-7k6nhz:
// for every caller under every fence, the deleted records recalled are among
// the records the same caller recalled while they lived. The live rule inside
// an account (scopeRead) reads a type shared in the account to every member,
// and any other type — member-private, or a notification — by its creator or
// a read grant; the creator passes it under every sharing rule, so the
// creator's rule for a deleted record (creator, deleted in her account) is
// never wider. A member-private record of jo's, the notification addressed
// to jo, and a record mara holds a grant on stay hidden from mara deleted,
// as the first two are live.
func TestEventLog_ADeleteNeverWidensWhatTheCreatorRead(t *testing.T) {
	t.Parallel()
	private := stubReadFence{armed: true, shared: map[string]bool{}}
	fences := []struct {
		name  string
		fence repositories.ReadFence
	}{
		{"member-private", private},
		{"tasks shared", stubReadFence{armed: true, shared: map[string]bool{"task": true, "": true}}},
		{"shared by default, notifications private", ruleReadFence{stubReadFence{armed: true}, true, []string{"notification"}}},
		{"private by default, tasks shared", ruleReadFence{stubReadFence{armed: true}, false, []string{"task"}}},
		{"admin", adminReadFence{private}},
		{"work for the account", namedReadFence{private}},
	}
	callers := map[string]context.Context{
		"mara in acct-mara":  asAgent(t.Context(), "mara", "acct-mara"),
		"jo in acct-mara":    asAgent(t.Context(), "jo", "acct-mara"),
		"dana in acct-dana":  asAgent(t.Context(), "dana", "acct-dana"),
		"mara in acct-side":  asAgent(t.Context(), "mara", "acct-side"),
		"work for acct-mara": forAccount(t.Context(), "acct-mara"),
	}
	for _, f := range fences {
		log := twinRecordLog(t, f.fence)
		for who, ctx := range callers {
			live, gone := recalledSubjects(t, log, ctx)
			for s := range gone {
				if !live[s] {
					t.Errorf("%s, %s: recalls deleted %s, which it did not recall live (live %v)", f.name, who, s, live)
				}
			}
		}
	}
	// Not vacuous: the creator recalls her own deleted records, a
	// notification of hers included, and nothing of jo's.
	_, gone := recalledSubjects(t, twinRecordLog(t, private), callers["mara in acct-mara"])
	if !gone["mara-task"] || !gone["mara-note"] || len(gone) != 2 {
		t.Errorf("member-private, mara in acct-mara recalls deleted %v, want mara-task and mara-note alone", gone)
	}
}
