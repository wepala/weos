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

package repositories

import (
	"context"
	"errors"
	"time"
)

// The outcomes a job lease records.
const (
	// LeaseRunning is a lease whose holder is doing the work now.
	LeaseRunning = "running"
	// LeaseSucceeded is a finished run that returned no error.
	LeaseSucceeded = "succeeded"
	// LeaseFailed is a finished run that returned an error.
	LeaseFailed = "failed"
	// LeaseInterrupted is a run whose process died before it finished. A
	// process of the same holder instance that starts again records it, so the
	// work is free to run at once rather than when the lease lapses.
	LeaseInterrupted = "interrupted"
)

// JobLease is one row of the job lease table: the claim on one piece of
// background work, a (job, key) pair, and the record of its last run.
//
// The key is usually an account id (ForEachAccount), and is a connection id
// for a bank pull. Account is the account the work is done for.
type JobLease struct {
	Job     string
	Key     string
	Account string
	// Holder names the process that holds or last held the lease, and
	// Instance the place it runs (a host and its listen address, or
	// WEOS_INSTANCE_ID). A process that starts again on the same instance
	// takes back what its dead predecessor held there (ReclaimInstance,
	// InterruptLease).
	Holder   string
	Instance string
	// Outcome is one of the Lease* values.
	Outcome   string
	Error     string
	ClaimedAt time.Time
	// RenewedAt is the holder's last claim or renewal: its heartbeat.
	RenewedAt  time.Time
	ExpiresAt  time.Time
	FinishedAt *time.Time
	// Runs counts the runs that finished, whatever their outcome.
	Runs int
}

// LeaseClaim asks for one (job, key) lease.
type LeaseClaim struct {
	Job      string
	Key      string
	Account  string
	Holder   string
	Instance string
	// TTL is how long the claim holds without a renewal.
	TTL time.Duration
	// NotFinishedSince, when set, refuses the claim if a run of the same
	// (job, key) SUCCEEDED at or after it: the work of that window is done. A
	// run that failed or was interrupted does not count, so the next claim of
	// the window runs the work again.
	NotFinishedSince time.Time
}

// JobLeaseRepository keeps the job lease table. Every method is safe to call
// from several processes on one database: a claim is one conditional write.
type JobLeaseRepository interface {
	// Claim takes the lease when nobody holds it or its holder let it lapse,
	// and no run succeeded inside the claim's window. It is not re-entrant:
	// a holder that claims a lease it still holds is refused. It reports
	// whether the claim was taken.
	Claim(ctx context.Context, claim LeaseClaim) (bool, error)
	// Renew extends a lease the holder still holds. It reports false when the
	// holder no longer holds it.
	Renew(ctx context.Context, job, key, holder string, ttl time.Duration) (bool, error)
	// Finish records the outcome of the holder's run and releases the lease.
	// runErr is nil for a run that succeeded.
	Finish(ctx context.Context, job, key, holder string, runErr error) error
	// ReclaimInstance marks interrupted every lease still running under the
	// instance by a holder other than the one given whose holder has stopped
	// renewing it — last renewed more than two thirds of its TTL ago, where
	// a live holder renews every third — and releases it. A lease its holder
	// still renews is left alone, so a live process that shares the instance
	// keeps its work. It returns the leases it marked.
	ReclaimInstance(ctx context.Context, instance, holder string) ([]JobLease, error)
	// InterruptLease marks the (job, key) lease interrupted and releases it,
	// when holder still holds it running — for a holder the caller knows is
	// dead. It reports whether it did.
	InterruptLease(ctx context.Context, job, key, holder string) (bool, error)
	// List returns the leases of a job, every job when job is empty, in job
	// and key order.
	List(ctx context.Context, job string) ([]JobLease, error)
}

// ErrLeaseLost is returned when a holder records a run on a lease it no
// longer holds: it lapsed and another process took it.
var ErrLeaseLost = errors.New("the lease is no longer held")

// ErrLeaseBusy is wrapped by a lease operation that met a database busy with
// another process's write — a locked SQLite file, a PostgreSQL lock timeout,
// deadlock or serialization failure. It means "not now": the caller tries
// again, and does not record the work as failed.
var ErrLeaseBusy = errors.New("the lease table is busy")
