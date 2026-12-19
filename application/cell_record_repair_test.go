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
	svc, partition, logs := cellSignInsWith(t, accountID, rows, 1, nil)
	return svc, partition, logs
}

// cellSignInsWith is cellSignIns with fails record writes failing first and
// credentials as the credential store the OAuth pre-check reads. A nil store
// leaves the pre-check out, so every OAuth sign-in counts as one of an
// existing account.
func cellSignInsWith(t *testing.T, accountID string, rows map[string]string, fails int,
	credentials *fakeCredentialRepo) (authapp.AuthenticationService, AccountPartition, *signInLogs) {
	t.Helper()
	account, err := new(entities.Account).With(accountID, "Maya Okafor", entities.AccountTypePersonal)
	if err != nil {
		t.Fatalf("make the account: %v", err)
	}
	cells := &failingRecords{memCells: newMemCells(rows), fails: fails}
	partition := NewRecordedCellPartition("n4h7k2qd", cells, time.Minute)
	logs := &signInLogs{}
	base := &newAccountSignalService{AuthenticationService: signInsAs{account: account}}
	if credentials != nil {
		base.credentials = credentials
	}
	svc := recordNewAccountsOnCell(base, partition, cells, logs)
	return svc, partition, logs
}

// linesAt returns the lines the cell logged at level.
func linesAt(logs *signInLogs, level string) []signInLogLine {
	var out []signInLogLine
	for _, l := range logs.all() {
		if l.level == level {
			out = append(out, l)
		}
	}
	return out
}

// warnings returns the warning lines the cell logged.
func warnings(logs *signInLogs) []signInLogLine {
	return linesAt(logs, "warn")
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

// An existing account recorded at sign-in is the design, not a fault, but the
// operator sees it: the repair logs one warning naming the account and the
// cell, and a sign-in that writes nothing logs nothing. Here the sign-up
// created the account and its record write failed; the next sign-in finds the
// credential and repairs the missed record.
func TestRecordingAnAccountAtSignInLogsOneWarning(t *testing.T) {
	ctx := context.Background()
	credentials := &fakeCredentialRepo{}
	svc, _, logs := cellSignInsWith(t, "acct-maya", nil, 1, credentials)
	info := authapp.UserInfo{Provider: "google", ProviderUserID: "g-1", Email: "maya@example.com"}

	if _, _, _, err := svc.FindOrCreateAgent(ctx, info); err == nil {
		t.Fatal("the sign-up whose cell record failed succeeded; want it refused")
	}
	if got := warnings(logs); len(got) != 0 {
		t.Fatalf("a failed write logged %d warnings, want 0", len(got))
	}

	credentials.cred = &entities.Credential{} // the sign-up created the credential
	if _, _, _, err := svc.FindOrCreateAgent(ctx, info); err != nil {
		t.Fatalf("the sign-in that repairs the record: %v", err)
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

// A new account is recorded as part of the sign-up that creates it. That
// record is not a missed one, so it logs no warning, only a debug line.
func TestANewAccountRecordedAtCreationLogsNoWarning(t *testing.T) {
	signUps := map[string]func(context.Context, authapp.AuthenticationService) error{
		"an OAuth sign-up": func(ctx context.Context, svc authapp.AuthenticationService) error {
			_, _, _, err := svc.FindOrCreateAgent(ctx, authapp.UserInfo{Provider: "google", ProviderUserID: "g-3", Email: "ines@example.com"})
			return err
		},
		"a password registration": func(ctx context.Context, svc authapp.AuthenticationService) error {
			_, _, _, err := svc.RegisterPassword(ctx, "ines@example.com", "Ines Duarte", "correct horse battery")
			return err
		},
	}
	for name, signUp := range signUps {
		t.Run(name, func(t *testing.T) {
			svc, partition, logs := cellSignInsWith(t, "acct-ines", nil, 0, &fakeCredentialRepo{})
			if err := signUp(context.Background(), svc); err != nil {
				t.Fatalf("the sign-up: %v", err)
			}
			requireHeld(t, partition, "acct-ines", true)
			if got := warnings(logs); len(got) != 0 {
				t.Fatalf("recording a new account logged %d warnings, want 0:\n%s", len(got), logs.text())
			}
			debug := linesAt(logs, "debug")
			if len(debug) != 1 || debug[0].field("account_id") != "acct-ines" || debug[0].field("cell_id") != "n4h7k2qd" {
				t.Fatalf("want one debug line naming acct-ines on n4h7k2qd, got:\n%s", logs.text())
			}
		})
	}
}

// When the pre-check cannot read the credential store, the sign-in is not
// known to be a sign-up, so a record it writes is logged as a repair.
func TestARecordAfterAFailedCredentialLookupLogsAWarning(t *testing.T) {
	credentials := &fakeCredentialRepo{err: errors.New("database unavailable")}
	svc, _, logs := cellSignInsWith(t, "acct-maya", nil, 0, credentials)
	info := authapp.UserInfo{Provider: "google", ProviderUserID: "g-1", Email: "maya@example.com"}
	if _, _, _, err := svc.FindOrCreateAgent(context.Background(), info); err != nil {
		t.Fatalf("the sign-in: %v", err)
	}
	if got := warnings(logs); len(got) != 1 {
		t.Fatalf("logged %d warnings, want 1:\n%s", len(got), logs.text())
	}
}
