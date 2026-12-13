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
		rows, _ := repo.List(ctx, c.Job)
		var got repositories.JobLease
		for _, r := range rows {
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
		if ok, _ := repo.Claim(ctx, c); !ok {
			t.Fatal("first claim of the window refused")
		}
		clock.at = clock.at.Add(time.Second)
		if err := repo.Finish(ctx, c.Job, c.Key, "p5", nil); err != nil {
			t.Fatal(err)
		}
		other := c
		other.Holder = "p6"
		if ok, _ := repo.Claim(ctx, other); ok {
			t.Fatal("a second process of the same window ran the work again")
		}
		clock.at = clock.at.Add(time.Hour)
		other.NotFinishedSince = clock.at
		if ok, _ := repo.Claim(ctx, other); !ok {
			t.Fatal("the next window's claim was refused")
		}
		_ = repo.Finish(ctx, c.Job, c.Key, "p6", nil)
		rows, _ := repo.List(ctx, c.Job)
		for _, r := range rows {
			if r.Key == "acct-w" && r.Runs != 2 {
				t.Fatalf("runs = %d, want 2 — one per window", r.Runs)
			}
		}
	})

	t.Run("a restarted process of the same instance takes back its predecessor's lease", func(t *testing.T) {
		c := repositories.LeaseClaim{Job: "bank-pull", Key: "conn-1", Account: "acct-a", Holder: "dead", Instance: "host:8080", TTL: time.Hour}
		if ok, _ := repo.Claim(ctx, c); !ok {
			t.Fatal("claim refused")
		}
		live := repositories.LeaseClaim{Job: "bank-pull", Key: "conn-2", Account: "acct-b", Holder: "live", Instance: "host:8081", TTL: time.Hour}
		if ok, _ := repo.Claim(ctx, live); !ok {
			t.Fatal("claim refused")
		}
		got, err := repo.ReclaimInstance(ctx, "host:8080", "reborn")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Key != "conn-1" || got[0].Outcome != repositories.LeaseInterrupted {
			t.Fatalf("reclaimed = %+v, want conn-1 alone, interrupted", got)
		}
		again := c
		again.Holder = "reborn"
		if ok, _ := repo.Claim(ctx, again); !ok {
			t.Fatal("the restarted process waited for its predecessor's lease to lapse")
		}
		other := live
		other.Holder = "reborn"
		if ok, _ := repo.Claim(ctx, other); ok {
			t.Fatal("the restart took a lease another live instance holds")
		}
	})
}

func TestJobLeaseRepository_Rules(t *testing.T) {
	checkLeaseRules(t, openLeaseSQLite(t))
}

func TestJobLeaseRepository_Rules_Postgres(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set — the PostgreSQL lease rules are skipped")
	}
	fresh, err := testpg.FreshDatabase(t, dsn, "job_lease")
	if err != nil {
		t.Fatal(err)
	}
	db := openPostgresReplica(t, fresh)
	if err := db.AutoMigrate(&models.JobLease{}); err != nil {
		t.Fatal(err)
	}
	checkLeaseRules(t, db)
}

// Two processes on one database: every claim is one conditional write, so of
// many racing claimants exactly one takes the lease.
func TestJobLeaseRepository_OneOfManyRacingClaimantsTakesTheLease(t *testing.T) {
	db := openLeaseSQLite(t)
	repo := ProvideJobLeaseRepository(db)
	var wg sync.WaitGroup
	var mu sync.Mutex
	taken := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := claimOf(string(rune('a'+i)), "host")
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
