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

package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/services"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	"github.com/labstack/echo/v4"
	"github.com/segmentio/ksuid"
)

// ServeUploadedFiles serves the files the local storage backend wrote under
// localPath. A file in an account folder, accounts/<account>/uploads/<name>,
// is served only to a caller whose active account is <account>. A flat file
// from before account folders existed is served to any caller the route's auth
// middleware admitted. Every other request gets the same 404 a missing file
// gets, so a probe cannot tell a file it may not read from one that does not
// exist.
//
// store is the store of record when it is not the local directory — the
// bucket a FileService fans uploads out to — or nil on a local-only instance.
// With a store, the local directory is a read-through cache in front of it
// (docs/decisions/uploads-bucket-is-store-of-record.md): an account file the
// directory has no copy of is read from the store, after the same account
// check, written back into the directory, and served. A file the store does not hold either gets
// the same 404; a store that cannot be reached gets a 502, never an empty or
// partial file. Flat files never read through: they predate the bucket keys.
//
// routePrefix is the full path the route is mounted at, ending in a slash. It
// is stripped from the request path, so it must match the registration.
func ServeUploadedFiles(
	routePrefix, localPath string, store services.FileReader, logger entities.Logger,
) echo.HandlerFunc {
	flatRoot := http.Dir(localPath)
	return func(c echo.Context) error {
		ctx := c.Request().Context()
		name, ok := servableUploadName(routePrefix, c.Request().URL.Path, activeAccountID(c))
		if !ok {
			return uploadNotFound(c)
		}

		file, err := openUpload(localPath, flatRoot, name)
		if errors.Is(err, fs.ErrNotExist) && store != nil && path.Dir(name) != "/" {
			return serveFromStore(c, localPath, store, name, logger)
		}
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				logger.Warn(ctx, "could not open uploaded file", "name", name, "error", err)
			}
			return uploadNotFound(c)
		}
		// The file is only read, so a failed close loses nothing.
		defer func() { _ = file.Close() }()

		info, err := file.Stat()
		if err != nil {
			logger.Warn(ctx, "could not stat uploaded file", "name", name, "error", err)
			return uploadNotFound(c)
		}
		if !info.Mode().IsRegular() {
			return uploadNotFound(c)
		}
		serveUpload(c, info.Name(), info.ModTime(), file)
		return nil
	}
}

// serveUpload writes a stored file as the response. It stops a stored file
// from running as a page: force a download, forbid type sniffing, and deny it
// every resource if a browser renders it. The same URL is 200 for its account
// and 404 for every other, so no shared cache may keep the 200 and hand it to
// another account.
func serveUpload(c echo.Context, name string, modTime time.Time, content io.ReadSeeker) {
	header := c.Response().Header()
	header.Set("Content-Disposition", "attachment")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "default-src 'none'")
	header.Set("Cache-Control", "private, no-store")
	http.ServeContent(c.Response(), c.Request(), name, modTime, content)
}

// readThroughDir is the folder under localPath a file read from the store is
// spooled into before it is renamed into its account folder. It keeps a
// half-written spool out of the account's folder, where the read route would
// serve it and the account's file count would count it.
const readThroughDir = ".read-through"

// serveFromStore reads an account file the local directory has no copy of
// from the store, and serves it. The whole object is spooled to a file first,
// so a read the store cuts short is a 502 and never a short 200: headers are
// only written once every byte is on disk. The spool is renamed into the
// account folder, so the next read is served locally; when the directory
// cannot take it the spool is a temporary file, served once and removed.
func serveFromStore(
	c echo.Context, localPath string, store services.FileReader, name string, logger entities.Logger,
) error {
	ctx := c.Request().Context()
	key := strings.TrimPrefix(name, "/")
	object, err := store.Open(ctx, key)
	if errors.Is(err, services.ErrFileNotFound) {
		return uploadNotFound(c)
	}
	if err != nil {
		logStoreReadFailure(ctx, logger, name, err)
		return respondError(c, http.StatusBadGateway, "file storage unavailable")
	}
	// The object is only read, so a failed close loses nothing.
	defer func() { _ = object.Close() }()

	spool, keep, discard := openSpool(ctx, localPath, key, logger)
	if spool == nil {
		return respondError(c, http.StatusInternalServerError, "could not read the file")
	}
	defer discard()

	written, err := io.Copy(spool, object)
	if err == nil && object.Size >= 0 && written != object.Size {
		err = fmt.Errorf("the store sent %d of %d bytes", written, object.Size)
	}
	if err != nil {
		logStoreReadFailure(ctx, logger, name, err)
		return respondError(c, http.StatusBadGateway, "file storage unavailable")
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		logger.Warn(ctx, "could not rewind the spooled upload", "name", name, "error", err)
		return respondError(c, http.StatusInternalServerError, "could not read the file")
	}
	keep()
	serveUpload(c, path.Base(name), object.ModTime, spool)
	return nil
}

// logStoreReadFailure logs a read from the store that did not complete. A
// read the caller canceled — the person closed the tab, or the client hung
// up — is not a store fault, so it is logged at Debug: at Warn it would read
// exactly like a bucket outage and set off the same alarms.
func logStoreReadFailure(ctx context.Context, logger entities.Logger, name string, err error) {
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		logger.Debug(ctx, "the caller canceled a read of an uploaded file from the store", "name", name, "error", err)
		return
	}
	logger.Warn(ctx, "could not read uploaded file from the store", "name", name, "error", err)
}

// openSpool opens the file a store read is copied into. It prefers a spool
// under localPath's read-through folder, which keep renames into the account
// folder at key once the copy is whole; otherwise it uses a temporary file
// keep leaves alone. discard closes the spool and removes it unless keep moved
// it. A nil spool means neither could be created.
func openSpool(
	ctx context.Context, localPath, key string, logger entities.Logger,
) (spool *os.File, keep, discard func()) {
	noop := func() {}
	root, err := os.OpenRoot(localPath)
	if err == nil {
		spool, keep, discard, err = openCacheSpool(ctx, root, key, logger)
		if err == nil {
			return spool, keep, discard
		}
		// root was only opened to place the spool; closing it releases a
		// handle and writes nothing, so a failed close loses nothing.
		_ = root.Close()
	}
	logger.Warn(ctx, "could not cache an upload read from the store; serving it once", "key", key, "error", err)
	tmp, err := os.CreateTemp("", "weos-read-through-*")
	if err != nil {
		logger.Warn(ctx, "could not spool an upload read from the store", "key", key, "error", err)
		return nil, noop, noop
	}
	return tmp, noop, func() {
		// The response is already written from tmp. A failed close or remove
		// leaves one temporary file for the OS to reap; it is never served.
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}
}

// openCacheSpool creates a spool in root's read-through folder. Every path is
// opened through root, so a symlink planted in the upload directory cannot
// carry the write outside it. On success the returned discard closes root.
//
// The account folder the spool is renamed into is made here, before the copy,
// and never again by keep. An erasure of the account that runs while the copy
// does — the store had already begun sending — removes the folder, and the
// rename into it then fails, so the file does not come back behind the
// erasure. Made after the copy instead, the folder would come back for an
// erasure that ran at any point during it.
func openCacheSpool(
	ctx context.Context, root *os.Root, key string, logger entities.Logger,
) (spool *os.File, keep, discard func(), err error) {
	if err := root.MkdirAll(readThroughDir, 0o750); err != nil {
		return nil, nil, nil, err
	}
	if err := root.MkdirAll(path.Dir(key), 0o750); err != nil {
		return nil, nil, nil, err
	}
	spoolName := path.Join(readThroughDir, ksuid.New().String())
	spool, err = root.OpenFile(spoolName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, nil, nil, err
	}
	kept := false
	keep = func() {
		err := spool.Sync()
		if err == nil {
			err = root.Rename(spoolName, key)
		}
		if err != nil {
			// The open spool stays readable, so this read is still served
			// from it; only the cache is lost, and the next read of the file
			// goes to the store again. Logged, because a cache that can never
			// be written sends every read to the store and nothing else says
			// why. An erasure of the account during the copy also lands here.
			logger.Warn(ctx, "could not cache an upload read from the store; the next read goes to the store again",
				"key", key, "error", err)
			return
		}
		kept = true
	}
	discard = func() {
		// The response is already written from the spool. A failed close or
		// remove leaves at most one orphan under the read-through folder, which
		// is outside every account folder, so never served or counted, and is
		// removed by the sweep at the next start.
		_ = spool.Close()
		if !kept {
			_ = root.Remove(spoolName)
		}
		_ = root.Close()
	}
	return spool, keep, discard, nil
}

// SweepReadThroughSpools removes everything in the read-through folder under
// localPath. Call it once at start, before the read route serves: a spool
// there belongs to a read a previous process did not finish (it crashed or was
// killed mid-copy), because a read that finishes renames or removes its own.
// Nothing else ever removes one, so without the sweep each crash leaves a file
// on the upload disk for good. A failure is logged and does not stop the
// start: a leftover spool costs disk space, never a wrong answer.
func SweepReadThroughSpools(ctx context.Context, localPath string, logger entities.Logger) {
	root, err := os.OpenRoot(localPath)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		logger.Warn(ctx, "could not sweep leftover read-through spools", "dir", localPath, "error", err)
		return
	}
	// root is only used to remove the folder; closing it releases a handle
	// and writes nothing, so a failed close loses nothing.
	defer func() { _ = root.Close() }()
	leftovers, err := countEntries(root, readThroughDir)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && leftovers == 0) {
		return
	}
	if err == nil {
		err = root.RemoveAll(readThroughDir)
	}
	if err != nil {
		logger.Warn(ctx, "could not sweep leftover read-through spools",
			"dir", filepath.Join(localPath, readThroughDir), "error", err)
		return
	}
	logger.Info(ctx, "removed leftover read-through spools",
		"dir", filepath.Join(localPath, readThroughDir), "count", leftovers)
}

// countEntries counts what the folder name under root holds.
func countEntries(root *os.Root, name string) (int, error) {
	dir, err := root.Open(name)
	if err != nil {
		return 0, err
	}
	// The folder is only listed, so a failed close loses nothing.
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir(-1)
	return len(entries), err
}

// servableUploadName maps a request path to the name the file is opened by,
// and decides on that same decoded, cleaned name, so an encoded "../" cannot
// pass the account check and then resolve into another folder.
//
// Only two shapes are servable: a flat <name> at the root, and
// accounts/<accountID>/uploads/<name> in the caller's own account. "accounts"
// and "uploads" match exactly rather than case-folded, which also stops a
// case-insensitive filesystem from opening another account's folder through
// ACCOUNTS/<other>/.
func servableUploadName(routePrefix, requestPath, accountID string) (string, bool) {
	rest, ok := strings.CutPrefix(requestPath, routePrefix)
	if !ok {
		return "", false
	}
	cleaned := path.Clean("/" + rest)
	segments := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
	switch {
	case len(segments) == 1 && segments[0] != "":
		return cleaned, true
	case len(segments) == 4 && segments[0] == "accounts" && accountID != "" &&
		segments[1] == accountID && segments[2] == "uploads":
		return cleaned, true
	default:
		return "", false
	}
}

// openUpload opens a name servableUploadName accepted. An account file opens
// through an os.Root at its account's uploads folder, so a symlink planted there
// that leads out of the folder is refused, not followed. A flat file opens as
// it did before account folders.
func openUpload(localPath string, flatRoot http.FileSystem, name string) (http.File, error) {
	dir, file := path.Split(name)
	if dir == "/" {
		return flatRoot.Open(name)
	}
	root, err := os.OpenRoot(filepath.Join(localPath, filepath.FromSlash(dir)))
	if err != nil {
		return nil, err
	}
	// A file opened through the root stays open after the root closes, and the
	// root is only read, so a failed close loses nothing.
	defer func() { _ = root.Close() }()
	return root.Open(file)
}

func activeAccountID(c echo.Context) string {
	if identity := auth.AgentFromCtx(c.Request().Context()); identity != nil {
		return identity.ActiveAccountID
	}
	return ""
}

func uploadNotFound(c echo.Context) error {
	return respondError(c, http.StatusNotFound, "file not found")
}
