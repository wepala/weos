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
	"strings"
	"testing"
	"time"

	"github.com/wepala/weos/v3/application"
)

func TestMaintenanceAssignOwner_OffersTheSoleAccountAdoption(t *testing.T) {
	found, _, err := rootCmd.Find([]string{"maintenance", "assign-owner"})
	if err != nil {
		t.Fatalf("weos maintenance assign-owner is not registered: %v", err)
	}
	for _, flag := range []string{"sole-account", "limit"} {
		if found.Flags().Lookup(flag) == nil {
			t.Errorf("assign-owner has no --%s flag", flag)
		}
	}
}

func TestPrintAdoptSoleAccountReport_AFinishedRunSaysNothingIsLeft(t *testing.T) {
	var out bytes.Buffer
	printAdoptSoleAccountReport(&out, application.AdoptSoleAccountReport{
		AccountID: "acct-1", Accounts: 1, Ownerless: 53, Assigned: 53, Elapsed: 130 * time.Millisecond,
	})
	for _, want := range []string{
		"1 account(s) with members and 53 record(s) with no account",
		"assigned 53 record(s) to account acct-1",
		"nothing left to adopt",
		"took 130ms",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report lacks %q:\n%s", want, out.String())
		}
	}
}

func TestPrintAdoptSoleAccountReport_ARefusalSaysWhyAndHowManyItLeft(t *testing.T) {
	var out bytes.Buffer
	printAdoptSoleAccountReport(&out, application.AdoptSoleAccountReport{
		Accounts: 2, Ownerless: 53, Left: 53, Refused: true,
		Reason: "the instance holds 2 accounts, so it cannot tell whose records these are",
	})
	for _, want := range []string{"refused to adopt: the instance holds 2 accounts", "53 record(s) left with no account"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "nothing left to adopt") {
		t.Errorf("a refused run says nothing is left:\n%s", out.String())
	}
}

func TestPrintAdoptSoleAccountReport_APreviewSaysNothingWasWritten(t *testing.T) {
	var out bytes.Buffer
	printAdoptSoleAccountReport(&out, application.AdoptSoleAccountReport{
		AccountID: "acct-1", Accounts: 1, Ownerless: 4, Left: 4, DryRun: true,
	})
	if !strings.Contains(out.String(), "DRY RUN") || strings.Contains(out.String(), "assigned") {
		t.Errorf("a preview must say it wrote nothing and report no assignment:\n%s", out.String())
	}
}

func TestMCP_OffersTheSessionAccount(t *testing.T) {
	found, _, err := rootCmd.Find([]string{"mcp"})
	if err != nil {
		t.Fatalf("weos mcp is not registered: %v", err)
	}
	if found.Flags().Lookup("account") == nil {
		t.Error("mcp has no --account flag")
	}
}

// Finding wm-vymlog: a run that only left rows for a reproject did its work.
// A start-up that runs the command must not be stopped by it, and the
// operator is told the repair.
func TestAdoptSoleAccountOutcome_RowsLeftForAReprojectAreNotAFailure(t *testing.T) {
	report := application.AdoptSoleAccountReport{
		AccountID: "acct-1", Accounts: 1, Ownerless: 3, Assigned: 2, Left: 1,
		NeedsReproject: []application.AssignOwnerSkip{{ID: "urn:task:1", TypeSlug: "task", Reason: "the record is behind its events"}},
	}
	if err := adoptSoleAccountOutcome(report, nil, ""); err != nil {
		t.Fatalf("a run that left 1 row for a reproject failed: %v", err)
	}
	var out bytes.Buffer
	printAdoptSoleAccountReport(&out, report)
	for _, want := range []string{"urn:task:1", "weos worker reproject", "run this command again"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report lacks %q:\n%s", want, out.String())
		}
	}
}

func TestAdoptSoleAccountOutcome_AResourceThatCouldNotBeAssignedFailsAfterTheRest(t *testing.T) {
	report := application.AdoptSoleAccountReport{
		AccountID: "acct-1", Accounts: 1, Ownerless: 3, Assigned: 2, Left: 1,
		Failed: []application.AssignOwnerSkip{{ID: "urn:task:9", TypeSlug: "task", Reason: "resource not found"}},
	}
	err := adoptSoleAccountOutcome(report, nil, "")
	if err == nil || !strings.Contains(err.Error(), "1 resource(s) could not be assigned") {
		t.Fatalf("err = %v, want a failure that counts the 1 resource", err)
	}
	var out bytes.Buffer
	printAdoptSoleAccountReport(&out, report)
	for _, want := range []string{"urn:task:9 (task): resource not found", "assigned 2 record(s)", "Run this command again"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the report lacks %q:\n%s", want, out.String())
		}
	}
}

func TestAdoptSoleAccountOutcome_ARefusalAndAStoppedRunFail(t *testing.T) {
	refused := application.AdoptSoleAccountReport{Accounts: 2, Refused: true, Reason: "the instance holds 2 accounts"}
	if err := adoptSoleAccountOutcome(refused, application.ErrSoleAccountAmbiguous, ""); err == nil ||
		!strings.Contains(err.Error(), "refused: the instance holds 2 accounts") {
		t.Fatalf("a refusal: err = %v", err)
	}
	if err := adoptSoleAccountOutcome(application.AdoptSoleAccountReport{}, application.ErrAdoptionStopped, ""); err == nil {
		t.Fatal("a run stopped by a failing store did not fail")
	}
	foreign := application.AdoptSoleAccountReport{
		ForeignRows: []application.AssignOwnerForeignRow{{ID: "urn:task:4", TypeSlug: "task"}},
	}
	if err := adoptSoleAccountOutcome(foreign, nil, ""); err == nil {
		t.Fatal("a row owned by another account has no repair, and the run did not fail")
	}
}
