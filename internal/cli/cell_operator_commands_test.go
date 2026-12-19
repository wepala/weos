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
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authentities "github.com/akeemphilbert/pericarp/pkg/auth/domain/entities"
	authmodels "github.com/akeemphilbert/pericarp/pkg/auth/infrastructure/models"
	"github.com/glebarez/sqlite"
	"github.com/spf13/cobra"
	gormlib "gorm.io/gorm"

	"github.com/wepala/weos/v3/application"
	weosgorm "github.com/wepala/weos/v3/infrastructure/database/gorm"
	"github.com/wepala/weos/v3/infrastructure/models"
	"github.com/wepala/weos/v3/internal/config"
)

// These tests run the operator commands that act for one account on a cell
// (CELL_ID): each refuses an account another cell holds, and one no cell
// record holds, before it changes anything. A CLI is an operator action, not
// a sign-in, so it never records an account's cell.

// operatorCell is a fresh store for a cell command: acct-here on this cell,
// acct-there on the other cell, acct-unrecorded on none, each with a member.
// It points the command's configuration at the store, as the cell thisCell,
// and returns the store.
func operatorCell(t *testing.T) *gormlib.DB {
	t.Helper()
	dir := t.TempDir()
	dsn := filepath.Join(dir, "cell.db")
	db, err := gormlib.Open(sqlite.Open(dsn), &gormlib.Config{})
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	if err := db.AutoMigrate(&authmodels.AccountModel{}, &authmodels.AccountMemberModel{}, &models.AccountCell{}); err != nil {
		t.Fatalf("migrate the store: %v", err)
	}
	for _, id := range []string{"acct-here", "acct-there", "acct-unrecorded"} {
		if err := db.Create(&authmodels.AccountModel{ID: id, Name: id, AccountType: "personal", Active: true,
			CreatedAt: time.Now()}).Error; err != nil {
			t.Fatalf("seed the account: %v", err)
		}
		if err := db.Create(&authmodels.AccountMemberModel{AccountID: id, AgentID: "agent-ops",
			RoleID: authentities.RoleOwner, CreatedAt: time.Now()}).Error; err != nil {
			t.Fatalf("seed the membership: %v", err)
		}
	}
	cells := weosgorm.ProvideAccountCellRepository(db)
	for account, cell := range map[string]string{"acct-here": thisCell, "acct-there": otherCell} {
		if _, err := cells.Record(context.Background(), account, cell); err != nil {
			t.Fatal(err)
		}
	}

	c := config.Default()
	c.DatabaseDSN = dsn
	c.Storage.LocalPath = filepath.Join(dir, "uploads")
	c.LogLevel = "error"
	c.CellID = thisCell
	c.AccountMode = config.AccountModeShared
	c.InstanceAdminAccountID = cellInstanceAdmin
	if c.AuthEnabled() {
		c.OAuth.JWTSigningKey = bootSigningKeyPEM(t)
	}
	before := cfg
	cfg = &CLIConfig{Config: c}
	t.Cleanup(func() { cfg = before })
	t.Setenv("DATABASE_DSN", dsn)
	// The commands read cmd.Context(), which only Execute sets.
	for _, c := range []*cobra.Command{accountDeleteCmd, maintenanceAdoptAccountCmd} {
		c.SetContext(context.Background())
	}
	return db
}

func requireAccountRow(t *testing.T, db *gormlib.DB, account string) {
	t.Helper()
	var n int64
	if err := db.Model(&authmodels.AccountModel{}).Where("id = ?", account).Count(&n).Error; err != nil || n != 1 {
		t.Fatalf("account %s has %d row(s) (err %v), want it kept", account, n, err)
	}
}

func requireNoCellRecord(t *testing.T, db *gormlib.DB, account string) {
	t.Helper()
	if cell, found, err := weosgorm.ProvideAccountCellRepository(db).CellOf(context.Background(), account); err != nil || found {
		t.Fatalf("CellOf(%s) = %q, %v, %v; the command must record nothing", account, cell, found, err)
	}
}

func confirmAccountDelete(t *testing.T) {
	t.Helper()
	before := accountDeleteConfirm
	accountDeleteConfirm = true
	t.Cleanup(func() { accountDeleteConfirm = before })
}

// `weos account delete` on a cell refuses an account another cell holds, and
// erases nothing: the account's graph lives on the cell that holds it.
func TestCell_AccountDeleteRefusesAnAccountAnotherCellHolds(t *testing.T) {
	db := operatorCell(t)
	confirmAccountDelete(t)
	err := runAccountDelete(accountDeleteCmd, []string{"acct-there"})
	if !errors.Is(err, application.ErrAccountOnAnotherCell) {
		t.Fatalf("err = %v, want ErrAccountOnAnotherCell", err)
	}
	for _, words := range []string{"acct-there", "held by cell " + otherCell} {
		if !strings.Contains(err.Error(), words) {
			t.Errorf("the error %q does not say %q", err, words)
		}
	}
	requireAccountRow(t, db, "acct-there")
}

// An account no cell record holds is refused and left unrecorded.
func TestCell_AccountDeleteRefusesAnUnrecordedAccount(t *testing.T) {
	db := operatorCell(t)
	confirmAccountDelete(t)
	err := runAccountDelete(accountDeleteCmd, []string{"acct-unrecorded"})
	if !errors.Is(err, application.ErrAccountHasNoCell) {
		t.Fatalf("err = %v, want ErrAccountHasNoCell", err)
	}
	requireAccountRow(t, db, "acct-unrecorded")
	requireNoCellRecord(t, db, "acct-unrecorded")
}

func setAdoptFlags(t *testing.T, from, account string) {
	t.Helper()
	flags := maintenanceAdoptAccountCmd.Flags()
	for name, value := range map[string]string{"from": from, "account": account, "agent": "agent-ops", "write": "true"} {
		if err := flags.Set(name, value); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for name, value := range map[string]string{"from": "", "account": "", "agent": "", "write": "false"} {
			_ = flags.Set(name, value)
		}
	})
}

// A real `weos maintenance adopt-account` run on a cell refuses when the
// account it moves into is another cell's.
func TestCell_AdoptAccountRefusesATargetAnotherCellHolds(t *testing.T) {
	operatorCell(t)
	setAdoptFlags(t, "acct-here", "acct-there")
	err := runMaintenanceAdoptAccount(maintenanceAdoptAccountCmd, nil)
	if !errors.Is(err, application.ErrAccountOnAnotherCell) {
		t.Fatalf("err = %v, want ErrAccountOnAnotherCell", err)
	}
	if !strings.Contains(err.Error(), "acct-there") {
		t.Errorf("the error %q does not name the account", err)
	}
}

// It refuses when the account it moves out of is another cell's too.
func TestCell_AdoptAccountRefusesASourceAnotherCellHolds(t *testing.T) {
	operatorCell(t)
	setAdoptFlags(t, "acct-there", "acct-here")
	err := runMaintenanceAdoptAccount(maintenanceAdoptAccountCmd, nil)
	if !errors.Is(err, application.ErrAccountOnAnotherCell) {
		t.Fatalf("err = %v, want ErrAccountOnAnotherCell", err)
	}
}

// And it refuses an account no cell record holds, recording nothing.
func TestCell_AdoptAccountRefusesAnUnrecordedAccount(t *testing.T) {
	db := operatorCell(t)
	setAdoptFlags(t, "acct-unrecorded", "acct-here")
	err := runMaintenanceAdoptAccount(maintenanceAdoptAccountCmd, nil)
	if !errors.Is(err, application.ErrAccountHasNoCell) {
		t.Fatalf("err = %v, want ErrAccountHasNoCell", err)
	}
	requireNoCellRecord(t, db, "acct-unrecorded")
}
