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
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"
)

// memLeases is the job lease table in memory, with the rules of the SQL one:
// a claim is taken when the row is not held (or lapsed) and no run succeeded
// inside the window.
type memLeases struct {
	mu   sync.Mutex
	rows map[string]*repositories.JobLease
}

func newMemLeases() *memLeases { return &memLeases{rows: map[string]*repositories.JobLease{}} }

func (m *memLeases) Claim(_ context.Context, c repositories.LeaseClaim) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	k := c.Job + "/" + c.Key
	row := m.rows[k]
	if row != nil {
		if row.Outcome == repositories.LeaseRunning && row.ExpiresAt.After(now) {
			return false, nil
		}
		if !c.NotFinishedSince.IsZero() && row.Outcome == repositories.LeaseSucceeded && row.FinishedAt != nil && !row.FinishedAt.Before(c.NotFinishedSince) {
			return false, nil
		}
	} else {
		row = &repositories.JobLease{Job: c.Job, Key: c.Key}
		m.rows[k] = row
	}
	row.Account, row.Holder, row.Instance = c.Account, c.Holder, c.Instance
	row.Outcome, row.Error, row.ClaimedAt, row.ExpiresAt = repositories.LeaseRunning, "", now, now.Add(c.TTL)
	row.RenewedAt = now
	return true, nil
}

func (m *memLeases) Renew(_ context.Context, job, key, holder string, ttl time.Duration) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.rows[job+"/"+key]
	if row == nil || row.Holder != holder || row.Outcome != repositories.LeaseRunning {
		return false, nil
	}
	row.RenewedAt = time.Now()
	row.ExpiresAt = row.RenewedAt.Add(ttl)
	return true, nil
}

func (m *memLeases) Finish(_ context.Context, job, key, holder string, runErr error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.rows[job+"/"+key]
	if row == nil || row.Holder != holder || row.Outcome != repositories.LeaseRunning {
		return repositories.ErrLeaseLost
	}
	now := time.Now()
	row.Outcome, row.Error = repositories.LeaseSucceeded, ""
	if runErr != nil {
		row.Outcome, row.Error = repositories.LeaseFailed, runErr.Error()
	}
	row.FinishedAt, row.ExpiresAt = &now, now
	row.Runs++
	return nil
}

func (m *memLeases) ReclaimInstance(_ context.Context, instance, holder string) ([]repositories.JobLease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	var out []repositories.JobLease
	for _, row := range m.rows {
		ttl := row.ExpiresAt.Sub(row.RenewedAt)
		if row.Instance == instance && row.Holder != holder && row.Outcome == repositories.LeaseRunning &&
			3*now.Sub(row.RenewedAt) > 2*ttl {
			row.Outcome = repositories.LeaseInterrupted
			out = append(out, *row)
		}
	}
	return out, nil
}

func (m *memLeases) InterruptLease(_ context.Context, job, key, holder string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	row := m.rows[job+"/"+key]
	if row == nil || row.Holder != holder || row.Outcome != repositories.LeaseRunning {
		return false, nil
	}
	row.Outcome, row.ExpiresAt = repositories.LeaseInterrupted, time.Now()
	return true, nil
}

func (m *memLeases) List(_ context.Context, job string) ([]repositories.JobLease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []repositories.JobLease
	for _, row := range m.rows {
		if job == "" || row.Job == job {
			out = append(out, *row)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Job+out[i].Key < out[j].Job+out[j].Key })
	return out, nil
}

func (m *memLeases) runs(job, key string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if row := m.rows[job+"/"+key]; row != nil {
		return row.Runs
	}
	return 0
}

func TestForEachAccount_RunsEachAccountAsItsOwnAccountAndGoesOnPastAFailure(t *testing.T) {
	leases := newMemLeases()
	runner := NewJobRunner(leases, &fenceReader{accounts: []string{"acct-a", "acct-b", "acct-c"}}, &errorLog{}, "p1", "host:8080", time.Minute)
	var seen []string
	run, err := runner.ForEachAccount(context.Background(), "notices", JobOptions{}, func(ctx context.Context, account string) error {
		scope := ScopeFromContext(ctx)
		if scope == nil || scope.AccountID != account || !scope.AccountWide {
			t.Errorf("account %s ran with scope %+v, want that account, account-wide", account, scope)
		}
		seen = append(seen, account)
		switch account {
		case "acct-a":
			return errors.New("the bank refused")
		case "acct-b":
			panic("a bad row")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 3 {
		t.Fatalf("ran for %v, want every account despite the failures", seen)
	}
	if len(run.Ran) != 1 || run.Ran[0] != "acct-c" || len(run.Failed) != 2 {
		t.Fatalf("run = %+v, want acct-c ran, acct-a and acct-b failed", run)
	}
	rows, _ := leases.List(context.Background(), "notices")
	for _, row := range rows {
		want := repositories.LeaseFailed
		if row.Key == "acct-c" {
			want = repositories.LeaseSucceeded
		}
		if row.Outcome != want || row.Runs != 1 {
			t.Errorf("lease %s = %s, %d runs; want %s, 1 run", row.Key, row.Outcome, row.Runs, want)
		}
	}
}

// QA5: two processes that start together run a boot pass once per account.
func TestForEachAccount_TwoProcessesOfOneWindowRunEachAccountOnce(t *testing.T) {
	leases := newMemLeases()
	reader := &fenceReader{accounts: []string{"acct-a", "acct-b"}}
	p1 := NewJobRunner(leases, reader, &errorLog{}, "p1", "host:8080", time.Minute)
	p2 := NewJobRunner(leases, reader, &errorLog{}, "p2", "host:8081", time.Minute)
	var mu sync.Mutex
	count := map[string]int{}
	work := func(_ context.Context, account string) error {
		mu.Lock()
		count[account]++
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		return nil
	}
	var wg sync.WaitGroup
	for _, p := range []*JobRunner{p1, p2} {
		wg.Add(1)
		go func(p *JobRunner) {
			defer wg.Done()
			if _, err := p.ForEachAccount(context.Background(), "category-backfill", JobOptions{Since: p.BootedAt()}, work); err != nil {
				t.Error(err)
			}
		}(p)
	}
	wg.Wait()
	for _, a := range reader.accounts {
		if count[a] != 1 || leases.runs("category-backfill", a) != 1 {
			t.Errorf("account %s ran %d times (%d recorded), want once", a, count[a], leases.runs("category-backfill", a))
		}
	}
	// A process that starts later is a new window, and runs again.
	p3 := NewJobRunner(leases, reader, &errorLog{}, "p3", "host:8080", time.Minute)
	if _, err := p3.ForEachAccount(context.Background(), "category-backfill", JobOptions{Since: p3.BootedAt()}, work); err != nil {
		t.Fatal(err)
	}
	if count["acct-a"] != 2 {
		t.Errorf("a later start ran account a %d times in total, want 2", count["acct-a"])
	}
}

func TestAcquire_WaitsForTheHolderThenTakesTheLease(t *testing.T) {
	leases := newMemLeases()
	p1 := NewJobRunner(leases, &fenceReader{}, &errorLog{}, "p1", "host:8080", time.Minute)
	p2 := NewJobRunner(leases, &fenceReader{}, &errorLog{}, "p2", "host:8081", time.Minute)
	release1, err := p1.Acquire(context.Background(), "bank-pull", "conn-1", "acct-a", 0)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		release2, err := p2.Acquire(context.Background(), "bank-pull", "conn-1", "acct-a", 0)
		if err == nil {
			release2(nil)
		}
		got <- err
	}()
	select {
	case <-got:
		t.Fatal("the second process took a lease the first still held")
	case <-time.After(150 * time.Millisecond):
	}
	release1(nil)
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the second process never took the lease once it was free")
	}
	if n := leases.runs("bank-pull", "conn-1"); n != 2 {
		t.Fatalf("runs = %d, want 2", n)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	release, _ := p1.Acquire(context.Background(), "bank-pull", "conn-1", "acct-a", 0)
	if _, err := p2.Acquire(ctx, "bank-pull", "conn-1", "acct-a", 0); err == nil {
		t.Fatal("a wait that ran out still took the lease")
	}
	release(nil)
}

// deadPid is the pid of a process that has exited.
func deadPid(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func holderOf(host string, pid int, tag string) string {
	return fmt.Sprintf("%s:%d:%s", host, pid, tag)
}

// wm-w0fv0t: a process that starts again on the same host takes back at once
// what its dead predecessor left running, however recently that one renewed.
func TestReclaim_FreesWhatADeadProcessOfThisInstanceLeftRunning(t *testing.T) {
	leases := newMemLeases()
	dead := NewJobRunner(leases, &fenceReader{}, &errorLog{}, holderOf("box", deadPid(t), "aaaa"), "box:8080", time.Hour)
	if _, err := dead.Acquire(context.Background(), "bank-pull", "conn-1", "acct-a", 0); err != nil {
		t.Fatal(err)
	}
	reborn := NewJobRunner(leases, &fenceReader{}, &errorLog{}, holderOf("box", os.Getpid(), "bbbb"), "box:8080", time.Hour)
	got, err := reborn.Reclaim(context.Background())
	if err != nil || len(got) != 1 || got[0].Key != "conn-1" {
		t.Fatalf("reclaim = (%+v, %v), want conn-1", got, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	release, err := reborn.Acquire(ctx, "bank-pull", "conn-1", "acct-a", 0)
	if err != nil {
		t.Fatalf("the restarted process still waits on its predecessor's lease: %v", err)
	}
	release(nil)
}

// Finding wm-zm499x: a starting process does not take a lease from a process
// of its instance that is still alive and renewing.
func TestReclaim_LeavesALiveProcessOfThisInstanceAlone(t *testing.T) {
	for name, pid := range map[string]int{
		"another live process on this host":                 os.Getppid(),
		"a process with this pid, in another pid namespace": os.Getpid(),
	} {
		t.Run(name, func(t *testing.T) {
			leases := newMemLeases()
			live := NewJobRunner(leases, &fenceReader{}, &errorLog{}, holderOf("box", pid, "aaaa"), "box:8080", time.Hour)
			release, err := live.Acquire(context.Background(), "bank-pull", "conn-1", "acct-a", 0)
			if err != nil {
				t.Fatal(err)
			}
			defer release(nil)
			starting := NewJobRunner(leases, &fenceReader{}, &errorLog{}, holderOf("box", os.Getpid(), "bbbb"), "box:8080", time.Hour)
			got, err := starting.Reclaim(context.Background())
			if err != nil || len(got) != 0 {
				t.Fatalf("reclaim = (%+v, %v), want nothing taken from a live holder", got, err)
			}
		})
	}
	t.Run("a process on another host", func(t *testing.T) {
		leases := newMemLeases()
		live := NewJobRunner(leases, &fenceReader{}, &errorLog{}, holderOf("other-box", deadPid(t), "aaaa"), "shared-id", time.Hour)
		release, err := live.Acquire(context.Background(), "bank-pull", "conn-1", "acct-a", 0)
		if err != nil {
			t.Fatal(err)
		}
		defer release(nil)
		starting := NewJobRunner(leases, &fenceReader{}, &errorLog{}, holderOf("box", os.Getpid(), "bbbb"), "shared-id", time.Hour)
		if got, err := starting.Reclaim(context.Background()); err != nil || len(got) != 0 {
			t.Fatalf("reclaim = (%+v, %v), want nothing taken from a holder on another host", got, err)
		}
	})
}

// Finding wm-ga3zlz: a run that failed inside the window is not the window's
// run — the next process of the same window runs it again.
func TestForEachAccount_AFailedRunOfTheWindowIsRunAgainByTheNextProcess(t *testing.T) {
	leases := newMemLeases()
	reader := &fenceReader{accounts: []string{"acct-a"}}
	window := JobOptions{Since: time.Now()}
	p1 := NewJobRunner(leases, reader, &errorLog{}, "p1", "host:8080", time.Minute)
	if _, err := p1.ForEachAccount(context.Background(), "category-backfill", window, func(context.Context, string) error {
		return errors.New("the database went away")
	}); err != nil {
		t.Fatal(err)
	}
	p2 := NewJobRunner(leases, reader, &errorLog{}, "p2", "host:8081", time.Minute)
	run, err := p2.ForEachAccount(context.Background(), "category-backfill", window, func(context.Context, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Ran) != 1 {
		t.Fatalf("run = %+v, want the failed account run again in the same window", run)
	}
	run, err = NewJobRunner(leases, reader, &errorLog{}, "p3", "host:8082", time.Minute).
		ForEachAccount(context.Background(), "category-backfill", window, func(context.Context, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Skipped) != 1 {
		t.Fatalf("run = %+v, want the account skipped once a run of the window succeeded", run)
	}
}

// busyLeases answers ErrLeaseBusy to the first busy claims, then behaves.
type busyLeases struct {
	*memLeases
	mu   sync.Mutex
	busy int
}

func (b *busyLeases) Claim(ctx context.Context, c repositories.LeaseClaim) (bool, error) {
	b.mu.Lock()
	if b.busy > 0 {
		b.busy--
		b.mu.Unlock()
		return false, fmt.Errorf("claim: %w", repositories.ErrLeaseBusy)
	}
	b.mu.Unlock()
	return b.memLeases.Claim(ctx, c)
}

// Finding wm-f6qx9a: a busy database is "not now". Acquire tries again on
// its poll loop, and ForEachAccount runs the account once the database
// answers, never booking it as failed.
func TestJobLeases_ABusyDatabaseIsNotNow(t *testing.T) {
	leases := &busyLeases{memLeases: newMemLeases(), busy: 3}
	p := NewJobRunner(leases, &fenceReader{accounts: []string{"acct-a"}}, &errorLog{}, "p1", "host:8080", time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	release, err := p.Acquire(ctx, "bank-pull", "conn-1", "acct-a", 0)
	if err != nil {
		t.Fatalf("acquire on a busy database = %v, want it to wait and take the lease", err)
	}
	release(nil)

	leases.busy = 3
	run, err := p.ForEachAccount(context.Background(), "notices", JobOptions{}, func(context.Context, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Ran) != 1 || len(run.Failed) != 0 {
		t.Fatalf("run = %+v, want the account run once the database answered", run)
	}
}

// lostLeases renews nothing: renew reports the lease gone, or fails.
type lostLeases struct {
	*memLeases
	renewErr error
}

func (l *lostLeases) Renew(context.Context, string, string, string, time.Duration) (bool, error) {
	return false, l.renewErr
}

// Finding wm-wj2fzq: a holder that loses its lease stops. The work's context
// is canceled with ErrLeaseLost when a renewal says the lease is gone, and
// when renewals keep failing until the lease has lapsed.
func TestWithLease_AHolderThatLosesItsLeaseIsCanceled(t *testing.T) {
	for name, renewErr := range map[string]error{
		"the renewal says the lease is gone":       nil,
		"the renewals fail until the lease lapses": errors.New("connection reset"),
	} {
		t.Run(name, func(t *testing.T) {
			leases := &lostLeases{memLeases: newMemLeases(), renewErr: renewErr}
			p := NewJobRunner(leases, &fenceReader{}, &errorLog{}, "p1", "host:8080", 60*time.Millisecond)
			ran, err := p.WithLease(context.Background(), "bank-pull", "conn-1", "acct-a", JobOptions{}, func(ctx context.Context) error {
				select {
				case <-ctx.Done():
					return context.Cause(ctx)
				case <-time.After(3 * time.Second):
					return errors.New("the work ran on after its lease was lost")
				}
			})
			if !ran || !errors.Is(err, ErrLeaseLost) {
				t.Fatalf("WithLease = (%v, %v), want the work canceled with ErrLeaseLost", ran, err)
			}
		})
	}
}

func TestAcquireContext_AHolderThatLosesItsLeaseIsCanceled(t *testing.T) {
	leases := &lostLeases{memLeases: newMemLeases()}
	p := NewJobRunner(leases, &fenceReader{}, &errorLog{}, "p1", "host:8080", 60*time.Millisecond)
	runCtx, release, err := p.AcquireContext(context.Background(), "bank-pull", "conn-1", "acct-a", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer release(nil)
	select {
	case <-runCtx.Done():
		if !errors.Is(context.Cause(runCtx), ErrLeaseLost) {
			t.Fatalf("cause = %v, want ErrLeaseLost", context.Cause(runCtx))
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the work's context was not canceled when its lease was lost")
	}
}

// A lease that is renewed is never canceled, and release cancels nothing it
// should not: the caller's context is untouched.
func TestWithLease_ARenewedLeaseIsNotCanceled(t *testing.T) {
	p := NewJobRunner(newMemLeases(), &fenceReader{}, &errorLog{}, "p1", "host:8080", 60*time.Millisecond)
	ran, err := p.WithLease(context.Background(), "bank-pull", "conn-1", "acct-a", JobOptions{}, func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-time.After(300 * time.Millisecond):
			return nil
		}
	})
	if !ran || err != nil {
		t.Fatalf("WithLease = (%v, %v), want a renewed lease to run to the end", ran, err)
	}
}

// warnLog records warnings.
type warnLog struct {
	errorLog
	warns []string
}

func (l *warnLog) Warn(_ context.Context, msg string, kv ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	line := msg
	for i := 0; i+1 < len(kv); i += 2 {
		line += " " + kv[i].(string) + "=" + toString(kv[i+1])
	}
	l.warns = append(l.warns, line)
}

// Finding wm-o5we1u: a JOB_LEASE_TTL that did not take is named in a warning.
func TestProvideJobRunner_WarnsWhenJobLeaseTTLIsIgnored(t *testing.T) {
	log := &warnLog{}
	cfg := config.Default()
	cfg.JobLeaseTTLIgnored = "soon"
	r := ProvideJobRunner(cfg, newMemLeases(), &fenceReader{}, log)
	if r.ttl != DefaultJobLeaseTTL {
		t.Fatalf("ttl = %v, want the default", r.ttl)
	}
	if len(log.warns) != 1 || !strings.Contains(log.warns[0], "JOB_LEASE_TTL") || !strings.Contains(log.warns[0], "soon") {
		t.Fatalf("warnings = %q, want one naming JOB_LEASE_TTL and its value", log.warns)
	}
}

// Finding wm-o5we1u: a lease TTL too small to divide into renewals does not
// crash the process.
func TestWithLease_ATinyTTLDoesNotPanic(t *testing.T) {
	p := NewJobRunner(newMemLeases(), &fenceReader{}, &errorLog{}, "p1", "host:8080", 2*time.Nanosecond)
	ran, err := p.WithLease(context.Background(), "notices", "acct-a", "acct-a", JobOptions{TTL: 2}, func(context.Context) error {
		time.Sleep(20 * time.Millisecond)
		return nil
	})
	if !ran || err != nil {
		t.Fatalf("WithLease = (%v, %v)", ran, err)
	}
}

// hungLeases never answers a renewal or a finish until the call's context
// ends.
type hungLeases struct{ *memLeases }

func (h *hungLeases) Renew(ctx context.Context, _, _, _ string, _ time.Duration) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

func (h *hungLeases) Finish(ctx context.Context, _, _, _ string, _ error) error {
	<-ctx.Done()
	return ctx.Err()
}

// Finding wm-o5we1u: a renewal and a finish that hang are bounded, so a
// stalled database does not hang the run or shutdown.
func TestWithLease_AHungDatabaseDoesNotHangTheRun(t *testing.T) {
	old := leaseFinishTimeout
	leaseFinishTimeout = 50 * time.Millisecond
	defer func() { leaseFinishTimeout = old }()
	p := NewJobRunner(&hungLeases{newMemLeases()}, &fenceReader{}, &errorLog{}, "p1", "host:8080", 60*time.Millisecond)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = p.WithLease(context.Background(), "notices", "acct-a", "acct-a", JobOptions{}, func(ctx context.Context) error {
			<-ctx.Done()
			return context.Cause(ctx)
		})
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("a hung renewal or finish hung the run")
	}
}
