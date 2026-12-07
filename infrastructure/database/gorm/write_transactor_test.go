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
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/infrastructure/models"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/infrastructure"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
	"go.uber.org/fx"
	"gorm.io/gorm"
)

// These tests cover the WriteTransactor (wm-l8jtn8): the one store
// transaction a resource write batch chunk runs in. They use the real gated
// dialector on a file database — the handle the server opens.

type transactorTestEnv struct {
	db      *gorm.DB
	dsn     string
	store   *infrastructure.GormEventStore
	triples *TripleRepository
}

func newTransactorTestEnv(t *testing.T) *transactorTestEnv {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "transactor_test.db")
	db, err := gorm.Open(DialectorForDSN(dsn), gormConfig())
	if err != nil {
		t.Fatalf("open gated db: %v", err)
	}
	if err := db.AutoMigrate(&gateTestRow{}, &models.Triple{}); err != nil {
		t.Fatalf("auto-migrate: %v", err)
	}
	store, err := infrastructure.NewGormEventStore(db)
	if err != nil {
		t.Fatalf("event store: %v", err)
	}
	return &transactorTestEnv{db: db, dsn: dsn, store: store, triples: &TripleRepository{db: db}}
}

func testEvent(aggregate string) domain.EventEnvelope[any] {
	return domain.EventEnvelope[any]{
		ID: "evt-" + aggregate, AggregateID: aggregate, EventType: "Thing.Happened",
		Payload: map[string]any{"n": 1}, Created: time.Now().UTC(), SequenceNo: 1,
	}
}

// groupWrites makes one write of each kind a chunk makes under txCtx: an
// event append, a triple, and a row through the attached transaction.
func (e *transactorTestEnv) groupWrites(txCtx context.Context, aggregate string) error {
	if err := e.store.Append(txCtx, aggregate, 0, testEvent(aggregate)); err != nil {
		return err
	}
	if err := e.triples.SaveTriple(txCtx, aggregate, "relatesTo", "urn:thing:other"); err != nil {
		return err
	}
	return subscriptions.TxFromContext(txCtx).WithContext(txCtx).Create(&gateTestRow{Name: aggregate}).Error
}

func (e *transactorTestEnv) counts(t *testing.T, aggregate string) (events, triples, rows int) {
	t.Helper()
	ctx := context.Background()
	stored, err := e.store.GetEvents(ctx, aggregate)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	found, err := e.triples.FindBySubject(ctx, aggregate)
	if err != nil {
		t.Fatalf("read triples: %v", err)
	}
	var n int64
	if err := e.db.Model(&gateTestRow{}).Where("name = ?", aggregate).Count(&n).Error; err != nil {
		t.Fatalf("count rows: %v", err)
	}
	return len(stored), len(found), int(n)
}

// TestWriteTransactor_GroupCommitsOrRollsBackWhole: the event store's append
// and the triple repository's write JOIN the transaction the transactor
// attaches — they are invisible to other connections while it is open, all
// there after a commit, and all gone after an error. pericarp joins only a
// real transaction begun on the store's own pool, so this also proves core's
// handle (no PrepareStmt, the gated pool) is one it joins.
func TestWriteTransactor_GroupCommitsOrRollsBackWhole(t *testing.T) {
	e := newTransactorTestEnv(t)
	tr := NewWriteTransactor(e.db, e.dsn, nil)
	ctx := context.Background()

	err := tr.InTransaction(ctx, func(txCtx context.Context) error {
		if err := e.groupWrites(txCtx, "urn:thing:kept"); err != nil {
			return err
		}
		if ev, tri, rows := e.counts(t, "urn:thing:kept"); ev+tri+rows != 0 {
			t.Errorf("an open group is visible outside it: %d events, %d triples, %d rows", ev, tri, rows)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("InTransaction: %v", err)
	}
	if ev, tri, rows := e.counts(t, "urn:thing:kept"); ev != 1 || tri != 1 || rows != 1 {
		t.Errorf("after the commit: %d events, %d triples, %d rows; want 1 of each", ev, tri, rows)
	}

	boom := errors.New("the group fails after its writes")
	err = tr.InTransaction(ctx, func(txCtx context.Context) error {
		if err := e.groupWrites(txCtx, "urn:thing:dropped"); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("InTransaction error = %v, want the group's own", err)
	}
	if ev, tri, rows := e.counts(t, "urn:thing:dropped"); ev+tri+rows != 0 {
		t.Errorf("after the rollback: %d events, %d triples, %d rows; want none", ev, tri, rows)
	}
}

// TestWriteTransactor_TakesTheWriteGateOnceAndHoldsIt: a group of several
// writes begins ONE gated transaction, and another gated writer waits until
// the group ends instead of failing with "database is locked".
func TestWriteTransactor_TakesTheWriteGateOnceAndHoldsIt(t *testing.T) {
	e := newTransactorTestEnv(t)
	tr := NewWriteTransactor(e.db, e.dsn, nil)

	var begins atomic.Int64
	SetBusyRetryObserver(func(_ int, err error) {
		if err == nil {
			begins.Add(1)
		}
	})
	defer SetBusyRetryObserver(nil)

	other := make(chan error, 1)
	err := tr.InTransaction(context.Background(), func(txCtx context.Context) error {
		for _, aggregate := range []string{"urn:thing:a", "urn:thing:b", "urn:thing:c"} {
			if err := e.groupWrites(txCtx, aggregate); err != nil {
				return err
			}
		}
		if got := begins.Load(); got != 1 {
			t.Errorf("gated transactions begun by a group of nine writes = %d, want 1", got)
		}
		go func() { other <- e.db.Create(&gateTestRow{Name: "other writer"}).Error }()
		select {
		case err := <-other:
			t.Errorf("another writer finished while the group held the gate (err=%v)", err)
		case <-time.After(200 * time.Millisecond): // queued, as it must be
		}
		return nil
	})
	if err != nil {
		t.Fatalf("InTransaction: %v", err)
	}
	select {
	case err := <-other:
		if err != nil {
			t.Errorf("the queued writer failed once the group ended: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the queued writer never ran after the group ended")
	}
}

// TestWriteTransactor_PanicRollsBackAndReleasesTheGate: a panic inside the
// group leaves nothing written and does not wedge the next writer.
func TestWriteTransactor_PanicRollsBackAndReleasesTheGate(t *testing.T) {
	e := newTransactorTestEnv(t)
	tr := NewWriteTransactor(e.db, e.dsn, nil)

	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic did not reach the caller")
			}
		}()
		err := tr.InTransaction(context.Background(), func(txCtx context.Context) error {
			if err := e.groupWrites(txCtx, "urn:thing:panicked"); err != nil {
				return err
			}
			panic("the group panics")
		})
		// Reached only when the group returned instead of panicking: its
		// setup writes failed, or the panic was swallowed.
		t.Errorf("InTransaction returned (err %v) instead of re-raising the panic", err)
	}()
	if ev, tri, rows := e.counts(t, "urn:thing:panicked"); ev+tri+rows != 0 {
		t.Errorf("after the panic: %d events, %d triples, %d rows; want none", ev, tri, rows)
	}
	done := make(chan error, 1)
	go func() { done <- e.db.Create(&gateTestRow{Name: "after the panic"}).Error }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("a write after the panic failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a write after the panic never ran: the gate was not released")
	}
}

// TestWriteTransactor_RefusesANestedGroup: a context that already carries a
// transaction gets an error, not a second transaction that would wait for the
// first one's lock.
func TestWriteTransactor_RefusesANestedGroup(t *testing.T) {
	e := newTransactorTestEnv(t)
	tr := NewWriteTransactor(e.db, e.dsn, nil)
	ran := false
	err := tr.InTransaction(context.Background(), func(txCtx context.Context) error {
		return tr.InTransaction(txCtx, func(context.Context) error {
			ran = true
			return nil
		})
	})
	if !errors.Is(err, ErrNestedWriteTransaction) {
		t.Errorf("nested InTransaction error = %v, want ErrNestedWriteTransaction", err)
	}
	if ran {
		t.Error("the nested group ran")
	}
}

// TestWriteTransactor_WakesSubscribersAfterACommitOnly: the notifier runs
// once when a group commits and not when it rolls back.
func TestWriteTransactor_WakesSubscribersAfterACommitOnly(t *testing.T) {
	e := newTransactorTestEnv(t)
	var woken atomic.Int64
	tr := NewWriteTransactor(e.db, e.dsn, func() { woken.Add(1) })
	ctx := context.Background()

	if err := tr.InTransaction(ctx, func(txCtx context.Context) error {
		if woken.Load() != 0 {
			t.Error("subscribers were woken before the commit")
		}
		return e.groupWrites(txCtx, "urn:thing:woken")
	}); err != nil {
		t.Fatalf("InTransaction: %v", err)
	}
	if got := woken.Load(); got != 1 {
		t.Errorf("wake-ups after a commit = %d, want 1", got)
	}
	errRolledBack := errors.New("rolled back")
	if err := tr.InTransaction(ctx, func(context.Context) error { return errRolledBack }); !errors.Is(err, errRolledBack) {
		t.Fatalf("InTransaction of a failing group = %v, want the group's error", err)
	}
	if got := woken.Load(); got != 1 {
		t.Errorf("wake-ups after a rollback = %d, want still 1", got)
	}
}

// TestWriteTransactor_Availability: available on a SQLite file in WAL mode;
// not on an in-memory database, and not on a file in a rollback-journal mode,
// where a read on another connection can wait for the group's own lock; and
// not while the pool allows one connection, which the group itself would hold.
func TestWriteTransactor_Availability(t *testing.T) {
	open := func(t *testing.T, dsn string) *gorm.DB {
		t.Helper()
		db, err := gorm.Open(DialectorForDSN(dsn), gormConfig())
		if err != nil {
			t.Fatalf("open %q: %v", dsn, err)
		}
		return db
	}
	wal := filepath.Join(t.TempDir(), "wal.db")
	rollback := filepath.Join(t.TempDir(), "rollback.db") + "?_pragma=journal_mode(DELETE)"
	cases := []struct {
		name, dsn string
		want      bool
		// reason is a part of the reason the transactor gives for its answer.
		reason string
	}{
		{"a WAL file", wal, true, "WAL mode"},
		{"a rollback-journal file", rollback, false, "journal mode is delete"},
		{"an in-memory database", ":memory:", false, "in-memory"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewWriteTransactor(open(t, tc.dsn), tc.dsn, nil)
			if got := tr.Available(); got != tc.want {
				t.Errorf("Available() = %v, want %v", got, tc.want)
			}
			if !strings.Contains(tr.Reason(), tc.reason) {
				t.Errorf("Reason() = %q, want it to say %q", tr.Reason(), tc.reason)
			}
			if got := tr.MaxGroupWrites(); got != 0 {
				t.Errorf("MaxGroupWrites() = %d on SQLite, want 0: no limit of the store's own", got)
			}
		})
	}
	// pericarp does not join a transaction begun on a PrepareStmt handle:
	// each append would commit on its own, outside the group. Core opens its
	// handle without it (gormConfig); a handle that has it gets no groups.
	t.Run("core's handle is opened without PrepareStmt", func(t *testing.T) {
		if gormConfig().PrepareStmt {
			t.Fatal("gormConfig() turns PrepareStmt on: the event store would not join a write group")
		}
	})
	t.Run("a handle opened with PrepareStmt", func(t *testing.T) {
		dsn := filepath.Join(t.TempDir(), "prepared.db")
		cfg := gormConfig()
		cfg.PrepareStmt = true
		db, err := gorm.Open(DialectorForDSN(dsn), cfg)
		if err != nil {
			t.Fatalf("open %q: %v", dsn, err)
		}
		tr := NewWriteTransactor(db, dsn, nil)
		if tr.Available() {
			t.Error("Available() = true on a PrepareStmt handle, want false")
		}
		if !strings.Contains(tr.Reason(), "PrepareStmt") {
			t.Errorf("Reason() = %q, want it to name PrepareStmt", tr.Reason())
		}
	})
	// A group holds one connection, and the writes inside it read through the
	// pool. The pool's limit can be set at any time, so it is read each time
	// the transactor is asked, not once when it is built.
	t.Run("a pool of one connection", func(t *testing.T) {
		dsn := filepath.Join(t.TempDir(), "one_connection.db")
		db := open(t, dsn)
		pool, err := db.DB()
		if err != nil {
			t.Fatalf("get the pool: %v", err)
		}
		expect := func(t *testing.T, tr *WriteTransactor, want bool, reason string) {
			t.Helper()
			if got := tr.Available(); got != want {
				t.Errorf("Available() = %v, want %v", got, want)
			}
			if !strings.Contains(tr.Reason(), reason) {
				t.Errorf("Reason() = %q, want it to say %q", tr.Reason(), reason)
			}
		}
		pool.SetMaxOpenConns(1)
		built := NewWriteTransactor(db, dsn, nil)
		expect(t, built, false, "one connection")
		pool.SetMaxOpenConns(2)
		expect(t, built, true, "WAL mode")
		pool.SetMaxOpenConns(1)
		expect(t, built, false, "one connection")
		pool.SetMaxOpenConns(0) // no limit
		expect(t, built, true, "WAL mode")

		// A store that cannot group for another reason keeps that reason: the
		// size of its pool is not what stops it.
		memory := open(t, ":memory:")
		memoryPool, err := memory.DB()
		if err != nil {
			t.Fatalf("get the in-memory pool: %v", err)
		}
		memoryPool.SetMaxOpenConns(1)
		expect(t, NewWriteTransactor(memory, ":memory:", nil), false, "in-memory")
	})
	if (*WriteTransactor)(nil).Available() {
		t.Error("a nil transactor reports itself available")
	}
	if NewWriteTransactor(nil, wal, nil).Available() {
		t.Error("a transactor with no database reports itself available")
	}
}

// TestTripleRepository_WritesOutsideATransactionAreUnchanged: with no
// transaction on the context a triple write commits on its own, as before.
func TestTripleRepository_WritesOutsideATransactionAreUnchanged(t *testing.T) {
	e := newTransactorTestEnv(t)
	ctx := context.Background()
	if err := e.triples.SaveTriple(ctx, "urn:thing:s", "p", "urn:thing:o"); err != nil {
		t.Fatalf("SaveTriple: %v", err)
	}
	if err := e.triples.SaveTriple(ctx, "urn:thing:s", "p", "urn:thing:o"); err != nil {
		t.Fatalf("SaveTriple again (idempotent): %v", err)
	}
	if _, tri, _ := e.counts(t, "urn:thing:s"); tri != 1 {
		t.Errorf("%d triples after two saves of the same triple, want 1", tri)
	}
	if err := e.triples.DeleteTriple(ctx, "urn:thing:s", "p", "urn:thing:o"); err != nil {
		t.Fatalf("DeleteTriple: %v", err)
	}
	if _, tri, _ := e.counts(t, "urn:thing:s"); tri != 0 {
		t.Errorf("%d triples after the delete, want 0", tri)
	}
}

// TestWriteTransactor_APostgresGroupIsCapped: on a PostgreSQL DSN the
// transactor limits a group to PostgresMaxGroupWrites. Only the mapping from
// the DSN to the limit is tested: the handle here is a SQLite one, and no
// test run executes a write group on PostgreSQL.
func TestWriteTransactor_APostgresGroupIsCapped(t *testing.T) {
	e := newTransactorTestEnv(t)
	tr := NewWriteTransactor(e.db, "postgres://weos@localhost:5432/weos", nil)
	if !tr.Available() {
		t.Fatalf("Available() = false on a PostgreSQL DSN (%s)", tr.Reason())
	}
	if got := tr.MaxGroupWrites(); got != 64 {
		t.Errorf("MaxGroupWrites() = %d, want 64", got)
	}
	if got := (*WriteTransactor)(nil).MaxGroupWrites(); got != 0 {
		t.Errorf("a nil transactor's MaxGroupWrites() = %d, want 0", got)
	}
}

// TestProvideWriteTransactor_LogsWhetherBatchesAreAvailable: the provider
// writes one info line at boot saying whether WriteBatch runs in chunked
// transactions, with the reason — without it a batch that falls back to
// one-by-one writes is silent.
func TestProvideWriteTransactor_LogsWhetherBatchesAreAvailable(t *testing.T) {
	// maxOpen is the pool's limit when the provider runs; 0 is no limit.
	provide := func(t *testing.T, dsn string, maxOpen int) *fieldLogger {
		t.Helper()
		db, err := gorm.Open(DialectorForDSN(dsn), gormConfig())
		if err != nil {
			t.Fatalf("open %q: %v", dsn, err)
		}
		pool, err := db.DB()
		if err != nil {
			t.Fatalf("get the pool of %q: %v", dsn, err)
		}
		pool.SetMaxOpenConns(maxOpen)
		logger := &fieldLogger{}
		params := struct {
			fx.In
			DB       *gorm.DB
			Config   config.Config
			Notifier *subscriptions.InProcessNotifier `optional:"true"`
			Logger   entities.Logger                  `optional:"true"`
		}{DB: db, Config: config.Config{DatabaseDSN: dsn}, Logger: logger}
		if ProvideWriteTransactor(params).Transactor == nil {
			t.Fatal("no transactor provided")
		}
		return logger
	}

	t.Run("available", func(t *testing.T) {
		logger := provide(t, filepath.Join(t.TempDir(), "wal.db"), 0)
		lines := logger.find("info", "resource write batches are available", nil)
		if len(lines) != 1 {
			t.Fatalf("%d boot lines saying batches are available, want 1: %+v", len(lines), logger.entries)
		}
		if store, _ := lines[0].fields["store"].(string); !strings.Contains(store, "WAL") {
			t.Errorf("the line's store = %q, want it to name WAL mode", store)
		}
	})
	t.Run("not available", func(t *testing.T) {
		logger := provide(t, ":memory:", 0)
		lines := logger.find("info", "resource write batches are not available", nil)
		if len(lines) != 1 {
			t.Fatalf("%d boot lines saying batches are not available, want 1: %+v", len(lines), logger.entries)
		}
		if reason, _ := lines[0].fields["reason"].(string); !strings.Contains(reason, "in-memory") {
			t.Errorf("the line's reason = %q, want it to name the in-memory database", reason)
		}
	})
	t.Run("not available on a pool of one connection", func(t *testing.T) {
		logger := provide(t, filepath.Join(t.TempDir(), "one_connection.db"), 1)
		lines := logger.find("info", "resource write batches are not available", nil)
		if len(lines) != 1 {
			t.Fatalf("%d boot lines saying batches are not available, want 1: %+v", len(lines), logger.entries)
		}
		if reason, _ := lines[0].fields["reason"].(string); !strings.Contains(reason, "one connection") {
			t.Errorf("the line's reason = %q, want it to name the pool of one connection", reason)
		}
		if said := logger.find("info", "resource write batches are available", nil); len(said) != 0 {
			t.Errorf("the boot log also says batches are available: %+v", said)
		}
	})
	t.Run("no logger", func(t *testing.T) {
		logWriteBatchAvailability(context.Background(), NewWriteTransactor(nil, "", nil), nil)
	})
}
