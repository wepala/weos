---
title: "ADR: The Upload Bucket Is the Store of Record"
parent: Architecture Decision Records
layout: default
nav_order: 20
---

# ADR: The Upload Bucket Is the Store of Record, and the Local Upload Folder Is a Read-Through Cache

**Status:** Accepted (Implemented)
**Date:** 2026-12-18
**Tickets:** beads `wm-jg83b3` (the change), `wm-5fu7t` (the follow-up it closes), review findings `wm-noc6e9`, `wm-ojalfw`, `wm-0ym608`, `wm-4f1zq3`, `wm-vtv2a9`, `wm-g0sz4c`
**Amends:** [What Core Carries for WeHungry]({% link decisions/wehungry-food-types-uploads-and-account-erasure.md %}) — its story 2 consequence "the route serves the local replica only"

## Context and Problem Statement

With `STORAGE_GCS_BUCKET` or `STORAGE_S3_BUCKET` set, an upload is written to the bucket
first (the composite's primary) and then to `STORAGE_LOCAL_PATH` (its secondary). The read
route, `GET /api/uploads/files/accounts/<account>/uploads/<name>`, served the local folder
only. The bucket copy was never read back.

That made the local folder, not the bucket, the copy every read depended on. A machine whose
disk is replaced, an instance rolled onto a fresh disk, or an account moved to another
instance that serves from its own disk, answered `404` for every file it had not itself
received, though the bucket held each one. `Storage.LocalPath` had to outlive the machine,
which is the job the bucket was configured to do.

## Decision Drivers

- A file the bucket holds must be servable from any instance that serves its account, with
  nothing copied by hand first.
- The account check must not weaken: a read of the bucket may only ever reach the caller's
  own account's uploads, never another key.
- A file must be whole or not sent. A short or failed read must never become a short `200`.
- A missing file and an unreachable store must stay distinguishable: `404` for the first,
  `502` for the second.
- A local-only instance (no bucket) must behave exactly as before.
- Reads after the first should not cost a bucket round trip.

## Considered Options

1. **Keep serving the local folder only**, and require the local disk to outlive the machine.
2. **Redirect to a signed, expiring bucket URL** for every read.
3. **Proxy every read from the bucket**, with no local copy.
4. **The bucket is the store of record, and the local folder a read-through cache in front of
   it.** Serve the local copy when there is one; otherwise read the bucket, write the copy
   back into the local folder, and serve it.

## Decision

**Option 4.**

- `services.FileReader` (`domain/services/file_service.go`) is the read port:
  `Open(ctx, key) (*StoredFile, error)`. It is an interface of its own, found by type
  assertion like `AccountFileCounter`. The GCS and S3 backends implement it; the local
  backend does not, because on a local-only instance the folder the route serves from is
  already the store of record. The composite implements it by asking its primary.
- A key that is not `accounts/<account>/uploads/<name>` is refused by each backend before the
  bucket is asked (`storage.ValidateUploadKey`), and the route runs its account check on the
  decoded, cleaned path before it calls `Open`. Both the refusal and a key the bucket holds no
  object under wrap `services.ErrFileNotFound`, which the route answers `404`, the same body
  as any missing file. Any other error is a `502` "file storage unavailable".
- The route copies the whole object into a spool in the account's read-through folder,
  `STORAGE_LOCAL_PATH/accounts/<account>/.read-through`, checks its size, and only then writes
  headers, so a cut-short read is a `502`, never a short `200`. The spool sits inside the
  account's folder, so erasing the account removes it too, even one a crash left behind; it sits
  outside the `uploads` folder, so the route never serves it, and the local backend's
  `CountAccountFiles` skips it. The spool is synced, given the bucket object's modification
  time (so a client resuming with `If-Range` across the first, bucket-served read and a later,
  cached one gets its range), then renamed into the account folder, so the next read is
  local. The account folder is created before the copy, never after it. Erasure deletes the
  bucket object first and the local folder second, so an erasure that runs while a copy is
  in progress (the bucket had already begun sending) removes the folder, and the rename into
  it then fails: the file does not come back behind the erasure. Creating the folder after
  the copy would bring it back for an erasure at any point during the copy. When the cache
  cannot be written the read is still served, from the spool or a temporary file, and the
  failure is logged at WARN. A local disk that fails during the copy (the cache volume runs
  out of space) is not a bucket fault: the object is read again into the temporary file. The
  temporary file's name is removed as soon as it is created, so a process that stops mid-copy
  leaves nothing in the system temporary directory. When no local spool can take the file the
  answer is a `500`, not the bucket's `502`.
- Opening and copying the bucket object is bounded by `STORAGE_READ_THROUGH_TIMEOUT` (one
  minute by default). A read still running then answers `502` and logs a WARN, instead of
  holding the request open while the bucket stalls or its client retries. Serving a local copy
  is not bounded by it.
- At most eight reads from the bucket run at once. Each spools a whole object before it serves
  a byte and holds its slot until its spool is discarded, so the spools never hold more than
  eight objects. A read that waits for a slot waits within `STORAGE_READ_THROUGH_TIMEOUT`; one
  still waiting then answers `503` with `Retry-After` and logs a WARN.
- The account's folder, its `.read-through` folder and its `uploads` folder must each be a
  folder, not a symlink. A symlink to another place inside the upload directory would carry a
  spool or a cached file where erasing the account does not look, so the read is served once
  from a temporary file instead and nothing is cached.
- Every start empties each account's `.read-through` folder: a spool there belongs to a read
  a previous process did not finish, and nothing short of the account's erasure removes it.
- Flat files from before account folders never read through. They were never written under a
  bucket key the route can name.
- A composite whose primary cannot read (the local backend first) answers `Open` with
  `ErrFileNotFound`, so its missing files stay `404`, as on a local-only instance.
- A read the caller canceled is logged at DEBUG, not WARN, so a closed tab does not read
  like a bucket outage.

### Permissions the read needs

Uploads, the per-account file count and erasure create, list and delete objects. The read
adds one permission they never needed, so a least-privilege role written before this change
can lack it, and nothing fails until a local copy is gone:

| Bucket | Needs | Note |
|---|---|---|
| GCS | `storage.objects.get` (with `.create`, `.list`, `.delete`) | `roles/storage.objectAdmin` carries all four. |
| S3 | `s3:GetObject` (with `s3:PutObject`, `s3:DeleteObject`, and `s3:ListBucket` on the bucket) | Without `s3:ListBucket`, S3 answers a missing key with `403 AccessDenied`, not `NoSuchKey`. |

A denied read is not a missing file: it stays a `502`, and the backend's error, which the
route logs at WARN, names the permission. On S3 `AccessDenied` is deliberately **not** mapped
to `ErrFileNotFound` — that would turn a real permission fault into a quiet `404` on every
file.

## Consequences

- `Storage.LocalPath` no longer has to outlive the machine on an instance with a bucket. Its
  contents are a cache, and losing them costs a bucket read per file, not the files.
- The first read of a file the cache does not hold waits for the whole object before it
  sends a byte; up to `STORAGE_MAX_UPLOAD_BYTES` (50 MB by default) must arrive within the
  response-header timeout of every proxy in front of the instance. Two reads of the same
  uncached file each read the bucket in full; the atomic rename keeps the result correct.
- The cache is never evicted. A file for an account that has left the instance stays until
  the account is erased on that instance or the disk is replaced.
- A missing file in the caller's own account now costs one bucket round trip before its `404`.
- Every serve of a file reports the bucket's last-modified time: the cached copy is given
  it before it is kept. Responses carry `Cache-Control: private, no-store`, so nothing
  caches on it.
- Erasure removes the local folder on the instance that runs it. An account served from more
  than one upload disk, at once or one after the other, keeps whatever another disk holds:
  the uploads it received there and the files it read through there. This predates the read
  route reading the bucket — an upload always left a copy on the disk that received it — and
  is not something the route can see, because it cannot know which other disks will serve the
  account. Reaching every disk is the erasure's job, and is tracked separately.
- The erasure window is not zero: an erasure that deletes both the bucket object and the
  local folder after the bucket has begun answering the read but before the folder is
  created — inside the bucket's time to first byte — can still leave one cached file.
- An upload whose local cache write fails still fails, and leaves its object in the bucket
  (recorded only by an error log line), as the WeHungry record describes. With the bucket the
  store of record that is the stricter of the two choices, and is tracked separately.

## Further Reading

- `api/handlers/upload_file_handler.go` — `ServeUploadedFiles`, `serveFromStore`,
  `SweepReadThroughSpools`.
- `domain/services/file_service.go` — `FileReader`, `StoredFile`, `ErrFileNotFound`.
- `infrastructure/storage/gcs/gcs.go` and `infrastructure/storage/s3/s3.go` — `Open`.
- [Environment variables]({% link _reference/environment-variables.md %}) — the `STORAGE_*`
  settings and the permissions each bucket needs.
