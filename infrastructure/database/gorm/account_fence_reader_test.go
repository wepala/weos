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
	"strings"
	"testing"
	"time"

	"github.com/wepala/weos/v3/infrastructure/models"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestAccountIndexName_FitsPostgresNamesAndStaysDistinct(t *testing.T) {
	if got := accountIndexName("recipes"); got != "idx_recipes_account_id" {
		t.Errorf("a short table's index is %q, want idx_recipes_account_id", got)
	}
	long := strings.Repeat("planned_loan_payment_", 4)
	a, b := accountIndexName(long+"a"), accountIndexName(long+"b")
	if len(a) > 63 || len(b) > 63 {
		t.Errorf("a long table's index name outruns 63 bytes: %d, %d", len(a), len(b))
	}
	if a == b {
		t.Errorf("two long tables share the index name %q", a)
	}
}

func TestAccountFenceReader_ReadsTheAccountsAndTheRecordsWithNone(t *testing.T) {
	f := newPurgeFixture(t)
	ctx := context.Background()
	reader := ProvideAccountFenceReader(f.db)

	accounts, err := reader.AccountsWithMembers(ctx)
	f.must(err)
	if len(accounts) != 0 {
		t.Fatalf("an instance nobody has joined lists the accounts %v", accounts)
	}
	f.account("acct-harbor")
	f.account("acct-quay")
	f.person("agent-1", "acct-harbor")
	f.person("agent-2", "acct-harbor")
	f.person("agent-3", "acct-quay")
	accounts, err = reader.AccountsWithMembers(ctx)
	f.must(err)
	if len(accounts) != 2 || accounts[0] != "acct-harbor" || accounts[1] != "acct-quay" {
		t.Fatalf("accounts with members = %v, want [acct-harbor acct-quay]", accounts)
	}

	now := time.Now()
	gone := now
	f.must(f.db.Create(&[]models.Resource{
		{ID: "urn:recipe:1", TypeSlug: "recipe", Data: "{}", Status: "active", CreatedAt: now},
		{ID: "urn:recipe:2", TypeSlug: "recipe", Data: "{}", Status: "active", CreatedAt: now, AccountID: "acct-harbor"},
		{ID: "urn:note:1", TypeSlug: "note", Data: "{}", Status: "active", CreatedAt: now},
		{ID: "urn:recipe:3", TypeSlug: "recipe", Data: "{}", Status: "active", CreatedAt: now, DeletedAt: &gone},
	}).Error)

	n, err := reader.CountOwnerless(ctx)
	f.must(err)
	if n != 2 {
		t.Fatalf("records with no account = %d, want 2 (a deleted one and an owned one are not counted)", n)
	}
	found, err := reader.FindOwnerless(ctx, 0)
	f.must(err)
	if len(found) != 2 || found[0].ID != "urn:note:1" || found[1].ID != "urn:recipe:1" {
		t.Fatalf("found = %+v, want the note and then the recipe", found)
	}
	limited, err := reader.FindOwnerless(ctx, 1)
	f.must(err)
	if len(limited) != 1 {
		t.Fatalf("a limit of 1 returned %d", len(limited))
	}

	tables, err := reader.AccountTables(ctx, "instance")
	f.must(err)
	byName := map[string]int{}
	for i, table := range tables {
		byName[table.Name] = i
		if strings.HasPrefix(table.Name, "sqlite_") {
			t.Errorf("the database's own table %s is listed as one of the instance's", table.Name)
		}
	}
	resources := tables[byName["resources"]]
	if !resources.HasAccount || resources.Rows != 4 || resources.Ownerless != 3 || resources.InstanceOwned != 0 {
		t.Errorf("resources = %+v, want an account column, 4 rows, 3 with no account", resources)
	}
	if agents := tables[byName["agents"]]; agents.HasAccount {
		t.Errorf("agents = %+v, want a table reported as carrying no account", agents)
	}
}

// Finding wm-sts14p: the fence asks for the accounts on every write that
// names none. The probe for the members table is made until the table exists,
// and never after: a table that exists does not go away.
func TestAccountFenceReader_ProbesForTheMembersTableOnlyUntilItExists(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), gormConfig())
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	reader := &AccountFenceReader{db: db}
	ctx := context.Background()

	accounts, err := reader.AccountsWithMembers(ctx)
	if err != nil || len(accounts) != 0 {
		t.Fatalf("with no members table: got (%v, %v), want no account and no error", accounts, err)
	}
	if reader.membersTable.Load() {
		t.Fatal("a missing members table was remembered as present")
	}
	if err := db.Exec("CREATE TABLE account_members (account_id TEXT, agent_id TEXT)").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("INSERT INTO account_members VALUES ('acct-harbor', 'agent-1')").Error; err != nil {
		t.Fatal(err)
	}
	accounts, err = reader.AccountsWithMembers(ctx)
	if err != nil || len(accounts) != 1 || accounts[0] != "acct-harbor" {
		t.Fatalf("once the table exists: got (%v, %v), want [acct-harbor]", accounts, err)
	}
	if !reader.membersTable.Load() {
		t.Fatal("the members table was found and not remembered: every later write probes for it again")
	}
}

// TestAccountFenceReader_CountsAProjectionRowThatMissedItsOwner pins that an
// owned record whose projection row names no account holds the fence back:
// the read fence filters the projection row, so arming over it would hide
// the record from its person. A row owned as its record is, and the identity
// tables, are not counted.
func TestAccountFenceReader_CountsAProjectionRowThatMissedItsOwner(t *testing.T) {
	f := newPurgeFixture(t)
	ctx := context.Background()
	reader := ProvideAccountFenceReader(f.db)
	f.account("acct-harbor")
	f.person("agent-1", "acct-harbor")
	f.recipe("urn:recipe:owned", "acct-harbor", "agent-1")
	n, err := reader.CountOwnerless(ctx)
	f.must(err)
	if n != 0 {
		t.Fatalf("an instance whose every record and row names an account counts %d without one", n)
	}
	f.recipe("urn:recipe:gap", "acct-harbor", "agent-1")
	f.must(f.db.Exec("UPDATE recipes SET account_id = '' WHERE id = ?", "urn:recipe:gap").Error)
	n, err = reader.CountOwnerless(ctx)
	f.must(err)
	if n != 1 {
		t.Fatalf("an owned record whose projection row names no account counts %d, want 1", n)
	}
}
