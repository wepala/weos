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
	"encoding/base64"
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	"gorm.io/gorm"
)

// stubReadFence is the account fence as the repository reads it: armed or
// not, the types shared in an account, and the scope of the identity on ctx.
type stubReadFence struct {
	armed  bool
	shared map[string]bool
}

func (f stubReadFence) Armed() bool { return f.armed }

func (f stubReadFence) SharedInAccount(typeSlug string) bool { return f.shared[typeSlug] }

func (f stubReadFence) ScopeFromContext(ctx context.Context) *repositories.VisibilityScope {
	id := auth.AgentFromCtx(ctx)
	if id == nil {
		return nil
	}
	return &repositories.VisibilityScope{AgentID: id.AgentID, AccountID: id.ActiveAccountID}
}

func asAgent(ctx context.Context, agent, account string) context.Context {
	return auth.ContextWithAgent(ctx, &auth.Identity{AgentID: agent, AccountIDs: []string{account}, ActiveAccountID: account})
}

// newFenceRepo holds tasks in two accounts: Mara's (acct-mara, written by
// mara and by her partner jo) and Dana's (acct-dana), and one the instance
// owns.
func newFenceRepo(t *testing.T, fence repositories.ReadFence) *ResourceRepository {
	t.Helper()
	return newFenceRepoOn(t, newTestDB(t), fence)
}

// newFenceRepoOn is newFenceRepo on db, an empty database of either dialect.
func newFenceRepoOn(t *testing.T, db *gorm.DB, fence repositories.ReadFence) *ResourceRepository {
	t.Helper()
	// The people of each account (pericarp's table): jo is Mara's partner.
	for _, stmt := range []string{
		"CREATE TABLE account_members (account_id TEXT, agent_id TEXT, role_id TEXT)",
		"INSERT INTO account_members VALUES ('acct-mara', 'mara', 'owner'), ('acct-mara', 'jo', 'member'), ('acct-dana', 'dana', 'owner')",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	repo := newDocumentFilterRepo(t, db, "task", "", nil)
	for _, r := range [][3]string{
		{"urn:task:mara-1", "mara", "acct-mara"},
		{"urn:task:jo-1", "jo", "acct-mara"},
		{"urn:task:dana-1", "dana", "acct-dana"},
		{"urn:task:instance-1", "", entities.InstanceAccountID},
	} {
		if err := repo.Save(t.Context(), makeTestResourceForAgent(t, r[0], "task", `{"name":"x"}`, r[1], r[2])); err != nil {
			t.Fatal(err)
		}
	}
	repo.SetReadFence(fence)
	return repo
}

func flatIDs(t *testing.T, page repositories.PaginatedResponse[map[string]any], err error) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(page.Data))
	for _, row := range page.Data {
		ids = append(ids, row["id"].(string))
	}
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

// TestReadFence_UnarmedReadsAsBeforeTheFence pins that the fence changes
// nothing until it is armed: the per-agent rule alone, whatever account a row
// names, and a read by id of another account's row still finds it.
func TestReadFence_UnarmedReadsAsBeforeTheFence(t *testing.T) {
	t.Parallel()
	repo := newFenceRepo(t, stubReadFence{armed: false, shared: map[string]bool{"task": true}})
	ctx := asAgent(t.Context(), "mara", "acct-mara")
	scope := &repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"}
	page, err := repo.FindAllByTypeFlat(ctx, "task", "", 50, repositories.SortOptions{}, scope)
	if got := flatIDs(t, page, err); got != "urn:task:instance-1,urn:task:mara-1" {
		t.Errorf("unarmed listing = %s, want her own (the per-agent rule) and the instance's", got)
	}
	if _, err := repo.FindByID(ctx, "urn:task:dana-1"); err != nil {
		t.Errorf("unarmed, a read by id of another account's row = %v, want it found", err)
	}
	page, err = repo.FindAllByTypeFlat(ctx, "task", "", 50, repositories.SortOptions{},
		&repositories.VisibilityScope{AccountID: "acct-mara", AccountWide: true})
	if got := flatIDs(t, page, err); got != "urn:task:dana-1,urn:task:instance-1,urn:task:jo-1,urn:task:mara-1" {
		t.Errorf("unarmed, an account-wide scope = %s, want every row (it reads as no scope)", got)
	}
}

// TestReadFence_UnarmedListsTheInstancesRecords pins the list half of finding
// wm-f00lq0 before the fence arms (an instance not yet adopted): a record the
// instance owns names no creator, and every member still lists it — beside her
// own, and without another member's.
func TestReadFence_UnarmedListsTheInstancesRecords(t *testing.T) {
	t.Parallel()
	repo := newFenceRepo(t, stubReadFence{armed: false})
	ctx := asAgent(t.Context(), "dana", "acct-dana")
	scope := &repositories.VisibilityScope{AgentID: "dana", AccountID: "acct-dana"}
	page, err := repo.FindAllByTypeFlat(ctx, "task", "", 50, repositories.SortOptions{}, scope)
	if got := flatIDs(t, page, err); got != "urn:task:dana-1,urn:task:instance-1" {
		t.Errorf("unarmed listing = %s, want her own and the instance's", got)
	}
	entities, err := repo.FindAllByType(ctx, "task", "", 50, repositories.SortOptions{}, scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(entities.Data) != 2 {
		t.Errorf("unarmed entity listing holds %d rows, want her own and the instance's", len(entities.Data))
	}
}

// TestReadFence_ArmedListsOnlyTheAccountAndTheInstance pins the account
// predicate on a listing: another account's row is never listed, the
// instance's always is, and inside the account the per-member rule holds for
// a type that is not shared.
func TestReadFence_ArmedListsOnlyTheAccountAndTheInstance(t *testing.T) {
	t.Parallel()
	repo := newFenceRepo(t, stubReadFence{armed: true})
	ctx := asAgent(t.Context(), "mara", "acct-mara")
	scope := &repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"}
	page, err := repo.FindAllByTypeFlat(ctx, "task", "", 50, repositories.SortOptions{}, scope)
	if got := flatIDs(t, page, err); got != "urn:task:instance-1,urn:task:mara-1" {
		t.Errorf("armed member-private listing = %s, want her own and the instance's", got)
	}
	filtered, err := repo.FindAllByTypeFlatWithFilters(ctx, "task",
		[]repositories.FilterCondition{{Field: "id", Operator: "eq", Value: "urn:task:dana-1"}}, "", 50,
		repositories.SortOptions{}, scope)
	if got := flatIDs(t, filtered, err); got != "" {
		t.Errorf("a filter naming another account's row listed %s, want nothing", got)
	}
	entities, err := repo.FindAllByType(ctx, "task", "", 50, repositories.SortOptions{}, scope)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entities.Data {
		if e.AccountID() == "acct-dana" {
			t.Errorf("the entity listing holds %s of another account", e.GetID())
		}
	}
}

// TestReadFence_ArmedSharedTypeListsEveryMembersRows pins account-shared
// reads: a type shared in the account lists every member's rows of it.
func TestReadFence_ArmedSharedTypeListsEveryMembersRows(t *testing.T) {
	t.Parallel()
	repo := newFenceRepo(t, stubReadFence{armed: true, shared: map[string]bool{"task": true}})
	ctx := asAgent(t.Context(), "mara", "acct-mara")
	scope := &repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"}
	page, err := repo.FindAllByTypeFlat(ctx, "task", "", 50, repositories.SortOptions{}, scope)
	if got := flatIDs(t, page, err); got != "urn:task:instance-1,urn:task:jo-1,urn:task:mara-1" {
		t.Errorf("armed shared listing = %s, want both members' rows and the instance's", got)
	}
}

// TestReadFence_ArmedNoScopeReadsTheContextsAccount pins a read that passes no
// scope: under a caller it reads every row of the caller's account (the
// write side's diff), and with no caller it is the system's.
func TestReadFence_ArmedNoScopeReadsTheContextsAccount(t *testing.T) {
	t.Parallel()
	repo := newFenceRepo(t, stubReadFence{armed: true})
	ctx := asAgent(t.Context(), "mara", "acct-mara")
	page, err := repo.FindAllByTypeFlat(ctx, "task", "", 50, repositories.SortOptions{}, nil)
	if got := flatIDs(t, page, err); got != "urn:task:instance-1,urn:task:jo-1,urn:task:mara-1" {
		t.Errorf("an unscoped read under her = %s, want every row of her account", got)
	}
	page, err = repo.FindAllByTypeFlat(t.Context(), "task", "", 50, repositories.SortOptions{}, nil)
	if got := flatIDs(t, page, err); got != "urn:task:dana-1,urn:task:instance-1,urn:task:jo-1,urn:task:mara-1" {
		t.Errorf("the system's read = %s, want every row", got)
	}
	byField, err := repo.FindAllByTypeAndField(ctx, "task", "status", "active")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range byField {
		if e.AccountID() == "acct-dana" {
			t.Errorf("a field lookup under her found %s of another account", e.GetID())
		}
	}
	if len(byField) != 3 {
		t.Errorf("a field lookup under her found %d rows, want her account's 2 and the instance's", len(byField))
	}
}

// TestReadFence_ArmedReadByIDAnswersNotFoundOutsideTheAccount pins the
// by-id half: another account's row is not found — the answer an id that
// never existed gets — while her own, her account's and the instance's are.
func TestReadFence_ArmedReadByIDAnswersNotFoundOutsideTheAccount(t *testing.T) {
	t.Parallel()
	repo := newFenceRepo(t, stubReadFence{armed: true})
	ctx := asAgent(t.Context(), "mara", "acct-mara")
	for _, id := range []string{"urn:task:dana-1", "urn:task:never"} {
		if _, err := repo.FindByID(ctx, id); !errors.Is(err, repositories.ErrNotFound) {
			t.Errorf("FindByID(%s) = %v, want ErrNotFound", id, err)
		}
		if _, err := repo.FindFlatByID(ctx, "task", id); !errors.Is(err, repositories.ErrNotFound) {
			t.Errorf("FindFlatByID(%s) = %v, want ErrNotFound", id, err)
		}
	}
	for _, id := range []string{"urn:task:mara-1", "urn:task:jo-1", "urn:task:instance-1"} {
		if _, err := repo.FindByID(ctx, id); err != nil {
			t.Errorf("FindByID(%s) = %v, want it found", id, err)
		}
		if _, err := repo.FindFlatByID(ctx, "task", id); err != nil {
			t.Errorf("FindFlatByID(%s) = %v, want it found", id, err)
		}
	}
	if _, err := repo.FindByID(t.Context(), "urn:task:dana-1"); err != nil {
		t.Errorf("the system's read by id = %v, want it found", err)
	}
}

// TestReadFence_ArmedReadsThePeopleWhoShareTheAccount pins the one kind of row
// that names no account: a person's own row, which belongs to no one account
// because a person can belong to several. A person who shares the caller's
// account is read — by id and in a listing — and one who does not is not.
func TestReadFence_ArmedReadsThePeopleWhoShareTheAccount(t *testing.T) {
	t.Parallel()
	repo := newFenceRepo(t, stubReadFence{armed: true})
	table := repo.projMgr.TableName("task")
	for _, person := range []string{"jo", "dana"} {
		if err := repo.db.Exec("INSERT INTO "+table+" (id, type_slug, account_id, created_by) VALUES (?, 'task', NULL, NULL)", person).Error; err != nil {
			t.Fatal(err)
		}
	}
	ctx := asAgent(t.Context(), "mara", "acct-mara")
	if _, err := repo.FindFlatByID(ctx, "task", "jo"); err != nil {
		t.Errorf("her partner's own row = %v, want it found", err)
	}
	if _, err := repo.FindFlatByID(ctx, "task", "dana"); !errors.Is(err, repositories.ErrNotFound) {
		t.Errorf("a person of another account = %v, want ErrNotFound", err)
	}
	scope := &repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"}
	page, err := repo.FindAllByTypeFlat(ctx, "task", "", 50, repositories.SortOptions{}, scope)
	if got := flatIDs(t, page, err); got != "jo,urn:task:instance-1,urn:task:mara-1" {
		t.Errorf("armed listing = %s, want her own, the instance's and her partner's person row", got)
	}
}

// Finding wm-g4d5qn: a record written with no creator (the stdio server, a
// consolidation pass) resolves its references' display labels under the
// scope of its owner, {AccountID: X} with no agent. Armed, that scope went
// through the per-member rule as an empty created_by, so only targets with no
// creator resolved and every other label was stored blank. A fenced scope
// with no agent reads every row of its account, as the unarmed lookup did —
// and still nothing of another account.
func TestReadFence_ADisplayLookupWithNoAgentReadsItsWholeAccount(t *testing.T) {
	t.Parallel()
	db := newTestDB(t)
	if err := db.Exec("CREATE TABLE account_members (account_id TEXT, agent_id TEXT, role_id TEXT)").Error; err != nil {
		t.Fatal(err)
	}
	repo := newDocumentFilterRepo(t, db, "task", `{"type":"object","properties":{"name":{"type":"string"}}}`, nil)
	for _, r := range [][4]string{
		{"urn:task:mara-1", "mara", "acct-mara", "Harbor ledger"},
		{"urn:task:dana-1", "dana", "acct-dana", "Quay escrow"},
	} {
		if err := repo.Save(t.Context(), makeTestResourceForAgent(t, r[0], "task",
			`{"name":"`+r[3]+`"}`, r[1], r[2])); err != nil {
			t.Fatal(err)
		}
	}
	repo.SetReadFence(stubReadFence{armed: true, shared: map[string]bool{}})
	ref := repositories.ForwardReference{TargetTypeSlug: "task", DisplayProperty: "name"}
	writer := &repositories.VisibilityScope{AccountID: "acct-mara"}

	val, found, err := repo.lookupDisplayFromProjection(t.Context(), ref, "urn:task:mara-1", writer)
	if err != nil || !found || val != "Harbor ledger" {
		t.Errorf("a creatorless writer's label for mara's task = (%q, %v, %v), want Harbor ledger", val, found, err)
	}
	val, found, err = repo.lookupDisplayFromProjection(t.Context(), ref, "urn:task:dana-1", writer)
	if err != nil || found || val != "" {
		t.Errorf("a creatorless writer's label for another account's task = (%q, %v, %v), want none", val, found, err)
	}
}

// Finding wm-2592fr: an identity with an agent and no active account read
// only the instance's records once the fence armed, and nothing said why —
// a person whose session never settled on an account saw an empty app. It
// now answers ErrNoActiveAccount, on a listing, a read by id and a read by
// field. Unarmed it reads as before the fence.
func TestReadFence_AnAgentWithNoAccountIsRefusedExplicitly(t *testing.T) {
	t.Parallel()
	repo := newFenceRepo(t, stubReadFence{armed: true})
	ctx := asAgent(t.Context(), "mara", "")
	scope := &repositories.VisibilityScope{AgentID: "mara"}
	if _, err := repo.FindAllByTypeFlat(ctx, "task", "", 50, repositories.SortOptions{}, scope); !errors.Is(err, repositories.ErrNoActiveAccount) {
		t.Errorf("a listing with no active account: err = %v, want ErrNoActiveAccount", err)
	}
	if _, err := repo.FindAllByType(ctx, "task", "", 50, repositories.SortOptions{}, scope); !errors.Is(err, repositories.ErrNoActiveAccount) {
		t.Errorf("an entity listing with no active account: err = %v, want ErrNoActiveAccount", err)
	}
	if _, err := repo.FindByID(ctx, "urn:task:instance-1"); !errors.Is(err, repositories.ErrNoActiveAccount) {
		t.Errorf("a read by id with no active account: err = %v, want ErrNoActiveAccount", err)
	}
	if _, err := repo.FindAllByTypeAndField(ctx, "task", "status", "active"); !errors.Is(err, repositories.ErrNoActiveAccount) {
		t.Errorf("a read by field with no active account: err = %v, want ErrNoActiveAccount", err)
	}

	unarmed := newFenceRepo(t, stubReadFence{armed: false})
	page, err := unarmed.FindAllByTypeFlat(ctx, "task", "", 50, repositories.SortOptions{}, scope)
	if got := flatIDs(t, page, err); got != "urn:task:instance-1,urn:task:mara-1" {
		t.Errorf("unarmed, a listing with no active account = %s, want her own and the instance's as before", got)
	}
}

// Copilot review 6317066829: a caller that acts in no account learned which
// ids exist in any account, because the account check ran after the row was
// loaded — an existing id answered 409 and a missing one 404. The check now
// comes first, so both answer ErrNoActiveAccount.
func TestReadFence_AnAgentWithNoAccountCannotProbeWhichIDsExist(t *testing.T) {
	t.Parallel()
	repo := newFenceRepo(t, stubReadFence{armed: true})
	ctx := asAgent(t.Context(), "mara", "")
	for _, id := range []string{"urn:task:dana-1", "urn:task:never-written"} {
		if _, err := repo.FindByID(ctx, id); !errors.Is(err, repositories.ErrNoActiveAccount) {
			t.Errorf("FindByID(%s) with no active account: err = %v, want ErrNoActiveAccount", id, err)
		}
		if _, err := repo.FindFlatByID(ctx, "task", id); !errors.Is(err, repositories.ErrNoActiveAccount) {
			t.Errorf("FindFlatByID(%s) with no active account: err = %v, want ErrNoActiveAccount", id, err)
		}
	}
}

// Copilot review 6317066829: with the target's projection row missing, the
// display label falls back to the canonical record, and that check still drew
// the per-member rule the armed fence lifts — a label of an account-shared
// record another member wrote, or one a creatorless writer references, was
// stored NULL though a listing shows the record. The canonical check now draws
// the boundary the projection lookup draws, and still nothing of another
// account.
func TestReadFence_TheCanonicalLabelFallbackDrawsTheFencesBoundary(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		shared bool
		writer *repositories.VisibilityScope
		target string
		want   bool
	}{
		{"a shared type, another member's record", true,
			&repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"}, "urn:task:jo-1", true},
		{"a creatorless writer, a record with a creator", false,
			&repositories.VisibilityScope{AccountID: "acct-mara"}, "urn:task:jo-1", true},
		{"a member-private type, another member's record", false,
			&repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"}, "urn:task:jo-1", false},
		{"a shared type, another account's record", true,
			&repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"}, "urn:task:dana-1", false},
		{"a creatorless writer, another account's record", false,
			&repositories.VisibilityScope{AccountID: "acct-mara"}, "urn:task:dana-1", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := newFenceRepo(t, stubReadFence{armed: true, shared: map[string]bool{"task": tc.shared}})
			entity, err := repo.FindByID(t.Context(), tc.target)
			if err != nil {
				t.Fatal(err)
			}
			got, err := repo.canonicalLookupVisible(t.Context(), entity, tc.writer)
			if err != nil || got != tc.want {
				t.Errorf("canonicalLookupVisible = (%v, %v), want %v", got, err, tc.want)
			}
		})
	}
}

// Copilot review 6317066829: a joined listing returns resources.data while
// the fence read the projection row's account. A projection row whose
// nonempty account disagrees with its record's (a move that stopped half way,
// a row of a third account) exposed the record's document to the row's
// account. Such a row is now left out of joined and flat listings alike; a
// person's row, which names no account, still lists.
func TestReadFence_ARowWhoseAccountDisagreesWithItsRecordIsNotListed(t *testing.T) {
	t.Parallel()
	repo := newFenceRepo(t, stubReadFence{armed: true, shared: map[string]bool{"task": true}})
	// Dana's record, under a projection row that says Mara's account.
	if err := repo.db.Exec("UPDATE "+repo.projMgr.TableName("task")+" SET account_id = ? WHERE id = ?",
		"acct-mara", "urn:task:dana-1").Error; err != nil {
		t.Fatal(err)
	}
	ctx := asAgent(t.Context(), "mara", "acct-mara")
	scope := &repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"}
	page, err := repo.FindAllByTypeFlat(ctx, "task", "", 50, repositories.SortOptions{}, scope)
	if got := flatIDs(t, page, err); strings.Contains(got, "dana-1") {
		t.Errorf("flat listing = %s, want no row whose record is in another account", got)
	}
	entities, err := repo.FindAllByType(ctx, "task", "", 50, repositories.SortOptions{}, scope)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entities.Data {
		if e.GetID() == "urn:task:dana-1" {
			t.Errorf("joined listing returned dana's record (account %s) to mara", e.AccountID())
		}
	}
	if len(entities.Data) != 3 {
		t.Errorf("joined listing holds %d rows, want mara's, jo's and the instance's", len(entities.Data))
	}
	if _, err := repo.FindFlatByID(ctx, "task", "urn:task:dana-1"); !errors.Is(err, repositories.ErrNotFound) {
		t.Errorf("FindFlatByID of the disagreeing row: err = %v, want ErrNotFound", err)
	}
}

// sharingRuleFence is a stub fence that states its sharing rule whole, as the
// application's fence does (repositories.AccountSharingRule).
type sharingRuleFence struct {
	stubReadFence
	byDefault  bool
	exceptions []string
}

func (f sharingRuleFence) SharedInAccount(typeSlug string) bool {
	for _, s := range f.exceptions {
		if s == typeSlug {
			return !f.byDefault
		}
	}
	return f.byDefault
}

func (f sharingRuleFence) AccountSharing() (bool, []string) { return f.byDefault, f.exceptions }

// Copilot review 6317066829: an ancestor's projection keeps a subtype's rows
// with the subtype's own type. The sharing rule was taken from the type the
// listing asked for, so listing an account-shared ancestor showed another
// member's rows of a member-private subtype. The rule now applies per row,
// whichever type is asked for.
func TestReadFence_TheSharingRuleAppliesToEachRowsOwnType(t *testing.T) {
	t.Parallel()
	for _, fence := range []sharingRuleFence{
		// visibility member: task declared shared, secret-task not declared.
		{stubReadFence: stubReadFence{armed: true}, byDefault: false, exceptions: []string{"task"}},
		// visibility account: secret-task declared member-private.
		{stubReadFence: stubReadFence{armed: true}, byDefault: true, exceptions: []string{"secret-task"}},
	} {
		repo := newFenceRepo(t, fence)
		// jo's row is a member-private subtype's, kept in the task projection.
		for _, table := range []string{"resources", repo.projMgr.TableName("task")} {
			if err := repo.db.Exec("UPDATE "+table+" SET type_slug = ? WHERE id = ?",
				"secret-task", "urn:task:jo-1").Error; err != nil {
				t.Fatal(err)
			}
		}
		ctx := asAgent(t.Context(), "mara", "acct-mara")
		scope := &repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"}
		page, err := repo.FindAllByTypeFlat(ctx, "task", "", 50, repositories.SortOptions{}, scope)
		if got := flatIDs(t, page, err); got != "urn:task:instance-1,urn:task:mara-1" {
			t.Errorf("default %v: flat listing = %s, want her own and the instance's, not jo's private row",
				fence.byDefault, got)
		}
		entities, err := repo.FindAllByType(ctx, "task", "", 50, repositories.SortOptions{}, scope)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entities.Data {
			if e.GetID() == "urn:task:jo-1" {
				t.Errorf("default %v: joined listing returned jo's member-private row to mara", fence.byDefault)
			}
		}
		// jo still lists her own row.
		joCtx := asAgent(t.Context(), "jo", "acct-mara")
		page, err = repo.FindAllByTypeFlat(joCtx, "task", "", 50, repositories.SortOptions{},
			&repositories.VisibilityScope{AgentID: "jo", AccountID: "acct-mara"})
		if got := flatIDs(t, page, err); !strings.Contains(got, "urn:task:jo-1") || !strings.Contains(got, "urn:task:mara-1") {
			t.Errorf("default %v: jo's flat listing = %s, want her own row and mara's shared one", fence.byDefault, got)
		}
	}
}

// Copilot review 6318509329: the canonical label fallback loaded the target
// under the caller's context, and a writer the fence refuses — one that acts
// in no account, whose write ACCOUNT_MODE=single stored under the instance's
// one account — failed the lookup, so the label was stored NULL though the
// row's owner reads the target. The target is now loaded as the system loads
// it and judged against the writer's scope alone; that scope still keeps out
// another account's record.
func TestReadFence_TheCanonicalLabelFallbackIgnoresTheCallersAccount(t *testing.T) {
	t.Parallel()
	repo := newFenceRepo(t, stubReadFence{armed: true})
	accountless := asAgent(t.Context(), "mara", "")
	ref := repositories.ForwardReference{TargetTypeSlug: "task", DisplayProperty: "name"}
	writer := &repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"}
	val, found, err := repo.lookupDisplayFromCanonical(accountless, ref, "urn:task:mara-1", writer)
	if err != nil || !found || val != "x" {
		t.Errorf("label of her own task under an accountless context = (%q, %v, %v), want x", val, found, err)
	}
	val, found, err = repo.lookupDisplayFromCanonical(accountless, ref, "urn:task:dana-1", writer)
	if err != nil || found || val != "" {
		t.Errorf("label of another account's task = (%q, %v, %v), want none", val, found, err)
	}
}

// newLabelFenceRepo holds, in Mara's account, a member-private course jo
// wrote and an account-shared course instance jo wrote that references it. The
// instance's row caches the course's name, resolved as jo, who reads it.
func newLabelFenceRepo(t *testing.T) *ResourceRepository {
	t.Helper()
	repo, ctx := setupReferenceProjectionTest(t)
	for _, stmt := range []string{
		"CREATE TABLE account_members (account_id TEXT, agent_id TEXT, role_id TEXT)",
		"INSERT INTO account_members VALUES ('acct-mara', 'mara', 'owner'), ('acct-mara', 'jo', 'member')",
	} {
		if err := repo.db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range [][3]string{
		{"urn:course:jo-plan", "course", `{"name":"Leave the firm by June"}`},
		{"urn:course-instance:jo-1", "course-instance", `{"name":"Weekly review","courseId":"urn:course:jo-plan"}`},
		{"urn:course-instance:jo-2", "course-instance", `{"name":"Monthly review","courseId":"urn:course:shared-plan"}`},
		{"urn:course:shared-plan", "course", `{"name":"Open the second office"}`},
	} {
		if err := repo.Save(ctx, makeTestResourceForAgent(t, r[0], r[1], r[2], "jo", "acct-mara")); err != nil {
			t.Fatal(err)
		}
	}
	// The shared plan is the instance's, so every member reads it; its label
	// is written after it exists.
	if err := repo.db.Exec("UPDATE resources SET account_id = ?, created_by = '' WHERE id = ?",
		entities.InstanceAccountID, "urn:course:shared-plan").Error; err != nil {
		t.Fatal(err)
	}
	if err := repo.db.Exec("UPDATE course_instances SET course_id_display = ? WHERE id = ?",
		"Open the second office", "urn:course-instance:jo-2").Error; err != nil {
		t.Fatal(err)
	}
	// Course instances are shared in the account; courses are member-private.
	repo.SetReadFence(sharingRuleFence{stubReadFence: stubReadFence{armed: true}, byDefault: false,
		exceptions: []string{"course-instance"}})
	return repo
}

func labelOf(t *testing.T, rows []map[string]any, id string) any {
	t.Helper()
	for _, row := range rows {
		if row["id"] == id {
			return row["courseIdDisplay"]
		}
	}
	t.Fatalf("row %s not listed", id)
	return nil
}

// Copilot review 6318509329: an account-shared row caches the label of the
// record it references, resolved as the row's creator. Another member who
// lists the row read the name of a member-private record she cannot read
// herself. A flat listing and a flat read by id now clear a label whose target
// the reader cannot read; the reference itself stays, and a target she reads —
// the instance's, her own, or one granted to her — keeps its label.
func TestReadFence_AFlatRowHidesTheLabelOfATargetTheReaderCannotRead(t *testing.T) {
	t.Parallel()
	repo := newLabelFenceRepo(t)
	mara := asAgent(t.Context(), "mara", "acct-mara")
	maraScope := &repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"}

	page, err := repo.FindAllByTypeFlat(mara, "course-instance", "", 50, repositories.SortOptions{}, maraScope)
	if err != nil {
		t.Fatal(err)
	}
	if got := labelOf(t, page.Data, "urn:course-instance:jo-1"); got != nil {
		t.Errorf("mara's flat listing shows jo's private course as %v, want no label", got)
	}
	if got := labelOf(t, page.Data, "urn:course-instance:jo-2"); got != "Open the second office" {
		t.Errorf("mara's flat listing labels the instance's course %v, want its name", got)
	}
	row, err := repo.FindFlatByID(mara, "course-instance", "urn:course-instance:jo-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := row["courseIdDisplay"]; got != nil {
		t.Errorf("mara's flat read by id shows jo's private course as %v, want no label", got)
	}
	if got := row["courseId"]; got != "urn:course:jo-plan" {
		t.Errorf("mara's flat read by id has reference %v, want it kept", got)
	}

	// jo, who wrote the course, still reads its label.
	jo := asAgent(t.Context(), "jo", "acct-mara")
	page, err = repo.FindAllByTypeFlat(jo, "course-instance", "", 50, repositories.SortOptions{},
		&repositories.VisibilityScope{AgentID: "jo", AccountID: "acct-mara"})
	if err != nil {
		t.Fatal(err)
	}
	if got := labelOf(t, page.Data, "urn:course-instance:jo-1"); got != "Leave the firm by June" {
		t.Errorf("jo's flat listing labels her course %v, want its name", got)
	}

	// A read grant gives mara the label.
	if err := repo.db.Exec("INSERT INTO resource_permissions (id, resource_id, agent_id, actions, granted_by) VALUES (?, ?, ?, ?, ?)",
		"perm-1", "urn:course:jo-plan", "mara", `["read"]`, "jo").Error; err != nil {
		t.Fatal(err)
	}
	row, err = repo.FindFlatByID(mara, "course-instance", "urn:course-instance:jo-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := row["courseIdDisplay"]; got != "Leave the firm by June" {
		t.Errorf("with a read grant, mara's flat read by id labels the course %v, want its name", got)
	}
}

// The label check changes nothing unarmed: a listing and a read by id show
// the cached label as before the fence.
func TestReadFence_UnarmedAFlatRowKeepsItsCachedLabel(t *testing.T) {
	t.Parallel()
	repo := newLabelFenceRepo(t)
	repo.SetReadFence(stubReadFence{armed: false})
	mara := asAgent(t.Context(), "mara", "acct-mara")
	page, err := repo.FindAllByTypeFlat(mara, "course-instance", "", 50, repositories.SortOptions{},
		&repositories.VisibilityScope{AccountID: "acct-mara", AccountWide: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := labelOf(t, page.Data, "urn:course-instance:jo-1"); got != "Leave the firm by June" {
		t.Errorf("unarmed listing labels the course %v, want the cached name", got)
	}
	row, err := repo.FindFlatByID(mara, "course-instance", "urn:course-instance:jo-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := row["courseIdDisplay"]; got != "Leave the firm by June" {
		t.Errorf("unarmed read by id labels the course %v, want the cached name", got)
	}
}

// Copilot review 6318969683: a flat listing sorted by a reference's cached
// label built its cursor from the row after the label was cleared, so the
// cursor carried the row's id in place of its sort value and the next page
// skipped rows that sort after it, though has_more was true. Every row is
// listed across the pages, and no cursor carries the hidden label.
func TestReadFence_PagingByAHiddenLabelListsEveryRow(t *testing.T) {
	t.Parallel()
	repo := newLabelFenceRepo(t)
	mara := asAgent(t.Context(), "mara", "acct-mara")
	maraScope := &repositories.VisibilityScope{AgentID: "mara", AccountID: "acct-mara"}
	for _, order := range []string{"asc", "desc"} {
		opts := repositories.SortOptions{SortBy: "courseIdDisplay", SortOrder: order}
		var listed []string
		cursor := ""
		for range 4 {
			page, err := repo.FindAllByTypeFlat(mara, "course-instance", cursor, 1, opts, maraScope)
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range page.Data {
				listed = append(listed, row["id"].(string))
			}
			if raw, err := base64.RawURLEncoding.DecodeString(page.Cursor); err != nil ||
				strings.Contains(string(raw), "Leave the firm") {
				t.Errorf("%s: a cursor carries the hidden label or does not decode: %q (%v)", order, raw, err)
			}
			if !page.HasMore {
				break
			}
			cursor = page.Cursor
		}
		if len(listed) != 2 {
			t.Errorf("%s: paging by the label listed %v, want both course instances", order, listed)
		}
	}
}
