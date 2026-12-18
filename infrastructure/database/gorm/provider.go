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
	"log"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	weosmodels "github.com/wepala/weos/v3/infrastructure/models"
	"github.com/wepala/weos/v3/internal/config"
	"github.com/wepala/weos/v3/internal/oauth"

	authgorm "github.com/akeemphilbert/pericarp/pkg/auth/infrastructure/database/gorm"
	// The pure-Go SQLite driver (no cgo) so cross-compiled builds work and
	// FTS5 is unconditionally available — the cgo driver only ships FTS5
	// behind the sqlite_fts5 build tag.
	"github.com/glebarez/sqlite"
	"go.uber.org/fx"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// gormConfig returns the shared GORM config. The logger writes to stderr, never
// stdout: the `weos mcp` stdio transport speaks JSON-RPC over stdout, and any
// stray write there corrupts the protocol stream. (GORM's default logger logs
// to stdout — which silently breaks stdio MCP clients.) RecordNotFound is
// ignored because the repositories map it to a domain not-found error as normal
// control flow, so it is not worth logging.
func gormConfig() *gorm.Config {
	return &gorm.Config{
		Logger: gormlogger.New(
			// No "\r\n" prefix (GORM's default uses one, which prepends a blank
			// line to every entry) — keep stderr log lines clean.
			log.New(os.Stderr, "", log.LstdFlags),
			gormlogger.Config{
				SlowThreshold:             200 * time.Millisecond,
				LogLevel:                  gormlogger.Warn,
				IgnoreRecordNotFoundError: true,
				Colorful:                  false,
			},
		),
	}
}

// GormDBResult holds the GORM database connection results.
type GormDBResult struct {
	fx.Out
	GormDB *gorm.DB
	SQLDB  *sql.DB
}

// ProvideGormDB creates a GORM database connection.
// Automatically detects whether to use SQLite or PostgreSQL based on the DSN format.
// Returns both *gorm.DB and *sql.DB.
func ProvideGormDB(params struct {
	fx.In
	Config config.Config
	Logger entities.Logger `optional:"true"`
}) (GormDBResult, error) {
	dsn := params.Config.DatabaseDSN
	db, err := gorm.Open(DialectorForDSN(dsn), gormConfig())
	if err != nil {
		return GormDBResult{}, fmt.Errorf("failed to connect to database: %w", err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		return GormDBResult{}, fmt.Errorf("failed to get underlying sql.DB: %w", err)
	}
	logSQLiteJournalMode(context.Background(), db, dsn, params.Logger)

	// Configure the connection pool per dialect. PostgreSQL has real MVCC
	// concurrency and keeps its large pool. SQLite keeps a small pool for
	// concurrent readers (WAL); writers are serialized by the write gate (see
	// sqlite_write_gate.go), not by pool size — the pool must stay above one
	// connection, because a single shared connection forces reads and boot to
	// queue behind background subscriber writes (the regression that sank the
	// unmerged #425).
	if params.Config.IsPostgres() {
		sqlDB.SetMaxIdleConns(10)
		sqlDB.SetMaxOpenConns(100)
	} else {
		sqlDB.SetMaxIdleConns(5)
		sqlDB.SetMaxOpenConns(10)
	}

	models := []any{
		&weosmodels.ResourceType{},
		&weosmodels.Resource{},
		&weosmodels.SidebarSettings{},
		&weosmodels.RoleSettings{},
		&weosmodels.RoleResourceAccess{},
		&weosmodels.Triple{},
		&weosmodels.EventReference{},
		&weosmodels.ResourcePermission{},
		&weosmodels.BehaviorSettings{},
		&weosmodels.FeatureSetting{},
		&weosmodels.FeatureGrant{},
		&weosmodels.AccountErasure{},
		&weosmodels.JobLease{},
		&weosmodels.AccountCell{},
		&oauth.OAuthClient{},
		&oauth.OAuthAuthorizationCode{},
		&oauth.OAuthRefreshToken{},
	}
	if err := db.AutoMigrate(models...); err != nil {
		return GormDBResult{}, fmt.Errorf("failed to run auto migrate: %w", err)
	}
	if err := authgorm.AutoMigrate(db); err != nil {
		return GormDBResult{}, fmt.Errorf("failed to run auth auto migrate: %w", err)
	}

	return GormDBResult{
		GormDB: db,
		SQLDB:  sqlDB,
	}, nil
}

// DialectorForDSN detects the database driver from the DSN the same way the
// main DB provider does: PostgreSQL DSNs (per config.IsPostgresDSN) get the
// postgres driver untouched; everything else is treated as SQLite (file path
// or file: URI, with the worker pragmas applied and the write gate installed).
// Consumers that need their own GORM connection to the configured database
// (e.g. the ADK session service) use this so driver selection — and write
// serialization — never diverges.
func DialectorForDSN(dsn string) gorm.Dialector {
	if config.IsPostgresDSN(dsn) {
		return postgres.Open(dsn)
	}
	augmented := sqliteDSNWithWorkerPragmas(dsn)
	if IsSQLiteMemoryDSN(dsn) {
		// In-memory databases are single-connection and unique per DSN;
		// keying a shared gate on ":memory:" would serialize unrelated test
		// databases against each other. Skip the gate, same as the pragmas.
		return sqlite.Open(augmented)
	}
	return newGatedSQLiteDialector(augmented, dsn)
}

// ReadOnlyDialectorForDSN detects the driver the way DialectorForDSN does, for a
// command that only reads. PostgreSQL DSNs get the postgres driver untouched.
// A SQLite DSN is opened read-only (mode=ro) with none of the worker pragmas and
// no write gate: the server's journal_mode(WAL) pragma rewrites the header of a
// file in rollback journal mode, and a read-only connection refuses it.
func ReadOnlyDialectorForDSN(dsn string) gorm.Dialector {
	if config.IsPostgresDSN(dsn) {
		return postgres.Open(dsn)
	}
	return sqlite.Open(sqliteReadOnlyDSN(dsn))
}

// IsSQLiteMemoryDSN reports whether SQLite opens dsn as an in-memory database:
// the name is exactly ":memory:", plain or as the path of a file: URI, or dsn
// is a file: URI whose query sets mode=memory. The driver cuts the query off a
// plain path before it opens the file, so a mode parameter there names nothing.
// A file whose name only contains either text is a file. A file: URI's fragment
// names nothing, so it is ignored.
func IsSQLiteMemoryDSN(dsn string) bool {
	uri, isURI := strings.CutPrefix(dsn, "file:")
	if !isURI {
		name, _, _ := strings.Cut(dsn, "?")
		return name == ":memory:"
	}
	uri, _, _ = strings.Cut(uri, "#")
	path, query, _ := strings.Cut(uri, "?")
	if path == ":memory:" {
		return true
	}
	for _, param := range strings.Split(query, "&") {
		key, value, _ := strings.Cut(param, "=")
		if sqliteURIUnescape(key) == "mode" && sqliteURIUnescape(value) == "memory" {
			return true
		}
	}
	return false
}

// SQLiteFileName is the file a SQLite DSN names, as the driver and SQLite read
// it. A plain path's query is cut off. A file: URI's path ends at its query or
// fragment, and its %HH escapes are decoded, so file:/data/my%20db.sqlite names
// "/data/my db.sqlite".
func SQLiteFileName(dsn string) string {
	name, _, _ := strings.Cut(dsn, "?")
	path, isURI := strings.CutPrefix(name, "file:")
	if !isURI {
		return name
	}
	path, _, _ = strings.Cut(path, "#")
	return sqliteURIUnescape(path)
}

// sqliteURIUnescape decodes the %HH escapes in part of a SQLite URI the way
// SQLite does: a % not followed by two hex digits is kept as it is.
func sqliteURIUnescape(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHexDigit(s[i+1]) && isHexDigit(s[i+2]) {
			b.WriteByte(hexValue(s[i+1])<<4 | hexValue(s[i+2]))
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isHexDigit(c byte) bool {
	return ('0' <= c && c <= '9') || ('a' <= c && c <= 'f') || ('A' <= c && c <= 'F')
}

func hexValue(c byte) byte {
	switch {
	case c >= 'a':
		return c - 'a' + 10
	case c >= 'A':
		return c - 'A' + 10
	default:
		return c - '0'
	}
}

// sqliteURIPathEscaper escapes the characters a SQLite URI path gives meaning to.
var sqliteURIPathEscaper = strings.NewReplacer("%", "%25", "#", "%23")

// sqliteReadOnlyDSN rewrites a file-based SQLite DSN as a read-only file: URI.
// The driver reads URI parameters such as mode only from a file: URI, so a
// plain path is rewritten as one. A mode, a _txlock or a journal_mode pragma
// the DSN already names is dropped; every other parameter is kept. A file: URI's
// fragment is dropped too: SQLite ignores everything after the #, so a mode
// written after it would not apply. In-memory databases are left untouched.
func sqliteReadOnlyDSN(dsn string) string {
	if IsSQLiteMemoryDSN(dsn) {
		return dsn
	}
	if strings.HasPrefix(dsn, "file:") {
		dsn, _, _ = strings.Cut(dsn, "#")
	}
	name, query, _ := strings.Cut(dsn, "?")
	if !strings.HasPrefix(name, "file:") {
		name = "file:" + sqliteURIPathEscaper.Replace(name)
	}
	var params []string
	for _, param := range strings.Split(query, "&") {
		key, value, _ := strings.Cut(param, "=")
		// The driver decodes its own parameters (_pragma, _txlock) the way
		// url.ParseQuery does, so they are judged decoded, and a journal_mode
		// pragma is recognized the way sqliteDSNWithWorkerPragmas recognizes it.
		driverKey := queryUnescapeOrRaw(key)
		switch {
		case param == "", key == "mode", driverKey == "_txlock":
			continue
		case driverKey == "_pragma" && sqlitePragmaName(queryUnescapeOrRaw(value)) == "journal_mode":
			continue
		}
		params = append(params, param)
	}
	params = append(params, "mode=ro")
	return name + "?" + strings.Join(params, "&")
}

// queryUnescapeOrRaw decodes one query key or value the way url.ParseQuery
// does, and returns it as it is when the escape is malformed.
func queryUnescapeOrRaw(s string) string {
	if decoded, err := url.QueryUnescape(s); err == nil {
		return decoded
	}
	return s
}

// sqliteDSNWithWorkerPragmas augments a file-based SQLite DSN with the pragmas
// the background subscriber runtime needs to coexist with the synchronous write
// path. Background workers add concurrent writers (batch transactions plus the
// request-path appends), and SQLite allows only one writer at a time:
//
//   - busy_timeout makes a writer wait for the lock instead of failing
//     immediately with "database is locked". It is generous (15s) because a
//     background subscriber's write can queue behind another subscriber
//     whose handler is LLM-latency-bound (memory consolidation extracts
//     facts via a model call between reads and its write) — 5s left the
//     checkpoint write timing out under that load.
//   - journal_mode(WAL) lets the workers' feed reads run concurrently with a
//     write transaction instead of blocking on it.
//   - journal_size_limit(67108864) truncates the -wal file back to 64 MiB when
//     it is reset. Core never checkpoints explicitly, so without a limit a WAL
//     that grew once behind a long reader keeps that size on disk.
//   - _txlock=immediate takes the write lock at BEGIN so concurrent writers
//     serialize cleanly via busy_timeout rather than erroring on a deferred
//     lock upgrade mid-transaction.
//
// Pragmas use the glebarez/modernc DSN form — repeated
// `_pragma=name(value)` query parameters — not the cgo driver's `_name=value`
// form. In-memory databases (tests) are left untouched — WAL is not meaningful
// there and they are single-connection.
//
// A pragma the caller already set is preserved, but only a real setting counts:
// a `_pragma` parameter the driver will run for that pragma name, or a
// non-empty first `_txlock` parameter, read from the query the way the driver
// reads it (sqliteDriverQuery). The pragma's name anywhere else does not count —
// not in the path, not in a fragment, and not in the cgo driver's
// `_journal_mode=WAL&_busy_timeout=5000`, which this driver ignores. Matching
// the name as a substring once let exactly that cgo-style DSN open in
// rollback-journal mode with the driver's default timeout. Every parameter the
// caller passed is kept.
//
// Order matters. The driver runs its own `pragma BUSY_TIMEOUT(5000)` first and
// then every `_pragma` value in query order. Switching a rollback-journal file
// to WAL needs the file's exclusive lock, so a journal_mode pragma that runs
// before the busy timeout waits only 5000 ms for a reader, and the open fails
// with SQLITE_BUSY after that. So the busy timeout goes first in the query:
// core's, or the caller's own, moved ahead of the caller's other parameters. A
// caller's busy_timeout parameter that carries a "#" is left where it is,
// because moving it would move the fragment and cut the URI parameters after
// it off from SQLite. The other parameters keep their order, and core's other
// additions go after them.
func sqliteDSNWithWorkerPragmas(dsn string) string {
	if IsSQLiteMemoryDSN(dsn) {
		return dsn
	}
	base, query := sqliteDriverQuery(dsn)
	var front, rest []string
	set := map[string]bool{}
	txlock, txlockSeen := "", false
	for _, param := range strings.Split(query, "&") {
		if param == "" {
			continue
		}
		key, value, _ := strings.Cut(param, "=")
		key, value = queryUnescapeOrRaw(key), queryUnescapeOrRaw(value)
		switch {
		case key == "_pragma":
			name := sqlitePragmaName(value)
			set[name] = true
			if name == "busy_timeout" && !strings.Contains(param, "#") {
				front = append(front, param)
				continue
			}
		case key == "_txlock" && !txlockSeen:
			// The driver reads only the first _txlock value.
			txlock, txlockSeen = value, true
		}
		rest = append(rest, param)
	}
	if !set["busy_timeout"] {
		front = append(front, "_pragma=busy_timeout(15000)")
	}
	if !set["journal_mode"] {
		rest = append(rest, "_pragma=journal_mode(WAL)")
	}
	if !set["journal_size_limit"] {
		rest = append(rest, "_pragma=journal_size_limit(67108864)")
	}
	if txlock == "" {
		rest = append(rest, "_txlock=immediate")
	}
	return base + "?" + strings.Join(append(front, rest...), "&")
}

// sqliteDriverQuery splits a SQLite DSN where the glebarez/go-sqlite driver
// splits it when it opens a connection: at the first "?", when that "?" is not
// the first character. The driver decodes everything after it with
// url.ParseQuery for its own parameters and does not stop at a "#", so neither
// does this. With no such "?", the query is empty and base is the whole DSN.
func sqliteDriverQuery(dsn string) (base, query string) {
	pos := strings.IndexByte(dsn, '?')
	if pos < 1 {
		return dsn, ""
	}
	return dsn[:pos], dsn[pos+1:]
}

// sqlitePragmaName is the lower-case name of the pragma a `_pragma` value sets.
// The driver runs each value as "pragma <value>", so "journal_mode(WAL)",
// "JOURNAL_MODE=wal" and "main.journal_mode(WAL)" all set journal_mode: the
// name ends at "(", "=", ";" or a space, a schema prefix is dropped, and SQLite
// matches pragma names case-insensitively.
func sqlitePragmaName(value string) string {
	name := strings.TrimSpace(value)
	if i := strings.IndexAny(name, "(=; \t\r\n"); i >= 0 {
		name = name[:i]
	}
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		name = name[i+1:]
	}
	return strings.ToLower(strings.Trim(name, "\"'`[]"))
}

// logSQLiteJournalMode reads the journal mode a file-based SQLite database
// actually runs in and logs it once: info when it is wal, WARN naming the mode
// when it is anything else. Without WAL a reader blocks the writer's commit and
// every write pays the rollback journal's file I/O, and before this check that
// state was silent. PostgreSQL and in-memory databases are not checked. A nil
// logger writes to stderr, never stdout (stdout carries the MCP stdio protocol).
func logSQLiteJournalMode(ctx context.Context, db *gorm.DB, dsn string, logger entities.Logger) {
	if config.IsPostgresDSN(dsn) || IsSQLiteMemoryDSN(dsn) {
		return
	}
	file := SQLiteFileName(dsn)
	var mode string
	err := db.WithContext(ctx).Raw("PRAGMA journal_mode").Scan(&mode).Error
	mode = strings.ToLower(mode)
	switch {
	case err != nil:
		const msg = "sqlite journal mode could not be read; the database may not be in WAL mode"
		if logger == nil {
			fmt.Fprintf(os.Stderr, "weos: %s (database %s): %v\n", msg, file, err)
			return
		}
		logger.Warn(ctx, msg, "database", file, "error", err)
	case mode == "wal":
		if logger == nil {
			return
		}
		logger.Info(ctx, "sqlite journal mode", "journal_mode", mode, "database", file)
	default:
		const msg = "sqlite journal mode is not wal: readers block the writer and every write pays " +
			"rollback-journal I/O; set it with _pragma=journal_mode(WAL) or remove the DSN's journal_mode pragma"
		if logger == nil {
			fmt.Fprintf(os.Stderr, "weos: %s (journal_mode=%s, database %s)\n", msg, mode, file)
			return
		}
		logger.Warn(ctx, msg, "journal_mode", mode, "database", file)
	}
}
