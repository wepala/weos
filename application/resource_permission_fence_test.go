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

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	authrepos "github.com/akeemphilbert/pericarp/pkg/auth/domain/repositories"
)

// wm-mki1xt. Once the account fence is armed a read grant never crosses it:
// a grant to a person outside the record's account gives them nothing. So
// the permission service refuses to create one, rather than store a grant
// that looks live and is not.

// storedGrants records every grant the service writes.
type storedGrants struct {
	repositories.ResourcePermissionRepository
	written []*entities.ResourcePermission
}

func (s *storedGrants) Grant(_ context.Context, p *entities.ResourcePermission) error {
	s.written = append(s.written, p)
	return nil
}

// oneRecord answers FindByID with its one record.
type oneRecord struct {
	repositories.ResourceRepository
	record *entities.Resource
}

func (o oneRecord) FindByID(_ context.Context, id string) (*entities.Resource, error) {
	if o.record == nil || o.record.GetID() != id {
		return nil, repositories.ErrNotFound
	}
	return o.record, nil
}

// exactMembers answers FindMemberRole from its map only: anyone not in it is
// not a member.
type exactMembers struct {
	authrepos.AccountRepository
	roles map[string]string // "accountID|agentID" -> role
	err   error
}

func (m exactMembers) FindMemberRole(_ context.Context, accountID, agentID string) (string, error) {
	if m.err != nil {
		return "", m.err
	}
	return m.roles[accountID+"|"+agentID], nil
}

var permissionMembers = map[string]string{
	"acct-mara|mara": "owner", "acct-mara|jo": "member", "acct-dana|dana": "owner",
}

func permissionService(fence *AccountFence, record *entities.Resource, grants *storedGrants) *resourcePermissionService {
	return &resourcePermissionService{
		permRepo:     grants,
		resourceRepo: oneRecord{record: record},
		accountRepo:  exactMembers{roles: permissionMembers},
		fence:        fence,
		logger:       &errorLog{},
	}
}

func readGrant(resource, agent string) GrantPermissionCommand {
	return GrantPermissionCommand{ResourceID: resource, AgentID: agent, Actions: json.RawMessage(`["read"]`)}
}

func TestGrant_ArmedAcceptsAMemberOfTheRecordsAccount(t *testing.T) {
	for _, mode := range []string{config.AccountModeSingle, config.AccountModeShared} {
		t.Run(mode, func(t *testing.T) {
			grants := &storedGrants{}
			note := ownedResource(t, "urn:note:mara", "note", "mara", "acct-mara")
			svc := permissionService(armedFence(t, mode), note, grants)
			if err := svc.Grant(as("mara", "acct-mara"), readGrant(note.GetID(), "jo")); err != nil {
				t.Fatalf("granting jo, a member of acct-mara, read on a record of acct-mara: %v", err)
			}
			if len(grants.written) != 1 || grants.written[0].AgentID != "jo" {
				t.Fatalf("grants written = %+v, want one to jo", grants.written)
			}
		})
	}
}

func TestGrant_ArmedRefusesAPersonOfAnotherAccount(t *testing.T) {
	for _, mode := range []string{config.AccountModeSingle, config.AccountModeShared} {
		t.Run(mode, func(t *testing.T) {
			grants := &storedGrants{}
			note := ownedResource(t, "urn:note:mara", "note", "mara", "acct-mara")
			svc := permissionService(armedFence(t, mode), note, grants)
			err := svc.Grant(as("mara", "acct-mara"), readGrant(note.GetID(), "dana"))
			if !errors.Is(err, entities.ErrGranteeOutsideAccount) {
				t.Fatalf("granting dana, of acct-dana only, read on a record of acct-mara = %v; want ErrGranteeOutsideAccount", err)
			}
			if !strings.Contains(err.Error(), "dana") || !strings.Contains(err.Error(), "acct-mara") {
				t.Errorf("the refusal %q does not name the grantee and the record's account", err)
			}
			if len(grants.written) != 0 {
				t.Fatalf("a refused grant was written: %+v", grants.written)
			}
		})
	}
}

// Nobody is a member of the instance's own account, and the instance's
// records are not reached through grants once the fence is on.
func TestGrant_ArmedRefusesAGrantOnAnInstanceRecord(t *testing.T) {
	grants := &storedGrants{}
	setting := ownedResource(t, "urn:settings:site", "settings", "", InstanceAccountID)
	svc := permissionService(armedFence(t, config.AccountModeShared), setting, grants)
	err := svc.Grant(context.Background(), readGrant(setting.GetID(), "jo"))
	if !errors.Is(err, entities.ErrGranteeOutsideAccount) {
		t.Fatalf("a grant on an instance record = %v; want ErrGranteeOutsideAccount", err)
	}
	if len(grants.written) != 0 {
		t.Fatalf("a refused grant was written: %+v", grants.written)
	}
}

// Off mode has no fence, and an unarmed fence reads by the rules from before
// it (grants included), so both keep today's behavior. Adopt-account grants
// its agent read on a record still in the member-less source account, just
// before it moves the record; that is the grant this keeps working.
func TestGrant_OffAndUnarmedKeepTodaysBehavior(t *testing.T) {
	unarmed := NewAccountFence(config.AccountModeShared, nil, &errorLog{}, nil)
	for name, fence := range map[string]*AccountFence{
		"off":            armedFence(t, config.AccountModeOff),
		"no fence":       nil,
		"shared unarmed": unarmed,
	} {
		t.Run(name, func(t *testing.T) {
			grants := &storedGrants{}
			note := ownedResource(t, "urn:note:mara", "note", "mara", "acct-mara")
			svc := permissionService(fence, note, grants)
			if err := svc.Grant(as("mara", "acct-mara"), readGrant(note.GetID(), "dana")); err != nil {
				t.Fatalf("%s: granting dana read = %v; want it stored, as before", name, err)
			}
			if len(grants.written) != 1 {
				t.Fatalf("%s: grants written = %+v, want one", name, grants.written)
			}
		})
	}
}

func TestGrant_ArmedFailsWhenTheMembershipCannotBeRead(t *testing.T) {
	grants := &storedGrants{}
	note := ownedResource(t, "urn:note:mara", "note", "mara", "acct-mara")
	svc := permissionService(armedFence(t, config.AccountModeShared), note, grants)
	svc.accountRepo = exactMembers{roles: permissionMembers, err: errors.New("database is closed")}
	err := svc.Grant(context.Background(), readGrant(note.GetID(), "jo"))
	if err == nil || errors.Is(err, entities.ErrGranteeOutsideAccount) {
		t.Fatalf("a membership read that failed = %v; want that failure, not a refusal", err)
	}
	if len(grants.written) != 0 {
		t.Fatalf("a grant was written when the membership could not be read: %+v", grants.written)
	}
}
