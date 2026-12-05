---
title: Configuration
parent: Reference
layout: default
nav_order: 2
---

# Configuration

WeOS configuration is loaded in layers, with each step overriding the previous.

## Loading Order

1. **`config.Default()`** — hard-coded sensible defaults for local development
2. **`godotenv.Load()`** — loads a `.env` file (if present) into the process environment
3. **`cfg.LoadFromEnvironment()`** — reads environment variables into the Config struct
4. **CLI flags** — `--database-dsn`, `--verbose` override everything

## Config Fields

| Field | Type | Default | Env Var | Description |
|-------|------|---------|---------|-------------|
| `DatabaseDSN` | string | `"weos.db"` | `DATABASE_DSN` | Database connection string |
| `LogLevel` | string | `"info"` | `LOG_LEVEL` | Logging level: `debug`, `info`, `warn`, `error` |
| `EventDispatchTimeout` | integer seconds (`time.Duration` in Go) | `300` (5 minutes) | `EVENT_DISPATCH_TIMEOUT_SECONDS` | Bound on each committed event's synchronous projection; it cuts off only a handler that honors its context. The env var takes a whole number of seconds: `0` turns the bound off, and any other value (`5m`, `-5`, or more than `9223372036` seconds) is ignored with one WARN at boot naming it and the kept value. In Go, a zero field means the default; set `config.DispatchTimeoutDisabled` to turn the bound off. See [Environment Variables]({% link _reference/environment-variables.md %}) |
| `Server.Port` | int | `8080` | `SERVER_PORT` | HTTP server port |
| `Server.Host` | string | `"0.0.0.0"` | `SERVER_HOST` | HTTP server bind address |
| `SessionSecret` | string | `"change-me-in-production"` | `SESSION_SECRET` | Secret key for session cookies |
| `OAuth.GoogleClientID` | string | `""` | `GOOGLE_CLIENT_ID` | Google OAuth client ID |
| `OAuth.GoogleClientSecret` | string | `""` | `GOOGLE_CLIENT_SECRET` | Google OAuth client secret |
| `OAuth.FrontendURL` | string | `""` | `FRONTEND_URL` | Frontend URL for OAuth redirects |
| `InstanceAdminAccountID` | string | `""` | `INSTANCE_ADMIN_ACCOUNT` | Account whose owners and admins, acting in it, may change resource types and install presets over HTTP. Unset: any signed-in account may (see [Environment Variables]({% link _reference/environment-variables.md %})) |
| `LLM.GeminiAPIKey` | string | `""` | `GEMINI_API_KEY` | Google Gemini API key |
| `LLM.GeminiModel` | string | `"gemini-3.8-flash"` | `GEMINI_MODEL` | Gemini model ID |
| `LLM.FactExtractionTimeout` | integer seconds (`time.Duration` in Go) | `120` (2 minutes) | `CONSOLIDATION_EXTRACTION_TIMEOUT_SECONDS` | Time limit on one memory-consolidation model call. A call past it is abandoned, logged, and fails the episode, which the consolidation subscriber retries and then parks. Only a positive whole number of seconds is read; anything else keeps the default and is named in one WARN at boot. In Go, zero means the default |
| `BigQueryProjectID` | string | `""` | `BIGQUERY_PROJECT_ID` | BigQuery project ID (dual-write event store) |
| `BigQueryDatasetID` | string | `""` | `BIGQUERY_DATASET_ID` | BigQuery dataset ID |
| `BigQueryTableID` | string | `""` | `BIGQUERY_TABLE_ID` | BigQuery table ID |

## Database DSN Formats

The database driver is auto-detected from the DSN format:

**SQLite** (default):
```
weos.db
file:weos.db?_pragma=busy_timeout(30000)
```

WeOS uses a pure-Go SQLite driver, which reads a pragma only in the form `_pragma=name(value)`. On a file database WeOS adds `_pragma=journal_mode(WAL)`, `_pragma=busy_timeout(15000)` and `_txlock=immediate` itself, unless the DSN already sets that pragma (or `_txlock`) in this form. The cgo driver's form — `_journal_mode=WAL`, `_busy_timeout=5000`, `_foreign_keys=1` — is ignored by this driver. Versions before this fix also skipped their own WAL and busy-timeout pragmas when a DSN held that form, so the database ran in rollback-journal mode. The old form is now harmless, but it still does nothing: remove it, or use a bare path. At boot WeOS logs the journal mode the database runs in, and logs a WARN when it is not `wal`.

**PostgreSQL**:
```
host=localhost user=postgres password=secret dbname=weos sslmode=disable
postgres://postgres:secret@localhost:5432/weos?sslmode=disable
```

## OAuth

OAuth is **enabled** when both `GOOGLE_CLIENT_ID` and `GOOGLE_CLIENT_SECRET` are set. When OAuth is disabled, the server runs in development mode with `SoftAuth` middleware (uses `X-Dev-Agent` header for identity).

## Using a .env File

Create a `.env` file in the project root:

```bash
DATABASE_DSN=weos.db
LOG_LEVEL=debug
SERVER_PORT=8080
SESSION_SECRET=my-secret-key
```

The `.env` file is loaded automatically on startup. It's listed in `.gitignore` by default.

## Validation

`Config.Validate()` checks:
- `DatabaseDSN` must not be empty → `ErrMissingDatabaseDSN`
- `LogLevel` must be one of `debug`, `info`, `warn`, `error` → `ErrInvalidLogLevel`
