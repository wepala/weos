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
	"strings"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
	"go.uber.org/fx"
	"gorm.io/gorm"
)

// ErrNestedWriteTransaction is returned by WriteTransactor.InTransaction when
// the context already carries a transaction.
var ErrNestedWriteTransaction = errors.New(
	"a write transaction cannot begin under a context that already carries one")

// PostgresMaxGroupWrites is the most writes one group holds on PostgreSQL
// (MaxGroupWrites). Each write's event append runs in a savepoint of its own
// — a subtransaction — and PostgreSQL keeps 64 subtransaction ids per session
// in its fast cache; past that the cache overflows and other sessions'
// snapshots slow down. The repositories this package builds open no nested
// transaction, so a write that makes one append makes one subtransaction.
//
// This number comes from reading the code and PostgreSQL's documentation. No
// test run has executed a write group on PostgreSQL.
const PostgresMaxGroupWrites = 64

// WriteTransactor implements repositories.WriteTransactor on the shared
// *gorm.DB: the handle the event store, the repositories and the projection
// manager are all built on.
//
// The transaction is begun with db.Begin on that handle, so on a SQLite file
// it goes through the write gate once (sqlite_write_gate.go) and holds it
// until it ends, and it is begun immediate because the handle's DSN carries
// _txlock=immediate. It is attached to the context with
// subscriptions.ContextWithTx. pericarp's GormEventStore joins an attached
// transaction only when it is a real transaction begun on the store's own
// connection pool; this one is, because core opens its handle without
// PrepareStmt (a PrepareStmt session wraps the pool, and would not be
// joined) and hands the same handle to the event store.
type WriteTransactor struct {
	db *gorm.DB
	// available is canGroupWrites' answer for the store, taken once. Available
	// also reads the pool's limit, each time it is asked.
	available bool
	// reason says why available is what it is, for the boot log.
	reason string
	// maxWrites is the most writes one group should hold, or 0 for no limit.
	maxWrites int
	// notify wakes the in-process background subscribers after a commit. A
	// commit made here bypasses the notifying event store's own wake-up,
	// which fires on each append, before the group is visible. nil when the
	// assembly has no notifier.
	notify func()
}

// NewWriteTransactor builds a WriteTransactor on db, which was opened from
// dsn. notify may be nil.
//
// db MUST be the handle the event store was built on. The transactor cannot
// check that: it never sees the event store. An event store on another handle
// — another connection pool — does not join the group's transaction: each
// append commits by itself, a group that rolls back leaves its events behind,
// and on SQLite the append waits for the group's own write lock. The only
// sign is one warning from the event store about a transaction from a foreign
// pool. Core's fx wiring gives both the one shared handle.
//
// It is available on PostgreSQL, and on a SQLite file that runs in WAL mode.
// It is not available on an in-memory SQLite database or a SQLite file in a
// rollback-journal mode: there a read on another connection can be made to
// wait for the group's own write lock, so a group that reads through the
// ordinary handle could block itself until the busy timeout. Nor is it
// available on a handle opened with PrepareStmt, whose transactions the event
// store does not join (see canGroupWrites).
//
// Nor is it available while db's pool allows one connection (hasPoolOfOne).
// That is not decided here: the pool's limit can be set at any time, so
// Available and Reason read it each time they are asked.
func NewWriteTransactor(db *gorm.DB, dsn string, notify func()) *WriteTransactor {
	available, reason := canGroupWrites(db, dsn)
	t := &WriteTransactor{db: db, available: available, reason: reason, notify: notify}
	if available && config.IsPostgresDSN(dsn) {
		t.maxWrites = PostgresMaxGroupWrites
	}
	return t
}

// canGroupWrites reports whether a group of writes can share one transaction
// on db, and the reason for its answer. It judges what does not change while
// the handle is open; the size of the pool is hasPoolOfOne's.
func canGroupWrites(db *gorm.DB, dsn string) (bool, string) {
	if db == nil {
		return false, "there is no database handle"
	}
	// A transaction begun on a PrepareStmt handle is on a pool wrapper of its
	// own, which the event store does not join: each append would commit by
	// itself, outside the group, and a rolled-back group would leave its
	// events behind. Core does not open its handle that way; a handle that
	// was gets no groups rather than broken ones.
	if db.Config != nil && db.PrepareStmt {
		return false, "the database handle was opened with PrepareStmt, whose transactions the event store does not join"
	}
	if config.IsPostgresDSN(dsn) {
		return true, "PostgreSQL"
	}
	if IsSQLiteMemoryDSN(dsn) {
		return false, "an in-memory SQLite database has no second connection to read on beside the group"
	}
	var mode string
	if err := db.Raw("PRAGMA journal_mode").Scan(&mode).Error; err != nil {
		return false, "the SQLite journal mode could not be read: " + err.Error()
	}
	if !strings.EqualFold(mode, "wal") {
		return false, "the SQLite journal mode is " + mode + ", not wal: a read would wait for the group's own write lock"
	}
	return true, "a SQLite file in WAL mode"
}

// reasonPoolOfOne is why a handle whose pool allows one connection gets no
// groups.
const reasonPoolOfOne = "the database pool allows one connection: a group would hold it, " +
	"and a read through the pool inside the group would wait for it"

// hasPoolOfOne reports whether db's pool allows one open connection, as it is
// set now. A group holds one connection from its Begin to its commit, and the
// writes inside it read through the pool: the resource type lookup of a
// Create is the first. On a pool of one connection that read waits for the
// connection its own group holds, until its context ends, and without end
// under a context that has no deadline. A pool with no limit (0) or with two
// or more has a connection for it. A handle whose pool cannot be read is not
// judged by it.
func hasPoolOfOne(db *gorm.DB) bool {
	if db == nil {
		return false
	}
	sqlDB, err := db.DB()
	if err != nil || sqlDB == nil {
		// The handle is not on a *sql.DB pool, so there is no limit to read:
		// the store's kind alone decides, as it did before the pool was read.
		return false
	}
	return sqlDB.Stats().MaxOpenConnections == 1
}

// Reason says why the transactor is available, or why it is not, as Available
// answers now.
func (t *WriteTransactor) Reason() string {
	if t == nil {
		return "there is no write transactor"
	}
	if t.available && hasPoolOfOne(t.db) {
		return reasonPoolOfOne
	}
	return t.reason
}

// MaxGroupWrites implements repositories.WriteGroupLimiter: PostgresMaxGroupWrites
// on PostgreSQL, and 0 — no limit of the store's own — on SQLite.
func (t *WriteTransactor) MaxGroupWrites() int {
	if t == nil {
		return 0
	}
	return t.maxWrites
}

// Available implements repositories.WriteTransactor. The store's kind was
// judged when the transactor was built; the pool's limit is read on every
// call, so a pool narrowed to one connection later gets no group, and one
// widened again gets them back.
func (t *WriteTransactor) Available() bool {
	return t != nil && t.available && !hasPoolOfOne(t.db)
}

// InTransaction implements repositories.WriteTransactor.
func (t *WriteTransactor) InTransaction(ctx context.Context, fn func(txCtx context.Context) error) error {
	if subscriptions.TxFromContext(ctx) != nil {
		return ErrNestedWriteTransaction
	}
	err := t.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return fn(subscriptions.ContextWithTx(ctx, tx))
	})
	if err == nil && t.notify != nil {
		t.notify()
	}
	return err
}

var (
	_ repositories.WriteTransactor   = (*WriteTransactor)(nil)
	_ repositories.WriteGroupLimiter = (*WriteTransactor)(nil)
)

// WriteTransactorResult is the fx result of ProvideWriteTransactor.
type WriteTransactorResult struct {
	fx.Out
	Transactor repositories.WriteTransactor
}

// ProvideWriteTransactor provides the WriteTransactor for the configured
// database, and logs once whether write batches are available on it and why:
// where they are not, WriteBatch writes one by one and nothing else says so.
// The line is the answer at boot: a pool narrowed to one connection after it
// changes the answer (WriteTransactor.Available) and writes no second line.
// The notifier and the logger are optional: an assembly with no background
// subscriber runtime has no notifier.
func ProvideWriteTransactor(params struct {
	fx.In
	DB       *gorm.DB
	Config   config.Config
	Notifier *subscriptions.InProcessNotifier `optional:"true"`
	Logger   entities.Logger                  `optional:"true"`
}) WriteTransactorResult {
	var notify func()
	if params.Notifier != nil {
		notify = params.Notifier.Notify
	}
	transactor := NewWriteTransactor(params.DB, params.Config.DatabaseDSN, notify)
	logWriteBatchAvailability(context.Background(), transactor, params.Logger)
	return WriteTransactorResult{Transactor: transactor}
}

// logWriteBatchAvailability writes the one boot line that says whether a
// WriteBatch runs in chunked transactions on this database.
func logWriteBatchAvailability(ctx context.Context, t *WriteTransactor, logger entities.Logger) {
	if logger == nil {
		return
	}
	if !t.Available() {
		logger.Info(ctx, "resource write batches are not available: WriteBatch writes one by one",
			"reason", t.Reason())
		return
	}
	logger.Info(ctx, "resource write batches are available: WriteBatch writes in chunked transactions",
		"store", t.Reason(), "maxChunk", t.MaxGroupWrites())
}
