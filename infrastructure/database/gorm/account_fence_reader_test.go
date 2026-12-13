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
	"os"
	"strings"
	"testing"
	"time"

	"github.com/wepala/weos/v3/infrastructure/models"
	"github.com/wepala/weos/v3/internal/testpg"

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
// the record from its person. A row owned as its record is, the identity
// tables, and a table adoption never stamps are not counted (finding
// wm-zmp5op).
func TestAccountFenceReader_CountsAProjectionRowThatMissedItsOwner(t *testing.T) {
	checkOwnerlessCountsTheAdoptedTables(t, newPurgeFixture(t))
}

// The same, on PostgreSQL, where a text id compared with an integer id is an
// error rather than a conversion. Set TEST_POSTGRES_DSN to run it.
func TestAccountFenceReader_CountsAProjectionRowThatMissedItsOwner_Postgres(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set — the PostgreSQL ownerless count is skipped")
	}
	fresh, err := testpg.FreshDatabase(t, dsn, "fence_reader")
	if err != nil {
		t.Fatal(err)
	}
	checkOwnerlessCountsTheAdoptedTables(t, newPurgeFixtureOn(t, openPostgresReplica(t, fresh)))
}

// ownerlessProber is the reader's existence probe, which the fence's start
// asks in place of a count.
type ownerlessProber interface {
	HasOwnerless(ctx context.Context) (bool, error)
}

func checkOwnerlessCountsTheAdoptedTables(t *testing.T, f *purgeFixture) {
	t.Helper()
	ctx := context.Background()
	reader := ProvideAccountFenceReader(f.db)
	f.account("acct-harbor")
	f.person("agent-1", "acct-harbor")
	f.recipe("urn:recipe:owned", "acct-harbor", "agent-1")
	// The instance's own tables with an account and an integer id
	// (behavior_settings, feature_grants) are migrated by the fixture. A
	// table that is no type's projection, which adoption never stamps, holds
	// a row with no account under an owned record's id: it must not count,
	// or one such row holds the fence unarmed forever while adoption reports
	// nothing left to adopt.
	f.must(f.db.Exec("CREATE TABLE side_notes (id TEXT PRIMARY KEY, account_id TEXT)").Error)
	f.must(f.db.Exec("INSERT INTO side_notes (id, account_id) VALUES (?, '')", "urn:recipe:owned").Error)

	n, err := reader.CountOwnerless(ctx)
	f.must(err)
	if n != 0 {
		t.Fatalf("an instance whose every record and row names an account counts %d without one", n)
	}
	prober, ok := reader.(ownerlessProber)
	if !ok {
		t.Fatal("the fence reader has no existence probe, so the start counts every table to arm the fence")
	}
	holds, err := prober.HasOwnerless(ctx)
	f.must(err)
	if holds {
		t.Fatal("an instance whose every record and row names an account probes as holding one without")
	}
	found, err := reader.FindOwnerless(ctx, 0)
	f.must(err)
	if len(found) != 0 {
		t.Fatalf("an instance whose every record and row names an account lists %v without one", found)
	}

	f.recipe("urn:recipe:gap", "acct-harbor", "agent-1")
	f.must(f.db.Exec("UPDATE recipes SET account_id = '' WHERE id = ?", "urn:recipe:gap").Error)
	n, err = reader.CountOwnerless(ctx)
	f.must(err)
	if n != 1 {
		t.Fatalf("an owned record whose projection row names no account counts %d, want 1", n)
	}
	holds, err = prober.HasOwnerless(ctx)
	f.must(err)
	if !holds {
		t.Fatal("an owned record whose projection row names no account is not found by the probe")
	}
	found, err = reader.FindOwnerless(ctx, 0)
	f.must(err)
	if len(found) != 1 || found[0].ID != "urn:recipe:gap" || found[0].RecordAccountID != "acct-harbor" {
		t.Fatalf("the resources with no account listed = %+v, want urn:recipe:gap with its record's owner acct-harbor", found)
	}
}

// Copilot review 6319277737 on wepala/weos#598: the graph service asks
// whether any record names an account other than its caller's and the
// instance's before it runs a free-form query on a graph store every account
// shares. A deleted record of another account counts, since its facts leave
// the graph only once the projection applies the delete; a live record with
// no account counts, since its account cannot be told; a deleted record with
// no account does not, since no adoption ever gives it one.
func TestAccountFenceReader_HoldsRecordsOfOtherAccounts(t *testing.T) {
	f := newPurgeFixture(t)
	ctx := context.Background()
	reader := ProvideAccountFenceReader(f.db).(*AccountFenceReader)
	mine := []string{"acct-m", "instance"}
	holds := func(want bool, why string) {
		t.Helper()
		got, err := reader.HoldsRecordsOfOtherAccounts(ctx, mine)
		f.must(err)
		if got != want {
			t.Errorf("%s: HoldsRecordsOfOtherAccounts = %v, want %v", why, got, want)
		}
	}
	now := time.Now()
	gone := now
	create := func(r models.Resource) {
		t.Helper()
		r.TypeSlug, r.Data, r.Status, r.CreatedAt = "recipe", "{}", "active", now
		f.must(f.db.Create(&r).Error)
	}

	holds(false, "an empty instance")
	create(models.Resource{ID: "urn:recipe:m1", AccountID: "acct-m"})
	create(models.Resource{ID: "urn:recipe:i1", AccountID: "instance"})
	create(models.Resource{ID: "urn:recipe:old", DeletedAt: &gone})
	holds(false, "the caller's, the instance's and a deleted record with no account")

	// One account on each side of the allowed ones, and one between them.
	for _, other := range []string{"acct-a", "acct-n", "zz-acct"} {
		id := "urn:recipe:" + other
		create(models.Resource{ID: id, AccountID: other, DeletedAt: &gone})
		holds(true, "a deleted record of "+other)
		f.must(f.db.Delete(&models.Resource{}, "id = ?", id).Error)
		holds(false, "after "+other+"'s record is purged")
	}

	create(models.Resource{ID: "urn:recipe:none"})
	holds(true, "a live record with no account")
}

// Copilot review 6319607464 on wepala/weos#598: ResourceRepository.Delete
// removes an account's last record at once, while the graph's projection
// removes its facts later, so HoldsRecordsOfOtherAccounts stops seeing the
// account while the graph may still hold its facts. HoldsOtherAccounts sees
// it for as long as the account exists — a row in accounts, or a member — and
// an account erasure drops the account's graph before it removes that row.
func TestAccountFenceReader_HoldsOtherAccounts(t *testing.T) {
	f := newPurgeFixture(t)
	ctx := context.Background()
	reader := ProvideAccountFenceReader(f.db).(*AccountFenceReader)
	mine := []string{"acct-m", "instance"}
	holds := func(want bool, why string) {
		t.Helper()
		got, err := reader.HoldsOtherAccounts(ctx, mine)
		f.must(err)
		if got != want {
			t.Errorf("%s: HoldsOtherAccounts = %v, want %v", why, got, want)
		}
	}

	holds(false, "an empty instance")
	f.account("acct-m")
	f.person("mara", "acct-m")
	f.account("instance")
	holds(false, "the caller's account with its member, and the instance's")

	// One account on each side of the allowed ones, and one between them.
	for _, other := range []string{"acct-a", "acct-n", "zz-acct"} {
		f.account(other)
		holds(true, "the account row of "+other)
		f.must(f.db.Exec("DELETE FROM accounts WHERE id = ?", other).Error)
		holds(false, "after "+other+"'s account row is removed")
		f.must(f.db.Exec("INSERT INTO account_members (account_id, agent_id, role_id, created_at) VALUES (?, 'x', 'owner', ?)",
			other, time.Now()).Error)
		holds(true, "a member of "+other+", with no account row")
		f.must(f.db.Exec("DELETE FROM account_members WHERE account_id = ?", other).Error)
		holds(false, "after "+other+"'s member is removed")
	}

	// The gap of the review: the other account's last record is deleted the
	// way ResourceRepository.Delete deletes it. The records say nothing; the
	// account still exists.
	f.account("acct-d")
	f.person("dana", "acct-d")
	f.recipe("urn:recipe:d1", "acct-d", "dana")
	repo := &ResourceRepository{db: f.db, projMgr: f.pm, logger: &testLogger{}}
	f.must(repo.Delete(ctx, "urn:recipe:d1"))
	recordsHold, err := reader.HoldsRecordsOfOtherAccounts(ctx, mine)
	f.must(err)
	if recordsHold {
		t.Fatal("a deleted record of acct-d is still seen; the test no longer shows the gap of the review")
	}
	holds(true, "acct-d after its last record is deleted")
}

// HoldsOtherAccounts answers for a store with neither the accounts nor the
// members table: it holds no account, and the probe is not an error.
func TestAccountFenceReader_HoldsOtherAccountsWithNoAccountTables(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), gormConfig())
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	got, err := ProvideAccountFenceReader(db).(*AccountFenceReader).HoldsOtherAccounts(context.Background(), []string{"acct-m"})
	if err != nil || got {
		t.Fatalf("with no account tables: got (%v, %v), want false and no error", got, err)
	}
}
