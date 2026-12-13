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

package e2e

import (
	"context"
	"errors"
	"testing"

	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
)

// Copilot review 6318509329: ACCOUNT_MODE=single stores a signed-in write
// that names no account under the instance's one account. Once the fence was
// armed, the projection handler read the record back under the writer's
// context, the read fence refused that context (it acts in no account), and
// the create failed after the fence had accepted and stamped it. The
// projection reads the record it maintains as the system does; the writer's
// own reads are still refused.
func TestCreate_SingleModeAccountlessWriteProjectsWithTheFenceArmed(t *testing.T) {
	env := newAssignOwnerEnvMode(t, false, config.AccountModeSingle)
	ctx := context.Background()
	// One account on the instance, so the single mode has an account to name.
	if err := env.db.Exec("DELETE FROM account_members WHERE account_id = ?", env.otherAccount).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := env.fence.Refresh(ctx); err != nil || !env.fence.Armed() {
		t.Fatalf("the fence is not armed (err %v): the test would prove nothing", err)
	}

	id := env.create(t, env.ownerAgent, "", "task", "File the Q3 receipts")
	env.requireOwner(t, "task", id, env.ownerAccount, "after an accountless signed-in create")

	// The writer's own read is not widened: it still acts in no account.
	accountless := auth.ContextWithAgent(ctx, &auth.Identity{AgentID: env.ownerAgent})
	if _, err := env.resourceRepo.FindByID(accountless, id); !errors.Is(err, repositories.ErrNoActiveAccount) {
		t.Errorf("a read by id as an agent in no account: err = %v, want ErrNoActiveAccount", err)
	}
}
