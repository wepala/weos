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

package mcp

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
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	gormlib "gorm.io/gorm"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/domain/repositories"
	weosgorm "github.com/wepala/weos/v3/infrastructure/database/gorm"
	"github.com/wepala/weos/v3/infrastructure/models"
	"github.com/wepala/weos/v3/internal/config"
)

const (
	sessionThisCell  = "n4h7k2qd"
	sessionOtherCell = "q8z3m5vw"
)

// memberAccounts is the account fence's reader with a fixed set of accounts
// that have members; the session check reads nothing else of it.
type memberAccounts struct{ ids []string }

func (m memberAccounts) AccountsWithMembers(context.Context) ([]string, error) { return m.ids, nil }
func (memberAccounts) CountOwnerless(context.Context) (int, error)             { return 0, nil }
func (memberAccounts) FindOwnerless(context.Context, int) ([]repositories.OwnerlessResource, error) {
	return nil, nil
}
func (memberAccounts) AccountTables(context.Context, string) ([]repositories.AccountTable, error) {
	return nil, nil
}

// sessionCells is the account -> cell record in a fresh store, with
// acct-here on this cell, acct-there on the other and acct-unrecorded on
// none.
func sessionCells(t *testing.T) repositories.AccountCells {
	t.Helper()
	db, err := gormlib.Open(sqlite.Open(filepath.Join(t.TempDir(), "cells.db")), &gormlib.Config{})
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	if err := db.AutoMigrate(&models.AccountCell{}); err != nil {
		t.Fatalf("migrate the store: %v", err)
	}
	cells := weosgorm.ProvideAccountCellRepository(db)
	for account, cell := range map[string]string{"acct-here": sessionThisCell, "acct-there": sessionOtherCell} {
		if _, err := cells.Record(context.Background(), account, cell); err != nil {
			t.Fatal(err)
		}
	}
	return cells
}

func sharedFence() *application.AccountFence {
	return application.NewAccountFence(config.AccountModeShared,
		memberAccounts{ids: []string{"acct-here", "acct-there", "acct-unrecorded"}}, nil, nil)
}

// On a cell, `weos mcp --account` refuses an account another cell holds,
// before the server is built, with an error that names the account and the
// cell that holds it.
func TestStdioSessionRefusesAnAccountAnotherCellHolds(t *testing.T) {
	partition := application.NewRecordedCellPartition(sessionThisCell, sessionCells(t), time.Hour)
	_, err := sessionAccountOnThisCell(context.Background(), sharedFence(), partition, "acct-there")
	if !errors.Is(err, application.ErrAccountOnAnotherCell) {
		t.Fatalf("err = %v, want ErrAccountOnAnotherCell", err)
	}
	for _, words := range []string{"acct-there", "held by cell " + sessionOtherCell} {
		if !strings.Contains(err.Error(), words) {
			t.Errorf("the error %q does not say %q", err, words)
		}
	}
}

// The check reads the record past the partition's cache: an account cached
// as held a moment before it moved away is refused.
func TestStdioSessionRefusesAnAccountThatMovedAwayWithinTheCacheTTL(t *testing.T) {
	cells := sessionCells(t)
	partition := application.NewRecordedCellPartition(sessionThisCell, cells, time.Hour)
	if held, err := partition.Holds(context.Background(), "acct-here"); err != nil || !held {
		t.Fatalf("Holds(acct-here) = %v, %v, want true", held, err)
	}
	if _, err := cells.Move(context.Background(), "acct-here", sessionOtherCell); err != nil {
		t.Fatal(err)
	}
	_, err := sessionAccountOnThisCell(context.Background(), sharedFence(), partition, "acct-here")
	if !errors.Is(err, application.ErrAccountOnAnotherCell) {
		t.Fatalf("err = %v, want ErrAccountOnAnotherCell", err)
	}
}

// An account with no cell record is refused, and the command does not record
// it: a CLI is an operator action, not a sign-in.
func TestStdioSessionRefusesAnUnrecordedAccountAndRecordsNothing(t *testing.T) {
	cells := sessionCells(t)
	partition := application.NewRecordedCellPartition(sessionThisCell, cells, time.Hour)
	_, err := sessionAccountOnThisCell(context.Background(), sharedFence(), partition, "acct-unrecorded")
	if !errors.Is(err, application.ErrAccountHasNoCell) {
		t.Fatalf("err = %v, want ErrAccountHasNoCell", err)
	}
	for _, words := range []string{"acct-unrecorded", "seed-cell", "move-cell"} {
		if !strings.Contains(err.Error(), words) {
			t.Errorf("the error %q does not say %q", err, words)
		}
	}
	if cell, found, err := cells.CellOf(context.Background(), "acct-unrecorded"); err != nil || found {
		t.Fatalf("CellOf(acct-unrecorded) = %q, %v, %v; the session must record nothing", cell, found, err)
	}
}

// An account this cell holds is the session's account.
func TestStdioSessionRunsForAnAccountThisCellHolds(t *testing.T) {
	partition := application.NewRecordedCellPartition(sessionThisCell, sessionCells(t), time.Hour)
	account, err := sessionAccountOnThisCell(context.Background(), sharedFence(), partition, "acct-here")
	if err != nil || account != "acct-here" {
		t.Fatalf("account = %q, %v; want acct-here", account, err)
	}
}

// With no --account on a shared instance the session names no account, so
// there is nothing to check (its writes are refused by the account guard).
func TestStdioSessionWithNoAccountChecksNoCell(t *testing.T) {
	partition := application.NewRecordedCellPartition(sessionThisCell, sessionCells(t), time.Hour)
	account, err := sessionAccountOnThisCell(context.Background(), sharedFence(), partition, "")
	if err != nil || account != "" {
		t.Fatalf("account = %q, %v; want none and no error", account, err)
	}
}

// With CELL_ID unset nothing changes: an account no record names is still
// the session's account.
func TestStdioSessionWithNoCellChecksNothing(t *testing.T) {
	partition, err := application.ProvideAccountPartition(config.Config{}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	account, err := sessionAccountOnThisCell(context.Background(), sharedFence(), partition, "acct-unrecorded")
	if err != nil || account != "acct-unrecorded" {
		t.Fatalf("account = %q, %v; want acct-unrecorded", account, err)
	}
}

// Run refuses the session before the transport starts: with CELL_ID set and
// --account naming an account another cell holds, it returns the refusal
// instead of serving on stdio.
func TestRunRefusesAnotherCellsAccountBeforeTheTransportStarts(t *testing.T) {
	dir := t.TempDir()
	dsn := filepath.Join(dir, "cell.db")
	db, err := gormlib.Open(sqlite.Open(dsn), &gormlib.Config{})
	if err != nil {
		t.Fatalf("open the store: %v", err)
	}
	if err := db.AutoMigrate(&authmodels.AccountModel{}, &authmodels.AccountMemberModel{}, &models.AccountCell{}); err != nil {
		t.Fatalf("migrate the store: %v", err)
	}
	if err := db.Create(&authmodels.AccountModel{ID: "acct-there", Name: "acct-there", AccountType: "personal",
		Active: true, CreatedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&authmodels.AccountMemberModel{AccountID: "acct-there", AgentID: "agent-ops",
		RoleID: authentities.RoleOwner, CreatedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := weosgorm.ProvideAccountCellRepository(db).Record(context.Background(), "acct-there", sessionOtherCell); err != nil {
		t.Fatal(err)
	}
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
	t.Setenv("DATABASE_DSN", dsn)
	t.Setenv("CELL_ID", sessionThisCell)
	t.Setenv("ACCOUNT_MODE", config.AccountModeShared)
	t.Setenv("INSTANCE_ADMIN_ACCOUNT", "acct-instance-admin")
	for _, name := range []string{"OXIGRAPH_URL", "OXIGRAPH_STORE_PATH", "OXIGRAPH_ACCOUNT_STORE_PATH"} {
		t.Setenv(name, "")
	}

	err = Run(nil, WithAccount("acct-there"))
	if !errors.Is(err, application.ErrAccountOnAnotherCell) {
		t.Fatalf("Run = %v, want ErrAccountOnAnotherCell before the transport starts", err)
	}
}

// A cell runs only ACCOUNT_MODE=shared, so the stdio session never resolves
// an instance's one account on a cell: Run with CELL_ID set and
// ACCOUNT_MODE=single (or off) is refused before the transport starts, with
// the error that says a cell must run ACCOUNT_MODE=shared.
func TestRunRefusesACellThatIsNotShared(t *testing.T) {
	for _, mode := range []string{config.AccountModeSingle, config.AccountModeOff} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("DATABASE_DSN", filepath.Join(t.TempDir(), "cell.db"))
			t.Setenv("CELL_ID", sessionThisCell)
			t.Setenv("ACCOUNT_MODE", mode)
			for _, name := range []string{"OXIGRAPH_URL", "OXIGRAPH_STORE_PATH", "OXIGRAPH_ACCOUNT_STORE_PATH"} {
				t.Setenv(name, "")
			}
			err := Run(nil)
			if !errors.Is(err, config.ErrCellNeedsSharedAccountMode) {
				t.Fatalf("Run = %v, want ErrCellNeedsSharedAccountMode before the transport starts", err)
			}
		})
	}
}

// stdioSessionOn connects a client to server over an in-memory transport,
// rooted the way Run roots the stdio session: the local transport, writing for
// account.
func stdioSessionOn(t *testing.T, server *gomcp.Server, account string) *gomcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithCancel(application.SystemForAccount(stdioSession(), account, ""))
	t.Cleanup(cancel)
	clientTransport, serverTransport := gomcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatalf("connect the server: %v", err)
	}
	session, err := gomcp.NewClient(&gomcp.Implementation{Name: "test", Version: "0"}, nil).
		Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("connect the client: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// A stdio session stays open across a move. Its account is checked before
// every tool call, not only at start: once "weos account move-cell" moves the
// account to another cell, the session's next call is refused with a message
// that names the account and the cell that holds it now, and the tool does
// not run. The check reads the record past the partition's hour-long cache.
func TestStdioSessionRefusesToolCallsOnceItsAccountMovesAway(t *testing.T) {
	cells := sessionCells(t)
	partition := application.NewRecordedCellPartition(sessionThisCell, cells, time.Hour)
	server := whoamiServer()
	guardStdioSession(server, sharedFence(), partition, "acct-here")
	session := stdioSessionOn(t, server, "acct-here")

	if _, res := whoami(t, session); res.IsError {
		t.Fatalf("a call for the account this cell holds was refused: %q", resultText(res))
	}
	if held, err := partition.Holds(context.Background(), "acct-here"); err != nil || !held {
		t.Fatalf("Holds(acct-here) = %v, %v, want the cache to say true", held, err)
	}
	if _, err := cells.Move(context.Background(), "acct-here", sessionOtherCell); err != nil {
		t.Fatal(err)
	}
	_, res := whoami(t, session)
	if !res.IsError {
		t.Fatal("a call made after the session's account moved to another cell ran")
	}
	for _, words := range []string{"acct-here", "held by cell " + sessionOtherCell} {
		if !strings.Contains(resultText(res), words) {
			t.Errorf("the refusal %q does not say %q", resultText(res), words)
		}
	}

	// Moved back, the same open session works again.
	if _, err := cells.Move(context.Background(), "acct-here", sessionThisCell); err != nil {
		t.Fatal(err)
	}
	if _, res := whoami(t, session); res.IsError {
		t.Fatalf("a call after the account moved back was refused: %q", resultText(res))
	}
}

// With no cell, or with no session account, the per-call check is not mounted,
// and tool calls run as before.
func TestStdioSessionWithNoCellChecksNoCallsAgainstACell(t *testing.T) {
	for name, tc := range map[string]struct {
		partition application.AccountPartition
		account   string
	}{
		"no partition":       {nil, "acct-here"},
		"no session account": {application.NewRecordedCellPartition(sessionThisCell, sessionCells(t), 0), ""},
	} {
		t.Run(name, func(t *testing.T) {
			server := whoamiServer()
			guardStdioSession(server, nil, tc.partition, tc.account)
			if _, res := whoami(t, stdioSessionOn(t, server, tc.account)); res.IsError {
				t.Fatalf("a call was refused: %q", resultText(res))
			}
		})
	}
}
