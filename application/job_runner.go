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
//     lease. One account's failure is recorded on its lease, logged, and does
//     not stop the next account's run.
//   - Acquire takes one (job, key) lease for work that is not per account — a
//     bank pull, keyed by its connection — waiting its turn while another
//     process holds it.
//   - A lease lapses after its TTL unless its holder renews it, which a
//     running job does on its own; a crashed process therefore blocks work
//     for one TTL at most. A process that starts again on the same instance
//     does not wait even that long: Reclaim marks what its dead predecessor
//     left running as interrupted, and frees it at once.
//
// On a one-process instance every claim is uncontended, so the work runs as
// it did before the lease existed.

// DefaultJobLeaseTTL is how long a lease holds without a renewal. A running
// job renews it every third of the TTL.
const DefaultJobLeaseTTL = 2 * time.Minute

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
	// Failed maps the accounts whose work ran here and failed to the error.
	Failed map[string]error
	// Skipped lists the accounts whose lease another process held, or whose
	// work of this window was already done.
	Skipped []string
}

// JobRunner runs background work under job leases.
type JobRunner struct {
	leases   repositories.JobLeaseRepository
	accounts repositories.AccountFenceReader
	logger   entities.Logger
	holder   string
	instance string
	bootedAt time.Time
	ttl      time.Duration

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

// Reclaim marks interrupted every lease a dead process of this instance left
// running, and frees it, once per process; later calls return the first
// answer. Only a serving process calls it — a command run beside a live
// server on the same instance must not take that server's leases.
func (r *JobRunner) Reclaim(ctx context.Context) ([]repositories.JobLease, error) {
	r.reclaimOnce.Do(func() {
		r.reclaimed, r.reclaimErr = r.leases.ReclaimInstance(ctx, r.instance, r.holder)
		if r.reclaimErr == nil && len(r.reclaimed) > 0 && r.logger != nil {
			r.logger.Warn(ctx, "job leases: a process of this instance stopped with work under way; that work is free to run again",
				"instance", r.instance, "leases", len(r.reclaimed))
		}
	})
	return r.reclaimed, r.reclaimErr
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
	for _, account := range accounts {
		if err := ctx.Err(); err != nil {
			return run, err
		}
		ran, runErr := r.WithLease(ctx, job, account, account, opts, func(ctx context.Context) error {
			return fn(WithWriteRail(SystemForAccount(ctx, account, ""), job), account)
		})
		switch {
		case !ran && runErr == nil:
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
// A claim that meets a busy database (repositories.ErrLeaseBusy) is "not
// now": it is tried again on a backing-off poll for up to the lease TTL, and
// when the database is still busy after that the work is skipped, with a
// warning, rather than recorded as failed.
func (r *JobRunner) WithLease(ctx context.Context, job, key, account string, opts JobOptions,
	fn func(ctx context.Context) error) (bool, error) {
	release, ok, err := r.claimWhenNotBusy(ctx, job, key, account, opts)
	if err != nil || !ok {
		return false, err
	}
	runErr := runGuarded(ctx, fn)
	release(runErr)
	return true, runErr
}

// Acquire takes the (job, key) lease, waiting its turn while another holder
// has it — or while the database is busy (repositories.ErrLeaseBusy) — until
// ctx ends. The returned release records the outcome and frees
// the lease; it must be called exactly once.
func (r *JobRunner) Acquire(ctx context.Context, job, key, account string, ttl time.Duration) (func(runErr error), error) {
	poll := 100 * time.Millisecond
	for {
		release, ok, err := r.claim(ctx, job, key, account, JobOptions{TTL: ttl})
		if err != nil && !errors.Is(err, repositories.ErrLeaseBusy) {
			return nil, err
		}
		if ok {
			return release, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for the lease on %s/%s: %w", job, key, ctx.Err())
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
func (r *JobRunner) claimWhenNotBusy(ctx context.Context, job, key, account string, opts JobOptions) (func(error), bool, error) {
	deadline := time.Now().Add(r.ttlFor(opts))
	poll := 100 * time.Millisecond
	for {
		release, ok, err := r.claim(ctx, job, key, account, opts)
		if !errors.Is(err, repositories.ErrLeaseBusy) {
			return release, ok, err
		}
		if time.Now().After(deadline) {
			if r.logger != nil {
				r.logger.Warn(ctx, "job lease: the database stayed busy; this run is skipped and the work runs at its next turn",
					"job", job, "key", key, "error", err)
			}
			return nil, false, nil
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(poll):
		}
		if poll < time.Second {
			poll *= 2
		}
	}
}

// claim takes the lease and starts its renewal. release stops the renewal,
// then records the outcome.
func (r *JobRunner) claim(ctx context.Context, job, key, account string, opts JobOptions) (func(error), bool, error) {
	ttl := r.ttlFor(opts)
	ok, err := r.leases.Claim(ctx, repositories.LeaseClaim{
		Job: job, Key: key, Account: account, Holder: r.holder, Instance: r.instance,
		TTL: ttl, NotFinishedSince: opts.Since,
	})
	if err != nil || !ok {
		return nil, false, err
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(ttl / 3)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				held, rerr := r.leases.Renew(context.WithoutCancel(ctx), job, key, r.holder, ttl)
				if r.logger != nil && (rerr != nil || !held) {
					r.logger.Warn(ctx, "job lease: the lease could not be renewed; another process may take this work over",
						"job", job, "key", key, "held", held, "error", rerr)
				}
			}
		}
	}()
	var once sync.Once
	release := func(runErr error) {
		once.Do(func() {
			close(stop)
			<-done
			if ferr := r.leases.Finish(context.WithoutCancel(ctx), job, key, r.holder, runErr); ferr != nil && r.logger != nil {
				r.logger.Warn(ctx, "job lease: the run's outcome could not be recorded", "job", job, "key", key, "error", ferr)
			}
		})
	}
	return release, true, nil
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
