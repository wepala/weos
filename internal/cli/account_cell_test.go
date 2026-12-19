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
package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authentities "github.com/akeemphilbert/pericarp/pkg/auth/domain/entities"
	authmodels "github.com/akeemphilbert/pericarp/pkg/auth/infrastructure/models"
	"github.com/glebarez/sqlite"
	gormlib "gorm.io/gorm"

	weosgorm "github.com/wepala/weos/v3/infrastructure/database/gorm"
	"github.com/wepala/weos/v3/infrastructure/models"
)

// The seed records every account of the instance, from the accounts table: an
// account that has no members yet is recorded too, so no cell's projector
// skips its resources. An account already on a cell keeps it.
func TestSeedCellRecordsEveryAccountEvenOneWithNoMembers(t *testing.T) {
	db, err := gormlib.Open(sqlite.Open(filepath.Join(t.TempDir(), "seed.db")), &gormlib.Config{})
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	if err := db.AutoMigrate(&authmodels.AccountModel{}, &authmodels.AccountMemberModel{}, &models.AccountCell{}); err != nil {
		t.Fatalf("migrate the store: %v", err)
	}
	for _, id := range []string{"acct-harbor", "acct-empty", "acct-elsewhere"} {
		if err := db.Create(&authmodels.AccountModel{ID: id, Name: id, AccountType: "personal", Active: true,
			CreatedAt: time.Now()}).Error; err != nil {
			t.Fatalf("seed the account: %v", err)
		}
	}
	for _, id := range []string{"acct-harbor", "acct-elsewhere"} {
		if err := db.Create(&authmodels.AccountMemberModel{AccountID: id, AgentID: "agent-ops",
			RoleID: authentities.RoleOwner, CreatedAt: time.Now()}).Error; err != nil {
			t.Fatalf("seed the membership: %v", err)
		}
	}
	cells := weosgorm.ProvideAccountCellRepository(db)
	ctx := context.Background()
	if _, err := cells.Record(ctx, "acct-elsewhere", "q8z3m5vw"); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := seedCell(ctx, &out, cells, "n4h7k2qd"); err != nil {
		t.Fatalf("seedCell: %v", err)
	}
	if !strings.Contains(out.String(), "recorded 2 account(s) on cell n4h7k2qd; left 1 already on a cell") {
		t.Errorf("seed said %q", out.String())
	}
	for account, want := range map[string]string{
		"acct-harbor": "n4h7k2qd", "acct-empty": "n4h7k2qd", "acct-elsewhere": "q8z3m5vw",
	} {
		if cell, found, err := cells.CellOf(ctx, account); err != nil || !found || cell != want {
			t.Errorf("CellOf(%s) = %q, %v, %v; want %s", account, cell, found, err, want)
		}
	}
}

// A move changes only the record. The new cell's graph subscriber skipped the
// account's events and nothing replays them on its own, so the command says
// how the account's graph gets there: a copy made only after the old cell
// drained, or a replay on the new cell. The help states the whole procedure.
func TestMoveCellSaysHowTheAccountsGraphReachesTheNewCell(t *testing.T) {
	db, err := gormlib.Open(sqlite.Open(filepath.Join(t.TempDir(), "move.db")), &gormlib.Config{})
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	if err := db.AutoMigrate(&models.AccountCell{}); err != nil {
		t.Fatalf("migrate the store: %v", err)
	}
	cells := weosgorm.ProvideAccountCellRepository(db)
	ctx := context.Background()
	if _, err := cells.Record(ctx, "acct-harbor", "n4h7k2qd"); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := moveCell(ctx, &out, cells, "acct-harbor", "q8z3m5vw"); err != nil {
		t.Fatalf("moveCell: %v", err)
	}
	if cell, found, err := cells.CellOf(ctx, "acct-harbor"); err != nil || !found || cell != "q8z3m5vw" {
		t.Fatalf("CellOf(acct-harbor) = %q, %v, %v; want q8z3m5vw", cell, found, err)
	}
	for _, words := range []string{
		"moved account acct-harbor from cell n4h7k2qd to cell q8z3m5vw",
		"not on cell q8z3m5vw yet",
		"writes to the account stopped",
		"no parked events",
		"weos worker checkpoint reset oxigraph@q8z3m5vw",
		"no --truncate",
	} {
		if !strings.Contains(out.String(), words) {
			t.Errorf("move-cell said %q; it does not say %q", out.String(), words)
		}
	}
	help := strings.Join(strings.Fields(accountMoveCellCmd.Long), " ")
	for _, words := range []string{
		"Stop every write to the account",
		"Read the event feed's head after the stop",
		"Resolve every parked event of the account",
		"A graph copied before steps 1 to 3 are done can lack events for good",
		"weos worker checkpoint reset oxigraph@<new cell>",
	} {
		if !strings.Contains(help, words) {
			t.Errorf("the help of move-cell does not say %q", words)
		}
	}
}
