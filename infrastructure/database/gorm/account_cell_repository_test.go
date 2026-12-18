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
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/wepala/weos/v3/infrastructure/models"
	"gorm.io/gorm"
)

func openCellSQLite(t *testing.T) *AccountCellRepository {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "cells.db") + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)"
	db, err := gorm.Open(sqlite.Open(dsn), gormConfig())
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.AccountCell{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return ProvideAccountCellRepository(db).(*AccountCellRepository)
}

func TestAnAccountKeepsTheCellItWasFirstRecordedOn(t *testing.T) {
	ctx := context.Background()
	r := openCellSQLite(t)
	if wrote, err := r.Record(ctx, "acct-maya", "n4h7k2qd"); err != nil || !wrote {
		t.Fatalf("first record = %v, %v; want written", wrote, err)
	}
	if wrote, err := r.Record(ctx, "acct-maya", "q8z3m5vw"); err != nil || wrote {
		t.Fatalf("second record = %v, %v; want left alone", wrote, err)
	}
	if cell, found, err := r.CellOf(ctx, "acct-maya"); err != nil || !found || cell != "n4h7k2qd" {
		t.Fatalf("CellOf = %q, %v, %v; want n4h7k2qd", cell, found, err)
	}
	if _, found, err := r.CellOf(ctx, "acct-nobody"); err != nil || found {
		t.Fatalf("an unrecorded account was found (%v, %v)", found, err)
	}
}

func TestTheSeedRecordsOnlyTheAccountsWithNoCellAndCanRunAgain(t *testing.T) {
	ctx := context.Background()
	r := openCellSQLite(t)
	if _, err := r.Record(ctx, "acct-tomas", "q8z3m5vw"); err != nil {
		t.Fatal(err)
	}
	ids := []string{"acct-maya", "acct-tomas", "acct-leila"}
	n, err := r.RecordUnrecorded(ctx, ids, "n4h7k2qd")
	if err != nil || n != 2 {
		t.Fatalf("first seed recorded %d (%v), want 2", n, err)
	}
	n, err = r.RecordUnrecorded(ctx, ids, "n4h7k2qd")
	if err != nil || n != 0 {
		t.Fatalf("second seed recorded %d (%v), want 0", n, err)
	}
	if cell, _, _ := r.CellOf(ctx, "acct-tomas"); cell != "q8z3m5vw" {
		t.Fatalf("the seed moved acct-tomas to %q", cell)
	}
	on, err := r.AccountsOn(ctx, "n4h7k2qd")
	if err != nil || len(on) != 2 || on[0] != "acct-leila" || on[1] != "acct-maya" {
		t.Fatalf("AccountsOn = %v, %v", on, err)
	}
}

func TestAMoveRecordsTheAccountOnTheNewCell(t *testing.T) {
	ctx := context.Background()
	r := openCellSQLite(t)
	if _, err := r.Record(ctx, "acct-maya", "n4h7k2qd"); err != nil {
		t.Fatal(err)
	}
	from, err := r.Move(ctx, "acct-maya", "q8z3m5vw")
	if err != nil || from != "n4h7k2qd" {
		t.Fatalf("Move = %q, %v; want from n4h7k2qd", from, err)
	}
	if cell, _, _ := r.CellOf(ctx, "acct-maya"); cell != "q8z3m5vw" {
		t.Fatalf("after the move the account is on %q", cell)
	}
}
