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
	"errors"
	"sort"
	"strings"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/akeemphilbert/pericarp/pkg/auth"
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
	db := newTestDB(t)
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
