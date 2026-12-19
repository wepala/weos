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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"
)

// Background work, once per account (the job lease). A job a process runs on
// its own — a boot pass, a ticker, a bank pull — is done for each account
// separately and ONE time however many processes run on the database: each
// (job, key) is claimed by one conditional write to the job_leases table
// before it runs, and the claim records its holder and its outcome.
//
//   - ForEachAccount lists the accounts that have members and runs the work
//     once for each, under SystemForAccount, each under its own (job, account)
//     lease. One account's failure is recorded on its lease (a failure to
//     claim the lease, only in JobRun.Failed), logged, and does not stop the
//     next account's run.
//   - Acquire takes one (job, key) lease for work that is not per account — a
//     bank pull, keyed by its connection — waiting its turn while another
//     process holds it.
//   - A lease lapses after its TTL unless its holder renews it, which a
//     running job does on its own; a crashed process therefore blocks work
//     for one TTL at most. A process that starts again on the same instance
//     does not wait even that long: Reclaim marks what its dead predecessor
//     left running as interrupted, and frees it at once — when the
//     predecessor ran on this host and its process is gone, or when it has
//     stopped renewing. A live process's lease is never taken.
//
// On a one-process instance every claim is uncontended, so the work runs as
// it did before the lease existed.

// ErrLeaseLost is the cause of a canceled work context when this process lost
// the job's lease while the work ran. It is repositories.ErrLeaseLost.
var ErrLeaseLost = repositories.ErrLeaseLost

// DefaultJobLeaseTTL is how long a lease holds without a renewal. A running
// job renews it every third of the TTL.
const DefaultJobLeaseTTL = 2 * time.Minute

// minRenewInterval floors the renewal interval, so a TTL too small to divide
// by three (JobOptions.TTL is not checked) cannot stop the ticker.
const minRenewInterval = time.Millisecond

// leaseFinishTimeout bounds the write that records a run's outcome, so a
// database that stops answering cannot hang a run, or shutdown, behind it. A
// variable so a test can shorten it.
var leaseFinishTimeout = 30 * time.Second

// JobOptions shape one run of a job.
type JobOptions struct {
	// Since, when set, skips an account (or key) whose run already succeeded
	// at or after it: the work of this window was done, by this process or
	// another. A run of the window that failed does not count: the next
	// process of the window runs it again. A boot pass passes the process's start (BootedAt), so two
	// processes that start together run it once; a ticker passes the start
	// of its tick.
	Since time.Time
	// TTL overrides the runner's lease TTL.
	TTL time.Duration
}

// JobRun says what one ForEachAccount did, account by account.
type JobRun struct {
	Job string
	// Ran lists the accounts whose work ran here and succeeded.
	Ran []string
	// Failed maps an account to its error: its work ran here and failed, or
	// its lease could not be claimed for a reason other than a busy database
	// (a claim error is only in the log and here, not on the lease).
	Failed map[string]error
	// Skipped lists the accounts whose lease another process held, whose
	// work of this window was already done, or (on a cell) that moved to
	// another cell after the run listed them, up to the moment the lease was
	// taken. A moved account's lease, when taken, is ended as not succeeded.
	Skipped []string
}

// JobRunner runs background work under job leases.
type JobRunner struct {
	leases   repositories.JobLeaseRepository
	accounts repositories.AccountFenceReader
	// partition, when set, keeps ForEachAccount to this cell's accounts
	// (CELL_ID): jobs and bank pulls on a cell touch only its own accounts.
	partition AccountPartition
	logger    entities.Logger
	holder    string
	instance  string
	bootedAt  time.Time
	ttl       time.Duration

	reclaimOnce sync.Once
	reclaimed   []repositories.JobLease
	reclaimErr  error
}

// NewJobRunner builds a runner. holder names this process; instance names the
// place it runs, which a restarted process shares with its predecessor.
func NewJobRunner(leases repositories.JobLeaseRepository, accounts repositories.AccountFenceReader,
	logger entities.Logger, holder, instance string, ttl time.Duration) *JobRunner {
	if ttl <= 0 {
		ttl = DefaultJobLeaseTTL
	}
	return &JobRunner{
		leases: leases, accounts: accounts, logger: logger,
		holder: holder, instance: instance, bootedAt: time.Now(), ttl: ttl,
	}
}

// ProvideJobRunner builds the process's runner. The holder is unique to this
// process. The instance is WEOS_INSTANCE_ID when set, else the host name and
// the HTTP port, so two processes on one host keep two instances and a
// process restarted in place is the same instance as the one it replaced.
// WEOS_INSTANCE_ID must be unique per process slot (see
// config.Config.JobInstanceID).
// JOB_LEASE_TTL (a Go duration) overrides the lease TTL.
func ProvideJobRunner(cfg config.Config, leases repositories.JobLeaseRepository,
	accounts repositories.AccountFenceReader, logger entities.Logger) *JobRunner {
	host, err := os.Hostname()
	if err != nil || host == "" {
		// With no host name, "host:port" would be the same instance on every
		// host, and a starting process would take back a live process's leases
		// on another host. A name of this process's own keeps the instance
		// apart: the cost is that a restart cannot take back its predecessor's
		// leases and waits for them to lapse. WEOS_INSTANCE_ID avoids both.
		host = "unknown-host-" + randomHex(4)
		if logger != nil {
			logger.Warn(context.Background(), "job runner: the host name could not be read; leases left by an earlier process of this instance lapse on their TTL instead of being taken back at start (set WEOS_INSTANCE_ID)",
				"error", err, "host", host)
		}
	}
	instance := cfg.JobInstanceID
	if instance == "" {
		instance = host + ":" + strconv.Itoa(cfg.Server.Port)
	}
	ttl := cfg.JobLeaseTTL
	if ttl <= 0 {
		ttl = DefaultJobLeaseTTL
	}
	if cfg.JobLeaseTTLIgnored != "" && logger != nil {
		logger.Warn(context.Background(), "JOB_LEASE_TTL ignored: it is not a Go duration of at least "+
			config.MinJobLeaseTTL.String()+"; the default lease TTL is used",
			"value", cfg.JobLeaseTTLIgnored, "default", DefaultJobLeaseTTL.String())
	}
	return NewJobRunner(leases, accounts, logger, processHolder(host), instance, ttl)
}

func processHolder(host string) string {
	return fmt.Sprintf("%s:%d:%s", host, os.Getpid(), randomHex(6))
}

// randomHex is n random bytes, hex-encoded. crypto/rand.Read's error is not
// checked because it has none to give: since Go 1.24 it never returns an
// error and crashes the program instead (go.mod requires go 1.25).
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Holder names this process in the leases it takes.
func (r *JobRunner) Holder() string { return r.holder }

// Instance names the place this process runs.
func (r *JobRunner) Instance() string { return r.instance }

// BootedAt is when this process's runner was built: the window of a boot pass.
func (r *JobRunner) BootedAt() time.Time { return r.bootedAt }

// Reclaim takes back, once per process, the leases a dead process of this
// instance left running, so their work is free to run again at once; later
// calls return the first answer. A holder is known dead when it ran on this
// host and its process is gone; a holder whose death cannot be seen is known
// dead when it stopped renewing (repositories ReclaimInstance). A lease a live
// holder still renews is never taken, and each lease taken is logged with
// its holder. Only a serving process calls it.
func (r *JobRunner) Reclaim(ctx context.Context) ([]repositories.JobLease, error) {
	r.reclaimOnce.Do(func() {
		r.reclaimed, r.reclaimErr = r.reclaim(ctx)
		for _, l := range r.reclaimed {
			if r.logger != nil {
				r.logger.Warn(ctx, "job lease: a process of this instance stopped with this work under way; it is free to run again",
					"instance", r.instance, "job", l.Job, "key", l.Key, "holder", l.Holder)
			}
		}
	})
	return r.reclaimed, r.reclaimErr
}

func (r *JobRunner) reclaim(ctx context.Context) ([]repositories.JobLease, error) {
	out, err := r.leases.ReclaimInstance(ctx, r.instance, r.holder)
	if err != nil {
		return out, err
	}
	all, err := r.leases.List(ctx, "")
	if err != nil {
		return out, err
	}
	for _, l := range all {
		if l.Instance != r.instance || l.Holder == r.holder || l.Outcome != repositories.LeaseRunning || !r.holderGone(l.Holder) {
			continue
		}
		ok, err := r.leases.InterruptLease(ctx, l.Job, l.Key, l.Holder)
		if err != nil {
			return out, err
		}
		if ok {
			l.Outcome = repositories.LeaseInterrupted
			out = append(out, l)
		}
	}
	return out, nil
}

// holderGone reports whether holder is a process of this host that no longer
// runs. A holder on another host, a holder whose name does not parse, and a
// holder with this process's own pid (a process restarted in a container,
// or one in another pid namespace) are never known gone here.
func (r *JobRunner) holderGone(holder string) bool {
	host, pid, ok := holderProcess(holder)
	myHost, myPid, mine := holderProcess(r.holder)
	if !ok || !mine || host != myHost || pid == myPid {
		return false
	}
	return processGone(pid)
}

// holderProcess splits a holder name made by processHolder, host:pid:tag.
func holderProcess(holder string) (string, int, bool) {
	last := strings.LastIndex(holder, ":")
	if last < 0 {
		return "", 0, false
	}
	mid := strings.LastIndex(holder[:last], ":")
	if mid <= 0 {
		return "", 0, false
	}
	pid, err := strconv.Atoi(holder[mid+1 : last])
	if err != nil {
		return "", 0, false
	}
	return holder[:mid], pid, true
}

// Leases lists the job leases of job, every job when job is empty.
func (r *JobRunner) Leases(ctx context.Context, job string) ([]repositories.JobLease, error) {
	return r.leases.List(ctx, job)
}

func (r *JobRunner) ttlFor(opts JobOptions) time.Duration {
	if opts.TTL > 0 {
		return opts.TTL
	}
	return r.ttl
}

// ForEachAccount runs fn once for each account that has members, in account
// order, under SystemForAccount(ctx, account, "") and WithWriteRail(job). Each
// account's run is claimed as the (job, account) lease first; an account whose
// lease is held elsewhere, or whose run of this window is done, is skipped.
// An error from fn is recorded on that account's lease and logged, and the
// loop goes on to the next account. The error returned is only for a failure
// to list the accounts, or a canceled ctx.
func (r *JobRunner) ForEachAccount(ctx context.Context, job string, opts JobOptions,
	fn func(ctx context.Context, account string) error) (JobRun, error) {
	run := JobRun{Job: job, Failed: map[string]error{}}
	accounts, err := r.accounts.AccountsWithMembers(ctx)
	if err != nil {
		return run, fmt.Errorf("%s: list the accounts: %w", job, err)
	}
	accounts, err = r.onThisCell(ctx, accounts)
	if err != nil {
		return run, fmt.Errorf("%s: read which accounts are on this cell: %w", job, err)
	}
	for _, account := range accounts {
		if err := ctx.Err(); err != nil {
			return run, err
		}
		// The list above was read before the first account's work began; an
		// account can move to another cell while an earlier account's job
		// runs. Ask again just before the claim, and skip one this cell no
		// longer holds. The leased work below asks a last time.
		held, err := r.stillOnThisCell(ctx, account)
		if err != nil {
			run.Failed[account] = err
			if r.logger != nil {
				r.logger.Error(ctx, "job: could not read whether this cell still holds the account; its run is not started",
					"job", job, "account", account, "error", err)
			}
			continue
		}
		if !held {
			run.Skipped = append(run.Skipped, account)
			continue
		}
		ran, runErr := r.WithLease(ctx, job, account, account, opts, func(ctx context.Context) error {
			// The claim can wait out a busy database for up to the lease TTL,
			// and the account can move to another cell meanwhile. Ask once
			// more with the lease held, just before the work. A moved account
			// ends the lease as not succeeded, so the window's work is still
			// to do for the cell that holds it now.
			held, err := r.stillOnThisCell(ctx, account)
			if err != nil {
				return err
			}
			if !held {
				return errAccountLeftThisCell
			}
			return fn(WithWriteRail(SystemForAccount(ctx, account, ""), job), account)
		})
		switch {
		case !ran && runErr == nil, errors.Is(runErr, errAccountLeftThisCell):
			run.Skipped = append(run.Skipped, account)
		case runErr != nil:
			run.Failed[account] = runErr
			if r.logger != nil {
				r.logger.Error(ctx, "job: the run for one account failed; the next account's run goes on",
					"job", job, "account", account, "error", runErr)
			}
		default:
			run.Ran = append(run.Ran, account)
		}
	}
	return run, nil
}

// WithLease runs fn under the (job, key) lease when it can be claimed now. It
// reports whether fn ran; ran is false, with no error, when another process
// holds the lease or the work of opts.Since is done. A claim that fails is
// returned as the error with ran false.
//
// fn's context is canceled, with ErrLeaseLost as its cause, when this process
// loses the lease while fn runs — a renewal finds another holder, or the
// renewals keep failing until the lease has lapsed — so the work stops
// before a second process runs it too. fn should return when its context
// ends.
//
// A claim that meets a busy database (repositories.ErrLeaseBusy) is "not
// now": it is tried again on a backing-off poll for up to the lease TTL, and
// when the database is still busy after that the work is skipped, with a
// warning, rather than recorded as failed.
func (r *JobRunner) WithLease(ctx context.Context, job, key, account string, opts JobOptions,
	fn func(ctx context.Context) error) (bool, error) {
	runCtx, release, ok, err := r.claimWhenNotBusy(ctx, job, key, account, opts)
	if err != nil || !ok {
		return false, err
	}
	runErr := runGuarded(runCtx, fn)
	release(runErr)
	return true, runErr
}

// Acquire takes the (job, key) lease, waiting its turn while another holder
// has it — or while the database is busy (repositories.ErrLeaseBusy) — until
// ctx ends. The returned release records the outcome and frees
// the lease; it must be called exactly once.
//
// The work cannot see a lost lease through Acquire; AcquireContext also
// returns a context that is canceled when the lease is lost.
func (r *JobRunner) Acquire(ctx context.Context, job, key, account string, ttl time.Duration) (func(runErr error), error) {
	_, release, err := r.AcquireContext(ctx, job, key, account, ttl)
	return release, err
}

// AcquireContext is Acquire, and also returns the context to do the work
// under: it is derived from ctx, and it is canceled with ErrLeaseLost as its
// cause when this process loses the lease while the work runs (see
// WithLease). release records the outcome, frees the lease and cancels the
// returned context; it must be called exactly once.
func (r *JobRunner) AcquireContext(ctx context.Context, job, key, account string, ttl time.Duration) (context.Context, func(runErr error), error) {
	poll := 100 * time.Millisecond
	for {
		runCtx, release, ok, err := r.claim(ctx, job, key, account, JobOptions{TTL: ttl})
		if err != nil && !errors.Is(err, repositories.ErrLeaseBusy) {
			return nil, nil, err
		}
		if ok {
			return runCtx, release, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, fmt.Errorf("wait for the lease on %s/%s: %w", job, key, ctx.Err())
		case <-time.After(poll):
		}
		if poll < time.Second {
			poll *= 2
		}
	}
}

// claimWhenNotBusy is claim, tried again while the database answers busy, for
// up to the lease TTL. A database still busy after that is reported as a
// claim not taken, with no error, and a warning.
func (r *JobRunner) claimWhenNotBusy(ctx context.Context, job, key, account string, opts JobOptions) (context.Context, func(error), bool, error) {
	deadline := time.Now().Add(r.ttlFor(opts))
	poll := 100 * time.Millisecond
	for {
		runCtx, release, ok, err := r.claim(ctx, job, key, account, opts)
		if !errors.Is(err, repositories.ErrLeaseBusy) {
			return runCtx, release, ok, err
		}
		if time.Now().After(deadline) {
			if r.logger != nil {
				r.logger.Warn(ctx, "job lease: the database stayed busy; this run is skipped and the work runs at its next turn",
					"job", job, "key", key, "error", err)
			}
			return nil, nil, false, nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, false, ctx.Err()
		case <-time.After(poll):
		}
		if poll < time.Second {
			poll *= 2
		}
	}
}

// claim takes the lease and starts its renewal. The returned context is
// derived from ctx and is canceled with ErrLeaseLost when the lease is lost
// (see WithLease). release stops the renewal, records the outcome, then
// cancels the context.
func (r *JobRunner) claim(ctx context.Context, job, key, account string, opts JobOptions) (context.Context, func(error), bool, error) {
	ttl := r.ttlFor(opts)
	ok, err := r.leases.Claim(ctx, repositories.LeaseClaim{
		Job: job, Key: key, Account: account, Holder: r.holder, Instance: r.instance,
		TTL: ttl, NotFinishedSince: opts.Since,
	})
	if err != nil || !ok {
		return nil, nil, false, err
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.renewUntilStopped(ctx, job, key, ttl, stop, cancel)
	}()
	var once sync.Once
	release := func(runErr error) {
		once.Do(func() {
			close(stop)
			<-done
			fctx, fcancel := context.WithTimeout(context.WithoutCancel(ctx), leaseFinishTimeout)
			ferr := r.leases.Finish(fctx, job, key, r.holder, runErr)
			fcancel()
			if ferr != nil && r.logger != nil {
				r.logger.Warn(ctx, "job lease: the run's outcome could not be recorded", "job", job, "key", key, "error", ferr)
			}
			cancel(context.Canceled)
		})
	}
	return runCtx, release, true, nil
}

// renewUntilStopped renews the lease every third of its TTL until stop
// closes. When a renewal finds the lease held by another — or the renewals
// keep failing until the lease has lapsed, so another process may have taken
// it — it cancels the work with ErrLeaseLost and stops.
func (r *JobRunner) renewUntilStopped(ctx context.Context, job, key string, ttl time.Duration,
	stop <-chan struct{}, cancel context.CancelCauseFunc) {
	every := max(ttl/3, minRenewInterval)
	t := time.NewTicker(every)
	defer t.Stop()
	heldUntil := time.Now().Add(ttl)
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			// A renewal gets one interval: one that has not landed by the next
			// tick has failed, and a hung database cannot stall the loop.
			rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), every)
			held, rerr := r.leases.Renew(rctx, job, key, r.holder, ttl)
			rcancel()
			switch {
			case rerr == nil && held:
				heldUntil = time.Now().Add(ttl)
			case rerr == nil:
				r.loseLease(ctx, job, key, ErrLeaseLost, cancel)
				return
			case !time.Now().Before(heldUntil):
				r.loseLease(ctx, job, key, fmt.Errorf("%w: the renewals failed until it lapsed: %w", ErrLeaseLost, rerr), cancel)
				return
			default:
				if r.logger != nil {
					r.logger.Warn(ctx, "job lease: a renewal failed; the next one is tried before the lease lapses",
						"job", job, "key", key, "error", rerr)
				}
			}
		}
	}
}

func (r *JobRunner) loseLease(ctx context.Context, job, key string, cause error, cancel context.CancelCauseFunc) {
	if r.logger != nil {
		r.logger.Warn(ctx, "job lease: this process lost the lease; the work is canceled so that two processes do not run it",
			"job", job, "key", key, "error", cause)
	}
	cancel(cause)
}

// runGuarded runs fn, turning a panic into an error so the lease records a
// failure and the loop goes on.
func runGuarded(ctx context.Context, fn func(ctx context.Context) error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = errors.Join(errJobPanicked, fmt.Errorf("%v", p))
		}
	}()
	return fn(ctx)
}

var errJobPanicked = errors.New("the job panicked")

// errAccountLeftThisCell ends a job's lease when the account moved to another
// cell between the claim and the work. It is recorded on the lease as a run
// that did not succeed, and ForEachAccount reports the account as skipped.
var errAccountLeftThisCell = errors.New("the account moved to another cell before its work began; the cell that holds it runs it")

// WithPartition keeps ForEachAccount to the accounts the partition holds.
func (r *JobRunner) WithPartition(p AccountPartition) *JobRunner {
	r.partition = p
	return r
}

// stillOnThisCell says whether this cell holds the account now; always true
// when the instance is not partitioned. It reads the record, not the
// partition's cache (holdsNow): the list ForEachAccount read through the cache
// put the account there, so a cached answer here would only repeat it, and an
// account that moved away within the cache's life would still run here.
func (r *JobRunner) stillOnThisCell(ctx context.Context, account string) (bool, error) {
	if r.partition == nil || r.partition.Cell() == "" {
		return true, nil
	}
	held, err := holdsNow(ctx, r.partition, account)
	if err != nil {
		return false, fmt.Errorf("read whether this cell holds the account: %w", err)
	}
	return held, nil
}

// onThisCell keeps the accounts this cell holds; every account when the
// instance is not partitioned.
func (r *JobRunner) onThisCell(ctx context.Context, accounts []string) ([]string, error) {
	if r.partition == nil || r.partition.Cell() == "" {
		return accounts, nil
	}
	kept := accounts[:0:0]
	for _, account := range accounts {
		holds, err := r.partition.Holds(ctx, account)
		if err != nil {
			return nil, err
		}
		if holds {
			kept = append(kept, account)
		}
	}
	return kept, nil
}
