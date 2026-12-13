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
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"
)

// adoptionReader reads the harness's records the way the gorm reader reads
// the resources table, with the accounts a test says the instance holds.
type adoptionReader struct {
	repo     *backfillRepo
	accounts []string
	// ghosts are listed as having no account and cannot be read: a resource
	// whose assignment fails.
	ghosts []string
}

func (r *adoptionReader) AccountsWithMembers(context.Context) ([]string, error) {
	return r.accounts, nil
}

func (r *adoptionReader) CountOwnerless(ctx context.Context) (int, error) {
	found, err := r.FindOwnerless(ctx, 0)
	return len(found), err
}

func (r *adoptionReader) FindOwnerless(_ context.Context, limit int) ([]repositories.OwnerlessResource, error) {
	r.repo.mu.Lock()
	defer r.repo.mu.Unlock()
	var out []repositories.OwnerlessResource
	for id, row := range r.repo.rows {
		switch {
		case row.accountID == "":
			out = append(out, repositories.OwnerlessResource{ID: id, TypeSlug: row.typeSlug, CreatedAt: row.createdAt})
		case !row.typeRowMissing && row.typeRowOwner == "":
			// An owned record whose projection row missed its owner, as the
			// gorm reader lists it (finding wm-zmp5op).
			out = append(out, repositories.OwnerlessResource{ID: id, TypeSlug: row.typeSlug,
				CreatedAt: row.createdAt, RecordAccountID: row.accountID})
		}
	}
	for _, id := range r.ghosts {
		out = append(out, repositories.OwnerlessResource{ID: id, TypeSlug: "task"})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (r *adoptionReader) AccountTables(context.Context, string) ([]repositories.AccountTable, error) {
	return nil, nil
}

// adoptionHarness is the owner-backfill harness with the instance's accounts
// and an account fence in the given mode.
func adoptionHarness(t *testing.T, instanceScoped map[string]bool, accounts []string, ids ...string) *backfillHarness {
	t.Helper()
	h := newBackfillHarness(t, ids...)
	reader := &adoptionReader{repo: h.repo, accounts: accounts}
	h.svc.fenceReader = reader
	h.svc.fence = NewAccountFence(config.AccountModeSingle, reader, noopLogger{}, instanceScoped)
	return h
}

var adoptionIDs = []string{"urn:task:1", "urn:task:2", "urn:task:3"}

func TestAdoptSoleAccount_GivesEveryOwnerlessRecordTheOneAccountByOneEventEach(t *testing.T) {
	h := adoptionHarness(t, nil, []string{"urn:account:owner"}, adoptionIDs...)
	report, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Refused || report.Ownerless != 3 || report.Assigned != 3 || report.Left != 0 || report.AccountID != h.account {
		t.Fatalf("report = %+v, want 3 found, 3 assigned to %s, none left", report, h.account)
	}
	for _, id := range adoptionIDs {
		if got := h.repo.recordOwner(id); got != h.account {
			t.Errorf("%s is owned by %q, want %q", id, got, h.account)
		}
		// The event it was written with, and the one assignment after it.
		if got := h.events(t, id); got != 2 {
			t.Errorf("%s holds %d events, want its own and one assignment", id, got)
		}
	}
	if !h.svc.fence.Armed() {
		t.Error("the fence is not armed after an adoption that left nothing")
	}
}

func TestAdoptSoleAccount_ASecondRunFindsNothingAndWritesNothing(t *testing.T) {
	h := adoptionHarness(t, nil, []string{"urn:account:owner"}, adoptionIDs...)
	if _, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{}); err != nil {
		t.Fatal(err)
	}
	report, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Ownerless != 0 || report.Assigned != 0 || report.Left != 0 || report.Refused {
		t.Fatalf("the second run's report = %+v, want nothing found and nothing done", report)
	}
	for _, id := range adoptionIDs {
		if got := h.events(t, id); got != 2 {
			t.Errorf("%s holds %d events after the second run, want 2", id, got)
		}
	}
}

func TestAdoptSoleAccount_RefusesWhenTheInstanceHoldsTwoAccounts(t *testing.T) {
	h := adoptionHarness(t, nil, []string{"urn:account:owner", "urn:account:other"}, adoptionIDs...)
	report, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{})
	if !errors.Is(err, ErrSoleAccountAmbiguous) {
		t.Fatalf("err = %v, want ErrSoleAccountAmbiguous", err)
	}
	if !report.Refused || report.Assigned != 0 || report.Left != 3 || report.Accounts != 2 {
		t.Fatalf("report = %+v, want a refusal that leaves all 3", report)
	}
	for _, id := range adoptionIDs {
		if got := h.events(t, id); got != 1 {
			t.Errorf("%s holds %d events after a refused run, want 1", id, got)
		}
	}
	if h.svc.fence.Armed() {
		t.Error("the fence is armed while records are still without an account")
	}
}

func TestAdoptSoleAccount_AnOperatorNamesTheAccountOnAnInstanceWithTwo(t *testing.T) {
	h := adoptionHarness(t, nil, []string{"urn:account:owner", "urn:account:other"}, adoptionIDs...)
	report, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{AccountID: h.account})
	if err != nil {
		t.Fatal(err)
	}
	if report.Refused || report.Assigned != 3 || report.Left != 0 {
		t.Fatalf("report = %+v, want all 3 assigned to the named account", report)
	}
	if _, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{AccountID: "urn:account:nobody"}); !errors.Is(err, ErrSoleAccountUnknown) {
		t.Fatalf("an account nobody holds: err = %v, want ErrSoleAccountUnknown", err)
	}
}

func TestAdoptSoleAccount_TwoAccountsAndNothingOwnerlessIsNotARefusal(t *testing.T) {
	h := adoptionHarness(t, nil, []string{"urn:account:owner", "urn:account:other"})
	report, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{})
	if err != nil || report.Refused || report.Left != 0 {
		t.Fatalf("report = %+v, err = %v; want a clean run with nothing to do", report, err)
	}
	if !h.svc.fence.Armed() {
		t.Error("the fence is not armed on an instance that holds no record without an account")
	}
}

func TestAdoptSoleAccount_AnInstanceWithNoAccountYetAdoptsNothingAndIsNotAnError(t *testing.T) {
	h := adoptionHarness(t, nil, nil, adoptionIDs...)
	report, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{})
	if err != nil {
		t.Fatal(err)
	}
	if !report.Refused || report.Assigned != 0 || report.Left != 3 {
		t.Fatalf("report = %+v, want nothing assigned and 3 left for the start after the first account", report)
	}
}

func TestAdoptSoleAccount_ARunCutShortIsFinishedByTheNext(t *testing.T) {
	h := adoptionHarness(t, nil, []string{"urn:account:owner"}, adoptionIDs...)
	report, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if report.Assigned != 2 || report.Left != 1 {
		t.Fatalf("the cut-short run's report = %+v, want 2 assigned and 1 left", report)
	}
	if h.svc.fence.Armed() {
		t.Error("the fence is armed with a record still without an account")
	}
	report, err = h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Assigned != 1 || report.Left != 0 || !h.svc.fence.Armed() {
		t.Fatalf("the next run's report = %+v (armed %v), want the last one assigned", report, h.svc.fence.Armed())
	}
}

func TestAdoptSoleAccount_ADryRunWritesNothing(t *testing.T) {
	h := adoptionHarness(t, nil, []string{"urn:account:owner"}, adoptionIDs...)
	report, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.Ownerless != 3 || report.Assigned != 0 || report.Left != 3 || !report.DryRun {
		t.Fatalf("the preview's report = %+v, want 3 found and nothing written", report)
	}
	for _, id := range adoptionIDs {
		if got := h.events(t, id); got != 1 {
			t.Errorf("%s holds %d events after a preview, want 1", id, got)
		}
	}
}

func TestAdoptSoleAccount_TheInstancesOwnRecordsGoToTheInstanceEvenWhenPeoplesAreRefused(t *testing.T) {
	h := adoptionHarness(t, map[string]bool{"task": true}, []string{"urn:account:owner", "urn:account:other"}, adoptionIDs...)
	report, _ := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{})
	if report.AssignedToInstance != 3 || report.Left != 0 {
		t.Fatalf("report = %+v, want the 3 instance-scoped records given to the instance", report)
	}
	for _, id := range adoptionIDs {
		if got := h.repo.recordOwner(id); got != InstanceAccountID {
			t.Errorf("%s is owned by %q, want the instance", id, got)
		}
	}
}

// Finding wm-vymlog: one resource the run cannot assign must not stop the
// rest. An old instance holds such rows, and a run that stops at the first
// leaves every record after it without an account on every start.
func TestAdoptSoleAccount_AResourceItCannotAssignIsReportedAndTheRestAreAssigned(t *testing.T) {
	h := adoptionHarness(t, nil, []string{"urn:account:owner"}, adoptionIDs...)
	h.svc.fenceReader.(*adoptionReader).ghosts = []string{"urn:task:0-unreadable"}
	report, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{})
	if err != nil {
		t.Fatalf("a run that met one unassignable resource returned %v, want its report and no error", err)
	}
	if report.Assigned != 3 {
		t.Fatalf("assigned %d of the 3 resources that could be assigned: %+v", report.Assigned, report)
	}
	if len(report.Failed) != 1 || report.Failed[0].ID != "urn:task:0-unreadable" || report.Failed[0].Reason == "" {
		t.Fatalf("failed = %+v, want the one unreadable resource with its reason", report.Failed)
	}
	if report.Left != 1 {
		t.Errorf("left = %d, want the 1 resource that could not be assigned", report.Left)
	}
	if h.svc.fence.Armed() {
		t.Error("the fence is armed while a record is still without an account")
	}
}

// A store that fails every assignment is not skipped one record at a time
// through the whole history: the run stops and says so.
func TestAdoptSoleAccount_ARunOfFailuresStopsTheRun(t *testing.T) {
	h := adoptionHarness(t, nil, []string{"urn:account:owner"})
	reader := h.svc.fenceReader.(*adoptionReader)
	for i := 0; i < adoptionMaxConsecutiveFailures+5; i++ {
		reader.ghosts = append(reader.ghosts, fmt.Sprintf("urn:task:ghost-%02d", i))
	}
	report, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{})
	if !errors.Is(err, ErrAdoptionStopped) {
		t.Fatalf("err = %v, want ErrAdoptionStopped", err)
	}
	if len(report.Failed) != adoptionMaxConsecutiveFailures {
		t.Fatalf("the run tried %d resources before it stopped, want %d", len(report.Failed), adoptionMaxConsecutiveFailures)
	}
}

// levelLog records every line a run logged, with its level.
type levelLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *levelLog) add(level, msg string, kv []any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	line := level + " " + msg
	for i := 0; i+1 < len(kv); i += 2 {
		line += fmt.Sprintf(" %v=%v", kv[i], kv[i+1])
	}
	l.lines = append(l.lines, line)
}

func (l *levelLog) Debug(_ context.Context, msg string, kv ...any) { l.add("debug", msg, kv) }
func (l *levelLog) Info(_ context.Context, msg string, kv ...any)  { l.add("info", msg, kv) }
func (l *levelLog) Warn(_ context.Context, msg string, kv ...any)  { l.add("warn", msg, kv) }
func (l *levelLog) Error(_ context.Context, msg string, kv ...any) { l.add("error", msg, kv) }

func (l *levelLog) with(level, text string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, line := range l.lines {
		if strings.HasPrefix(line, level+" ") && strings.Contains(line, text) {
			out = append(out, line)
		}
	}
	return out
}

// Finding wm-qwmiop: a long adoption says how far it is.
func TestAdoptSoleAccount_LogsItsProgress(t *testing.T) {
	ids := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		ids = append(ids, fmt.Sprintf("urn:task:%d", i))
	}
	h := adoptionHarness(t, nil, []string{"urn:account:owner"}, ids...)
	log := &levelLog{}
	h.svc.logger = log
	h.svc.adoptionProgressEvery = 2
	if _, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{}); err != nil {
		t.Fatal(err)
	}
	progress := log.with("info", "sole-account adoption progress")
	if len(progress) != 2 {
		t.Fatalf("progress lines = %d, want one after 2 and one after 4 assignments:\n%s", len(progress), strings.Join(log.lines, "\n"))
	}
	if !strings.Contains(progress[0], "assigned=2") || !strings.Contains(progress[0], "ownerless=5") {
		t.Errorf("the first progress line does not say how far the run is: %s", progress[0])
	}
}

// Copilot 4898122390: an assignment whose event and record landed while its
// projection row did not is reported as failed, "for the next run". The next
// run selected by the record's account alone, so it found nothing and left
// the row ownerless for good. It now finishes such a record from the record,
// with no second event.
func TestAdoptSoleAccount_TheNextRunFillsAProjectionRowTheAssignmentDidNotReach(t *testing.T) {
	const broken = "urn:task:2"
	h := adoptionHarness(t, nil, []string{"urn:account:owner"}, adoptionIDs...)
	h.repo.failTypeRow[broken] = true
	first, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Failed) != 1 || first.Failed[0].ID != broken {
		t.Fatalf("precondition: the first run's failures = %+v, want %s", first.Failed, broken)
	}
	if h.repo.recordOwner(broken) != h.account || h.repo.typeRowOwner(broken) != "" {
		t.Fatalf("precondition: want the record owned and the type row ownerless")
	}
	stored := h.events(t, broken)
	delete(h.repo.failTypeRow, broken)

	preview, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if preview.ToFill != 1 || preview.Filled != 0 || h.repo.typeRowOwner(broken) != "" {
		t.Fatalf("the preview's report = %+v, want 1 row to fill and nothing written", preview)
	}

	second, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{})
	if err != nil {
		t.Fatal(err)
	}
	if second.ToFill != 1 || second.Filled != 1 || second.Assigned != 0 || len(second.Failed) != 0 {
		t.Fatalf("the next run's report = %+v, want the one row filled and nothing assigned", second)
	}
	if got := h.repo.typeRowOwner(broken); got != h.account {
		t.Fatalf("the type row's owner after the next run = %q, want %q", got, h.account)
	}
	if after := h.events(t, broken); after != stored {
		t.Fatalf("the fill appended %d event(s); the assignment was already stored", after-stored)
	}

	third, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{})
	if err != nil || third.ToFill != 0 || third.Filled != 0 {
		t.Fatalf("a third run's report = %+v (err %v), want nothing to fill", third, err)
	}
}

// The instance's own records are finished the same way, on an instance whose
// people's records the run refuses to adopt.
func TestAdoptSoleAccount_FillsTheInstancesOwnRecordsEvenWhenPeoplesAreRefused(t *testing.T) {
	const broken = "urn:task:1"
	h := adoptionHarness(t, map[string]bool{"task": true}, []string{"urn:account:owner", "urn:account:other"}, adoptionIDs...)
	h.repo.failTypeRow[broken] = true
	// Two accounts: the run refuses people's records, and still gives the
	// instance its own.
	if _, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{}); !errors.Is(err, ErrSoleAccountAmbiguous) {
		t.Fatalf("the first run: err = %v, want ErrSoleAccountAmbiguous", err)
	}
	delete(h.repo.failTypeRow, broken)
	report, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Filled != 1 || h.repo.typeRowOwner(broken) != InstanceAccountID {
		t.Fatalf("report = %+v, type row owner %q; want the instance's record filled",
			report, h.repo.typeRowOwner(broken))
	}
}

// stuckCountReader never answers a count until its context ends: a database
// that holds the connection.
type stuckCountReader struct{ fenceReader }

func (r *stuckCountReader) CountOwnerless(ctx context.Context) (int, error) {
	<-ctx.Done()
	return 0, ctx.Err()
}

// Copilot 4900615203: a canceled adoption still counts what it left, on a
// context of its own, and that context had no deadline. A count that never
// answers must not keep the CLI or the start hook from returning.
func TestAdoptSoleAccount_ACanceledRunsFinalCountIsBounded(t *testing.T) {
	saved := adoptionFinishTimeout
	adoptionFinishTimeout = 50 * time.Millisecond
	t.Cleanup(func() { adoptionFinishTimeout = saved })

	svc := &OwnerBackfillService{fenceReader: &stuckCountReader{}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = svc.finishAdoption(ctx, AdoptSoleAccountReport{}, time.Now(), ctx.Err())
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the final count of a canceled adoption never returned")
	}
}

// Finding wm-zmp5op: the fence counts an owned record whose projection row
// names no account, whichever account owns it, and the adoption listed only
// the rows of the account it adopts into and of the instance. A row of
// another account then held the fence unarmed on every boot while the run
// reported it as skipped. The run fills it from its own record, so the
// fence arms; it changes no record's owner and stores no event.
func TestAdoptSoleAccount_FillsAProjectionRowOfAnotherAccountSoTheFenceArms(t *testing.T) {
	const other, gap = "urn:account:other", "urn:task:2"
	h := adoptionHarness(t, nil, []string{"urn:account:owner", other}, adoptionIDs...)
	h.repo.mu.Lock()
	h.repo.rows[gap].accountID = other
	h.repo.rows[gap].typeRowOwner = ""
	h.repo.mu.Unlock()
	stored := h.events(t, gap)

	report, err := h.svc.AdoptSoleAccount(context.Background(), AdoptSoleAccountCommand{AccountID: "urn:account:owner"})
	if err != nil {
		t.Fatal(err)
	}
	if report.Assigned != 2 || report.Filled != 1 || report.Skipped != 0 || report.Left != 0 {
		t.Fatalf("report = %+v, want the 2 ownerless records assigned, the other account's row filled, none left", report)
	}
	if got := h.repo.recordOwner(gap); got != other {
		t.Fatalf("the other account's record is owned by %q after the run, want %q", got, other)
	}
	if got := h.repo.typeRowOwner(gap); got != other {
		t.Fatalf("the other account's projection row is owned by %q after the run, want %q", got, other)
	}
	if after := h.events(t, gap); after != stored {
		t.Fatalf("the fill appended %d event(s) to a record that already had its owner", after-stored)
	}
	if !h.svc.fence.Armed() {
		t.Fatal("the fence is not armed after a run that left nothing")
	}
}
