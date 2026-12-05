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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
	"github.com/glebarez/sqlite"
	"go.uber.org/fx"
	"gorm.io/gorm"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/internal/config"
)

// deployedDSNParams is the query a deployed DSN carries: the cgo driver's
// spelling of WAL and a busy timeout. The pure-Go driver this repo uses reads
// only _pragma=name(value), so it ignores both parameters.
const deployedDSNParams = "?_journal_mode=WAL&_busy_timeout=5000"

// wm-9rdaer, wm-rblknn. Core adds a worker pragma unless the DSN carries a
// real setting for it in this driver's form: a _pragma=<name>(...) parameter for
// that pragma, or a _txlock parameter. The text of a pragma's name anywhere else
// — in the path, in a cgo-style parameter the driver ignores, in a fragment —
// does not count. Every parameter the caller passed is kept.
//
// The driver runs _pragma values in query order, after its own default
// busy_timeout of 5000 ms. So the busy timeout — core's, or the caller's own —
// is put first in the query, ahead of any journal_mode: the one-time switch of
// a rollback-journal file to WAL then waits up to that timeout for a reader,
// not the driver's 5000 ms.
func TestSqliteDSNWithWorkerPragmas_OnlyARealSettingSuppressesAPragma(t *testing.T) {
	t.Parallel()
	const (
		busy  = "_pragma=busy_timeout(15000)"
		wal   = "_pragma=journal_mode(WAL)"
		limit = "_pragma=journal_size_limit(67108864)"
		lock  = "_txlock=immediate"
		rest  = wal + "&" + limit + "&" + lock
		all   = busy + "&" + rest
	)
	for _, tc := range []struct{ name, dsn, want string }{
		{"bare path", "/data/app.db", "/data/app.db?" + all},
		{
			"deployed cgo-style parameters are ignored by the driver, so all four are added",
			"/data/app.db" + deployedDSNParams,
			"/data/app.db?" + busy + "&_journal_mode=WAL&_busy_timeout=5000&" + rest,
		},
		{
			"a caller's journal mode is kept, and core's busy timeout goes ahead of it",
			"/data/app.db?_pragma=journal_mode(DELETE)",
			"/data/app.db?" + busy + "&_pragma=journal_mode(DELETE)&" + limit + "&" + lock,
		},
		{
			"a caller's busy timeout is kept",
			"/data/app.db?_pragma=busy_timeout(1)",
			"/data/app.db?_pragma=busy_timeout(1)&" + rest,
		},
		{
			"a caller's busy timeout is moved ahead of the caller's journal mode",
			"/data/app.db?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(20000)",
			"/data/app.db?_pragma=busy_timeout(20000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&" +
				limit + "&" + lock,
		},
		{
			"a caller's journal size limit is kept",
			"/data/app.db?_pragma=journal_size_limit(1048576)",
			"/data/app.db?" + busy + "&_pragma=journal_size_limit(1048576)&" + wal + "&" + lock,
		},
		{
			"a caller's tx lock is kept",
			"/data/app.db?_txlock=deferred",
			"/data/app.db?" + busy + "&_txlock=deferred&" + wal + "&" + limit,
		},
		{
			"pragma names in directory names do not count",
			"/srv/journal_mode/busy_timeout/journal_size_limit/_txlock/app.db",
			"/srv/journal_mode/busy_timeout/journal_size_limit/_txlock/app.db?" + all,
		},
		{
			"pragma names in a file: URI fragment do not count",
			"file:/data/app.db#journal_mode&busy_timeout&journal_size_limit&_txlock",
			"file:/data/app.db#journal_mode&busy_timeout&journal_size_limit&_txlock?" + all,
		},
		{
			"pragma names in a fragment after a query do not count",
			"file:/data/app.db?cache=shared#journal_mode_busy_timeout_journal_size_limit",
			"file:/data/app.db?" + busy + "&cache=shared#journal_mode_busy_timeout_journal_size_limit&" + rest,
		},
		{
			"a mixed-case pragma name is a real setting",
			"/data/app.db?_pragma=JOURNAL_MODE(delete)&_pragma=Busy_Timeout(250)&_pragma=Journal_Size_Limit(0)",
			"/data/app.db?_pragma=Busy_Timeout(250)&_pragma=JOURNAL_MODE(delete)&_pragma=Journal_Size_Limit(0)&" + lock,
		},
		{
			"a schema-qualified assignment is a real setting",
			"/data/app.db?_pragma=main.journal_mode=TRUNCATE&_pragma=main.journal_size_limit=-1",
			"/data/app.db?" + busy + "&_pragma=main.journal_mode=TRUNCATE&_pragma=main.journal_size_limit=-1&" + lock,
		},
		{
			"a percent-encoded pragma is a real setting",
			"/data/app.db?_pragma=busy_timeout%281%29&%5Fpragma=journal_size_limit%3D0",
			"/data/app.db?_pragma=busy_timeout%281%29&%5Fpragma=journal_size_limit%3D0&" + wal + "&" + lock,
		},
		{
			"an unrelated pragma is kept and does not count",
			"file:weos.db?_pragma=foreign_keys(1)",
			"file:weos.db?" + busy + "&_pragma=foreign_keys(1)&" + rest,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sqliteDSNWithWorkerPragmas(tc.dsn); got != tc.want {
				t.Errorf("sqliteDSNWithWorkerPragmas(%q)\n got %q\nwant %q", tc.dsn, got, tc.want)
			}
		})
	}

	t.Run("in-memory DSNs are untouched", func(t *testing.T) {
		for _, dsn := range []string{
			":memory:", ":memory:?_pragma=foreign_keys(1)",
			"file::memory:?cache=shared", "file:test?mode=memory", "file:audit?mode=memory&cache=shared",
		} {
			if got := sqliteDSNWithWorkerPragmas(dsn); got != dsn {
				t.Errorf("in-memory DSN changed: %q -> %q", dsn, got)
			}
		}
	})
}

// wm-9rdaer, wm-rblknn. A database opened through the provider's dialector with
// the deployed DSN shape runs in WAL with core's busy timeout and WAL size limit
// on every pooled connection — pragmas in a DSN are applied per connection, so one connection
// is not proof. Before the fix this opened in rollback-journal mode with the
// driver's default 5000 ms timeout.
func TestDialectorForDSN_DeployedDSNOpensEveryConnectionInWAL(t *testing.T) {
	for _, tc := range []struct {
		name string
		dsn  func(dir string) string
	}{
		{"plain path with cgo-style parameters", func(dir string) string {
			return filepath.Join(dir, "app.db") + deployedDSNParams
		}},
		{"file: URI with a fragment", func(dir string) string {
			return "file:" + filepath.Join(dir, "app.db") + "#journal_mode"
		}},
		{"path whose directory names the pragmas", func(dir string) string {
			sub := filepath.Join(dir, "journal_mode", "busy_timeout")
			if err := os.MkdirAll(sub, 0o750); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(sub, "app.db")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := gorm.Open(DialectorForDSN(tc.dsn(t.TempDir())), gormConfig())
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			sqlDB, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sqlDB.Close() })
			sqlDB.SetMaxOpenConns(10)

			// Hold three connections at once, so each is a distinct pooled
			// connection rather than the same one returned three times.
			ctx := context.Background()
			const held = 3
			conns := make([]*sql.Conn, 0, held)
			t.Cleanup(func() {
				for _, c := range conns {
					_ = c.Close()
				}
			})
			for i := range held {
				conn, err := sqlDB.Conn(ctx)
				if err != nil {
					t.Fatalf("connection %d: %v", i, err)
				}
				conns = append(conns, conn)
				var mode string
				if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
					t.Fatalf("connection %d journal_mode: %v", i, err)
				}
				var timeout int
				if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil {
					t.Fatalf("connection %d busy_timeout: %v", i, err)
				}
				if !strings.EqualFold(mode, "wal") {
					t.Errorf("connection %d journal_mode = %q, want wal", i, mode)
				}
				if timeout != 15000 {
					t.Errorf("connection %d busy_timeout = %d, want 15000", i, timeout)
				}
				var limit int64
				if err := conn.QueryRowContext(ctx, "PRAGMA journal_size_limit").Scan(&limit); err != nil {
					t.Fatalf("connection %d journal_size_limit: %v", i, err)
				}
				if limit != 67108864 {
					t.Errorf("connection %d journal_size_limit = %d, want 67108864", i, limit)
				}
			}
			if got := sqlDB.Stats().OpenConnections; got < held {
				t.Errorf("pool has %d open connections, want at least %d distinct ones checked", got, held)
			}
		})
	}
}

// logEntry is one call a journalLogger saw.
type logEntry struct {
	level  string
	msg    string
	fields []any
}

// journalLogger records every call with its level and fields.
type journalLogger struct {
	mu      sync.Mutex
	entries []logEntry
}

func (l *journalLogger) add(level, msg string, fields []any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, logEntry{level: level, msg: msg, fields: fields})
}

func (l *journalLogger) Debug(_ context.Context, msg string, f ...any) { l.add("debug", msg, f) }
func (l *journalLogger) Info(_ context.Context, msg string, f ...any)  { l.add("info", msg, f) }
func (l *journalLogger) Warn(_ context.Context, msg string, f ...any)  { l.add("warn", msg, f) }
func (l *journalLogger) Error(_ context.Context, msg string, f ...any) { l.add("error", msg, f) }

// journalModeEntries returns the entries that report the journal mode.
func (l *journalLogger) journalModeEntries() []logEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []logEntry
	for _, e := range l.entries {
		if strings.Contains(e.msg, "journal mode") {
			out = append(out, e)
		}
	}
	return out
}

// fieldValue returns the value logged under key, or nil.
func fieldValue(fields []any, key string) any {
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i] == key {
			return fields[i+1]
		}
	}
	return nil
}

func provideGormDBForTest(t *testing.T, dsn string, logger entities.Logger) *gorm.DB {
	t.Helper()
	cfg := config.Default()
	cfg.DatabaseDSN = dsn
	res, err := ProvideGormDB(struct {
		fx.In
		Config config.Config
		Logger entities.Logger `optional:"true"`
	}{Config: cfg, Logger: logger})
	if err != nil {
		t.Fatalf("ProvideGormDB(%q): %v", dsn, err)
	}
	t.Cleanup(func() { _ = res.SQLDB.Close() })
	return res.GormDB
}

// wm-9rdaer. The provider checks the effective journal mode once at boot for a
// file-based SQLite database: info when it is wal, WARN naming the mode when it
// is anything else, so a wrong mode is never silent again.
func TestProvideGormDB_LogsTheJournalModeOnceAtBoot(t *testing.T) {
	t.Run("wal is logged at info", func(t *testing.T) {
		logger := &journalLogger{}
		provideGormDBForTest(t, filepath.Join(t.TempDir(), "app.db")+deployedDSNParams, logger)
		entries := logger.journalModeEntries()
		if len(entries) != 1 {
			t.Fatalf("journal-mode log entries = %+v, want exactly one", entries)
		}
		if entries[0].level != "info" || fieldValue(entries[0].fields, "journal_mode") != "wal" {
			t.Errorf("entry = %+v, want an info entry with journal_mode=wal", entries[0])
		}
	})

	t.Run("any other mode is logged at WARN with the mode named", func(t *testing.T) {
		logger := &journalLogger{}
		provideGormDBForTest(t, filepath.Join(t.TempDir(), "app.db")+"?_pragma=journal_mode(DELETE)", logger)
		entries := logger.journalModeEntries()
		if len(entries) != 1 {
			t.Fatalf("journal-mode log entries = %+v, want exactly one", entries)
		}
		if entries[0].level != "warn" || fieldValue(entries[0].fields, "journal_mode") != "delete" {
			t.Errorf("entry = %+v, want a warn entry with journal_mode=delete", entries[0])
		}
	})

	t.Run("an in-memory database is not checked", func(t *testing.T) {
		logger := &journalLogger{}
		provideGormDBForTest(t, ":memory:", logger)
		if entries := logger.journalModeEntries(); len(entries) != 0 {
			t.Errorf("journal-mode log entries for :memory: = %+v, want none", entries)
		}
	})
}

// errorLog collects errors from many goroutines. It never blocks a sender, so a
// broad failure is reported in full instead of hiding behind a timeout.
type errorLog struct {
	mu   sync.Mutex
	errs []error
}

func (l *errorLog) add(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, err)
}

func (l *errorLog) all() []error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]error(nil), l.errs...)
}

// wm-9rdaer regression guard, wm-rblknn. The test first asserts that the file is
// in WAL. Then, with WAL on, these all run on one file at the same time: the
// request path and a background subscriber's batch transactions through the
// write gate; a second handle opened outside the gate with the same pragmas (as
// another process, or a connection opened outside DialectorForDSN, would be),
// whose writes can meet the lock and must wait it out through busy_timeout; and
// readers. None of them may fail with "database is locked", and every write
// must land.
func TestGatedDB_WALWritersInsideAndOutsideTheGateDoNotLock(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "writers.db") + deployedDSNParams
	db, err := gorm.Open(DialectorForDSN(dsn), gormConfig())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	// The provider's SQLite pool shape.
	sqlDB.SetMaxIdleConns(5)
	sqlDB.SetMaxOpenConns(10)

	var mode string
	if err := db.Raw("PRAGMA journal_mode").Scan(&mode).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("journal_mode = %q, want wal: this guard only means something in WAL", mode)
	}
	if err := db.AutoMigrate(&gateTestRow{}); err != nil {
		t.Fatalf("auto-migrate: %v", err)
	}
	cps, err := subscriptions.NewGormCheckpointStore(db)
	if err != nil {
		t.Fatalf("checkpoint store: %v", err)
	}

	// The ungated handle: the same file and pragmas, no write gate.
	ungated, err := gorm.Open(sqlite.Open(sqliteDSNWithWorkerPragmas(dsn)), gormConfig())
	if err != nil {
		t.Fatalf("open ungated handle: %v", err)
	}
	ungatedSQL, err := ungated.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ungatedSQL.Close() })

	const (
		requestWriters   = 4
		requestWrites    = 25
		batches          = 15
		rowsPerBatch     = 6
		deletesPerBatch  = 2
		requestDeletesAt = 5 // every fifth request write also deletes a row
		ungatedWrites    = 30
	)
	ctx := context.Background()
	var errs errorLog
	var writers sync.WaitGroup

	// Readers run for as long as the writers do, and are stopped on every exit.
	stop := make(chan struct{})
	var readers sync.WaitGroup
	stopReaders := sync.OnceFunc(func() { close(stop); readers.Wait() })
	defer stopReaders()
	for range 2 {
		readers.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				var n int64
				if err := db.WithContext(ctx).Model(&gateTestRow{}).Count(&n).Error; err != nil {
					errs.add(fmt.Errorf("read: %w", err))
					return
				}
			}
		})
	}

	// The batch writer: one subscriber's batch transactions, each writing and
	// deleting rows through the batch (the handler's TxFromContext path) and
	// advancing its checkpoint.
	writers.Go(func() {
		for b := range batches {
			batch, acquired, err := cps.Acquire(ctx, "wal-guard")
			if err != nil || !acquired {
				errs.add(fmt.Errorf("batch %d acquire: acquired=%v err=%w", b, acquired, err))
				return
			}
			tx := subscriptions.TxFromContext(batch.HandlerContext(ctx))
			for r := range rowsPerBatch {
				if err := tx.Create(&gateTestRow{Name: fmt.Sprintf("batch-%d-%d", b, r)}).Error; err != nil {
					errs.add(fmt.Errorf("batch %d write: %w", b, err))
				}
			}
			if err := tx.Where("name IN ?", []string{
				fmt.Sprintf("batch-%d-0", b), fmt.Sprintf("batch-%d-1", b),
			}).Delete(&gateTestRow{}).Error; err != nil {
				errs.add(fmt.Errorf("batch %d delete: %w", b, err))
			}
			if err := batch.Commit(ctx, int64(b+1)); err != nil {
				errs.add(fmt.Errorf("batch %d commit: %w", b, err))
			}
		}
	})

	// The request path: each write is its own implicit transaction.
	for w := range requestWriters {
		writers.Go(func() {
			for i := range requestWrites {
				name := fmt.Sprintf("request-%d-%d", w, i)
				if err := db.WithContext(ctx).Create(&gateTestRow{Name: name}).Error; err != nil {
					errs.add(fmt.Errorf("request write %s: %w", name, err))
					continue
				}
				if i%requestDeletesAt == 0 {
					if err := db.WithContext(ctx).Where("name = ?", name).Delete(&gateTestRow{}).Error; err != nil {
						errs.add(fmt.Errorf("request delete %s: %w", name, err))
					}
				}
			}
		})
	}

	// The writer outside the gate: plain autocommit statements and explicit
	// transactions in turn. Nothing queues it in Go, so each write that meets
	// the lock waits in SQLite, bounded by busy_timeout.
	writers.Go(func() {
		for i := range ungatedWrites {
			row := &gateTestRow{Name: fmt.Sprintf("ungated-%d", i)}
			var err error
			if i%2 == 0 {
				err = ungated.WithContext(ctx).Exec(`INSERT INTO gate_test_rows (name) VALUES (?)`, row.Name).Error
			} else {
				err = ungated.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
					return tx.Create(row).Error
				})
			}
			if err != nil {
				errs.add(fmt.Errorf("ungated write %s: %w", row.Name, err))
			}
		}
	})

	done := make(chan struct{})
	go func() { writers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		for _, err := range errs.all() {
			t.Errorf("before the timeout: %v", err)
		}
		t.Fatal("concurrent writers did not finish within 60s")
	}
	stopReaders()

	for _, err := range errs.all() {
		if strings.Contains(err.Error(), "database is locked") || isSQLiteBusy(err) {
			t.Errorf("lock error under WAL: %v", err)
		} else {
			t.Errorf("write error under WAL: %v", err)
		}
	}

	want := int64(batches*(rowsPerBatch-deletesPerBatch) +
		requestWriters*(requestWrites-requestWrites/requestDeletesAt) + ungatedWrites)
	var got int64
	if err := db.Model(&gateTestRow{}).Count(&got).Error; err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("rows after the run = %d, want %d", got, want)
	}
}

// wm-rblknn. The first open after the upgrade switches a rollback-journal file
// to WAL, and the switch needs the file's exclusive lock. A reader that holds
// the file longer than the driver's default 5000 ms busy timeout (but less than
// core's 15000 ms) must make that open wait, not fail with SQLITE_BUSY: core's
// busy timeout has to run before the journal_mode pragma. The second case is a
// caller DSN that sets journal_mode(WAL) itself.
func TestDialectorForDSN_SwitchToWALWaitsOutAReaderPastTheDriverDefault(t *testing.T) {
	if testing.Short() {
		t.Skip("holds a reader for about 5.5 s")
	}
	// Just past the driver's 5000 ms default, so the old pragma order fails.
	const readerHold = 5500 * time.Millisecond
	for _, tc := range []struct{ name, query string }{
		{"deployed DSN shape", deployedDSNParams},
		{"caller sets journal_mode(WAL)", "?_pragma=journal_mode(WAL)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "rollback.db")
			ctx := context.Background()

			// A rollback-journal file with one row, and a reader on it.
			holder, err := sql.Open(sqlite.DriverName, path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = holder.Close() })
			if _, err := holder.ExecContext(ctx, "CREATE TABLE t (v INTEGER); INSERT INTO t VALUES (1)"); err != nil {
				t.Fatal(err)
			}
			var mode string
			if err := holder.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "delete" {
				t.Fatalf("seed journal_mode = %q (err %v), want delete", mode, err)
			}
			conn, err := holder.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM t").Scan(&n); err != nil {
				t.Fatal(err)
			}
			released := make(chan error, 1)
			go func() {
				time.Sleep(readerHold)
				_, err := conn.ExecContext(ctx, "COMMIT")
				released <- err
			}()

			start := time.Now()
			db, err := gorm.Open(DialectorForDSN(path+tc.query), gormConfig())
			elapsed := time.Since(start)
			if err := <-released; err != nil {
				t.Fatalf("release the reader: %v", err)
			}
			if err != nil {
				t.Fatalf("open under a %s reader failed after %s: %v", readerHold, elapsed.Round(time.Millisecond), err)
			}
			sqlDB, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sqlDB.Close() })
			if elapsed < 5*time.Second {
				t.Errorf("open took %s; the reader should have held it past 5 s", elapsed)
			}
			if err := db.Raw("PRAGMA journal_mode").Scan(&mode).Error; err != nil || !strings.EqualFold(mode, "wal") {
				t.Errorf("journal_mode = %q (err %v), want wal", mode, err)
			}
		})
	}
}
