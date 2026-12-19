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
	"testing"
	"time"
)

// A sign-in on a cell holds the account the record names on this cell, takes
// an account with no record (the repair, one warning), and never moves an
// account another cell holds.
func TestASignInOnACellRecordsAnUnrecordedAccountAndNeverMovesOne(t *testing.T) {
	ctx := context.Background()
	cells := newMemCells(map[string]string{"acct-maya": "n4h7k2qd", "acct-tomas": "q8z3m5vw"})
	logs := &signInLogs{}
	check := ProvideSignInCell(NewRecordedCellPartition("n4h7k2qd", cells, time.Minute), cells, logs)

	for account, want := range map[string]bool{"acct-maya": true, "acct-tomas": false} {
		if got, err := check.Holds(ctx, account); err != nil || got != want {
			t.Errorf("Holds(%s) = %v, %v; want %v", account, got, err, want)
		}
	}
	if len(linesAt(logs, "warn")) != 0 {
		t.Fatalf("a sign-in of a recorded account warned: %v", logs.all())
	}
	if cell, _, _ := cells.CellOf(ctx, "acct-tomas"); cell != "q8z3m5vw" {
		t.Fatalf("a sign-in moved acct-tomas to %q", cell)
	}

	// The partition has cached "not held" for an account with no record; the
	// sign-in still records it here and holds it.
	partition := NewRecordedCellPartition("n4h7k2qd", cells, time.Minute)
	if held, _ := partition.Holds(ctx, "acct-leila"); held {
		t.Fatal("an account with no record must not be held before the sign-in")
	}
	check = ProvideSignInCell(partition, cells, logs)
	if got, err := check.Holds(ctx, "acct-leila"); err != nil || !got {
		t.Fatalf("Holds(acct-leila) = %v, %v; want the account recorded and held", got, err)
	}
	if cell, found, _ := cells.CellOf(ctx, "acct-leila"); !found || cell != "n4h7k2qd" {
		t.Fatalf("acct-leila is on %q (%v), want n4h7k2qd", cell, found)
	}
	if held, _ := partition.Holds(ctx, "acct-leila"); !held {
		t.Fatal("the partition still answers its cached refusal after the record")
	}
	if w := linesAt(logs, "warn"); len(w) != 1 {
		t.Fatalf("the repair logged %d warnings, want 1: %v", len(w), logs.all())
	}
}

// With no cell every account is held and nothing is recorded.
func TestASignInWithNoCellRecordsNothing(t *testing.T) {
	cells := newMemCells(nil)
	check := ProvideSignInCell(allAccounts{}, cells, &signInLogs{})
	if got, err := check.Holds(context.Background(), "acct-maya"); err != nil || !got {
		t.Fatalf("Holds = %v, %v; want true", got, err)
	}
	if _, found, _ := cells.CellOf(context.Background(), "acct-maya"); found {
		t.Fatal("an instance with no cell recorded an account")
	}
}

// The check a handler asks before it has validated a credential writes
// nothing: it refuses only an account another cell holds, lets an account
// with no record pass, and leaves that account unrecorded.
func TestTheSignInCheckBeforeValidationRecordsNothing(t *testing.T) {
	ctx := context.Background()
	cells := newMemCells(map[string]string{"acct-maya": "n4h7k2qd", "acct-tomas": "q8z3m5vw"})
	logs := &signInLogs{}
	check := ProvideSignInCell(NewRecordedCellPartition("n4h7k2qd", cells, time.Minute), cells, logs)

	for account, want := range map[string]bool{"acct-maya": true, "acct-tomas": false, "acct-leila": true} {
		if got, err := check.HoldsWithoutRecording(ctx, account); err != nil || got != want {
			t.Errorf("HoldsWithoutRecording(%s) = %v, %v; want %v", account, got, err, want)
		}
	}
	if _, found, _ := cells.CellOf(ctx, "acct-leila"); found {
		t.Fatal("the check before validation recorded an account with no cell")
	}
	if cell, _, _ := cells.CellOf(ctx, "acct-tomas"); cell != "q8z3m5vw" {
		t.Fatalf("the check before validation moved acct-tomas to %q", cell)
	}
	if w := linesAt(logs, "warn"); len(w) != 0 {
		t.Fatalf("the check before validation warned: %v", logs.all())
	}

	noCell := ProvideSignInCell(allAccounts{}, cells, logs)
	if got, err := noCell.HoldsWithoutRecording(ctx, "acct-tomas"); err != nil || !got {
		t.Fatalf("with no cell HoldsWithoutRecording = %v, %v; want true", got, err)
	}
}
