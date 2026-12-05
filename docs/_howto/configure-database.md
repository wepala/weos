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

WeOS uses a pure-Go SQLite driver, which reads a pragma only in the form `_pragma=name(value)`. On a file database WeOS adds `_pragma=journal_mode(WAL)`, `_pragma=busy_timeout(15000)` and `_txlock=immediate` itself, unless the DSN already sets that pragma (or `_txlock`) in this form. The cgo driver's form — `_journal_mode=WAL`, `_busy_timeout=5000`, `_foreign_keys=1` — is ignored by this driver. Versions before this fix also skipped their own WAL and busy-timeout pragmas when a DSN held that form, so the database ran in rollback-journal mode. The old form is now harmless, but it still does nothing: remove it, or use a bare path. At boot WeOS logs the journal mode the database runs in, and logs a WARN when it is not `wal`.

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
