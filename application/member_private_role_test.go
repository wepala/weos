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
	"errors"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"
)

// wm-pv20o7.1. Once the account fence is armed, a role in the account opens
// nothing of a member-private record that names a creator: not its read by id,
// and not its permissions, which would be a way to that read. Who changes or
// deletes a record by role is unchanged.

// privateFenceStates is fenceStates with "diary" declared member-private and
// ACCOUNT_VISIBILITY=account, so a type that keeps its privacy keeps it by its
// own declaration.
func privateFenceStates(t *testing.T) map[string]*AccountFence {
	t.Helper()
	states := fenceStates(t)
	for _, fence := range states {
		if fence != nil {
			fence.SetReadVisibility(config.AccountVisibilityAccount, map[string]string{"diary": AccountScopeMember})
		}
	}
	return states
}

func privateService(fence *AccountFence, grants map[string]bool) *resourceService {
	return &resourceService{
		fence:       fence,
		accountRepo: fakeAccounts{roles: managingMembers},
		permRepo:    grantRepo{grants: grants},
	}
}

func TestMemberPrivate_ARoleReadsNoOtherMembersRecordOnceTheFenceIsArmed(t *testing.T) {
	for name, fence := range privateFenceStates(t) {
		t.Run(name, func(t *testing.T) {
			svc := privateService(fence, nil)
			jos := ownedResource(t, "urn:diary:jo", "diary", "jo", "acct-mara")
			for _, who := range []string{"mara", "ana"} { // owner, admin
				err := svc.checkInstanceAccess(as(who, "acct-mara"), jos, "read")
				if fence.Armed() && !errors.Is(err, repositories.ErrNotFound) {
					t.Errorf("armed, %s reading jo's diary = %v, want ErrNotFound", who, err)
				}
				if !fence.Armed() && err != nil {
					t.Errorf("unarmed, %s reading jo's diary = %v, want allowed as before", who, err)
				}
				for _, action := range []string{"modify", "delete"} {
					if err := svc.checkInstanceAccess(as(who, "acct-mara"), jos, action); err != nil {
						t.Errorf("%s: %s of jo's diary = %v, want allowed as before", who, action, err)
					}
				}
			}
			if err := svc.checkInstanceAccess(as("jo", "acct-mara"), jos, "read"); err != nil {
				t.Errorf("jo reading her own diary = %v, want allowed", err)
			}
		})
	}
}

func TestMemberPrivate_WhatStillOpensARecordToTheAccountsOwner(t *testing.T) {
	fence := privateFenceStates(t)["shared armed"]
	read := func(record *entities.Resource, grants map[string]bool) error {
		return privateService(fence, grants).checkInstanceAccess(as("mara", "acct-mara"), record, "read")
	}
	if err := read(ownedResource(t, "urn:diary:jo", "diary", "jo", "acct-mara"),
		map[string]bool{"urn:diary:jo|mara": true}); err != nil {
		t.Errorf("mara reading jo's diary with a grant = %v, want allowed", err)
	}
	if err := read(ownedResource(t, "urn:diary:sweep", "diary", "", "acct-mara"), nil); err != nil {
		t.Errorf("mara reading a diary that names no creator = %v, want allowed", err)
	}
	// The declaration decides, not the setting: an undeclared type stays
	// open to the owner even where members do not read each other's records.
	fence.SetReadVisibility(config.AccountVisibilityMember, map[string]string{"diary": AccountScopeMember})
	if err := read(ownedResource(t, "urn:note:jo", "note", "jo", "acct-mara"), nil); err != nil {
		t.Errorf("mara reading jo's note, a type not declared member-private = %v, want allowed", err)
	}
}

func TestMemberPrivate_ARoleManagesNoOtherMembersPermissionsOnceTheFenceIsArmed(t *testing.T) {
	for name, fence := range privateFenceStates(t) {
		t.Run(name, func(t *testing.T) {
			jos := ownedResource(t, "urn:diary:jo", "diary", "jo", "acct-mara")
			for _, who := range []string{"mara", "ana"} {
				grants := &managedGrants{}
				for route, err := range manageAll(managingService(fence, jos, grants), as(who, "acct-mara"), jos.GetID(), who) {
					if fence.Armed() && !errors.Is(err, entities.ErrAccessDenied) {
						t.Errorf("armed, %s: %s on jo's diary = %v, want ErrAccessDenied", route, who, err)
					}
					if !fence.Armed() && err != nil {
						t.Errorf("unarmed, %s: %s on jo's diary = %v, want allowed as before", route, who, err)
					}
				}
				if fence.Armed() && (len(grants.granted) != 0 || len(grants.revoked) != 0 || grants.listed != 0) {
					t.Errorf("%s was refused and still reached the grants: %+v", who, grants)
				}
			}
			for route, err := range manageAll(managingService(fence, jos, &managedGrants{}), as("jo", "acct-mara"), jos.GetID(), "mara") {
				if err != nil {
					t.Errorf("%s: jo on her own diary = %v, want allowed", route, err)
				}
			}
			ownerless := ownedResource(t, "urn:diary:sweep", "diary", "", "acct-mara")
			for route, err := range manageAll(managingService(fence, ownerless, &managedGrants{}), as("mara", "acct-mara"), ownerless.GetID(), "jo") {
				if err != nil {
					t.Errorf("%s: mara on a diary that names no creator = %v, want allowed", route, err)
				}
			}
		})
	}
}
