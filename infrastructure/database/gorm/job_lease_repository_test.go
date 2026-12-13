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
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/models"
	"github.com/wepala/weos/v3/internal/testpg"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func openLeaseSQLite(t *testing.T) *gorm.DB {
	t.Helper()
	// A file, not :memory:, so every pooled connection sees one database.
	dsn := filepath.Join(t.TempDir(), "leases.db") + "?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)"
	db, err := gorm.Open(sqlite.Open(dsn), gormConfig())
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&models.JobLease{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

type leaseClock struct{ at time.Time }

func (c *leaseClock) now() time.Time { return c.at }

func leaseRepoAt(db *gorm.DB, clock *leaseClock) *JobLeaseRepository {
	return &JobLeaseRepository{db: db, now: clock.now}
}

func claimOf(holder, instance string) repositories.LeaseClaim {
	return repositories.LeaseClaim{Job: "category-backfill", Key: "acct-a", Account: "acct-a", Holder: holder, Instance: instance, TTL: time.Minute}
}

// claimed claims c and fails the test on an error: a claim that errors is
// never read as a claim that was refused.
func claimed(t *testing.T, repo *JobLeaseRepository, c repositories.LeaseClaim) bool {
	t.Helper()
	ok, err := repo.Claim(context.Background(), c)
	if err != nil {
		t.Fatalf("claim %s/%s by %s: %v", c.Job, c.Key, c.Holder, err)
	}
	return ok
}

func listed(t *testing.T, repo *JobLeaseRepository, job string) []repositories.JobLease {
	t.Helper()
	rows, err := repo.List(context.Background(), job)
	if err != nil {
		t.Fatalf("list %s: %v", job, err)
	}
	return rows
}

func checkLeaseRules(t *testing.T, db *gorm.DB) {
	ctx := context.Background()
	clock := &leaseClock{at: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
	repo := leaseRepoAt(db, clock)

	t.Run("a held lease refuses a second holder until it lapses", func(t *testing.T) {
		if ok, err := repo.Claim(ctx, claimOf("p1", "host:8080")); err != nil || !ok {
			t.Fatalf("first claim = (%v, %v), want taken", ok, err)
		}
		if ok, err := repo.Claim(ctx, claimOf("p2", "host:8081")); err != nil || ok {
			t.Fatalf("second claim while held = (%v, %v), want refused", ok, err)
		}
		if ok, err := repo.Claim(ctx, claimOf("p1", "host:8080")); err != nil || ok {
			t.Fatalf("the holder claiming again = (%v, %v), want refused: a claim is not re-entrant", ok, err)
		}
		clock.at = clock.at.Add(2 * time.Minute)
		if ok, err := repo.Claim(ctx, claimOf("p2", "host:8081")); err != nil || !ok {
			t.Fatalf("claim after the lease lapsed = (%v, %v), want taken", ok, err)
		}
		if err := repo.Finish(ctx, "category-backfill", "acct-a", "p1", nil); !errors.Is(err, repositories.ErrLeaseLost) {
			t.Fatalf("the lapsed holder recording its run = %v, want ErrLeaseLost", err)
		}
		if err := repo.Finish(ctx, "category-backfill", "acct-a", "p2", nil); err != nil {
			t.Fatalf("finish: %v", err)
		}
	})

	t.Run("a renewed lease does not lapse", func(t *testing.T) {
		c := claimOf("p3", "host:8080")
		c.Key = "acct-r"
		if ok, err := repo.Claim(ctx, c); err != nil || !ok {
			t.Fatalf("claim = (%v, %v)", ok, err)
		}
		clock.at = clock.at.Add(50 * time.Second)
		if held, err := repo.Renew(ctx, c.Job, c.Key, "p3", time.Minute); err != nil || !held {
			t.Fatalf("renew = (%v, %v), want held", held, err)
		}
		clock.at = clock.at.Add(50 * time.Second)
		other := c
		other.Holder = "p4"
		if ok, err := repo.Claim(ctx, other); err != nil || ok {
			t.Fatalf("claim of a renewed lease = (%v, %v), want refused", ok, err)
		}
		if err := repo.Finish(ctx, c.Job, c.Key, "p3", errors.New("bank refused")); err != nil {
			t.Fatalf("finish: %v", err)
		}
		var got repositories.JobLease
		for _, r := range listed(t, repo, c.Job) {
			if r.Key == "acct-r" {
				got = r
			}
		}
		if got.Outcome != repositories.LeaseFailed || got.Error != "bank refused" || got.Runs != 1 || got.FinishedAt == nil {
			t.Fatalf("the failed run's record = %+v, want failed, its error, one run, a finish time", got)
		}
	})

	t.Run("a run finished inside the window is not claimed again; a later window is", func(t *testing.T) {
		c := claimOf("p5", "host:8080")
		c.Key = "acct-w"
		boot := clock.at
		c.NotFinishedSince = boot
		if !claimed(t, repo, c) {
			t.Fatal("first claim of the window refused")
		}
		clock.at = clock.at.Add(time.Second)
		if err := repo.Finish(ctx, c.Job, c.Key, "p5", nil); err != nil {
			t.Fatal(err)
		}
		other := c
		other.Holder = "p6"
		if claimed(t, repo, other) {
			t.Fatal("a second process of the same window ran the work again")
		}
		clock.at = clock.at.Add(time.Hour)
		other.NotFinishedSince = clock.at
		if !claimed(t, repo, other) {
			t.Fatal("the next window's claim was refused")
		}
		if err := repo.Finish(ctx, c.Job, c.Key, "p6", nil); err != nil {
			t.Fatalf("finish: %v", err)
		}
		found := false
		for _, r := range listed(t, repo, c.Job) {
			if r.Key == "acct-w" {
				found = true
				if r.Runs != 2 {
					t.Fatalf("runs = %d, want 2 — one per window", r.Runs)
				}
			}
		}
		if !found {
			t.Fatal("the windowed lease is not in the job record")
		}
	})

	t.Run("a run that failed inside the window does not count as the window's run", func(t *testing.T) {
		c := claimOf("p7", "host:8080")
		c.Key = "acct-f"
		c.NotFinishedSince = clock.at
		if !claimed(t, repo, c) {
			t.Fatal("first claim of the window refused")
		}
		clock.at = clock.at.Add(time.Second)
		if err := repo.Finish(ctx, c.Job, c.Key, "p7", errors.New("the bank refused")); err != nil {
			t.Fatal(err)
		}
		retry := c
		retry.Holder = "p8"
		if !claimed(t, repo, retry) {
			t.Fatal("a failed run of the window kept every other process from retrying it until the next window")
		}
		if err := repo.Finish(ctx, c.Job, c.Key, "p8", nil); err != nil {
			t.Fatal(err)
		}
		third := c
		third.Holder = "p9"
		if claimed(t, repo, third) {
			t.Fatal("the window's work ran again after a run of it succeeded")
		}
	})

	t.Run("a restarted process of the same instance takes back a lease its predecessor stopped renewing", func(t *testing.T) {
		c := repositories.LeaseClaim{Job: "bank-pull", Key: "conn-1", Account: "acct-a", Holder: "dead", Instance: "host:8080", TTL: time.Hour}
		if !claimed(t, repo, c) {
			t.Fatal("claim refused")
		}
		live := repositories.LeaseClaim{Job: "bank-pull", Key: "conn-2", Account: "acct-b", Holder: "live", Instance: "host:8081", TTL: time.Hour}
		if !claimed(t, repo, live) {
			t.Fatal("claim refused")
		}
		// More than two thirds of the TTL with no renewal: a live holder renews
		// every third, so this one has stopped. The lease has not lapsed.
		clock.at = clock.at.Add(41 * time.Minute)
		got, err := repo.ReclaimInstance(ctx, "host:8080", "reborn")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Key != "conn-1" || got[0].Outcome != repositories.LeaseInterrupted || got[0].Holder != "dead" {
			t.Fatalf("reclaimed = %+v, want conn-1 alone, interrupted, naming its holder", got)
		}
		again := c
		again.Holder = "reborn"
		if !claimed(t, repo, again) {
			t.Fatal("the restarted process waited for its predecessor's lease to lapse")
		}
		other := live
		other.Holder = "reborn"
		if claimed(t, repo, other) {
			t.Fatal("the restart took a lease another live instance holds")
		}
	})

	t.Run("a lease its holder still renews is not reclaimed by another process of the instance", func(t *testing.T) {
		c := repositories.LeaseClaim{Job: "bank-pull", Key: "conn-3", Account: "acct-a", Holder: "sibling", Instance: "host:9090", TTL: time.Hour}
		if !claimed(t, repo, c) {
			t.Fatal("claim refused")
		}
		// Claimed long ago, renewed on time ever since.
		for range 4 {
			clock.at = clock.at.Add(20 * time.Minute)
			if held, err := repo.Renew(ctx, c.Job, c.Key, "sibling", time.Hour); err != nil || !held {
				t.Fatalf("renew = (%v, %v)", held, err)
			}
		}
		clock.at = clock.at.Add(39 * time.Minute)
		got, err := repo.ReclaimInstance(ctx, "host:9090", "starting")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("reclaimed = %+v, want nothing: its holder renewed it %s ago", got, 39*time.Minute)
		}
		if held, err := repo.Renew(ctx, c.Job, c.Key, "sibling", time.Hour); err != nil || !held {
			t.Fatalf("the live holder lost its lease to a starting process: renew = (%v, %v)", held, err)
		}
	})

	t.Run("an interrupt is fenced on the holder", func(t *testing.T) {
		c := repositories.LeaseClaim{Job: "bank-pull", Key: "conn-4", Account: "acct-a", Holder: "gone", Instance: "host:7070", TTL: time.Hour}
		if !claimed(t, repo, c) {
			t.Fatal("claim refused")
		}
		if ok, err := repo.InterruptLease(ctx, c.Job, c.Key, "someone-else"); err != nil || ok {
			t.Fatalf("interrupt naming the wrong holder = (%v, %v), want refused", ok, err)
		}
		if ok, err := repo.InterruptLease(ctx, c.Job, c.Key, "gone"); err != nil || !ok {
			t.Fatalf("interrupt = (%v, %v), want taken", ok, err)
		}
		again := c
		again.Holder = "next"
		if !claimed(t, repo, again) {
			t.Fatal("an interrupted lease was not free at once")
		}
	})
}

func TestJobLeaseRepository_Rules(t *testing.T) {
	checkLeaseRules(t, openLeaseSQLite(t))
}

func openLeasePostgres(t *testing.T, name string) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set — the PostgreSQL lease tests are skipped")
	}
	fresh, err := testpg.FreshDatabase(t, dsn, name)
	if err != nil {
		t.Fatal(err)
	}
	db := openPostgresReplica(t, fresh)
	if err := db.AutoMigrate(&models.JobLease{}); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestJobLeaseRepository_Rules_Postgres(t *testing.T) {
	checkLeaseRules(t, openLeasePostgres(t, "job_lease"))
}

// Two processes on one database: every claim is one conditional write, so of
// many racing claimants exactly one takes the lease.
func checkOneOfManyRacingClaimants(t *testing.T, db *gorm.DB) {
	repo := ProvideJobLeaseRepository(db)
	var wg sync.WaitGroup
	var mu sync.Mutex
	taken := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := claimOf(string(rune('a'+i)), "host")
			// A window, so the racing claims carry the Unix-millisecond
			// parameter a boot pass's claim carries.
			c.NotFinishedSince = time.Now()
			ok, err := repo.Claim(context.Background(), c)
			if err != nil {
				t.Errorf("claim %d: %v", i, err)
			}
			if ok {
				mu.Lock()
				taken++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if taken != 1 {
		t.Fatalf("%d claimants took the lease, want exactly 1", taken)
	}
}

func TestJobLeaseRepository_OneOfManyRacingClaimantsTakesTheLease(t *testing.T) {
	checkOneOfManyRacingClaimants(t, openLeaseSQLite(t))
}

func TestJobLeaseRepository_OneOfManyRacingClaimantsTakesTheLease_Postgres(t *testing.T) {
	checkOneOfManyRacingClaimants(t, openLeasePostgres(t, "job_lease_race"))
}

// Finding wm-f6qx9a: a claim that meets a database busy with another
// process's write is "not now", not a failure — the error says so, so the
// runner can try again on its poll loop.
func TestJobLeaseRepository_AClaimOnABusyDatabaseSaysItIsBusy(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "leases.db")
	holder, err := gorm.Open(sqlite.Open(file+"?_pragma=journal_mode(WAL)"), gormConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.AutoMigrate(&models.JobLease{}); err != nil {
		t.Fatal(err)
	}
	// Another process holds the write lock.
	tx := holder.Begin()
	if err := tx.Exec("INSERT INTO job_leases (job, lease_key, outcome) VALUES ('other', 'k', 'running')").Error; err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	claimant, err := gorm.Open(sqlite.Open(file+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(50)"), gormConfig())
	if err != nil {
		t.Fatal(err)
	}
	ok, err := ProvideJobLeaseRepository(claimant).Claim(context.Background(), claimOf("p1", "host:8080"))
	if err == nil {
		t.Fatalf("claim on a locked database = %v with no error, want a busy error", ok)
	}
	if !errors.Is(err, repositories.ErrLeaseBusy) {
		t.Fatalf("claim on a locked database = %v, want it to wrap ErrLeaseBusy", err)
	}
}

func TestJobLeaseRepository_PostgresLockAndSerializationErrorsAreBusy(t *testing.T) {
	for state, want := range map[string]bool{"40001": true, "40P01": true, "55P03": true, "23505": false} {
		if got := leaseBusy(sqlStateError(state)); got != want {
			t.Errorf("SQLSTATE %s busy = %v, want %v", state, got, want)
		}
	}
	if leaseBusy(errors.New("syntax error")) {
		t.Error("a plain error read as busy")
	}
}

type sqlStateError string

func (e sqlStateError) Error() string    { return "pg error " + string(e) }
func (e sqlStateError) SQLState() string { return string(e) }
