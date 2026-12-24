---
title: Environment Variables
parent: Reference
layout: default
nav_order: 7
---

# Environment Variables

All environment variables can be set in a `.env` file in the project root, which is loaded automatically on startup.

## Core

| Variable | Type | Default | Description |
|----------|------|---------|-------------|
| `DATABASE_DSN` | string | `weos.db` | Database connection string. File paths or `file:` URIs use SQLite; `host=...` or `postgres://...` URIs use PostgreSQL. |
| `LOG_LEVEL` | string | `info` | Logging level: `debug`, `info`, `warn`, `error`. `debug` uses Zap's development config; others use production config. |
| `EVENT_DISPATCH_TIMEOUT_SECONDS` | integer seconds | `300` | Bound, in whole seconds, on the synchronous projection of each committed event. A write stores its events first and then projects them into the read model, detached from the request, so this is the only limit on a projection that waits (on SQLite: a write queued behind the one writer, or held by `busy_timeout`). It exists to free a handler that is truly hung, not to cut a slow but healthy wait, and it cuts off only a handler that honors its context. A projection cut off by it, or one that fails for any other reason, logs one ERROR line naming the event (`event stored but its projection failed`); the write itself is kept. A row left missing (a cut-off create) comes back only from `weos worker reproject`, run with the server **stopped** (it races a live server's writes). A row left stale is also repaired by the next write to that resource, where the stale-row heal is present; that heal needs an existing row, so it cannot restore a missing one. `0` turns the bound off; any other value that is not a whole number of seconds (`5m`, `-5`), or is above `9223372036` (the most seconds a Go duration holds), is ignored, keeps the default and logs one WARN at boot. |
| `ACCOUNT_MODE` | string | `off` | What happens to a resource write that names no account. `off`: it is stored with no account, as before; no account index is built, and `weos mcp --account` is refused. `single`: the instance holds one account; the write is given that account, and an ERROR line names the rail that forgot it (`account fence: a write names no account; stored under the instance's one account`, with `rail`, `type` and `account`). Before the instance has an account the write is stored with none, for the next sole-account adoption; once the instance holds a second account the write is refused. `shared`: the instance may hold many accounts, and with a sign-in configured `serve` refuses to start unless `INSTANCE_ADMIN_ACCOUNT` is set; the write is refused with the error `the write names no account` and the ERROR line `account fence: refused a write that names no account`. Over HTTP a refused write answers `409` with the code `account_required`. The ERROR line is written once per rail and resource type in a process; the same rail's later writes are logged at `debug`. Records of a resource type a preset declares instance-scoped, and a preset's own fixtures, belong to the instance (`instance`) in both modes and are never refused. Outside `off` every projection table gets an index on `account_id`; a table that has it gets no DDL, and PostgreSQL builds a missing one `CONCURRENTLY`, in the background. Core does not adopt old records at start: its start only counts the records with no account, and logs a warning when there are any. Run `weos maintenance assign-owner --sole-account` to adopt them, or let the binary that embeds core run the adoption at its own start. Once no record names no account (the start, or an adoption, finds none), the **read fence** arms: every scoped read — listings, reads by id, reference labels, keyword search — answers only the caller's active account's records and the instance's own (`instance`), and a record of another account answers `404`, as a record that does not exist does. A signed-in person who acts in no account is refused rather than shown the instance's records alone: the resource routes answer `409` with the code `account_required`. Inside the account, `ACCOUNT_VISIBILITY` decides who reads whose records. Until the fence arms, reads are unchanged. Any other value stops the boot. See `weos maintenance assign-owner --sole-account` and `weos mcp --account` |
| `ACCOUNT_VISIBILITY` | string | `member` | Who inside one account reads a record of a type that declares no visibility of its own, once the read fence is armed (see `ACCOUNT_MODE`). `member`: the record's creator, or a member holding a read grant on it. `account`: every member and agent of the account. A type a preset declares member-private stays one person's under either value, the account's owners and admins included: once the fence is armed they get `404` for another member's record by id unless they hold a grant on it, and `404` for listing, granting or revoking the permissions on it (`403` when they hold a read grant). From then on only the record's creator can grant the read, with one exception: an operator who moves an abandoned account's records with [`weos maintenance adopt-account`]({% link _reference/cli.md %}#weos-maintenance-adopt-account) `--write` gives the owner or admin named by `--agent` a read grant on every record it moves, the member-private ones included. A grant that exists already keeps opening the record, whoever made it, until the creator revokes it. Owners and admins still change and delete the record, and they still read a record that names no creator. That holds for what an owner or admin asks for as themselves: while `ACCOUNT_IMPERSONATION` is `on`, the default, they can act as the member and read the record as its creator does. A type declared account-shared or instance-scoped is every member's under either. A notification is always its recipient's alone. **Upgrade note:** the default is the narrower one, so on an instance whose members share their records, set `ACCOUNT_VISIBILITY=account` before the fence arms, or each member stops seeing the others' records. Outside `ACCOUNT_MODE=off` the start logs the value in effect, and whether it was set or defaulted (`account fence: read visibility inside an account`, with `mode`, `accountVisibility` and `source`). It changes nothing while `ACCOUNT_MODE` is `off`. Any other value stops the boot |
| `ACCOUNT_IMPERSONATION` | string | `on` | Whether an owner or admin of an account may act as a member of it (`POST /api/admin/impersonate`). `on`: they may, as before the setting existed. `off`: nobody may. Every signed-in caller who asks to start one gets `403` with the code `impersonation_disabled`, whatever their role and whoever they name. An impersonation under way when the instance restarts with `off` ends: its next request, a start included, is refused with `403` and the code `impersonation_target_not_member`, its cookie is cleared, and later requests are answered as the person signed in. Where that next request is `GET /api/auth/me`, it is not refused: it clears the cookie and answers for the person signed in. Stopping an impersonation still works. Set it to `off` where a member-private record must stay private from the account's owners and admins. It holds under every `ACCOUNT_MODE` and does not wait for the read fence. Upper and lower case are read alike and an empty value is an unset one, as for `ACCOUNT_MODE` and `ACCOUNT_VISIBILITY`. The start of `serve` logs the value in effect, and whether it was set or defaulted (`impersonation of an account's members by its owners and admins`, with `accountImpersonation` and `source`). Any other value stops the boot, so a mistyped `off` never leaves impersonation open. The code `impersonation_target_not_member` is the one every impersonation that no longer passes gets; here it does not mean that the person left the account. **Upgrade note**, for a Go service that mounts core's middleware or handlers itself: three functions of `api/middleware` take one more argument, `switchedOff bool`. It is the last argument of `Impersonation` and of `JudgeImpersonation`, and the third of `MayImpersonate`, after the account repository. Pass `true` when the instance sets `off`; `false` keeps the behavior from before. The compiler finds those three. It does not find the two handler configs: `ImpersonationOff` in `handlers.ImpersonationHandlerConfig` and in `handlers.AccountHandlerConfig` is optional and defaults to `false`, which is impersonation **on**. Set both to the same value, or `POST /api/admin/impersonate` still starts one on an instance that sets `off`. The binary's own `serve` sets them all |

## Server

| Variable | Type | Default | Description |
|----------|------|---------|-------------|
| `SERVER_PORT` | int | `8080` | HTTP server port |
| `PORT` | int | | Alternative port variable (overrides `SERVER_PORT` in serve command) |
| `SERVER_HOST` | string | `0.0.0.0` | HTTP server bind address |
| `SESSION_SECRET` | string | `change-me-in-production` | Secret key for session cookie encryption |

## Authentication (OAuth)

OAuth is enabled when both `GOOGLE_CLIENT_ID` and `GOOGLE_CLIENT_SECRET` are set. When disabled, the server runs in development mode.

| Variable | Type | Default | Description |
|----------|------|---------|-------------|
| `GOOGLE_CLIENT_ID` | string | | Google OAuth 2.0 client ID |
| `GOOGLE_CLIENT_SECRET` | string | | Google OAuth 2.0 client secret |
| `FRONTEND_URL` | string | | Frontend URL for OAuth redirect callbacks |

## Authentication (email + password)

Sign-in and registration are separate settings, so an instance can accept sign-ins from the accounts it already has without letting anyone who reaches the hostname create another.

| Variable | Type | Default | Description |
|----------|------|---------|-------------|
| `PASSWORD_AUTH_ENABLED` | bool | `false` | Mounts `POST /api/auth/password-login` |
| `PASSWORD_REGISTRATION_ENABLED` | bool | `false` | Mounts `POST /api/auth/register`. Requires `PASSWORD_AUTH_ENABLED` — on its own it does nothing, since the accounts it created could not sign in |

An endpoint that is off is never mounted, so its path answers exactly what a path the server has never had answers — nothing to probe and no allowlist to keep correct.

What that looks like depends on the deployment rather than on registration: an unmatched `POST` under `/api` gets a bare `404`, while `GET`/`PUT`/`DELETE` are claimed by the generic resource route and get `401`, and on an instance with OAuth configured every unmatched path answers `401` with a `WWW-Authenticate: Bearer` challenge. In each case `/api/auth/register` answers identically to any address the server has never had, which is the property that matters.

Set `SESSION_SECRET` to a real value before enabling either one — with the default secret, sessions are forgeable.

> **Upgrading:** `PASSWORD_AUTH_ENABLED` used to mount registration as well. A deployment that sets only that variable keeps working for sign-in, but its register route is now closed. That is the intended change; set `PASSWORD_REGISTRATION_ENABLED=true` to restore the old behaviour on an instance that genuinely wants open self-service signup.

## Instance administration

Resource types and presets are shared by every account on an instance. On an instance with sign-in, every first sign-in makes its person the owner of a new account, so "owner or admin" alone means "anyone who signed in".

| Variable | Type | Default | Description |
|----------|------|---------|-------------|
| `INSTANCE_ADMIN_ACCOUNT` | string | | The id of the account whose owners and admins run the instance. When set, `POST /api/resource-types`, `PUT` and `DELETE /api/resource-types/:id`, and `POST /api/resource-types/presets/:name` admit only an owner or admin of this account who is acting in it. Anyone else gets `403` with code `instance_admin_required`, whose message says to act in the instance admin account and to end any impersonation first; a request with no session gets `401`; a role that cannot be read gets `500` with code `instance_admin_check_failed`. Each is the standard error envelope (`error`, `code`, `messages`). The `GET` routes are not affected. With `ACCOUNT_MODE=shared` and a sign-in configured, it is **required**: unset (or only spaces), `serve` refuses to start and says to set it, because otherwise the owner or admin of any account — and every person owns the account their first sign-in made — may change the records the instance owns. `single` and `off` start without it, with one warning when sign-in is on; with no sign-in it is ignored in every mode |

Behaviors are not covered. `PUT /api/resource-types/:typeSlug/behaviors` sets the behaviors of the caller's own active account only, and an owner or admin of that account may set them, whether or not this variable is set.

The account must exist. On a fresh instance it exists only after the operator's first sign-in: deploy, sign in as the operator, read `data.account_id` from `GET /api/auth/me`, set the variable, and restart (see [Deploy to Production]({% link _howto/deploy-to-production.md %})). When the named account does not exist, `serve` still starts but logs a warning, and every change to resource types and presets is refused.

When it is unset, those routes behave as before — any signed-in account can change the resource types — and `serve` logs one warning at boot if sign-in is configured. With no sign-in configured at all (local development) it is ignored. The command line (`weos resource-type ...`) is not affected: whoever can run it already has the database.

The variable does not yet cover the MCP tools (`/api/mcp`) or the role and sidebar settings routes, which share the same problem.

## MCP Server

| Variable | Type | Default | Description |
|----------|------|---------|-------------|
| `MCP_SERVICES` | string | (all) | Comma-separated list of MCP tool groups to enable: `person`, `organization`, `resource-type`, `resource` |

## LLM Integration

| Variable | Type | Default | Description |
|----------|------|---------|-------------|
| `GEMINI_API_KEY` | string | | Google Gemini API key |
| `GEMINI_MODEL` | string | `gemini-3.8-flash` | Gemini model identifier |
| `CONSOLIDATION_EXTRACTION_TIMEOUT_SECONDS` | integer seconds | `120` | Time limit on one memory-consolidation model call (fact extraction). A call that outruns it is abandoned and logged (`consolidation: fact extraction timed out`) against the note; the consolidation subscriber retries the note and then parks it for `weos worker parked replay consolidation <event-id>`. Every worker start logs one WARN with how many notes are parked and how many timed out; they are not replayed automatically. On SQLite the call runs outside any write transaction, so it never holds the one writer — on a parked replay too. Only a positive whole number of seconds is read; any other value (`0`, `-5`, `2m`) keeps the default and logs one WARN at boot naming it and the limit applied. There is no "off". |

## Feature Flags

| Variable | Type | Default | Description |
|----------|------|---------|-------------|
| `FEATURES` | JSON | | Feature declarations, as a JSON array of `{key, displayName, description, default, manageable, grantable}`. A malformed value stops the boot rather than declaring nothing |
| `FEATURE_CACHE_MAX_AGE_SECONDS` | int | `900` | How long a caller's resolved feature set may be served before it is resolved again |
| `FEATURE_PRIMARY_ACCOUNT_ID` | string | | The account whose owners and admins may change instance-level settings. Needed on instances with more than one account |
| `FEATURE_NOTIFY_CHANNEL` | string | `weos_feature_cache` | Postgres `LISTEN/NOTIFY` channel used to invalidate feature caches across replicas |

See the [Feature Flags reference]({% link _reference/feature-flags.md %}).

## File Storage

| Variable | Type | Default | Description |
|----------|------|---------|-------------|
| `STORAGE_LOCAL_PATH` | string | `./uploads` | Directory uploads are written to and served from (`GET /api/uploads/files/...`). With a bucket configured it is a read-through cache in front of the bucket: an account's file it has no copy of is read from the bucket, written back here and served. Each account's `accounts/<account>/.read-through` folder holds that account's reads in progress and is emptied at every start. See [The Upload Bucket Is the Store of Record]({% link decisions/uploads-bucket-is-store-of-record.md %}) |
| `STORAGE_GCS_BUCKET` | string | | Google Cloud Storage bucket that is the store of record for uploads. The instance's identity needs `storage.objects.create`, `storage.objects.list`, `storage.objects.delete` and `storage.objects.get` on it (`roles/storage.objectAdmin` carries all four). `storage.objects.get` is what reads a file back when the local copy is gone: without it nothing fails until then, and then every such read answers `502` and logs a WARN naming the permission. Takes precedence over `STORAGE_S3_BUCKET` when both are set |
| `STORAGE_S3_BUCKET` | string | | AWS S3 bucket that is the store of record for uploads. The instance's identity needs `s3:PutObject`, `s3:DeleteObject` and `s3:GetObject` on the bucket's objects and `s3:ListBucket` on the bucket. `s3:GetObject` is what reads a file back when the local copy is gone. Without `s3:ListBucket`, S3 answers a read of a missing key with `403 AccessDenied` instead of `NoSuchKey`, so the read route answers `502`, not `404`; core does not read `AccessDenied` as a missing file, because that would hide a real permission fault. A denied read logs a WARN naming both permissions |
| `STORAGE_S3_REGION` | string | `us-east-1` | Region of `STORAGE_S3_BUCKET` |
| `STORAGE_MAX_UPLOAD_BYTES` | int | `52428800` (50 MB) | Largest upload accepted, in bytes |
| `STORAGE_READ_THROUGH_TIMEOUT` | duration | `1m` | Longest a read of an upload from the bucket may take when the local copy is gone: opening the object and copying all of it. A read still running then answers `502` and logs a WARN. Serving a local copy is not bounded by it. At most eight reads from the bucket run at once; a read that waits for a slot past this timeout answers `503` A value that is not a positive Go duration (`90s`, `2m`) is ignored |

## Analytics (Optional)

| Variable | Type | Default | Description |
|----------|------|---------|-------------|
| `BIGQUERY_PROJECT_ID` | string | | Google BigQuery project ID. When set, enables dual-write event store (events written to both primary DB and BigQuery). |
| `BIGQUERY_DATASET_ID` | string | | BigQuery dataset ID |
| `BIGQUERY_TABLE_ID` | string | | BigQuery table ID |

## Example .env File

```bash
# Database
DATABASE_DSN=weos.db
LOG_LEVEL=debug

# Server
SERVER_PORT=8080
SESSION_SECRET=my-super-secret-key

# OAuth (comment out for dev mode)
# GOOGLE_CLIENT_ID=your-client-id.apps.googleusercontent.com
# GOOGLE_CLIENT_SECRET=your-client-secret
# FRONTEND_URL=http://localhost:3000

# Email + password sign-in (both default to false)
# PASSWORD_AUTH_ENABLED=true
# PASSWORD_REGISTRATION_ENABLED=true
```
