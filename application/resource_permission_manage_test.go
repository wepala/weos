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
	"errors"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"
)

// wm-9hth6j. Who may grant, revoke and list the permissions on a record is
// decided by the caller's role in the RECORD's account, as the per-member
// access rule decides it (checkMemberAccess). Every person owns their own
// personal account, so a role read in the caller's own account let anyone who
// knew a record's id grant themselves read on it.

// managedGrants records every grant, revoke and listing the service makes.
type managedGrants struct {
	repositories.ResourcePermissionRepository
	granted []*entities.ResourcePermission
	revoked []string
	listed  int
}

func (m *managedGrants) Grant(_ context.Context, p *entities.ResourcePermission) error {
	m.granted = append(m.granted, p)
	return nil
}

func (m *managedGrants) Revoke(_ context.Context, _, agentID string) error {
	m.revoked = append(m.revoked, agentID)
	return nil
}

func (m *managedGrants) FindByResource(context.Context, string) ([]*entities.ResourcePermission, error) {
	m.listed++
	return nil, nil
}

func managingService(fence *AccountFence, record *entities.Resource, grants *managedGrants) *resourcePermissionService {
	return &resourcePermissionService{
		permRepo:     grants,
		resourceRepo: oneRecord{record: record},
		accountRepo:  exactMembers{roles: permissionMembers},
		fence:        fence,
		logger:       &errorLog{},
	}
}

// fenceStates is every state the account fence can be in: off (with and
// without a fence), on but not armed, and armed.
func fenceStates(t *testing.T) map[string]*AccountFence {
	t.Helper()
	return map[string]*AccountFence{
		"off":            armedFence(t, config.AccountModeOff),
		"no fence":       nil,
		"shared unarmed": NewAccountFence(config.AccountModeShared, nil, &errorLog{}, nil),
		"single armed":   armedFence(t, config.AccountModeSingle),
		"shared armed":   armedFence(t, config.AccountModeShared),
	}
}

// manageAll runs the three routes of the permission handler — Grant, Revoke
// and List — as ctx on record, and returns each error by route.
func manageAll(svc *resourcePermissionService, ctx context.Context, record, grantee string) map[string]error {
	_, listErr := svc.ListForResource(ctx, record)
	return map[string]error{
		"grant":  svc.Grant(ctx, readGrant(record, grantee)),
		"revoke": svc.Revoke(ctx, RevokePermissionCommand{ResourceID: record, AgentID: grantee}),
		"list":   listErr,
	}
}

// Dana owns acct-dana, her own account, and is no member of acct-mara. She
// may not manage the permissions on a record of acct-mara, in any state of
// the fence, on any of the three routes.
func TestManagePermissions_AnOwnerOfAnotherAccountIsRefused(t *testing.T) {
	for name, fence := range fenceStates(t) {
		t.Run(name, func(t *testing.T) {
			grants := &managedGrants{}
			note := ownedResource(t, "urn:note:mara", "note", "mara", "acct-mara")
			svc := managingService(fence, note, grants)
			for route, err := range manageAll(svc, as("dana", "acct-dana"), note.GetID(), "dana") {
				if !errors.Is(err, entities.ErrAccessDenied) {
					t.Errorf("%s: dana, owner of acct-dana only, on a record of acct-mara = %v; want ErrAccessDenied",
						route, err)
				}
			}
			if len(grants.granted) != 0 || len(grants.revoked) != 0 || grants.listed != 0 {
				t.Fatalf("a refused caller reached the grants: granted %+v, revoked %v, listed %d",
					grants.granted, grants.revoked, grants.listed)
			}
		})
	}
}

// An owner of the record's account, its creator, and the system all manage
// its permissions, in every state of the fence.
func TestManagePermissions_TheRecordsOwnerCreatorAndSystemManage(t *testing.T) {
	for name, fence := range fenceStates(t) {
		t.Run(name, func(t *testing.T) {
			jos := ownedResource(t, "urn:note:jo", "note", "jo", "acct-mara")
			for who, ctx := range map[string]context.Context{
				"mara, owner of the record's account": as("mara", "acct-mara"),
				"jo, its creator":                     as("jo", "acct-mara"),
				"the system":                          context.Background(),
			} {
				grants := &managedGrants{}
				svc := managingService(fence, jos, grants)
				for route, err := range manageAll(svc, ctx, jos.GetID(), "mara") {
					if err != nil {
						t.Errorf("%s: %s on jo's record of acct-mara = %v; want it allowed", route, who, err)
					}
				}
			}
		})
	}
}

// A plain member of the record's account who did not create it does not
// manage its permissions.
func TestManagePermissions_AMemberWhoIsNotTheCreatorIsRefused(t *testing.T) {
	for name, fence := range fenceStates(t) {
		t.Run(name, func(t *testing.T) {
			maras := ownedResource(t, "urn:note:mara", "note", "mara", "acct-mara")
			svc := managingService(fence, maras, &managedGrants{})
			for route, err := range manageAll(svc, as("jo", "acct-mara"), maras.GetID(), "jo") {
				if !errors.Is(err, entities.ErrAccessDenied) {
					t.Errorf("%s: jo, a member, on mara's record = %v; want ErrAccessDenied", route, err)
				}
			}
		})
	}
}

// A notification is its recipient's alone (finding wm-37q3za): an owner of
// the account it names does not manage its permissions; its recipient does.
func TestManagePermissions_AnAccountOwnerDoesNotManageAMembersNotification(t *testing.T) {
	for name, fence := range fenceStates(t) {
		t.Run(name, func(t *testing.T) {
			notice := ownedResource(t, "urn:notification:jo", NotificationTypeSlug, "jo", "acct-mara")
			svc := managingService(fence, notice, &managedGrants{})
			for route, err := range manageAll(svc, as("mara", "acct-mara"), notice.GetID(), "mara") {
				if !errors.Is(err, entities.ErrAccessDenied) {
					t.Errorf("%s: mara, owner of acct-mara, on jo's notification = %v; want ErrAccessDenied",
						route, err)
				}
			}
			for route, err := range manageAll(svc, as("jo", "acct-mara"), notice.GetID(), "jo") {
				if err != nil {
					t.Errorf("%s: jo, its recipient, on her notification = %v; want it allowed", route, err)
				}
			}
		})
	}
}

// A record with no account (ACCOUNT_MODE=off, or one written before the
// fence) has no account to hold a role in. Its creator manages it; an owner
// of some other account does not.
func TestManagePermissions_ARecordWithNoAccount(t *testing.T) {
	for _, name := range []string{"off", "no fence", "shared unarmed"} {
		t.Run(name, func(t *testing.T) {
			fence := fenceStates(t)[name]
			legacy := ownedResource(t, "urn:note:legacy", "note", "mara", "")
			svc := managingService(fence, legacy, &managedGrants{})
			for route, err := range manageAll(svc, as("mara", "acct-mara"), legacy.GetID(), "jo") {
				if err != nil {
					t.Errorf("%s: mara, its creator, on her record with no account = %v; want it allowed", route, err)
				}
			}
			for route, err := range manageAll(svc, as("dana", "acct-dana"), legacy.GetID(), "dana") {
				if !errors.Is(err, entities.ErrAccessDenied) {
					t.Errorf("%s: dana, owner of acct-dana, on mara's record with no account = %v; want ErrAccessDenied",
						route, err)
				}
			}
		})
	}
}

// A record of the instance's own account is managed by the instance's owner
// or admin, as a change to it is (checkInstanceRecordAccess): an owner or
// admin of INSTANCE_ADMIN_ACCOUNT, acting in it.
func TestManagePermissions_AnInstanceRecordFollowsTheInstanceAdminAccount(t *testing.T) {
	fence := NewAccountFence(config.AccountModeShared, nil, &errorLog{}, nil)
	fence.instanceAdmin = "acct-mara"
	setting := ownedResource(t, "urn:settings:site", "settings", "", InstanceAccountID)
	svc := managingService(fence, setting, &managedGrants{})
	if err := svc.Revoke(as("mara", "acct-mara"), RevokePermissionCommand{ResourceID: setting.GetID(), AgentID: "jo"}); err != nil {
		t.Errorf("mara, owner of the instance's admin account, revoking on an instance record = %v; want it allowed", err)
	}
	for who, ctx := range map[string]context.Context{
		"dana, owner of another account": as("dana", "acct-dana"),
		"jo, a member of the admin one":  as("jo", "acct-mara"),
	} {
		if err := svc.Revoke(ctx, RevokePermissionCommand{ResourceID: setting.GetID(), AgentID: "jo"}); !errors.Is(err, entities.ErrAccessDenied) {
			t.Errorf("%s revoking on an instance record = %v; want ErrAccessDenied", who, err)
		}
	}
}

// A membership that cannot be read refuses every route with that failure —
// not a 403 that hides it, and never a caller let through.
func TestManagePermissions_AMembershipReadThatFailsRefusesWithTheFailure(t *testing.T) {
	failure := errors.New("database is closed")
	for name, fence := range fenceStates(t) {
		t.Run(name, func(t *testing.T) {
			grants := &managedGrants{}
			jos := ownedResource(t, "urn:note:jo", "note", "jo", "acct-mara")
			svc := managingService(fence, jos, grants)
			svc.accountRepo = exactMembers{roles: permissionMembers, err: failure}
			for route, err := range manageAll(svc, as("mara", "acct-mara"), jos.GetID(), "mara") {
				if !errors.Is(err, failure) || errors.Is(err, entities.ErrAccessDenied) {
					t.Errorf("%s: a membership read that failed = %v; want that failure", route, err)
				}
			}
			if len(grants.granted) != 0 || len(grants.revoked) != 0 || grants.listed != 0 {
				t.Fatalf("a caller reached the grants when the membership could not be read: granted %+v, revoked %v, listed %d",
					grants.granted, grants.revoked, grants.listed)
			}
		})
	}
}
