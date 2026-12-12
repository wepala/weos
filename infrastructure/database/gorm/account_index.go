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
	"database/sql"
	"fmt"
	"time"

	"github.com/wepala/weos/v3/internal/config"

	"gorm.io/gorm"
)

// The account_id index of a projection table.
//
// Every read an account fences filters on account_id, so outside
// ACCOUNT_MODE=off a table without the index is scanned whole on every list.
// With the mode off nothing reads by account, and a product that embeds core
// and leaves the mode off pays nothing for the index: no DDL, no lookup.
//
// A table that has the index gets no DDL. One catalog lookup per table finds
// that out, so a start after the first sends no CREATE INDEX at all.
//
// On PostgreSQL a plain CREATE INDEX holds a lock that blocks every write to
// the table for the whole build, which during a rolling deploy stops the
// instances still serving. The build there is CONCURRENTLY, which blocks no
// write, and it runs in the background so that a start does not wait for a
// large table: a start that a health check kills part-way through a build
// would leave an invalid index and begin again from nothing at every start.
// One build runs at a time. An advisory lock keeps two instances that start
// together from building the same index twice, and an invalid index left by a
// build that was cut short is dropped and rebuilt.

// accountIndexState is what the catalog says about a table's account index.
type accountIndexState int

const (
	accountIndexMissing accountIndexState = iota
	accountIndexValid
	// accountIndexInvalid is PostgreSQL's leftover of a concurrent build that
	// did not finish. The planner never uses it, and it still costs every
	// write.
	accountIndexInvalid
)

func (s accountIndexState) String() string {
	switch s {
	case accountIndexValid:
		return "valid"
	case accountIndexInvalid:
		return "invalid"
	default:
		return "missing"
	}
}

// accountIndexLockPrefix namespaces the advisory lock of a build, so it never
// shares a lock id with another use of advisory locks. The server hashes the
// key (hashtext), so it holds no NUL byte: PostgreSQL text cannot carry one.
const accountIndexLockPrefix = "weos.account-index:"

// ensureAccountIndex gives tableName its account_id index when the instance
// reads by account and the table has none. On PostgreSQL it returns before
// the index is built; indexBuilds tracks the build.
func (pm *projectionManager) ensureAccountIndex(ctx context.Context, tableName string) error {
	if pm.accountMode == "" || pm.accountMode == config.AccountModeOff {
		return nil
	}
	index := accountIndexName(tableName)
	state, err := pm.accountIndexState(ctx, index)
	if err != nil {
		return err
	}
	if state == accountIndexValid {
		return nil
	}
	if pm.db.Name() == "postgres" {
		pm.indexBuilds.Add(1)
		go func() {
			defer pm.indexBuilds.Done()
			pm.buildAccountIndexOnPostgres(context.WithoutCancel(ctx), tableName, index)
		}()
		return nil
	}
	for _, ddl := range accountIndexDDL(pm.db.Name(), tableName, index, state) {
		if err := pm.db.WithContext(ctx).Exec(ddl).Error; err != nil {
			return err
		}
	}
	return nil
}

// accountIndexState reads the state of the index named index, through the
// pool.
func (pm *projectionManager) accountIndexState(ctx context.Context, index string) (accountIndexState, error) {
	return accountIndexStateOn(pm.db.WithContext(ctx), index)
}

// onConn returns a handle on pm.db whose every statement runs on conn, a
// connection already taken from the pool.
func (pm *projectionManager) onConn(ctx context.Context, conn *sql.Conn) *gorm.DB {
	db := pm.db.Session(&gorm.Session{NewDB: true, Context: ctx})
	db.Statement.ConnPool = conn
	return db
}

// accountIndexStateOn reads the state of the index named index through db.
func accountIndexStateOn(db *gorm.DB, index string) (accountIndexState, error) {
	switch db.Name() {
	case "postgres":
		var valid []bool
		if err := db.Raw(`SELECT i.indisvalid FROM pg_class c
			JOIN pg_index i ON i.indexrelid = c.oid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relname = ? AND n.nspname = current_schema()`, index).Scan(&valid).Error; err != nil {
			return accountIndexMissing, fmt.Errorf("look up the index %s: %w", index, err)
		}
		switch {
		case len(valid) == 0:
			return accountIndexMissing, nil
		case valid[0]:
			return accountIndexValid, nil
		default:
			return accountIndexInvalid, nil
		}
	default:
		var n int64
		if err := db.Raw("SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?",
			index).Scan(&n).Error; err != nil {
			return accountIndexMissing, fmt.Errorf("look up the index %s: %w", index, err)
		}
		if n > 0 {
			return accountIndexValid, nil
		}
		return accountIndexMissing, nil
	}
}

// accountIndexDDL is the statements that take a table's account index from
// state to valid, in order. None for an index that is there.
func accountIndexDDL(dialect, tableName, index string, state accountIndexState) []string {
	if state == accountIndexValid {
		return nil
	}
	if dialect != "postgres" {
		return []string{fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s (account_id)", index, tableName)}
	}
	var ddl []string
	if state == accountIndexInvalid {
		ddl = append(ddl, fmt.Sprintf("DROP INDEX CONCURRENTLY IF EXISTS %s", index))
	}
	return append(ddl, fmt.Sprintf("CREATE INDEX CONCURRENTLY IF NOT EXISTS %s ON %s (account_id)", index, tableName))
}

// buildAccountIndexOnPostgres builds one table's account index without
// blocking a write. It holds one pooled connection for the build: CREATE
// INDEX CONCURRENTLY cannot run in a transaction, and the advisory lock that
// keeps a second instance from building the same index is the session's.
//
// A failure is logged and not returned: nobody waits for the build. The table
// serves every read without the index, slower, and the next start tries
// again.
func (pm *projectionManager) buildAccountIndexOnPostgres(ctx context.Context, tableName, index string) {
	pm.indexBuildMu.Lock()
	defer pm.indexBuildMu.Unlock()

	fail := func(step string, err error) {
		pm.logger.Error(ctx, "the account index was not built; reads by account scan the table until the next start builds it",
			"table", tableName, "index", index, "step", step, "error", err)
	}
	sqlDB, err := pm.db.DB()
	if err != nil {
		fail("get the pool", err)
		return
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		fail("get a connection", err)
		return
	}
	defer func() { _ = conn.Close() }()

	var locked bool
	lockKey := accountIndexLockPrefix + index
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(hashtext($1))", lockKey).Scan(&locked); err != nil {
		fail("take the build lock", err)
		return
	}
	if !locked {
		pm.logger.Info(ctx, "another instance is building the account index", "table", tableName, "index", index)
		return
	}
	defer func() {
		// Best-effort: closing the session releases the lock too.
		_, _ = conn.ExecContext(ctx, "SELECT pg_advisory_unlock(hashtext($1))", lockKey)
	}()

	// Read the state again under the lock: another instance may have built
	// the index between the first lookup and the lock. It is read on the
	// connection the build holds, never through the pool: a pool of one
	// connection would wait forever for the connection this build holds, and
	// every later build waits behind indexBuildMu.
	state, err := accountIndexStateOn(pm.onConn(ctx, conn), index)
	if err != nil {
		fail("look up the index", err)
		return
	}
	if state == accountIndexValid {
		return
	}
	started := time.Now()
	pm.logger.Info(ctx, "building the account index in the background; writes to the table are not blocked",
		"table", tableName, "index", index, "found", state.String())
	for _, ddl := range accountIndexDDL("postgres", tableName, index, state) {
		if _, err := conn.ExecContext(ctx, ddl); err != nil {
			fail(ddl, err)
			return
		}
	}
	pm.logger.Info(ctx, "built the account index",
		"table", tableName, "index", index, "elapsed", time.Since(started).Round(time.Millisecond).String())
}
