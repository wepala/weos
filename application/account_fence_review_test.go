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

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
)

// Copilot review 6318165484: a record a person creates of an instance-scoped
// type is the instance's own, so creating one is changing the instance's
// records. Only the instance's owner or admin may, as for an update or a
// delete: an owner of another account, or a plain member of the admin
// account, is refused before any behavior runs. A preset's fixtures
// (WithInstanceWrite) and the system are not affected.
func TestCreate_OnlyTheInstanceAdminCreatesAnInstanceRecord(t *testing.T) {
	for _, mode := range []string{config.AccountModeSingle, config.AccountModeShared} {
		t.Run(mode, func(t *testing.T) {
			var calls []string
			svc := fixtureService(mode)
			svc.fence = NewAccountFence(mode, &fenceReader{accounts: []string{"acct-harbor", "acct-cove"}},
				noopLogger{}, map[string]bool{"category": true})
			svc.fence.instanceAdmin = "acct-harbor"
			svc.accountRepo = fakeAccounts{roles: map[string]string{
				"acct-harbor|agent-owner": "owner", "acct-harbor|agent-jo": "member", "acct-cove|agent-cove": "owner",
			}}
			svc.behaviors = ResourceBehaviorRegistry{"category": &trackBehavior{label: "category", calls: &calls}}
			create := func(ctx context.Context) error {
				_, err := svc.Create(ctx, CreateResourceCommand{
					TypeSlug: "category", Data: json.RawMessage(`{"name":"Groceries"}`),
				})
				return err
			}
			if err := create(as("agent-cove", "acct-cove")); !errors.Is(err, entities.ErrAccessDenied) {
				t.Errorf("the owner of another account created an instance record: err = %v, want ErrAccessDenied", err)
			}
			if err := create(as("agent-jo", "acct-harbor")); !errors.Is(err, entities.ErrAccessDenied) {
				t.Errorf("a member of the admin account created an instance record: err = %v, want ErrAccessDenied", err)
			}
			if len(calls) != 0 {
				t.Errorf("a behavior ran on a create the instance rule refused: %v", calls)
			}
			if err := create(as("agent-owner", "acct-harbor")); err != nil {
				t.Errorf("the owner of the admin account creating an instance record = %v, want allowed", err)
			}
			if err := create(context.Background()); err != nil {
				t.Errorf("the system creating an instance record = %v, want allowed", err)
			}
			if err := create(WithInstanceWrite(as("agent-cove", "acct-cove"))); err != nil {
				t.Errorf("a preset fixture written for the instance = %v, want allowed", err)
			}
		})
	}
}

// Copilot review 6318165484: once the fence is armed, a listing of a
// member-private type leaves out a record of the caller's account that names
// no creator unless she holds a grant on it, so a read by id must too. The
// empty-creator fallback was "every caller" before the fence; armed, the
// account fence is what places such a record, and inside the account the
// per-member rule holds.
func TestCheckInstanceAccess_ArmedACreatorlessMemberPrivateRecordIsNotEveryMembers(t *testing.T) {
	fence := armedFence(t, config.AccountModeShared)
	fence.SetReadVisibility(config.AccountVisibilityMember, nil)
	svc := fencedService(fence)
	record := ownedResource(t, "urn:note:sweep", "note", "", "acct-mara")

	if err := svc.checkInstanceAccess(as("jo", "acct-mara"), record, "read"); !errors.Is(err, repositories.ErrNotFound) {
		t.Errorf("armed, jo reading a creatorless member-private record by id = %v, want ErrNotFound", err)
	}
	if err := svc.checkInstanceAccess(as("mara", "acct-mara"), record, "read"); err != nil {
		t.Errorf("armed, mara (owner) reading it = %v, want allowed", err)
	}
	svc.permRepo = grantRepo{grants: map[string]bool{"urn:note:sweep|jo": true}}
	if err := svc.checkInstanceAccess(as("jo", "acct-mara"), record, "read"); err != nil {
		t.Errorf("armed, jo reading it with a grant = %v, want allowed", err)
	}

	// Unarmed, the rule is the one it had: the record is open to every caller.
	unarmed := NewAccountFence(config.AccountModeShared, &fenceReader{ownerless: 3}, &errorLog{}, nil)
	if _, err := unarmed.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	unarmed.SetReadVisibility(config.AccountVisibilityMember, nil)
	if err := fencedService(unarmed).checkInstanceAccess(as("jo", "acct-mara"), record, "read"); err != nil {
		t.Errorf("unarmed, jo reading a creatorless record = %v, want allowed as before", err)
	}
}

// Copilot review 6318165484: with no sign-in configured every caller is the
// seeded dev user and INSTANCE_ADMIN_ACCOUNT is ignored (the schema-change
// guard says so at start). The fence must ignore it the same way, or the dev
// user is refused changes to the instance's records it may make everywhere
// else. With a sign-in configured the fence keeps it.
func TestProvideAccountFence_IgnoresTheInstanceAdminAccountWithNoSignIn(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.Config
		want string
	}{
		{"no sign-in", config.Config{AccountMode: config.AccountModeSingle, InstanceAdminAccountID: "acct-mara"}, ""},
		{"password sign-in", config.Config{
			AccountMode: config.AccountModeShared, InstanceAdminAccountID: " acct-mara ", PasswordAuthEnabled: true,
		}, "acct-mara"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fence, err := ProvideAccountFence(AccountFenceParams{
				Config: tc.cfg, Reader: &fenceReader{accounts: []string{"acct-mara"}}, Logger: &levels{},
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := fence.InstanceAdminAccount(); got != tc.want {
				t.Fatalf("InstanceAdminAccount() = %q, want %q", got, tc.want)
			}
		})
	}
}

// Copilot review 6318165484: a recipient in a team account and her personal
// account is notified once for work in the team account; the retry of the
// same signal names her personal account, so the delivery is resolved there.
// The dedupe key is namespaced by recipient, so the lookup runs as the system
// across every account and finds the first delivery; the retry never stores a
// second one.
func TestNotify_ARetryInAnotherOfTheRecipientsAccountsIsStillDeduplicated(t *testing.T) {
	accounts := memberships{of: map[string][]string{"agent-ruth": {"team-harbor", "acct-hers"}}}
	store := &dedupeStore{storedUnder: "team-harbor"}
	svc := &notificationService{
		resources: store, logger: noopLogger{}, accounts: accounts,
		fence: armedFence(t, config.AccountModeShared),
	}
	retry := SystemForAccount(context.Background(), "acct-hers", "")
	got, err := svc.Notify(retry, NotificationInput{
		Recipient: "agent-ruth", Title: "Your statement is ready", DedupeKey: "statement-7",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(store.created) != 0 || got == nil || got.GetID() != "urn:notification:prior" {
		t.Fatalf("a retry in another of her accounts was created %d time(s) (lookups ran in %v), "+
			"want the earlier delivery returned", len(store.created), store.lookups)
	}
	for _, who := range store.lookupAgents {
		if who != "" {
			t.Fatalf("the dedupe lookup ran as %q, want the system", who)
		}
	}
}

// accountSeenBehavior records the account the identity on each hook's context
// acts in.
type accountSeenBehavior struct {
	entities.DefaultBehavior
	seen map[string]string
}

func (b *accountSeenBehavior) record(ctx context.Context, hook string) {
	if ident := auth.AgentFromCtx(ctx); ident != nil {
		b.seen[hook] = ident.AgentID + "@" + ident.ActiveAccountID
		return
	}
	b.seen[hook] = "system"
}

func (b *accountSeenBehavior) BeforeCreate(
	ctx context.Context, data json.RawMessage, _ *entities.ResourceType,
) (json.RawMessage, error) {
	b.record(ctx, "BeforeCreate")
	return data, nil
}

func (b *accountSeenBehavior) BeforeCreateCommit(ctx context.Context, _ *entities.Resource) error {
	b.record(ctx, "BeforeCreateCommit")
	return nil
}

func (b *accountSeenBehavior) AfterCreate(ctx context.Context, _ *entities.Resource) error {
	b.record(ctx, "AfterCreate")
	return nil
}

// Copilot review 6318969683: ACCOUNT_MODE=single stores a signed-in create
// that names no account under the instance's one account. Once the fence is
// armed, the type's behaviors must act in that account too: under the
// caller's accountless identity every read a hook makes is refused with
// ErrNoActiveAccount (the pantry's single-default hook then leaves two
// defaults). Unarmed, and with ACCOUNT_MODE=off, the hooks see the caller's
// identity as it is, and the caller's own context is never changed.
func TestCreate_ArmedSingleModeAccountlessCreateRunsItsBehaviorsInTheStampedAccount(t *testing.T) {
	cases := []struct {
		name  string
		mode  string
		armed bool
		want  string
	}{
		{"single armed", config.AccountModeSingle, true, "agent-jo@acct-harbor"},
		{"single unarmed", config.AccountModeSingle, false, "agent-jo@"},
		{"off", config.AccountModeOff, false, "agent-jo@"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := fixtureService(tc.mode)
			reader := &fenceReader{accounts: []string{"acct-harbor"}}
			if !tc.armed {
				reader.ownerless = 1
			}
			svc.fence = NewAccountFence(tc.mode, reader, noopLogger{}, nil)
			if _, err := svc.fence.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			if svc.fence.Armed() != tc.armed {
				t.Fatalf("fence armed = %v, want %v", svc.fence.Armed(), tc.armed)
			}
			b := &accountSeenBehavior{seen: map[string]string{}}
			svc.behaviors = ResourceBehaviorRegistry{"category": b}

			ident := &auth.Identity{AgentID: "agent-jo"}
			ctx := auth.ContextWithAgent(context.Background(), ident)
			if _, err := svc.Create(ctx, CreateResourceCommand{
				TypeSlug: "category", Data: json.RawMessage(`{"name":"Groceries"}`),
			}); err != nil {
				t.Fatal(err)
			}
			for _, hook := range []string{"BeforeCreate", "BeforeCreateCommit", "AfterCreate"} {
				if b.seen[hook] != tc.want {
					t.Errorf("%s ran as %q, want %q", hook, b.seen[hook], tc.want)
				}
			}
			if ident.ActiveAccountID != "" || auth.AgentFromCtx(ctx).ActiveAccountID != "" {
				t.Errorf("the caller's identity was changed: it acts in %q", ident.ActiveAccountID)
			}
		})
	}
}
