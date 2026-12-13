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

package application

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
)

// armedFence is a fence whose instance holds no record without an account.
func armedFence(t *testing.T, mode string) *AccountFence {
	t.Helper()
	fence := NewAccountFence(mode, &fenceReader{accounts: []string{"acct-mara", "acct-dana"}}, &errorLog{},
		map[string]bool{"settings": true})
	if _, err := fence.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if mode != config.AccountModeOff && !fence.Armed() {
		t.Fatal("a fence over an instance with no record lacking an account is not armed")
	}
	return fence
}

func TestAccountFence_SharedInAccountFollowsTheDeclarationThenTheSetting(t *testing.T) {
	fence := armedFence(t, config.AccountModeShared)
	fence.SetReadVisibility(config.AccountVisibilityMember, map[string]string{
		"diary": AccountScopeMember, "ledger": AccountScopeAccount,
	})
	for slug, want := range map[string]bool{"note": false, "diary": false, "ledger": true, "settings": true} {
		if got := fence.SharedInAccount(slug); got != want {
			t.Errorf("visibility member: SharedInAccount(%s) = %v, want %v", slug, got, want)
		}
	}
	fence.SetReadVisibility(config.AccountVisibilityAccount, map[string]string{
		"diary": AccountScopeMember, NotificationTypeSlug: AccountScopeAccount,
	})
	for slug, want := range map[string]bool{"note": true, "diary": false, NotificationTypeSlug: false} {
		if got := fence.SharedInAccount(slug); got != want {
			t.Errorf("visibility account: SharedInAccount(%s) = %v, want %v", slug, got, want)
		}
	}
}

func TestScopeFromContext_NamesTheCallerOrTheAccountTheWorkIsFor(t *testing.T) {
	ctx := context.Background()
	if got := ScopeFromContext(ctx); got != nil {
		t.Errorf("the system's scope = %+v, want nil", got)
	}
	got := ScopeFromContext(SystemForAccount(ctx, "acct-mara", ""))
	if got == nil || got.AccountID != "acct-mara" || !got.AccountWide || got.AgentID != "" {
		t.Errorf("work for an account = %+v, want every row of acct-mara", got)
	}
	got = ScopeFromContext(SystemForAccount(ctx, "acct-mara", "mara"))
	if got == nil || got.AccountID != "acct-mara" || got.AgentID != "mara" || got.AccountWide {
		t.Errorf("work as mara = %+v, want mara's scope in acct-mara", got)
	}
	got = AccountWideScope(SystemForAccount(ctx, "acct-mara", "mara"))
	if got == nil || got.AccountID != "acct-mara" || !got.AccountWide {
		t.Errorf("the account-wide scope of work as mara = %+v, want every row of acct-mara", got)
	}
	if got := AccountWideScope(ctx); got != nil {
		t.Errorf("the system's account-wide scope = %+v, want nil", got)
	}
}

// grantRepo answers HasPermission from a set of "resource|agent" grants.
type grantRepo struct {
	repositories.ResourcePermissionRepository
	grants map[string]bool
}

func (g grantRepo) HasPermission(_ context.Context, resourceID, agentID, _ string) (bool, error) {
	return g.grants[resourceID+"|"+agentID], nil
}

func ownedResource(t *testing.T, id, typeSlug, createdBy, account string) *entities.Resource {
	t.Helper()
	e := &entities.Resource{}
	if err := e.Restore(id, typeSlug, "active", json.RawMessage(`{"name":"x"}`), createdBy, account,
		time.Unix(0, 0), 1); err != nil {
		t.Fatal(err)
	}
	return e
}

func fencedService(fence *AccountFence) *resourceService {
	return &resourceService{
		fence: fence,
		accountRepo: fakeAccounts{roles: map[string]string{
			"acct-mara|mara": "owner", "acct-mara|jo": "member", "acct-dana|dana": "owner",
		}},
		permRepo: grantRepo{grants: map[string]bool{}},
	}
}

func as(agent, account string) context.Context {
	return auth.ContextWithAgent(context.Background(),
		&auth.Identity{AgentID: agent, AccountIDs: []string{account}, ActiveAccountID: account})
}

// TestCheckInstanceAccess_ArmedAnswersNotFoundOutsideTheAccount pins the
// fence on a record handed to the access check: another account's record is
// not found — whatever role the caller holds in her own — and a record of a
// member-private type that she may not read inside her account is not found
// either, so neither confirms the id.
func TestCheckInstanceAccess_ArmedAnswersNotFoundOutsideTheAccount(t *testing.T) {
	fence := armedFence(t, config.AccountModeShared)
	fence.SetReadVisibility(config.AccountVisibilityAccount, nil)
	svc := fencedService(fence)

	danas := ownedResource(t, "urn:note:dana", "note", "dana", "acct-dana")
	for _, action := range []string{"read", "modify", "delete"} {
		if err := svc.checkInstanceAccess(as("mara", "acct-mara"), danas, action); !errors.Is(err, repositories.ErrNotFound) {
			t.Errorf("%s of another account's record = %v, want ErrNotFound", action, err)
		}
	}
	marasNote := ownedResource(t, "urn:note:mara", "note", "mara", "acct-mara")
	if err := svc.checkInstanceAccess(as("jo", "acct-mara"), marasNote, "read"); err != nil {
		t.Errorf("jo reading a shared record of her account = %v, want allowed", err)
	}
	if err := svc.checkInstanceAccess(as("jo", "acct-mara"), marasNote, "modify"); !errors.Is(err, entities.ErrAccessDenied) {
		t.Errorf("jo changing mara's record = %v, want ErrAccessDenied (who may write is unchanged)", err)
	}
	notice := ownedResource(t, "urn:notification:mara", NotificationTypeSlug, "mara", "acct-mara")
	if err := svc.checkInstanceAccess(as("jo", "acct-mara"), notice, "read"); !errors.Is(err, repositories.ErrNotFound) {
		t.Errorf("jo reading mara's notification = %v, want ErrNotFound", err)
	}
	if err := svc.checkInstanceAccess(as("mara", "acct-mara"), notice, "read"); err != nil {
		t.Errorf("mara reading her own notification = %v, want allowed", err)
	}
}

// TestCheckInstanceAccess_UnarmedKeepsTheRuleItHad pins that an unarmed fence
// changes nothing: another account's record is denied, not hidden, and a
// shared type reads by the per-member rule.
func TestCheckInstanceAccess_UnarmedKeepsTheRuleItHad(t *testing.T) {
	fence := NewAccountFence(config.AccountModeShared, &fenceReader{ownerless: 3}, &errorLog{}, nil)
	if _, err := fence.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	fence.SetReadVisibility(config.AccountVisibilityAccount, nil)
	svc := fencedService(fence)
	danas := ownedResource(t, "urn:note:dana", "note", "dana", "acct-dana")
	if err := svc.checkInstanceAccess(as("mara", "acct-mara"), danas, "read"); !errors.Is(err, entities.ErrAccessDenied) {
		t.Errorf("unarmed, another account's record = %v, want ErrAccessDenied as before", err)
	}
}

// TestCheckInstanceAccess_OnlyTheInstanceAdminChangesTheInstancesRecords
// pins the instance's own records: every account reads them; with
// INSTANCE_ADMIN_ACCOUNT named, only an owner or admin acting in that account
// changes them; with none named, an owner or admin of the account the caller
// acts in — never a plain member, though the record names no creator (finding
// wm-f00lq0) — and the system always.
func TestCheckInstanceAccess_OnlyTheInstanceAdminChangesTheInstancesRecords(t *testing.T) {
	fence := armedFence(t, config.AccountModeShared)
	settings := ownedResource(t, "urn:settings:1", "settings", "", InstanceAccountID)
	svc := fencedService(fence)
	for _, action := range []string{"modify", "delete"} {
		if err := svc.checkInstanceAccess(as("jo", "acct-mara"), settings, action); !errors.Is(err, entities.ErrAccessDenied) {
			t.Errorf("with no instance admin account named, jo (a member) %s the settings = %v, want ErrAccessDenied", action, err)
		}
		if err := svc.checkInstanceAccess(as("mara", "acct-mara"), settings, action); err != nil {
			t.Errorf("with no instance admin account named, mara (an owner) %s the settings = %v, want allowed", action, err)
		}
		if err := svc.checkInstanceAccess(context.Background(), settings, action); err != nil {
			t.Errorf("the system %s the settings = %v, want allowed", action, err)
		}
	}
	if err := svc.checkInstanceAccess(as("jo", "acct-mara"), settings, "read"); err != nil {
		t.Errorf("with no instance admin account named, jo reading the settings = %v, want allowed", err)
	}
	nobody := auth.ContextWithAgent(context.Background(), &auth.Identity{AgentID: "drifter"})
	if err := svc.checkInstanceAccess(nobody, settings, "modify"); !errors.Is(err, entities.ErrAccessDenied) {
		t.Errorf("a person in no account changing the settings = %v, want ErrAccessDenied", err)
	}
	fence.instanceAdmin = "acct-mara"
	for _, who := range [][2]string{{"dana", "acct-dana"}, {"jo", "acct-mara"}, {"mara", "acct-mara"}} {
		if err := svc.checkInstanceAccess(as(who[0], who[1]), settings, "read"); err != nil {
			t.Errorf("%s reading the instance's settings = %v, want allowed", who[0], err)
		}
	}
	if err := svc.checkInstanceAccess(as("dana", "acct-dana"), settings, "modify"); !errors.Is(err, entities.ErrAccessDenied) {
		t.Errorf("dana (owner of her own account) changing the settings = %v, want ErrAccessDenied", err)
	}
	if err := svc.checkInstanceAccess(as("jo", "acct-mara"), settings, "modify"); !errors.Is(err, entities.ErrAccessDenied) {
		t.Errorf("jo (a member of the admin account) changing the settings = %v, want ErrAccessDenied", err)
	}
	if err := svc.checkInstanceAccess(as("mara", "acct-mara"), settings, "modify"); err != nil {
		t.Errorf("mara (owner of the admin account) changing the settings = %v, want allowed", err)
	}
}

// TestCreate_TheFenceRefusesBeforeAnyBehaviorRuns: a person with no account to
// work in, on an instance that may hold several, is refused as a write with no
// account — not by whatever the type's own behavior would have said first —
// and the behavior never sees the write (story wm-lj4hjr.2).
func TestCreate_TheFenceRefusesBeforeAnyBehaviorRuns(t *testing.T) {
	var calls []string
	svc := fixtureService(config.AccountModeShared)
	svc.behaviors = ResourceBehaviorRegistry{"category": &trackBehavior{label: "category", calls: &calls}}
	nobody := auth.ContextWithAgent(context.Background(), &auth.Identity{AgentID: "agent-dana"})
	_, err := svc.Create(nobody, CreateResourceCommand{TypeSlug: "category", Data: json.RawMessage(`{"name":"Groceries"}`)})
	if !errors.Is(err, entities.ErrNoAccount) {
		t.Fatalf("got %v, want ErrNoAccount", err)
	}
	if len(calls) != 0 {
		t.Fatalf("a behavior ran on a write the fence refused: %v", calls)
	}
}

// fencedLexicalIndex records the read fence it is given.
type fencedLexicalIndex struct {
	repositories.LexicalIndex
	fence repositories.ReadFence
}

func (i *fencedLexicalIndex) SetReadFence(f repositories.ReadFence) { i.fence = f }

// Finding wm-pdhhrf: the application gives the lexical index the same fence
// the repository reads, so search is fenced once the fence is armed.
func TestWireLexicalReadFence_GivesTheIndexTheFence(t *testing.T) {
	fence := NewAccountFence(config.AccountModeShared, nil, noopLogger{}, nil)
	index := &fencedLexicalIndex{}
	wireLexicalReadFence(index, fence)
	if index.fence != fence {
		t.Fatalf("the lexical index was given %v, want the account fence", index.fence)
	}
}

// Copilot review 6317066829: an ancestor's projection keeps each subtype's
// rows with their own type, so the repository applies the sharing rule per
// row from the whole rule at once. AccountSharing must give, for every type,
// the answer SharedInAccount gives — the listed types and any other.
func TestAccountFence_AccountSharingAgreesWithSharedInAccountForEveryType(t *testing.T) {
	fence := armedFence(t, config.AccountModeShared)
	declared := map[string]string{
		"diary": AccountScopeMember, "ledger": AccountScopeAccount, NotificationTypeSlug: AccountScopeAccount,
	}
	for _, visibility := range []string{config.AccountVisibilityMember, config.AccountVisibilityAccount} {
		fence.SetReadVisibility(visibility, declared)
		byDefault, exceptions := fence.AccountSharing()
		listed := map[string]bool{}
		for _, slug := range exceptions {
			listed[slug] = true
		}
		for _, slug := range []string{"note", "diary", "ledger", "settings", NotificationTypeSlug, "never-declared"} {
			if got, want := byDefault != listed[slug], fence.SharedInAccount(slug); got != want {
				t.Errorf("visibility %s: AccountSharing says %s shared = %v, SharedInAccount says %v",
					visibility, slug, got, want)
			}
		}
	}
}
