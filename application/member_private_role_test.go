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
	"strings"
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
					// The read's answer: a refusal that differed would confirm the
					// record the read says is not there.
					if fence.Armed() && (!errors.Is(err, repositories.ErrNotFound) || errors.Is(err, entities.ErrAccessDenied)) {
						t.Errorf("armed, %s: %s on jo's diary = %v, want ErrNotFound", route, who, err)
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

// wm-euk4hs. The permission routes give the read's own answer: a person who
// holds a read grant can open the record, so "not found" would be false to
// them. They are refused as anybody who may not manage it is, and reach no
// grant. A person without one is told it is not found, as their read is.
func TestMemberPrivate_AReaderIsForbiddenItsPermissionsAndNotToldItIsMissing(t *testing.T) {
	for _, name := range []string{"single armed", "shared armed"} {
		t.Run(name, func(t *testing.T) {
			fence := privateFenceStates(t)[name]
			jos := ownedResource(t, "urn:diary:jo", "diary", "jo", "acct-mara")
			for _, who := range []string{"mara", "ana", "sam"} { // owner, admin, member
				grants := &managedGrants{readers: map[string]bool{who: true}}
				for route, err := range manageAll(managingService(fence, jos, grants), as(who, "acct-mara"), jos.GetID(), who) {
					if !errors.Is(err, entities.ErrAccessDenied) || errors.Is(err, repositories.ErrNotFound) {
						t.Errorf("%s: %s, who reads jo's diary by a grant = %v, want ErrAccessDenied", route, who, err)
					}
				}
				if len(grants.granted) != 0 || len(grants.revoked) != 0 || grants.listed != 0 {
					t.Errorf("%s was refused and still reached the grants: %+v", who, grants)
				}
			}
			// Another person's grant says nothing about the caller.
			grants := &managedGrants{readers: map[string]bool{"sam": true}}
			for route, err := range manageAll(managingService(fence, jos, grants), as("mara", "acct-mara"), jos.GetID(), "mara") {
				if !errors.Is(err, repositories.ErrNotFound) || errors.Is(err, entities.ErrAccessDenied) {
					t.Errorf("%s: mara, who holds no grant = %v, want ErrNotFound", route, err)
				}
			}
			// A grant that cannot be read is neither answer.
			failure := errors.New("the database is away")
			log := &errorLog{}
			svc := managingService(fence, jos, &managedGrants{lookupErr: failure})
			svc.logger = log
			for route, err := range manageAll(svc, as("mara", "acct-mara"), jos.GetID(), "mara") {
				assertUnchecked(t, route+": a grant that cannot be read", err)
			}
			assertEachLogged(t, log, 3, failure)
		})
	}
}

// assertUnchecked wants err to say the caller's access could not be checked:
// not a refusal, not "not found", and with nothing of the lookup's own error,
// which names the agent, the account and the driver.
func assertUnchecked(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, entities.ErrAccessUnchecked) ||
		errors.Is(err, entities.ErrAccessDenied) || errors.Is(err, repositories.ErrNotFound) {
		t.Errorf("%s = %v, want ErrAccessUnchecked", what, err)
		return
	}
	for _, leak := range []string{"acct-mara", "mara", "sam", "database"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("%s: the error handed to the caller holds %q: %v", what, leak, err)
		}
	}
}

// assertEachLogged wants one error line per failed lookup, each with its cause.
func assertEachLogged(t *testing.T, log *errorLog, want int, cause error) {
	t.Helper()
	if len(log.lines) != want {
		t.Errorf("logged %d lines, want %d: %q", len(log.lines), want, log.lines)
	}
	for _, line := range log.lines {
		if !strings.Contains(line, cause.Error()) {
			t.Errorf("the line %q does not carry the cause", line)
		}
	}
}

// unreadableGrants cannot answer whether anybody holds a grant.
type unreadableGrants struct {
	repositories.ResourcePermissionRepository
	err error
}

func (g unreadableGrants) HasPermission(context.Context, string, string, string) (bool, error) {
	return false, g.err
}

// wm-frkgtg. A grant is the only way an owner reads a member-private record,
// so a lookup that fails is a fault to surface: it is not the refusal, or the
// "not found", that a person without the grant gets. The cause is logged and
// kept out of the error (wm-s807eb). The record's creator needs neither lookup.
func TestMemberAccess_ALookupThatFailsIsAFaultAndNotARefusal(t *testing.T) {
	failure := errors.New("the database is away")
	for name, fence := range privateFenceStates(t) {
		t.Run(name, func(t *testing.T) {
			noGrants := &resourceService{
				fence: fence, accountRepo: fakeAccounts{roles: managingMembers}, permRepo: unreadableGrants{err: failure},
			}
			noRoles := &resourceService{
				fence: fence, accountRepo: fakeAccounts{err: failure}, permRepo: grantRepo{},
			}
			for lookup, tc := range map[string]struct {
				svc                   *resourceService
				typeSlug, who, action string
			}{
				"a grant": {noGrants, "diary", "sam", "read"},
				"a role":  {noRoles, "note", "mara", "modify"},
			} {
				record := ownedResource(t, "urn:x:jo", tc.typeSlug, "jo", "acct-mara")
				log := &errorLog{}
				tc.svc.logger = log
				assertUnchecked(t, "reading "+lookup+" fails",
					tc.svc.checkInstanceAccess(as(tc.who, "acct-mara"), record, tc.action))
				assertEachLogged(t, log, 1, failure)
				if err := tc.svc.checkInstanceAccess(as("jo", "acct-mara"), record, tc.action); err != nil {
					t.Errorf("reading %s fails, and jo opens her own record = %v, want allowed", lookup, err)
				}
			}
		})
	}
}

// A change to a record the instance owns asks for the caller's role too, in
// the instance's admin account. A read of that role that fails is the same
// fault, for the change and for the record's permissions.
func TestInstanceRecord_ARoleThatCannotBeReadIsAFaultAndNotARefusal(t *testing.T) {
	failure := errors.New("the database is away")
	fence := armedFence(t, config.AccountModeShared)
	fence.instanceAdmin = "acct-mara"
	setting := ownedResource(t, "urn:settings:site", "settings", "", InstanceAccountID)
	accounts := exactMembers{err: failure}

	log := &errorLog{}
	records := &resourceService{fence: fence, accountRepo: accounts, permRepo: grantRepo{}, logger: log}
	assertUnchecked(t, "a change", records.checkInstanceAccess(as("mara", "acct-mara"), setting, "modify"))
	assertEachLogged(t, log, 1, failure)

	log = &errorLog{}
	permissions := managingService(fence, setting, &managedGrants{})
	permissions.accountRepo, permissions.logger = accounts, log
	for route, err := range manageAll(permissions, as("mara", "acct-mara"), setting.GetID(), "jo") {
		assertUnchecked(t, route, err)
	}
	assertEachLogged(t, log, 3, failure)
}
