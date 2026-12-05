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
	"go.uber.org/fx"
	"gorm.io/gorm"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/internal/config"
)

// deployedDSNParams is the query a deployed DSN carries: the cgo driver's
// spelling of WAL and a busy timeout. The pure-Go driver this repo uses reads
// only _pragma=name(value), so it ignores both parameters.
const deployedDSNParams = "?_journal_mode=WAL&_busy_timeout=5000"

// wm-9rdaer. Core adds a worker pragma unless the DSN carries a real setting
// for it in this driver's form: a _pragma=<name>(...) parameter for that
// pragma, or a _txlock parameter. The text of a pragma's name anywhere else —
// in the path, in a cgo-style parameter the driver ignores, in a fragment —
// does not count. Every parameter the caller passed is kept.
func TestSqliteDSNWithWorkerPragmas_OnlyARealSettingSuppressesAPragma(t *testing.T) {
	t.Parallel()
	const all = "_pragma=journal_mode(WAL)&_pragma=busy_timeout(15000)&_txlock=immediate"
	for _, tc := range []struct{ name, dsn, want string }{
		{"bare path", "/data/app.db", "/data/app.db?" + all},
		{
			"deployed cgo-style parameters are ignored by the driver, so all three are added",
			"/data/app.db" + deployedDSNParams,
			"/data/app.db" + deployedDSNParams + "&" + all,
		},
		{
			"a caller's journal mode is kept",
			"/data/app.db?_pragma=journal_mode(DELETE)",
			"/data/app.db?_pragma=journal_mode(DELETE)&_pragma=busy_timeout(15000)&_txlock=immediate",
		},
		{
			"a caller's busy timeout is kept",
			"/data/app.db?_pragma=busy_timeout(1)",
			"/data/app.db?_pragma=busy_timeout(1)&_pragma=journal_mode(WAL)&_txlock=immediate",
		},
		{
			"a caller's tx lock is kept",
			"/data/app.db?_txlock=deferred",
			"/data/app.db?_txlock=deferred&_pragma=journal_mode(WAL)&_pragma=busy_timeout(15000)",
		},
		{
			"pragma names in directory names do not count",
			"/srv/journal_mode/busy_timeout/_txlock/app.db",
			"/srv/journal_mode/busy_timeout/_txlock/app.db?" + all,
		},
		{
			"pragma names in a file: URI fragment do not count",
			"file:/data/app.db#journal_mode&busy_timeout&_txlock",
			"file:/data/app.db#journal_mode&busy_timeout&_txlock?" + all,
		},
		{
			"pragma names in a fragment after a query do not count",
			"file:/data/app.db?cache=shared#journal_mode_busy_timeout",
			"file:/data/app.db?cache=shared#journal_mode_busy_timeout&" + all,
		},
		{
			"a mixed-case pragma name is a real setting",
			"/data/app.db?_pragma=JOURNAL_MODE(delete)&_pragma=Busy_Timeout(250)",
			"/data/app.db?_pragma=JOURNAL_MODE(delete)&_pragma=Busy_Timeout(250)&_txlock=immediate",
		},
		{
			"a schema-qualified assignment is a real setting",
			"/data/app.db?_pragma=main.journal_mode=TRUNCATE",
			"/data/app.db?_pragma=main.journal_mode=TRUNCATE&_pragma=busy_timeout(15000)&_txlock=immediate",
		},
		{
			"a percent-encoded pragma is a real setting",
			"/data/app.db?_pragma=busy_timeout%281%29",
			"/data/app.db?_pragma=busy_timeout%281%29&_pragma=journal_mode(WAL)&_txlock=immediate",
		},
		{
			"a different pragma whose name starts the same does not count",
			"/data/app.db?_pragma=journal_size_limit(1048576)",
			"/data/app.db?_pragma=journal_size_limit(1048576)&" + all,
		},
		{
			"an unrelated pragma is kept and does not count",
			"file:weos.db?_pragma=foreign_keys(1)",
			"file:weos.db?_pragma=foreign_keys(1)&" + all,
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

// wm-9rdaer. A database opened through the provider's dialector with the
// deployed DSN shape runs in WAL with core's busy timeout on every pooled
// connection — pragmas in a DSN are applied per connection, so one connection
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

// wm-9rdaer regression guard. With WAL on, the request path and the background
// subscribers' batch transactions write to the same file at the same time while
// readers keep reading. Through the real dialector (write gate installed) and
// the deployed DSN shape, none of them may fail with "database is locked", and
// every write must land.
func TestGatedDB_WALRequestAndBatchWritersDoNotLock(t *testing.T) {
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

	const (
		requestWriters   = 4
		requestWrites    = 25
		batches          = 15
		rowsPerBatch     = 6
		deletesPerBatch  = 2
		requestDeletesAt = 5 // every fifth request write also deletes a row
	)
	ctx := context.Background()
	errs := make(chan error, requestWriters*requestWrites+batches+16)
	var writers sync.WaitGroup

	// The batch writer: one subscriber's batch transactions, each writing and
	// deleting rows through the batch (the handler's TxFromContext path) and
	// advancing its checkpoint.
	writers.Go(func() {
		for b := range batches {
			batch, acquired, err := cps.Acquire(ctx, "wal-guard")
			if err != nil || !acquired {
				errs <- fmt.Errorf("batch %d acquire: acquired=%v err=%w", b, acquired, err)
				return
			}
			tx := subscriptions.TxFromContext(batch.HandlerContext(ctx))
			for r := range rowsPerBatch {
				if err := tx.Create(&gateTestRow{Name: fmt.Sprintf("batch-%d-%d", b, r)}).Error; err != nil {
					errs <- fmt.Errorf("batch %d write: %w", b, err)
				}
			}
			if err := tx.Where("name IN ?", []string{
				fmt.Sprintf("batch-%d-0", b), fmt.Sprintf("batch-%d-1", b),
			}).Delete(&gateTestRow{}).Error; err != nil {
				errs <- fmt.Errorf("batch %d delete: %w", b, err)
			}
			if err := batch.Commit(ctx, int64(b+1)); err != nil {
				errs <- fmt.Errorf("batch %d commit: %w", b, err)
			}
		}
	})

	// The request path: each write is its own implicit transaction.
	for w := range requestWriters {
		writers.Go(func() {
			for i := range requestWrites {
				name := fmt.Sprintf("request-%d-%d", w, i)
				if err := db.WithContext(ctx).Create(&gateTestRow{Name: name}).Error; err != nil {
					errs <- fmt.Errorf("request write %s: %w", name, err)
					continue
				}
				if i%requestDeletesAt == 0 {
					if err := db.WithContext(ctx).Where("name = ?", name).Delete(&gateTestRow{}).Error; err != nil {
						errs <- fmt.Errorf("request delete %s: %w", name, err)
					}
				}
			}
		})
	}

	// Readers run for as long as the writers do.
	stop := make(chan struct{})
	var readers sync.WaitGroup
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
					errs <- fmt.Errorf("read: %w", err)
					return
				}
			}
		})
	}

	done := make(chan struct{})
	go func() { writers.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("concurrent writers did not finish within 60s")
	}
	close(stop)
	readers.Wait()
	close(errs)

	for err := range errs {
		if strings.Contains(err.Error(), "database is locked") || isSQLiteBusy(err) {
			t.Errorf("lock error under WAL: %v", err)
		} else {
			t.Errorf("write error under WAL: %v", err)
		}
	}

	want := int64(batches*(rowsPerBatch-deletesPerBatch) +
		requestWriters*(requestWrites-requestWrites/requestDeletesAt))
	var got int64
	if err := db.Model(&gateTestRow{}).Count(&got).Error; err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("rows after the run = %d, want %d", got, want)
	}
}
