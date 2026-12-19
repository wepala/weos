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
	"errors"
	"testing"
	"time"

	authapp "github.com/akeemphilbert/pericarp/pkg/auth/application"
	"github.com/akeemphilbert/pericarp/pkg/auth/domain/entities"
)

// A cell records an account on itself after pericarp has created it, outside
// that creation's transaction, so the write can fail with the account already
// made. These tests pin the repair: the person's next successful sign-in on
// the cell records the account, so it is not refused (421) for good.

// signInsAs answers every sign-in with one person's account, as pericarp does
// for a person who already exists.
type signInsAs struct {
	authapp.AuthenticationService
	account *entities.Account
}

func (a signInsAs) FindOrCreateAgent(context.Context, authapp.UserInfo) (*entities.Agent, *entities.Credential, *entities.Account, error) {
	return nil, nil, a.account, nil
}

func (a signInsAs) RegisterPassword(context.Context, string, string, string) (*entities.Agent, *entities.Credential, *entities.Account, error) {
	return nil, nil, a.account, nil
}

func (a signInsAs) VerifyPassword(context.Context, string, string) (*entities.Agent, *entities.Credential, *entities.Account, error) {
	return nil, nil, a.account, nil
}

// failingRecords is an account -> cell record whose next fails writes fail.
type failingRecords struct {
	*memCells
	fails int
}

func (f *failingRecords) Record(ctx context.Context, account, cell string) (bool, error) {
	if f.fails > 0 {
		f.fails--
		return false, errors.New("database unavailable")
	}
	return f.memCells.Record(ctx, account, cell)
}

// cellSignIns is the authentication service of the cell "n4h7k2qd", whose
// first record write fails, with the partition the cell's routes ask. The
// partition caches for a minute, so a repair that did not drop the cached
// refusal would leave the account refused. logs holds what the cell logged.
func cellSignIns(t *testing.T, accountID string, rows map[string]string) (authapp.AuthenticationService, AccountPartition, *signInLogs) {
	t.Helper()
	account, err := new(entities.Account).With(accountID, "Maya Okafor", entities.AccountTypePersonal)
	if err != nil {
		t.Fatalf("make the account: %v", err)
	}
	cells := &failingRecords{memCells: newMemCells(rows), fails: 1}
	partition := NewRecordedCellPartition("n4h7k2qd", cells, time.Minute)
	logs := &signInLogs{}
	svc := recordNewAccountsOnCell(&newAccountSignalService{AuthenticationService: signInsAs{account: account}},
		partition, cells, logs)
	return svc, partition, logs
}

// warnings returns the warning lines the cell logged.
func warnings(logs *signInLogs) []signInLogLine {
	var out []signInLogLine
	for _, l := range logs.all() {
		if l.level == "warn" {
			out = append(out, l)
		}
	}
	return out
}

func requireHeld(t *testing.T, partition AccountPartition, account string, want bool) {
	t.Helper()
	holds, err := partition.Holds(context.Background(), account)
	if err != nil {
		t.Fatalf("read the partition: %v", err)
	}
	if holds != want {
		t.Fatalf("the cell holds %s = %v, want %v", account, holds, want)
	}
}

func TestAFailedCellRecordIsRepairedByTheNextOAuthSignIn(t *testing.T) {
	ctx := context.Background()
	svc, partition, _ := cellSignIns(t, "acct-maya", nil)
	info := authapp.UserInfo{Provider: "google", ProviderUserID: "g-1", Email: "maya@example.com"}

	if _, _, _, err := svc.FindOrCreateAgent(ctx, info); err == nil {
		t.Fatal("the sign-in whose cell record failed succeeded; want it refused")
	}
	requireHeld(t, partition, "acct-maya", false)

	if _, _, _, err := svc.FindOrCreateAgent(ctx, info); err != nil {
		t.Fatalf("the next sign-in: %v", err)
	}
	requireHeld(t, partition, "acct-maya", true)
}

func TestAFailedCellRecordAtRegistrationIsRepairedByThePasswordSignIn(t *testing.T) {
	ctx := context.Background()
	svc, partition, _ := cellSignIns(t, "acct-maya", nil)

	if _, _, _, err := svc.RegisterPassword(ctx, "maya@example.com", "Maya Okafor", "correct horse battery"); err == nil {
		t.Fatal("the registration whose cell record failed succeeded; want it refused")
	}
	requireHeld(t, partition, "acct-maya", false)

	if _, _, _, err := svc.VerifyPassword(ctx, "maya@example.com", "correct horse battery"); err != nil {
		t.Fatalf("the password sign-in: %v", err)
	}
	requireHeld(t, partition, "acct-maya", true)
}

// The repair records only an account with no cell: a sign-in here never takes
// an account another cell holds.
func TestASignInNeverMovesAnAccountAnotherCellHolds(t *testing.T) {
	ctx := context.Background()
	svc, partition, _ := cellSignIns(t, "acct-tomas", map[string]string{"acct-tomas": "q8z3m5vw"})
	_, _, _, _ = svc.VerifyPassword(ctx, "tomas@example.com", "pw") // spends the failing write
	if _, _, _, err := svc.VerifyPassword(ctx, "tomas@example.com", "pw"); err != nil {
		t.Fatalf("the password sign-in: %v", err)
	}
	if _, _, _, err := svc.FindOrCreateAgent(ctx, authapp.UserInfo{Provider: "google", ProviderUserID: "g-2"}); err != nil {
		t.Fatalf("the OAuth sign-in: %v", err)
	}
	requireHeld(t, partition, "acct-tomas", false)
}

// An account recorded at sign-in is the design, not a fault, but the operator
// sees it: each write logs one warning naming the account and the cell, and a
// sign-in that writes nothing logs nothing.
func TestRecordingAnAccountAtSignInLogsOneWarning(t *testing.T) {
	ctx := context.Background()
	svc, _, logs := cellSignIns(t, "acct-maya", nil)
	info := authapp.UserInfo{Provider: "google", ProviderUserID: "g-1", Email: "maya@example.com"}

	_, _, _, _ = svc.FindOrCreateAgent(ctx, info) // spends the failing write
	if got := warnings(logs); len(got) != 0 {
		t.Fatalf("a failed write logged %d warnings, want 0", len(got))
	}

	if _, _, _, err := svc.FindOrCreateAgent(ctx, info); err != nil {
		t.Fatalf("the sign-in that records the account: %v", err)
	}
	got := warnings(logs)
	if len(got) != 1 {
		t.Fatalf("the write logged %d warnings, want 1", len(got))
	}
	if got[0].field("account_id") != "acct-maya" || got[0].field("cell_id") != "n4h7k2qd" {
		t.Fatalf("the warning names account %v on cell %v, want acct-maya on n4h7k2qd",
			got[0].field("account_id"), got[0].field("cell_id"))
	}

	if _, _, _, err := svc.VerifyPassword(ctx, "maya@example.com", "pw"); err != nil {
		t.Fatalf("the next sign-in: %v", err)
	}
	if got := warnings(logs); len(got) != 1 {
		t.Fatalf("a sign-in of an account already recorded logged a warning: %d in all, want 1", len(got))
	}
}

func TestASignInOfAnAccountAnotherCellHoldsLogsNoWarning(t *testing.T) {
	ctx := context.Background()
	svc, _, logs := cellSignIns(t, "acct-tomas", map[string]string{"acct-tomas": "q8z3m5vw"})
	_, _, _, _ = svc.VerifyPassword(ctx, "tomas@example.com", "pw") // spends the failing write
	if _, _, _, err := svc.VerifyPassword(ctx, "tomas@example.com", "pw"); err != nil {
		t.Fatalf("the password sign-in: %v", err)
	}
	if got := warnings(logs); len(got) != 0 {
		t.Fatalf("logged %d warnings for an account another cell holds, want 0", len(got))
	}
}
