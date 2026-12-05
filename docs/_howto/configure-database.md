---
title: Configure the Database
parent: How-to Guides
layout: default
nav_order: 2
---

# Configure the Database

WeOS auto-detects the database driver from the DSN format. No driver flag is needed.

## SQLite (Default)

Zero configuration. WeOS creates a `weos.db` file in the current directory:

```bash
weos serve
```

Or specify a custom path:

```bash
DATABASE_DSN=/path/to/my.db weos serve
```

SQLite with query parameters:

```bash
DATABASE_DSN="file:weos.db?_pragma=busy_timeout(30000)" weos serve
```

WeOS uses a pure-Go SQLite driver, which reads a pragma only as a `_pragma` parameter, `_pragma=name(value)` or `_pragma=name=value`. On a file database WeOS adds `_pragma=busy_timeout(15000)` (first, so that it applies before the switch to WAL), `_pragma=journal_mode(WAL)`, `_pragma=journal_size_limit(67108864)` and `_txlock=immediate` itself, unless the DSN already sets that pragma (or `_txlock`) in this form. The size limit truncates the `-wal` file back to 64 MiB after a checkpoint, so a WAL that grew once behind a long reader does not keep that size on disk. The cgo driver's form — `_journal_mode=WAL`, `_busy_timeout=5000`, `_foreign_keys=1` — is ignored by this driver. Versions before this fix also skipped their own WAL and busy-timeout pragmas when a DSN held that form, so the database ran in rollback-journal mode. The old form is now harmless, but it still does nothing: remove it, or use a bare path. At boot WeOS logs the journal mode the database runs in, and logs a WARN when it is not `wal`.

### What changes after the upgrade

- A SQLite database that ran in rollback-journal mode switches to WAL the first time WeOS opens it. From then
  on the database is three files: `weos.db`, `weos.db-wal` and `weos.db-shm`. The `-wal` and `-shm` files stay
  beside the database while WeOS runs, and they can stay after it stops. Recent commits can be in `weos.db-wal`
  only.
- A write that meets a lock now waits up to 15 seconds before it fails with "database is locked". Before, it
  waited the driver's default of 5 seconds.

### Back up and restore a SQLite database

In WAL mode, a copy of `weos.db` alone is not a backup: it can lack recent commits, or the whole schema.

- **While WeOS runs**, make a consistent copy with the `sqlite3` command-line tool. Use either command:

  ```bash
  sqlite3 /data/weos.db ".backup /backups/weos.db"
  sqlite3 /data/weos.db "VACUUM INTO '/backups/weos.db'"
  ```

  Each command writes one complete file that holds every committed write.
- **With WeOS stopped**, you can instead copy `weos.db`, `weos.db-wal` and `weos.db-shm` together, as one set.
- **To restore**, stop WeOS, put the backup in place as `weos.db`, and delete any `weos.db-wal` and
  `weos.db-shm` left beside it. Do this before you start WeOS again. Otherwise SQLite replays the old WAL onto
  the restored file.

## PostgreSQL

Set `DATABASE_DSN` to a PostgreSQL connection string:

```bash
# Key-value format
DATABASE_DSN="host=localhost user=postgres password=secret dbname=weos sslmode=disable" weos serve

# URI format
DATABASE_DSN="postgres://postgres:secret@localhost:5432/weos?sslmode=disable" weos serve
```

WeOS auto-detects PostgreSQL from the `host=` prefix or `postgres://` scheme.

## Using a .env File

Create a `.env` file in the project root:

```bash
DATABASE_DSN=postgres://postgres:secret@localhost:5432/weos?sslmode=disable
```

This is loaded automatically on startup. The `.env` file is in `.gitignore` by default.

## CLI Flag Override

The `--database-dsn` flag overrides both the default and the environment variable:

```bash
weos serve --database-dsn "postgres://localhost:5432/weos"
```

## Auto-Migration

On startup, WeOS runs GORM AutoMigrate for core tables (event store, resource types, settings). Projection tables are created dynamically when resource types are registered.
