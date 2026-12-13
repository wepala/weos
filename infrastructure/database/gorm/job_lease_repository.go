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
	"errors"
	"fmt"
	"time"

	gosqlite "github.com/glebarez/go-sqlite"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/models"

	"gorm.io/gorm"
)

// JobLeaseRepository implements repositories.JobLeaseRepository over the
// job_leases table. A claim is one INSERT … ON CONFLICT DO UPDATE … WHERE,
// which SQLite and PostgreSQL both run as one atomic write, so two processes
// on one database never both take the same (job, key).
type JobLeaseRepository struct {
	db  *gorm.DB
	now func() time.Time
}

// ProvideJobLeaseRepository returns the job lease table over db.
func ProvideJobLeaseRepository(db *gorm.DB) repositories.JobLeaseRepository {
	return &JobLeaseRepository{db: db, now: time.Now}
}

func millis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// claimSQL takes the lease when the row is new, or when the row is not held —
// its last holder finished, was interrupted, or let the lease lapse — and no
// run SUCCEEDED inside the claim's window: a run that failed or was
// interrupted is not the window's run, so the next claim of the window runs it
// again. Parameters: the new row's values, then now (for the lapse), the
// window start, the succeeded outcome and the window start again (0 means no
// window).
//
// Every parameter outside VALUES is CAST to BIGINT. PostgreSQL types an
// untyped parameter from its context, and in "? = 0" that context is the
// int4 literal: a Unix-millisecond window start then overflows int4 and the
// claim fails. The casts make the type explicit on every dialect.
const claimSQL = `INSERT INTO job_leases
	(job, lease_key, account_id, holder, instance, outcome, error, claimed_at, renewed_at, expires_at, finished_at, runs)
VALUES (?, ?, ?, ?, ?, ?, '', ?, ?, ?, 0, 0)
ON CONFLICT (job, lease_key) DO UPDATE SET
	account_id = excluded.account_id,
	holder = excluded.holder,
	instance = excluded.instance,
	outcome = excluded.outcome,
	error = '',
	claimed_at = excluded.claimed_at,
	renewed_at = excluded.renewed_at,
	expires_at = excluded.expires_at
WHERE (job_leases.outcome <> ? OR job_leases.expires_at < CAST(? AS BIGINT))
	AND (CAST(? AS BIGINT) = 0 OR job_leases.outcome <> ? OR job_leases.finished_at < CAST(? AS BIGINT))`

func (r *JobLeaseRepository) Claim(ctx context.Context, c repositories.LeaseClaim) (bool, error) {
	if c.Job == "" || c.Key == "" || c.Holder == "" {
		return false, errors.New("a lease claim needs a job, a key and a holder")
	}
	if c.TTL <= 0 {
		return false, errors.New("a lease claim needs a positive TTL")
	}
	now := r.now()
	since := millis(c.NotFinishedSince)
	res := r.db.WithContext(ctx).Exec(claimSQL,
		c.Job, c.Key, c.Account, c.Holder, c.Instance, repositories.LeaseRunning,
		now.UnixMilli(), now.UnixMilli(), now.Add(c.TTL).UnixMilli(),
		repositories.LeaseRunning, now.UnixMilli(), since, repositories.LeaseSucceeded, since)
	if res.Error != nil {
		return false, leaseErr(fmt.Sprintf("claim the lease on %s/%s", c.Job, c.Key), res.Error)
	}
	return res.RowsAffected > 0, nil
}

func (r *JobLeaseRepository) Renew(ctx context.Context, job, key, holder string, ttl time.Duration) (bool, error) {
	now := r.now()
	res := r.db.WithContext(ctx).Model(&models.JobLease{}).
		Where("job = ? AND lease_key = ? AND holder = ? AND outcome = ?", job, key, holder, repositories.LeaseRunning).
		Updates(map[string]any{"renewed_at": now.UnixMilli(), "expires_at": now.Add(ttl).UnixMilli()})
	if res.Error != nil {
		return false, leaseErr(fmt.Sprintf("renew the lease on %s/%s", job, key), res.Error)
	}
	return res.RowsAffected > 0, nil
}

func (r *JobLeaseRepository) Finish(ctx context.Context, job, key, holder string, runErr error) error {
	outcome, text := repositories.LeaseSucceeded, ""
	if runErr != nil {
		outcome, text = repositories.LeaseFailed, runErr.Error()
	}
	now := r.now().UnixMilli()
	res := r.db.WithContext(ctx).Model(&models.JobLease{}).
		Where("job = ? AND lease_key = ? AND holder = ? AND outcome = ?", job, key, holder, repositories.LeaseRunning).
		Updates(map[string]any{
			"outcome":     outcome,
			"error":       text,
			"finished_at": now,
			"expires_at":  now,
			"runs":        gorm.Expr("runs + 1"),
		})
	if res.Error != nil {
		return leaseErr(fmt.Sprintf("record the run of %s/%s", job, key), res.Error)
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("record the run of %s/%s: %w", job, key, repositories.ErrLeaseLost)
	}
	return nil
}

// ReclaimInstance takes back the instance's running leases whose holder has
// stopped renewing: last renewed more than two thirds of the lease's own TTL
// ago. A live holder renews every third of the TTL, and a renewal may take up
// to another third to land, so a lease that old has a holder that is gone.
// Each lease is marked interrupted by one write fenced on its holder and its
// last renewal, so a holder that renews meanwhile keeps its lease.
func (r *JobLeaseRepository) ReclaimInstance(ctx context.Context, instance, holder string) ([]repositories.JobLease, error) {
	if instance == "" {
		return nil, nil
	}
	now := r.now().UnixMilli()
	var rows []models.JobLease
	err := r.db.WithContext(ctx).
		Where("instance = ? AND holder <> ? AND outcome = ?", instance, holder, repositories.LeaseRunning).
		Where("3 * (CAST(? AS BIGINT) - renewed_at) > 2 * (expires_at - renewed_at)", now).
		Order("job, lease_key").Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("list the leases instance %s left running: %w", instance, err)
	}
	var out []repositories.JobLease
	for _, row := range rows {
		res := r.db.WithContext(ctx).Model(&models.JobLease{}).
			Where("job = ? AND lease_key = ? AND holder = ? AND outcome = ? AND renewed_at = ?",
				row.Job, row.LeaseKey, row.Holder, repositories.LeaseRunning, row.RenewedAt).
			Updates(map[string]any{"outcome": repositories.LeaseInterrupted, "expires_at": now})
		if res.Error != nil {
			return out, fmt.Errorf("take back the lease on %s/%s: %w", row.Job, row.LeaseKey, res.Error)
		}
		if res.RowsAffected == 0 {
			continue // finished, renewed or taken over meanwhile
		}
		row.Outcome, row.ExpiresAt = repositories.LeaseInterrupted, now
		out = append(out, toJobLease(row))
	}
	return out, nil
}

// InterruptLease marks the (job, key) lease interrupted and frees it, when
// holder still holds it running. It reports whether it did.
func (r *JobLeaseRepository) InterruptLease(ctx context.Context, job, key, holder string) (bool, error) {
	res := r.db.WithContext(ctx).Model(&models.JobLease{}).
		Where("job = ? AND lease_key = ? AND holder = ? AND outcome = ?", job, key, holder, repositories.LeaseRunning).
		Updates(map[string]any{"outcome": repositories.LeaseInterrupted, "expires_at": r.now().UnixMilli()})
	if res.Error != nil {
		return false, leaseErr(fmt.Sprintf("interrupt the lease on %s/%s", job, key), res.Error)
	}
	return res.RowsAffected > 0, nil
}

func (r *JobLeaseRepository) List(ctx context.Context, job string) ([]repositories.JobLease, error) {
	q := r.db.WithContext(ctx).Order("job, lease_key")
	if job != "" {
		q = q.Where("job = ?", job)
	}
	var rows []models.JobLease
	if err := q.Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("list the job leases: %w", err)
	}
	out := make([]repositories.JobLease, 0, len(rows))
	for _, row := range rows {
		out = append(out, toJobLease(row))
	}
	return out, nil
}

func fromMillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

func toJobLease(row models.JobLease) repositories.JobLease {
	l := repositories.JobLease{
		Job: row.Job, Key: row.LeaseKey, Account: row.AccountID, Holder: row.Holder, Instance: row.Instance,
		Outcome: row.Outcome, Error: row.Error, ClaimedAt: fromMillis(row.ClaimedAt), RenewedAt: fromMillis(row.RenewedAt),
		ExpiresAt: fromMillis(row.ExpiresAt),
		Runs:      row.Runs,
	}
	if row.FinishedAt != 0 {
		t := fromMillis(row.FinishedAt)
		l.FinishedAt = &t
	}
	return l
}

// sqliteLockedCode is SQLite's primary result code for "database table is
// locked" (SQLITE_LOCKED), the shared-cache sibling of SQLITE_BUSY.
const sqliteLockedCode = 6

// leaseBusy reports whether err is the database being busy with another
// process's write rather than a fault: SQLITE_BUSY or SQLITE_LOCKED, or a
// PostgreSQL serialization failure (40001), deadlock (40P01) or lock timeout
// (55P03). The PostgreSQL error is read through its SQLState method, so the
// driver is not imported here.
func leaseBusy(err error) bool {
	if err == nil {
		return false
	}
	if isSQLiteBusy(err) {
		return true
	}
	var se *gosqlite.Error
	if errors.As(err, &se) && se.Code()&0xff == sqliteLockedCode {
		return true
	}
	var pg interface{ SQLState() string }
	if errors.As(err, &pg) {
		switch pg.SQLState() {
		case "40001", "40P01", "55P03":
			return true
		}
	}
	return false
}

// leaseErr wraps a failed lease operation, marking it ErrLeaseBusy when the
// database was only busy.
func leaseErr(what string, err error) error {
	if leaseBusy(err) {
		return fmt.Errorf("%s: %w: %w", what, repositories.ErrLeaseBusy, err)
	}
	return fmt.Errorf("%s: %w", what, err)
}
