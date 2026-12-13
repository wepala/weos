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
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/models"

	pericarpdomain "github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/infrastructure"
	"go.uber.org/fx"
	"gorm.io/gorm"
)

// Story wm-lj4hjr.4 (design record one-instance-many-accounts, decision 3):
// the graph's permission filter and episodic recall read inside the same
// account fence as every other read.

func sortedJoin(ids []string) string {
	out := append([]string(nil), ids...)
	sort.Strings(out)
	return strings.Join(out, ",")
}

// TestFindAccessibleIDs_ArmedReadsInsideTheAccount pins the graph filter's
// fence: armed, another account's record is not accessible, and inside the
// account the rule of the record's type applies (here a task is shared in
// the account, so jo's task is Mara's too).
func TestFindAccessibleIDs_ArmedReadsInsideTheAccount(t *testing.T) {
	t.Parallel()
	all := []string{"urn:task:mara-1", "urn:task:jo-1", "urn:task:dana-1", "urn:task:instance-1"}
	ctx := asAgent(t.Context(), "mara", "acct-mara")
	scope := &repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"}

	shared := newFenceRepo(t, stubReadFence{armed: true, shared: map[string]bool{"task": true, "": true}})
	got, err := shared.FindAccessibleIDs(ctx, all, scope)
	if err != nil {
		t.Fatal(err)
	}
	if s := sortedJoin(got); s != "urn:task:instance-1,urn:task:jo-1,urn:task:mara-1" {
		t.Errorf("armed, shared in the account = %s, want her account's and the instance's, none of Dana's", s)
	}

	private := newFenceRepo(t, stubReadFence{armed: true, shared: map[string]bool{}})
	got, err = private.FindAccessibleIDs(ctx, all, scope)
	if err != nil {
		t.Fatal(err)
	}
	if s := sortedJoin(got); s != "urn:task:instance-1,urn:task:mara-1" {
		t.Errorf("armed, member-private = %s, want her own and the instance's", s)
	}
}

// TestFindAccessibleIDs_UnarmedKeepsThePerAgentRule pins that an unarmed
// fence (ACCOUNT_MODE=off, or not yet adopted) changes nothing.
func TestFindAccessibleIDs_UnarmedKeepsThePerAgentRule(t *testing.T) {
	t.Parallel()
	repo := newFenceRepo(t, stubReadFence{armed: false, shared: map[string]bool{"task": true}})
	ctx := asAgent(t.Context(), "mara", "acct-mara")
	got, err := repo.FindAccessibleIDs(ctx,
		[]string{"urn:task:mara-1", "urn:task:jo-1", "urn:task:dana-1", "urn:task:instance-1"},
		&repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"})
	if err != nil {
		t.Fatal(err)
	}
	// The per-agent rule: her own, and the instance's (created_by '').
	if s := sortedJoin(got); s != "urn:task:instance-1,urn:task:mara-1" {
		t.Errorf("unarmed = %s, want the per-agent rule unchanged", s)
	}
}

// newFencedEventLog holds one event per task of newFenceRepo, and an event of
// an aggregate no record names.
func newFencedEventLog(t *testing.T, fence repositories.ReadFence) *EventLogRepository {
	t.Helper()
	resources := newFenceRepo(t, fence)
	db := resources.db
	if err := db.AutoMigrate(&infrastructure.GormEventModel{}); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for i, agg := range []string{"urn:task:mara-1", "urn:task:jo-1", "urn:task:dana-1", "urn:task:instance-1", "urn:account:acct-x"} {
		row := infrastructure.GormEventModel{
			ID: "evt-" + agg, AggregateID: agg, EventType: "Resource.Created", Position: int64(i + 1),
			CreatedAt: base.Add(time.Duration(i) * time.Minute), Payload: map[string]any{"name": agg},
		}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	log := &EventLogRepository{db: db}
	log.SetResourceRepository(resources)
	return log
}

func eventAggregates(t *testing.T, page *repositories.PaginatedResponse[repositories.EventLogEntry], err error) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(page.Data))
	for _, e := range page.Data {
		ids = append(ids, e.AggregateID)
	}
	return sortedJoin(ids)
}

// TestEventLog_ArmedRecallsTheCallersAccountAlone pins decision 3's episodic
// fence: armed, an event is recalled when its aggregate's record is in the
// caller's account (the instance's own records are no person's episodes),
// and the per-member rule of the record's type applies inside the account.
func TestEventLog_ArmedRecallsTheCallersAccountAlone(t *testing.T) {
	t.Parallel()
	ctx := asAgent(t.Context(), "mara", "acct-mara")
	filter := repositories.EventLogFilter{Limit: 50}

	shared := newFencedEventLog(t, stubReadFence{armed: true, shared: map[string]bool{"task": true, "": true}})
	page, err := shared.Query(ctx, filter)
	if got := eventAggregates(t, page, err); got != "urn:task:jo-1,urn:task:mara-1" {
		t.Errorf("armed, shared = %s, want her account's records' events alone", got)
	}

	private := newFencedEventLog(t, stubReadFence{armed: true, shared: map[string]bool{}})
	page, err = private.Query(ctx, filter)
	if got := eventAggregates(t, page, err); got != "urn:task:mara-1" {
		t.Errorf("armed, member-private = %s, want her own record's events alone", got)
	}
	if e, err := private.GetByID(ctx, "evt-urn:task:dana-1"); err != nil || e != nil {
		t.Errorf("armed, another account's event by id = %v, %v; want none", e, err)
	}
	if e, err := private.GetByID(ctx, "evt-urn:task:mara-1"); err != nil || e == nil {
		t.Errorf("armed, her own event by id = %v, %v; want it", e, err)
	}
	recent, err := private.Recent(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 1 || recent[0].AggregateID != "urn:task:mara-1" {
		t.Errorf("armed, recent = %v, want her own record's event alone", recent)
	}

	// The system (no identity) reads the whole log.
	page, err = private.Query(t.Context(), filter)
	if got := eventAggregates(t, page, err); strings.Count(got, ",") != 4 {
		t.Errorf("the system = %s, want every event", got)
	}
}

// TestEventLog_UnarmedRecallsAsBefore pins that an unarmed fence leaves the
// episodic read as it was.
func TestEventLog_UnarmedRecallsAsBefore(t *testing.T) {
	t.Parallel()
	log := newFencedEventLog(t, stubReadFence{armed: false})
	page, err := log.Query(asAgent(t.Context(), "mara", "acct-mara"), repositories.EventLogFilter{Limit: 50})
	if got := eventAggregates(t, page, err); strings.Count(got, ",") != 4 {
		t.Errorf("unarmed = %s, want every event", got)
	}
}

// TestEventLog_ArmedRefusesAnAgentInNoAccount pins that an agent acting in no
// account is refused, as every other fenced read refuses it.
func TestEventLog_ArmedRefusesAnAgentInNoAccount(t *testing.T) {
	t.Parallel()
	log := newFencedEventLog(t, stubReadFence{armed: true})
	_, err := log.Query(asAgent(t.Context(), "mara", ""), repositories.EventLogFilter{Limit: 50})
	if err == nil {
		t.Fatal("an agent in no account was answered, want a refusal")
	}
}

// namedAccountKey marks a test context as work named for an account with no
// actor, as application.SystemForAccount does (the stdio server started with
// --account, a consolidation pass for one account).
type namedAccountKey struct{}

func forAccount(ctx context.Context, account string) context.Context {
	return context.WithValue(ctx, namedAccountKey{}, account)
}

// namedReadFence is stubReadFence plus the account-wide scope application's
// ScopeFromContext gives work named for an account with no actor.
type namedReadFence struct{ stubReadFence }

func (f namedReadFence) ScopeFromContext(ctx context.Context) *repositories.VisibilityScope {
	if s := f.stubReadFence.ScopeFromContext(ctx); s != nil {
		return s
	}
	if account, _ := ctx.Value(namedAccountKey{}).(string); account != "" {
		return &repositories.VisibilityScope{AccountID: account, AccountWide: true}
	}
	return nil
}

// TestFindAccessibleIDs_ArmedFencesWorkNamedForAnAccount pins finding
// wm-x15ai8: armed, work named for an account with no person behind it (the
// graph filter hands the repository a nil scope) reads that account's records
// and the instance's, never another account's. A true system caller, and any
// caller with the fence unarmed, still reads every id.
func TestFindAccessibleIDs_ArmedFencesWorkNamedForAnAccount(t *testing.T) {
	t.Parallel()
	all := []string{"urn:task:mara-1", "urn:task:jo-1", "urn:task:dana-1", "urn:task:instance-1"}
	named := forAccount(t.Context(), "acct-mara")

	armed := newFenceRepo(t, namedReadFence{stubReadFence{armed: true, shared: map[string]bool{}}})
	got, err := armed.FindAccessibleIDs(named, all, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s := sortedJoin(got); s != "urn:task:instance-1,urn:task:jo-1,urn:task:mara-1" {
		t.Errorf("armed, work named for acct-mara = %s, want every record of her account and the instance's", s)
	}
	got, err = armed.FindAccessibleIDs(t.Context(), all, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s := sortedJoin(got); s != sortedJoin(all) {
		t.Errorf("armed, the system = %s, want every id", s)
	}

	unarmed := newFenceRepo(t, namedReadFence{stubReadFence{armed: false}})
	got, err = unarmed.FindAccessibleIDs(named, all, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s := sortedJoin(got); s != sortedJoin(all) {
		t.Errorf("unarmed, work named for acct-mara = %s, want every id as before", s)
	}
}

// ruleReadFence is a fence that states its sharing rule for every type at
// once, as the production AccountFence does (repositories.AccountSharingRule),
// so a read takes the per-row type path. Its SharedInAccount answers false
// for every type, so a read that fell back to it would lose shared records.
type ruleReadFence struct {
	stubReadFence
	byDefault  bool
	exceptions []string
}

func (f ruleReadFence) AccountSharing() (bool, []string) { return f.byDefault, f.exceptions }

// newLeakyFenceRepo is newFenceRepo plus the two records of Dana's account
// that the unarmed per-agent rule hands Mara (finding wm-8fwapb): a fact
// consolidation wrote for Dana with no creator, and Dana's task that Mara
// holds a read grant on.
func newLeakyFenceRepo(t *testing.T, fence repositories.ReadFence) *ResourceRepository {
	t.Helper()
	repo := newFenceRepo(t, fence)
	if err := repo.Save(t.Context(),
		makeTestResourceForAgent(t, "urn:task:dana-fact", "task", `{"name":"x"}`, "", "acct-dana")); err != nil {
		t.Fatal(err)
	}
	grant := models.ResourcePermission{
		ID: "perm-mara-dana-1", ResourceID: "urn:task:dana-1", AgentID: "mara", Actions: `["read"]`, GrantedBy: "dana",
	}
	if err := repo.db.Create(&grant).Error; err != nil {
		t.Fatal(err)
	}
	return repo
}

// leakCases are the fences the leak tests run under, with the records Mara
// reads under each: never the creator-less fact or the granted task of
// Dana's account.
var leakCases = []struct {
	name  string
	fence repositories.ReadFence
	ids   string
}{
	{"member-private", stubReadFence{armed: true, shared: map[string]bool{}},
		"urn:task:instance-1,urn:task:mara-1"},
	{"shared", stubReadFence{armed: true, shared: map[string]bool{"task": true, "": true}},
		"urn:task:instance-1,urn:task:jo-1,urn:task:mara-1"},
	{"sharing rule, task shared by exception", ruleReadFence{stubReadFence{armed: true}, false, []string{"task"}},
		"urn:task:instance-1,urn:task:jo-1,urn:task:mara-1"},
	{"sharing rule, task private by exception", ruleReadFence{stubReadFence{armed: true}, true, []string{"task"}},
		"urn:task:instance-1,urn:task:mara-1"},
}

// TestFindAccessibleIDs_ArmedKeepsOutTheRecordsThePerAgentRuleLeaked pins
// finding wm-8fwapb: armed, the graph filter returns neither a creator-less
// record of another account nor another account's record the caller holds a
// read grant on, under the stub's type fallback and under the per-row type
// rule the production fence states. Unarmed, the per-agent rule still
// returns both, as it always did.
func TestFindAccessibleIDs_ArmedKeepsOutTheRecordsThePerAgentRuleLeaked(t *testing.T) {
	t.Parallel()
	all := []string{"urn:task:mara-1", "urn:task:jo-1", "urn:task:dana-1", "urn:task:dana-fact", "urn:task:instance-1"}
	ctx := asAgent(t.Context(), "mara", "acct-mara")
	scope := &repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"}
	for _, tc := range leakCases {
		got, err := newLeakyFenceRepo(t, tc.fence).FindAccessibleIDs(ctx, all, scope)
		if err != nil {
			t.Fatal(err)
		}
		if s := sortedJoin(got); s != tc.ids {
			t.Errorf("armed, %s = %s, want %s", tc.name, s, tc.ids)
		}
	}
	got, err := newLeakyFenceRepo(t, stubReadFence{armed: false}).FindAccessibleIDs(ctx, all, scope)
	if err != nil {
		t.Fatal(err)
	}
	if s := sortedJoin(got); s != "urn:task:dana-1,urn:task:dana-fact,urn:task:instance-1,urn:task:mara-1" {
		t.Errorf("unarmed = %s, want the per-agent rule unchanged", s)
	}
}

// TestEventLog_ArmedKeepsOutTheEventsThePerAgentRuleLeaked is the episodic
// half of finding wm-8fwapb: armed, recall answers no event of a
// creator-less record of another account, nor of another account's record
// the caller holds a read grant on.
func TestEventLog_ArmedKeepsOutTheEventsThePerAgentRuleLeaked(t *testing.T) {
	t.Parallel()
	ctx := asAgent(t.Context(), "mara", "acct-mara")
	for _, tc := range leakCases {
		resources := newLeakyFenceRepo(t, tc.fence)
		log := eventLogOver(t, resources,
			"urn:task:mara-1", "urn:task:jo-1", "urn:task:dana-1", "urn:task:dana-fact", "urn:task:instance-1")
		page, err := log.Query(ctx, repositories.EventLogFilter{Limit: 50})
		// The instance's own records are no person's episodes.
		want := strings.TrimPrefix(tc.ids, "urn:task:instance-1,")
		if got := eventAggregates(t, page, err); got != want {
			t.Errorf("armed, %s = %s, want %s", tc.name, got, want)
		}
	}
}

// eventLogOver is an event log over resources' database holding one event
// per aggregate.
func eventLogOver(t *testing.T, resources *ResourceRepository, aggregates ...string) *EventLogRepository {
	t.Helper()
	db := resources.db
	if err := db.AutoMigrate(&infrastructure.GormEventModel{}); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for i, agg := range aggregates {
		row := infrastructure.GormEventModel{
			ID: "evt-" + agg, AggregateID: agg, EventType: "Resource.Created", Position: int64(i + 1),
			CreatedAt: base.Add(time.Duration(i) * time.Minute), Payload: map[string]any{"name": agg},
		}
		if err := db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	log := &EventLogRepository{db: db}
	log.SetResourceRepository(resources)
	return log
}

// TestEventLog_FencedRecallSearchesByAggregateIndex pins finding wm-4q5o96:
// the fenced recall filters events on aggregate_id, and the events table the
// event store migrates carries an index on that column, so the fenced read
// searches the index rather than scanning the table. The index comes from
// pericarp's events model (gorm tag `index` on AggregateID, created by the
// same AutoMigrate on SQLite and PostgreSQL), which is why the event log adds
// no copy of it to eventLogIndexes; this test fails if that model drops it.
func TestEventLog_FencedRecallSearchesByAggregateIndex(t *testing.T) {
	t.Parallel()
	resources := newFenceRepo(t, stubReadFence{armed: true, shared: map[string]bool{}})
	if _, err := ProvideEventStore(struct {
		fx.In
		DB *gorm.DB
	}{DB: resources.db}); err != nil {
		t.Fatal(err)
	}
	if _, err := ProvideEventLogRepository(struct {
		fx.In
		DB         *gorm.DB
		EventStore pericarpdomain.EventStore
	}{DB: resources.db}); err != nil {
		t.Fatal(err)
	}
	log := &EventLogRepository{db: resources.db}
	log.SetResourceRepository(resources)
	ctx := asAgent(t.Context(), "mara", "acct-mara")

	stmt := resources.db.ToSQL(func(tx *gorm.DB) *gorm.DB {
		q, err := log.fence(ctx, tx.WithContext(ctx).Model(&infrastructure.GormEventModel{}))
		if err != nil {
			t.Fatal(err)
		}
		var rows []infrastructure.GormEventModel
		return q.Order("created_at DESC, id DESC").Limit(50).Find(&rows)
	})
	if !strings.Contains(stmt, "aggregate_id IN (SELECT") {
		t.Fatalf("fenced recall = %s, want it fenced on aggregate_id", stmt)
	}
	var plan []struct{ Detail string }
	if err := resources.db.Raw("EXPLAIN QUERY PLAN " + stmt).Scan(&plan).Error; err != nil {
		t.Fatal(err)
	}
	details := make([]string, 0, len(plan))
	for _, p := range plan {
		details = append(details, p.Detail)
	}
	joined := strings.Join(details, " | ")
	if !strings.Contains(joined, "SEARCH events USING INDEX") || !strings.Contains(joined, "(aggregate_id=?)") {
		t.Errorf("fenced recall plan = %s, want a search of events by an aggregate_id index", joined)
	}
}
