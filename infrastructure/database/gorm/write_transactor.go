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
	db        *gorm.DB
	available bool
	// notify wakes the in-process background subscribers after a commit. A
	// commit made here bypasses the notifying event store's own wake-up,
	// which fires on each append, before the group is visible. nil when the
	// assembly has no notifier.
	notify func()
}

// NewWriteTransactor builds a WriteTransactor on db, which was opened from
// dsn. notify may be nil.
//
// It is available on PostgreSQL, and on a SQLite file that runs in WAL mode.
// It is not available on an in-memory SQLite database or a SQLite file in a
// rollback-journal mode: there a read on another connection can be made to
// wait for the group's own write lock, so a group that reads through the
// ordinary handle could block itself until the busy timeout. Nor is it
// available on a handle opened with PrepareStmt, whose transactions the event
// store does not join (see canGroupWrites).
func NewWriteTransactor(db *gorm.DB, dsn string, notify func()) *WriteTransactor {
	return &WriteTransactor{db: db, available: canGroupWrites(db, dsn), notify: notify}
}

func canGroupWrites(db *gorm.DB, dsn string) bool {
	if db == nil {
		return false
	}
	// A transaction begun on a PrepareStmt handle is on a pool wrapper of its
	// own, which the event store does not join: each append would commit by
	// itself, outside the group, and a rolled-back group would leave its
	// events behind. Core does not open its handle that way; a handle that
	// was gets no groups rather than broken ones.
	if db.Config != nil && db.PrepareStmt {
		return false
	}
	if config.IsPostgresDSN(dsn) {
		return true
	}
	if IsSQLiteMemoryDSN(dsn) {
		return false
	}
	var mode string
	if err := db.Raw("PRAGMA journal_mode").Scan(&mode).Error; err != nil {
		return false
	}
	return strings.EqualFold(mode, "wal")
}

// Available implements repositories.WriteTransactor.
func (t *WriteTransactor) Available() bool { return t != nil && t.available }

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

var _ repositories.WriteTransactor = (*WriteTransactor)(nil)

// WriteTransactorResult is the fx result of ProvideWriteTransactor.
type WriteTransactorResult struct {
	fx.Out
	Transactor repositories.WriteTransactor
}

// ProvideWriteTransactor provides the WriteTransactor for the configured
// database. The notifier is optional: an assembly with no background
// subscriber runtime has none.
func ProvideWriteTransactor(params struct {
	fx.In
	DB       *gorm.DB
	Config   config.Config
	Notifier *subscriptions.InProcessNotifier `optional:"true"`
}) WriteTransactorResult {
	var notify func()
	if params.Notifier != nil {
		notify = params.Notifier.Notify
	}
	return WriteTransactorResult{
		Transactor: NewWriteTransactor(params.DB, params.Config.DatabaseDSN, notify),
	}
}
