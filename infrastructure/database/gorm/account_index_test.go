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
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wepala/weos/v3/internal/config"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// Finding wm-ws1iks. The account_id index serves the reads an account fences.
// With ACCOUNT_MODE=off nothing reads by account, so a product that embeds
// core and leaves the mode off must not pay for the index at its start.

var accountIndexSchema = []byte(`{"type":"object","properties":{"name":{"type":"string"}}}`)

// statements records every statement a gorm handle executes through Exec.
type statements struct {
	mu  sync.Mutex
	sql []string
}

func (s *statements) watch(t *testing.T, db *gorm.DB) {
	t.Helper()
	if err := db.Callback().Raw().Before("gorm:raw").Register("test:record-sql", func(tx *gorm.DB) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.sql = append(s.sql, tx.Statement.SQL.String())
	}); err != nil {
		t.Fatal(err)
	}
}

func (s *statements) indexDDL() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, q := range s.sql {
		if strings.Contains(q, "INDEX") && strings.Contains(q, "account_id") {
			out = append(out, q)
		}
	}
	return out
}

func accountIndexManager(t *testing.T, mode string) (*projectionManager, *gorm.DB, *statements) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), gormConfig())
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	seen := &statements{}
	seen.watch(t, db)
	return &projectionManager{db: db, logger: &testLogger{}, accountMode: mode}, db, seen
}

func sqliteAccountIndexes(t *testing.T, db *gorm.DB, table string) int64 {
	t.Helper()
	var n int64
	if err := db.Raw("SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?",
		accountIndexName(table)).Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func TestEnsureTable_OffModeBuildsNoAccountIndex(t *testing.T) {
	for _, mode := range []string{config.AccountModeOff, ""} {
		t.Run("mode "+mode, func(t *testing.T) {
			pm, db, seen := accountIndexManager(t, mode)
			if err := pm.EnsureTable(context.Background(), "recipe", accountIndexSchema, nil); err != nil {
				t.Fatal(err)
			}
			if n := sqliteAccountIndexes(t, db, "recipes"); n != 0 {
				t.Fatalf("off mode built %d account index(es), want none", n)
			}
			if ddl := seen.indexDDL(); len(ddl) != 0 {
				t.Fatalf("off mode ran index DDL: %v", ddl)
			}
		})
	}
}

func TestEnsureTable_ATableThatHasTheAccountIndexGetsNoDDL(t *testing.T) {
	for _, mode := range []string{config.AccountModeSingle, config.AccountModeShared} {
		t.Run(mode, func(t *testing.T) {
			pm, db, seen := accountIndexManager(t, mode)
			ctx := context.Background()
			if err := pm.EnsureTable(ctx, "recipe", accountIndexSchema, nil); err != nil {
				t.Fatal(err)
			}
			if n := sqliteAccountIndexes(t, db, "recipes"); n != 1 {
				t.Fatalf("the first pass left %d account index(es), want 1", n)
			}
			first := len(seen.indexDDL())
			if first != 1 {
				t.Fatalf("the first pass ran %d index statements, want 1: %v", first, seen.indexDDL())
			}
			// Every later start finds the index and sends no DDL at all.
			if err := pm.EnsureTable(ctx, "recipe", accountIndexSchema, nil); err != nil {
				t.Fatal(err)
			}
			if again := len(seen.indexDDL()); again != first {
				t.Fatalf("a pass over a table that has the index ran DDL again: %v", seen.indexDDL())
			}
		})
	}
}

// A product that turns the mode on later gets the index at that start.
func TestEnsureTable_TurningTheModeOnBuildsTheIndex(t *testing.T) {
	pm, db, _ := accountIndexManager(t, config.AccountModeOff)
	ctx := context.Background()
	if err := pm.EnsureTable(ctx, "recipe", accountIndexSchema, nil); err != nil {
		t.Fatal(err)
	}
	pm.accountMode = config.AccountModeSingle
	if err := pm.EnsureTable(ctx, "recipe", accountIndexSchema, nil); err != nil {
		t.Fatal(err)
	}
	if n := sqliteAccountIndexes(t, db, "recipes"); n != 1 {
		t.Fatalf("the start after the mode was turned on left %d account index(es), want 1", n)
	}
}

// On PostgreSQL a plain CREATE INDEX locks the table against writes for the
// whole build. The build is CONCURRENTLY there, and a leftover from a build
// that was cut short (an invalid index) is dropped the same way first.
func TestAccountIndexDDL(t *testing.T) {
	cases := []struct {
		name, dialect string
		state         accountIndexState
		want          []string
	}{
		{"sqlite, no index", "sqlite", accountIndexMissing,
			[]string{"CREATE INDEX IF NOT EXISTS idx_recipes_account_id ON recipes (account_id)"}},
		{"postgres, no index", "postgres", accountIndexMissing,
			[]string{"CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_recipes_account_id ON recipes (account_id)"}},
		{"postgres, a build that was cut short", "postgres", accountIndexInvalid, []string{
			"DROP INDEX CONCURRENTLY IF EXISTS idx_recipes_account_id",
			"CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_recipes_account_id ON recipes (account_id)",
		}},
		{"an index that is there", "postgres", accountIndexValid, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := accountIndexDDL(tc.dialect, "recipes", "idx_recipes_account_id", tc.state)
			if strings.Join(got, ";") != strings.Join(tc.want, ";") {
				t.Fatalf("DDL = %q, want %q", got, tc.want)
			}
		})
	}
}

// buildLog keeps what a background build logged, for a failed test to show.
type buildLog struct {
	testLogger
	mu    sync.Mutex
	lines []string
}

func (l *buildLog) add(level, msg string, kv []any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprint(level, " ", msg, " ", kv))
}
func (l *buildLog) Info(_ context.Context, msg string, kv ...any)  { l.add("info", msg, kv) }
func (l *buildLog) Error(_ context.Context, msg string, kv ...any) { l.add("error", msg, kv) }
func (l *buildLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// The PostgreSQL path, against a real server. Set TEST_POSTGRES_DSN to run it.
func TestEnsureTable_AccountIndexOnPostgres(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set — the PostgreSQL account index path is skipped")
	}
	db := openPostgresReplica(t, dsn)
	ctx := context.Background()
	slug := fmt.Sprintf("acctidx%d", time.Now().UnixNano())
	table := slugToTableName(slug)
	index := accountIndexName(table)
	t.Cleanup(func() { _ = db.Exec(fmt.Sprintf(`DROP TABLE IF EXISTS %q`, table)).Error })

	state := func(pm *projectionManager) accountIndexState {
		t.Helper()
		s, err := pm.accountIndexState(ctx, index)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	off := &projectionManager{db: db, logger: &testLogger{}, accountMode: config.AccountModeOff}
	if err := off.EnsureTable(ctx, slug, accountIndexSchema, nil); err != nil {
		t.Fatal(err)
	}
	off.indexBuilds.Wait()
	if got := state(off); got != accountIndexMissing {
		t.Fatalf("off mode: index state = %v, want missing", got)
	}

	// A build that was cut short leaves an invalid index of the same name.
	// Make one: a UNIQUE build over two rows with the same account fails and
	// leaves its index behind, invalid.
	for _, id := range []string{"a", "b"} {
		if err := db.Exec(fmt.Sprintf(
			`INSERT INTO %q (id, type_slug, account_id) VALUES (?, ?, 'acct-harbor')`, table), id, slug).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Exec(fmt.Sprintf(`CREATE UNIQUE INDEX CONCURRENTLY %s ON %s (account_id)`, index, table)).Error; err == nil {
		t.Fatal("the UNIQUE build over duplicate accounts did not fail; the test has no invalid index to start from")
	}
	log := &buildLog{}
	shared := &projectionManager{db: db, logger: log, accountMode: config.AccountModeShared}
	if got := state(shared); got != accountIndexInvalid {
		t.Fatalf("before the start: index state = %v, want invalid", got)
	}

	// A writer holds an open transaction on the table through the start. A
	// plain CREATE INDEX would wait for it; EnsureTable must return at once.
	tx := db.Begin()
	if err := tx.Exec(fmt.Sprintf(
		`INSERT INTO %q (id, type_slug, account_id) VALUES ('c', ?, 'acct-harbor')`, table), slug).Error; err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- shared.EnsureTable(ctx, slug, accountIndexSchema, nil) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("EnsureTable waited behind an open write on the table")
	}
	// A second writer is not blocked while the build is under way. Behind a
	// plain CREATE INDEX it would wait for the open transaction above.
	writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.WithContext(writeCtx).Exec(fmt.Sprintf(
		`INSERT INTO %q (id, type_slug, account_id) VALUES ('d', ?, 'acct-harbor')`, table), slug).Error; err != nil {
		t.Fatalf("a write was refused while the index was being built: %v", err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	shared.indexBuilds.Wait()
	if got := state(shared); got != accountIndexValid {
		t.Fatalf("after the build: index state = %v, want valid\n%s", got, log)
	}
	var unique bool
	if err := db.Raw(`SELECT i.indisunique FROM pg_class c JOIN pg_index i ON i.indexrelid = c.oid WHERE c.relname = ?`,
		index).Scan(&unique).Error; err != nil {
		t.Fatal(err)
	}
	if unique {
		t.Fatal("the invalid UNIQUE leftover was kept; it was not dropped and rebuilt")
	}
	if !strings.Contains(log.String(), "info built the account index") || strings.Contains(log.String(), "error ") {
		t.Fatalf("the build did not log its end, or logged an error:\n%s", log)
	}

	// The next start finds the index and builds nothing.
	if err := shared.EnsureTable(ctx, slug, accountIndexSchema, nil); err != nil {
		t.Fatal(err)
	}
	shared.indexBuilds.Wait()
	if n := strings.Count(log.String(), "building the account index"); n != 1 {
		t.Fatalf("the index was built %d times over two starts, want once:\n%s", n, log)
	}
}

// Copilot 4898122404: the build held one pooled connection and read the
// catalog again through the pool. A pool of one connection then waited
// forever for its own connection, and every later build waited behind it.
// The recheck runs on the connection the build holds.
func TestEnsureTable_AccountIndexBuildsOnAPoolOfOneConnection(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set — the PostgreSQL account index path is skipped")
	}
	db := openPostgresReplica(t, dsn)
	ctx := context.Background()
	slug := fmt.Sprintf("acctidxone%d", time.Now().UnixNano())
	table := slugToTableName(slug)
	t.Cleanup(func() { _ = db.Exec(fmt.Sprintf(`DROP TABLE IF EXISTS %q`, table)).Error })

	off := &projectionManager{db: db, logger: &testLogger{}, accountMode: config.AccountModeOff}
	if err := off.EnsureTable(ctx, slug, accountIndexSchema, nil); err != nil {
		t.Fatal(err)
	}
	// The manager under test gets a pool of its own, of one connection, so a
	// build stuck on it does not also hold the cleanup above.
	one := openPostgresReplica(t, dsn)
	oneDB, err := one.DB()
	if err != nil {
		t.Fatal(err)
	}
	oneDB.SetMaxOpenConns(1)

	log := &buildLog{}
	shared := &projectionManager{db: one, logger: log, accountMode: config.AccountModeShared}
	if err := shared.EnsureTable(ctx, slug, accountIndexSchema, nil); err != nil {
		t.Fatal(err)
	}
	built := make(chan struct{})
	go func() { shared.indexBuilds.Wait(); close(built) }()
	select {
	case <-built:
	case <-time.After(15 * time.Second):
		t.Fatalf("the build on a pool of one connection did not finish:\n%s", log)
	}
	check := &projectionManager{db: db, logger: &testLogger{}, accountMode: config.AccountModeShared}
	state, err := check.accountIndexState(ctx, accountIndexName(table))
	if err != nil {
		t.Fatal(err)
	}
	if state != accountIndexValid {
		t.Fatalf("after the build: index state = %v, want valid\n%s", state, log)
	}
}
