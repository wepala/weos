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
	"strings"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	authentities "github.com/akeemphilbert/pericarp/pkg/auth/domain/entities"
	authrepos "github.com/akeemphilbert/pericarp/pkg/auth/domain/repositories"
)

func storedResource(t *testing.T, id, typeSlug, createdBy, accountID string) *entities.Resource {
	t.Helper()
	e := &entities.Resource{}
	if err := e.Restore(id, typeSlug, "active", json.RawMessage(`{"title":"x"}`), createdBy, accountID, time.Now(), 1); err != nil {
		t.Fatal(err)
	}
	return e
}

func asAgent(agentID, accountID string) context.Context {
	return auth.ContextWithAgent(context.Background(),
		&auth.Identity{AgentID: agentID, ActiveAccountID: accountID, AccountIDs: []string{accountID}})
}

// Finding wm-37q3za: outside ACCOUNT_MODE=off a notification names its
// recipient's account. An admin or owner of that account must still not read,
// change or delete a member's notification: the admin bypass does not apply to
// notifications, on any route.
func TestCheckInstanceAccess_AnAccountAdminCannotReachAMembersNotification(t *testing.T) {
	svc := &resourceService{
		accountRepo: memberRoles{roles: map[string]string{
			"acct-harbor|agent-admin": "admin", "acct-harbor|agent-owner": "owner", "acct-harbor|agent-ruth": "member",
		}},
		permRepo: noPermissions{},
	}
	notice := storedResource(t, "urn:notification:1", NotificationTypeSlug, "agent-ruth", "acct-harbor")
	for _, who := range []string{"agent-admin", "agent-owner"} {
		for _, action := range []string{"read", "modify", "delete"} {
			err := svc.checkInstanceAccess(asAgent(who, "acct-harbor"), notice, action)
			if !errors.Is(err, entities.ErrAccessDenied) {
				t.Errorf("%s may %s a member's notification: err = %v, want ErrAccessDenied", who, action, err)
			}
		}
	}
	if err := svc.checkInstanceAccess(asAgent("agent-ruth", "acct-harbor"), notice, "read"); err != nil {
		t.Errorf("the recipient cannot read her own notification: %v", err)
	}
	// The bypass is unchanged for every other type.
	task := storedResource(t, "urn:task:1", "task", "agent-ruth", "acct-harbor")
	if err := svc.checkInstanceAccess(asAgent("agent-admin", "acct-harbor"), task, "read"); err != nil {
		t.Errorf("an account admin lost access to a member's task: %v", err)
	}
}

// memberships answers who is a member of what, for AccountForAgent.
type memberships struct {
	authrepos.AccountRepository
	of map[string][]string // agent -> accounts
}

func (m memberships) FindMemberRole(_ context.Context, accountID, agentID string) (string, error) {
	for _, a := range m.of[agentID] {
		if a == accountID {
			return "member", nil
		}
	}
	return "", nil
}

func (m memberships) FindByMember(_ context.Context, agentID string) ([]*authentities.Account, error) {
	var out []*authentities.Account
	for _, id := range m.of[agentID] {
		kind := authentities.AccountTypePersonal
		if strings.HasPrefix(id, "team-") {
			kind = authentities.AccountTypeTeam
		}
		a, err := (&authentities.Account{}).With(id, id, kind)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// Finding wm-ewjciy: a record written FOR an agent belongs to an account that
// agent is a member of. The sender's account is used only when the recipient
// is a member of it.
func TestAccountForAgent_TheRecipientsAccountNotTheSenders(t *testing.T) {
	accounts := memberships{of: map[string][]string{
		"agent-sender":   {"acct-sender"},
		"agent-ruth":     {"acct-ruth"},
		"agent-teammate": {"acct-sender", "acct-own"},
		"agent-two":      {"acct-one", "acct-two"},
		"agent-in-team":  {"team-harbor", "acct-hers"},
	}}
	sender := asAgent("agent-sender", "acct-sender")
	cases := []struct {
		name, recipient, want string
		ctx                   context.Context
	}{
		{"a recipient in another account gets her own account", "agent-ruth", "acct-ruth", sender},
		{"a recipient who is a member of the sender's account gets that account", "agent-teammate", "acct-sender", sender},
		{"the sender notifying herself gets her active account", "agent-sender", "acct-sender", sender},
		{"a recipient with no account gets none, not the sender's", "agent-nobody", "", sender},
		{"a recipient in two personal accounts, neither the sender's, gets none", "agent-two", "", sender},
		{"a recipient in a team and one personal account gets her personal account", "agent-in-team", "acct-hers", sender},
		{"a system rail's account is used when the recipient is a member of it", "agent-teammate", "acct-own",
			SystemForAccount(context.Background(), "acct-own", "")},
		{"a system rail's account is not used for a recipient outside it", "agent-ruth", "acct-ruth",
			SystemForAccount(context.Background(), "acct-own", "")},
		{"no caller at all: the recipient's one account", "agent-ruth", "acct-ruth", context.Background()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := AccountForAgent(tc.ctx, accounts, tc.recipient); got != tc.want {
				t.Fatalf("account = %q, want %q", got, tc.want)
			}
		})
	}
}

// notifyStore is the resource service a notification is created through. It
// keeps the identity each Create ran under.
type notifyStore struct {
	ResourceService
	created []*auth.Identity
}

func (s *notifyStore) ListByField(context.Context, string, string, string) (
	repositories.PaginatedResponse[*entities.Resource], error) {
	return repositories.PaginatedResponse[*entities.Resource]{}, nil
}

func (s *notifyStore) Create(ctx context.Context, cmd CreateResourceCommand) (*entities.Resource, error) {
	s.created = append(s.created, auth.AgentFromCtx(ctx))
	return (&entities.Resource{}).With("urn:notification:new", cmd.TypeSlug, cmd.Data, "", "")
}

// Findings wm-ewjciy and wm-37q3za, through Notify itself: in single and
// shared mode a notification a sender raises for somebody in another account
// is created as the recipient, in the recipient's account.
func TestNotify_ANotificationForSomeoneInAnotherAccountNamesTheirAccount(t *testing.T) {
	accounts := memberships{of: map[string][]string{"agent-sender": {"acct-sender"}, "agent-ruth": {"acct-ruth"}}}
	for _, mode := range []string{"single", "shared", "off"} {
		t.Run(mode, func(t *testing.T) {
			store := &notifyStore{}
			svc := &notificationService{
				resources: store, logger: noopLogger{}, accounts: accounts,
				fence: NewAccountFence(mode, &fenceReader{accounts: []string{"acct-sender", "acct-ruth"}}, noopLogger{}, nil),
			}
			_, err := svc.Notify(asAgent("agent-sender", "acct-sender"), NotificationInput{
				Recipient: "agent-ruth", Title: "You were invited",
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(store.created) != 1 || store.created[0] == nil {
				t.Fatalf("the notification was created %d times, want once as its recipient", len(store.created))
			}
			owner := store.created[0]
			want := "acct-ruth"
			if mode == "off" {
				want = "" // unchanged: no account at all
			}
			if owner.AgentID != "agent-ruth" || owner.ActiveAccountID != want {
				t.Fatalf("created as %s in account %q, want agent-ruth in %q", owner.AgentID, owner.ActiveAccountID, want)
			}
		})
	}
}

// fencedNotifyStore is the resource service as far as the account fence goes:
// it keeps the account each Create was stored under, or the fence's refusal.
type fencedNotifyStore struct {
	notifyStore
	fence    *AccountFence
	accounts []string
}

func (s *fencedNotifyStore) Create(ctx context.Context, cmd CreateResourceCommand) (*entities.Resource, error) {
	caller := ""
	if id := auth.AgentFromCtx(ctx); id != nil {
		caller = id.ActiveAccountID
	}
	account, err := s.fence.WriteAccount(ctx, cmd.TypeSlug, caller)
	if err != nil {
		return nil, err
	}
	s.accounts = append(s.accounts, account)
	return (&entities.Resource{}).With("urn:notification:new", cmd.TypeSlug, cmd.Data, "", account)
}

// Copilot 4898122365: a system rail (SystemForAccount) raises a notification
// for somebody whose account cannot be resolved. The rail's account is the
// SENDER's, so the notification must not be stored under it: the fence judges
// the write as one that names no account.
func TestNotify_AnUnresolvedRecipientDoesNotInheritTheSendersAccount(t *testing.T) {
	accounts := memberships{of: map[string][]string{"agent-sender": {"acct-sender"}}}
	sender := SystemForAccount(context.Background(), "acct-sender", "")
	for _, mode := range []string{config.AccountModeShared, config.AccountModeOff} {
		t.Run(mode, func(t *testing.T) {
			store := &fencedNotifyStore{
				fence: NewAccountFence(mode, &fenceReader{accounts: []string{"acct-sender", "acct-other"}}, noopLogger{}, nil),
			}
			svc := &notificationService{resources: store, logger: noopLogger{}, accounts: accounts, fence: store.fence}
			_, err := svc.Notify(sender, NotificationInput{Recipient: "agent-nobody", Title: "You were invited"})
			if mode == config.AccountModeOff {
				if err != nil || len(store.accounts) != 1 || store.accounts[0] != "" {
					t.Fatalf("off: accounts = %v, err = %v; want one notification with no account", store.accounts, err)
				}
				return
			}
			if !errors.Is(err, entities.ErrNoAccount) {
				t.Fatalf("shared: err = %v, stored under %v; want ErrNoAccount, not the sender's account",
					err, store.accounts)
			}
		})
	}
}

// Copilot 4900615055: a notification raised while a preset's fixtures are
// seeded (WithInstanceWrite) is its recipient's, not the instance's. Stored
// under InstanceAccountID it would lose its creator, and the empty-creator
// fallback would let anyone read it.
func TestNotify_ANotificationRaisedDuringAnInstanceWriteIsTheRecipients(t *testing.T) {
	accounts := memberships{of: map[string][]string{"agent-ruth": {"acct-harbor"}}}
	for _, mode := range []string{config.AccountModeSingle, config.AccountModeShared} {
		t.Run(mode, func(t *testing.T) {
			store := &fencedNotifyStore{
				fence: NewAccountFence(mode, &fenceReader{accounts: []string{"acct-harbor"}}, noopLogger{}, nil),
			}
			svc := &notificationService{resources: store, logger: noopLogger{}, accounts: accounts, fence: store.fence}
			seeding := WithInstanceWrite(asAgent("agent-installer", "acct-harbor"))
			if _, err := svc.Notify(seeding, NotificationInput{Recipient: "agent-ruth", Title: "A task is yours"}); err != nil {
				t.Fatal(err)
			}
			if len(store.accounts) != 1 || store.accounts[0] != "acct-harbor" {
				t.Fatalf("stored under %v, want the recipient's account acct-harbor", store.accounts)
			}
		})
	}
}

// dedupeStore is the resource service as an armed fence reads it: an earlier
// delivery stored under the recipient's account is found by a lookup whose
// context names that account, or by the system (no identity, no account
// named), which reads every account.
type dedupeStore struct {
	notifyStore
	storedUnder  string
	lookups      []string
	lookupAgents []string
}

func (s *dedupeStore) ListByField(ctx context.Context, _, _, _ string) (
	repositories.PaginatedResponse[*entities.Resource], error) {
	account, agent := writeAccountFrom(ctx), ""
	id := auth.AgentFromCtx(ctx)
	if id != nil {
		account, agent = id.ActiveAccountID, id.AgentID
	}
	s.lookups = append(s.lookups, account)
	s.lookupAgents = append(s.lookupAgents, agent)
	system := id == nil && account == ""
	if !system && account != s.storedUnder {
		return repositories.PaginatedResponse[*entities.Resource]{}, nil
	}
	prior, err := (&entities.Resource{}).With("urn:notification:prior", NotificationTypeSlug,
		json.RawMessage(`{"title":"x"}`), "agent-ruth", s.storedUnder)
	if err != nil {
		return repositories.PaginatedResponse[*entities.Resource]{}, err
	}
	return repositories.PaginatedResponse[*entities.Resource]{Data: []*entities.Resource{prior}}, nil
}

// Finding wm-9mwp3z: once the fence is armed, the dedupe lookup is fenced to
// the account its context names. Run as the sender, it missed a delivery
// stored under the recipient's account, and every retry raised a duplicate.
// It runs as the recipient, in the account the notification is stored under.
func TestNotify_TheDedupeLookupRunsInTheRecipientsAccount(t *testing.T) {
	accounts := memberships{of: map[string][]string{"agent-sender": {"acct-sender"}, "agent-ruth": {"acct-ruth"}}}
	store := &dedupeStore{storedUnder: "acct-ruth"}
	svc := &notificationService{
		resources: store, logger: noopLogger{}, accounts: accounts,
		fence: armedFence(t, config.AccountModeShared),
	}
	got, err := svc.Notify(asAgent("agent-sender", "acct-sender"), NotificationInput{
		Recipient: "agent-ruth", Title: "Your statement is ready", DedupeKey: "statement-7",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(store.created) != 0 || got == nil || got.GetID() != "urn:notification:prior" {
		t.Fatalf("a retried notification was created %d time(s) (lookups ran in %v), want the earlier delivery returned",
			len(store.created), store.lookups)
	}
}

// accountlessRefusingStore refuses a read by an agent with no active account,
// as the armed repository does (finding wm-2592fr), and finds nothing for any
// other caller.
type accountlessRefusingStore struct {
	notifyStore
}

func (s *accountlessRefusingStore) ListByField(ctx context.Context, _, _, _ string) (
	repositories.PaginatedResponse[*entities.Resource], error) {
	if id := auth.AgentFromCtx(ctx); id != nil && id.ActiveAccountID == "" {
		return repositories.PaginatedResponse[*entities.Resource]{}, repositories.ErrNoActiveAccount
	}
	return repositories.PaginatedResponse[*entities.Resource]{}, nil
}

// A recipient whose account does not resolve has no account to look a prior
// delivery up in. The armed repository refuses a read by an agent with no
// account, so the lookup runs as the system (the key is the recipient's own),
// and the write is then judged by the fence, as before.
func TestNotify_ARecipientWithNoAccountIsStillDeduplicated(t *testing.T) {
	store := &accountlessRefusingStore{}
	svc := &notificationService{
		resources: store, logger: noopLogger{}, accounts: memberships{of: map[string][]string{}},
		fence: armedFence(t, config.AccountModeSingle),
	}
	if _, err := svc.Notify(asAgent("agent-sender", "acct-mara"), NotificationInput{
		Recipient: "agent-nobody", Title: "Your statement is ready", DedupeKey: "statement-7",
	}); err != nil {
		t.Fatalf("a notification for a recipient with no account failed: %v", err)
	}
	if len(store.created) != 1 {
		t.Fatalf("created %d notification(s), want one", len(store.created))
	}
}
