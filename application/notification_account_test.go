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

	"github.com/akeemphilbert/pericarp/pkg/auth"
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
