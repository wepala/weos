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
	"github.com/wepala/weos/v3/infrastructure/storage"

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
// check, written back into the directory, and served. A file the store does
// not hold either gets the same 404; a store that cannot be reached, or does
// not finish sending the file within readTimeout, gets a 502, never an empty
// or partial file. readTimeout bounds only the read from the store; a
// non-positive value leaves it unbounded. Flat files never read through: they
// predate the bucket keys.
//
// At most maxStoreReads reads from the store run at once, so the spools on
// the upload disk and in the temporary directory never hold more than
// maxStoreReads whole objects. A read holds its slot only while its spool is
// staging space: a spool moved into the cache frees the slot before the file
// is sent, so a slow download of a cached file never keeps another read from
// the store waiting. A spool that is not kept is served once and holds its
// disk until the response is done, so it keeps its slot until then, and that
// response gets a write deadline (serveOnceDeadline) so a client that reads
// slowly or not at all cannot hold the slot for good. A read that waits for a
// slot waits within readTimeout; one still waiting then gets a 503.
//
// routePrefix is the full path the route is mounted at, ending in a slash. It
// is stripped from the request path, so it must match the registration.
func ServeUploadedFiles(
	routePrefix, localPath string, store services.FileReader, readTimeout time.Duration, logger entities.Logger,
) echo.HandlerFunc {
	flatRoot := http.Dir(localPath)
	slots := make(chan struct{}, maxStoreReads)
	return func(c echo.Context) error {
		ctx := c.Request().Context()
		name, ok := servableUploadName(routePrefix, c.Request().URL.Path, activeAccountID(c))
		if !ok {
			return uploadNotFound(c)
		}

		file, err := openUpload(localPath, flatRoot, name)
		if errors.Is(err, fs.ErrNotExist) && store != nil && path.Dir(name) != "/" {
			return serveFromStore(c, localPath, store, slots, name, readTimeout, logger)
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

// maxStoreReads is how many reads from the store one read route runs at once.
// Each spools a whole object, up to the largest upload, before it serves a
// byte, so this bounds the disk the spools can take. A variable so a test can
// lower it.
var maxStoreReads = 8

// spoolFile is the file a read from the store is copied into before it is
// served.
type spoolFile interface {
	io.ReadWriteSeeker
	io.Closer
	Sync() error
}

// wrapCacheSpool wraps every cache spool openCacheSpool opens. It is the
// identity; a test replaces it to stand in for a cache volume that fails
// mid-copy.
var wrapCacheSpool = func(f spoolFile) spoolFile { return f }

// spool is a whole copy of a store object on local disk, or a copy in
// progress. keep, called once the copy is whole, moves it into the account's
// uploads folder with the object's modification time, so the next read is
// served locally, and reports whether it did; a spool that cannot be kept
// does nothing and reports false. discard closes the spool and removes it
// unless keep moved it.
type spool struct {
	file    spoolFile
	keep    func(modTime time.Time) bool
	discard func()
}

// storeReadError marks a failure of the store's side of a copy, so the caller
// can tell it from a failure to write the copy locally.
type storeReadError struct{ err error }

func (e *storeReadError) Error() string { return e.err.Error() }
func (e *storeReadError) Unwrap() error { return e.err }

// serveFromStore reads an account file the local directory has no copy of
// from the store, and serves it. The whole object is spooled to a file first,
// so a read the store cuts short is a 502 and never a short 200: headers are
// only written once every byte is on disk. The spool is renamed into the
// account folder, so the next read is served locally; when the directory
// cannot take it the spool is an anonymous temporary file, served once.
//
// readTimeout, when positive, bounds waiting for one of slots, opening and
// copying the object. The copy is whole before anything is served, so serving
// the spool is not bounded by it. A spool moved into the cache gives its slot
// back before the file is sent: it is the cached file now, not staging space.
// A spool that is not kept holds its disk until it is discarded, after the
// response, so it keeps its slot until then and the response is sent within
// serveOnceDeadline.
func serveFromStore(
	c echo.Context, localPath string, store services.FileReader, slots chan struct{}, name string,
	readTimeout time.Duration, logger entities.Logger,
) error {
	ctx := c.Request().Context()
	if readTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, readTimeout)
		defer cancel()
	}
	held := false
	release := func() {
		if held {
			held = false
			<-slots
		}
	}
	select {
	case slots <- struct{}{}:
		held = true
		// Deferred before the spool's discard, so it runs after it.
		defer release()
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			logger.Debug(ctx, "the caller canceled a read of an uploaded file while it waited for the store",
				"name", name)
		} else {
			logger.Warn(ctx, "too many reads of uploaded files from the store at once; refused one",
				"name", name, "limit", cap(slots))
		}
		c.Response().Header().Set("Retry-After", "5")
		return respondError(c, http.StatusServiceUnavailable, "file storage busy")
	}
	key := strings.TrimPrefix(name, "/")
	object, sp, err := fetchFromStore(ctx, localPath, store, key, logger)
	var readErr *storeReadError
	switch {
	case errors.Is(err, services.ErrFileNotFound):
		return uploadNotFound(c)
	case errors.As(err, &readErr):
		logStoreReadFailure(ctx, logger, name, readErr.err)
		return respondError(c, http.StatusBadGateway, "file storage unavailable")
	case err != nil:
		logger.Warn(ctx, "could not spool an upload read from the store", "name", name, "error", err)
		return respondError(c, http.StatusInternalServerError, "could not read the file")
	}
	defer sp.discard()
	// After the copy the spool's offset is its size.
	size, err := sp.file.Seek(0, io.SeekCurrent)
	if err == nil {
		_, err = sp.file.Seek(0, io.SeekStart)
	}
	if err != nil {
		logger.Warn(ctx, "could not rewind the spooled upload", "name", name, "error", err)
		return respondError(c, http.StatusInternalServerError, "could not read the file")
	}
	if sp.keep(object.ModTime) {
		// The spool is the cached file now and takes no staging space, so the
		// slot goes to the next read before this one is sent. The send can
		// take as long as the client does; the server has no write timeout.
		release()
	} else {
		// The spool holds its disk until it is discarded, after the
		// response, so the slot stays held to keep that disk bounded, and
		// the response gets a deadline so the slot is not held for good.
		defer limitServeOnceWrite(c, name, size, logger)()
	}
	serveUpload(c, path.Base(name), object.ModTime, sp.file)
	return nil
}

// serveOnceMinTime and serveOnceMinRate set the write deadline of a response
// served from a spool that is not kept: serveOnceMinTime, plus the time the
// file takes to send at serveOnceMinRate bytes a second. A client slower than
// that is cut off, and can ask again. Variables so a test can change them.
var (
	serveOnceMinTime       = 30 * time.Second
	serveOnceMinRate int64 = 64 << 10
)

// serveOnceDeadline is how long a response served from a spool that is not
// kept, of size bytes, may take to send.
func serveOnceDeadline(size int64) time.Duration {
	d := serveOnceMinTime
	if serveOnceMinRate > 0 && size > 0 {
		d += time.Duration(size/serveOnceMinRate) * time.Second
	}
	return d
}

// limitServeOnceWrite puts the write deadline of serveOnceDeadline(size) on
// the response, and returns the function that takes it off again, which the
// caller runs once the response is sent. The deadline is on the connection,
// so a kept-alive connection would carry it into its next request if it were
// left on.
func limitServeOnceWrite(c echo.Context, name string, size int64, logger entities.Logger) (lift func()) {
	ctx := c.Request().Context()
	rc := http.NewResponseController(c.Response())
	err := rc.SetWriteDeadline(time.Now().Add(serveOnceDeadline(size)))
	switch {
	case errors.Is(err, http.ErrNotSupported):
		// Only a writer that is not a connection, such as a test recorder,
		// takes no deadline; no client is waiting on it.
		logger.Debug(ctx, "the response takes no write deadline; serving an upload once without one", "name", name)
		return func() {}
	case err != nil:
		logger.Warn(ctx, "could not bound the write of an upload served once", "name", name, "error", err)
		return func() {}
	}
	return func() {
		// The response is done. A connection that cannot take the deadline off
		// is one the send already broke, and the server closes it.
		_ = rc.SetWriteDeadline(time.Time{})
	}
}

// fetchFromStore copies the object at key into a spool. It tries a cache
// spool first, in the account's read-through folder; when that cannot be
// created, or the local disk fails while the object is copied into it (the
// cache volume runs out of space mid-copy), the object is read again into an
// anonymous temporary file instead, which is served once and not kept.
//
// The error is ErrFileNotFound for an object the store does not hold, a
// *storeReadError when the store could not be read or cut the read short, and
// anything else when no local spool could take the file. The returned object
// is closed; only its Size and ModTime are left to read.
func fetchFromStore(
	ctx context.Context, localPath string, store services.FileReader, key string, logger entities.Logger,
) (*services.StoredFile, *spool, error) {
	object, err := openObject(ctx, store, key)
	if err != nil {
		return nil, nil, err
	}
	cache, err := openCacheSpool(ctx, localPath, key, logger)
	if err == nil {
		err = copyObject(cache.file, object)
		closeObject(object)
		if err == nil {
			return object, cache, nil
		}
		cache.discard()
		if errors.As(err, new(*storeReadError)) {
			return nil, nil, err
		}
	}
	// Logged before the object is read again: when that read fails too, its
	// error is the one returned, and the disk's failure would be lost.
	logger.Warn(ctx, "could not cache an upload read from the store; serving it once from a temporary file",
		"key", key, "error", err)
	if cache != nil {
		// The local disk failed during the copy, not the store. The object is
		// spent, so it is read again, into a spool the cache's disk does not
		// hold.
		if object, err = openObject(ctx, store, key); err != nil {
			return nil, nil, err
		}
	}
	defer closeObject(object)
	tmp, err := openTempSpool()
	if err != nil {
		return nil, nil, err
	}
	if err := copyObject(tmp.file, object); err != nil {
		tmp.discard()
		return nil, nil, err
	}
	return object, tmp, nil
}

// openObject opens the object at key. A failure that is not a missing object
// is the store's, so it comes back as a *storeReadError.
func openObject(ctx context.Context, store services.FileReader, key string) (*services.StoredFile, error) {
	object, err := store.Open(ctx, key)
	if err != nil && !errors.Is(err, services.ErrFileNotFound) {
		return nil, &storeReadError{err: err}
	}
	return object, err
}

// closeObject closes an object read from the store. It is only read, so a
// failed close loses nothing.
func closeObject(object *services.StoredFile) { _ = object.Close() }

// copyObject copies all of object into dst. It tells the two sides of the
// copy apart: a read that fails, or yields fewer bytes than the store said it
// would, is a *storeReadError; a failed write is the local disk's, and comes
// back as it is.
func copyObject(dst io.Writer, object *services.StoredFile) error {
	w := &recordingWriter{w: dst}
	written, err := io.Copy(w, object)
	if w.err != nil {
		return w.err
	}
	if err == nil && object.Size >= 0 && written != object.Size {
		err = fmt.Errorf("the store sent %d of %d bytes", written, object.Size)
	}
	if err != nil {
		return &storeReadError{err: err}
	}
	return nil
}

// recordingWriter remembers the error its writer answered, so a copy that
// fails can be blamed on the right side.
type recordingWriter struct {
	w   io.Writer
	err error
}

func (r *recordingWriter) Write(p []byte) (int, error) {
	n, err := r.w.Write(p)
	if err != nil {
		r.err = err
	}
	return n, err
}

// logStoreReadFailure logs a read from the store that did not complete. A
// read the caller canceled — the person closed the tab, or the client hung
// up — is not a store fault, so it is logged at Debug: at Warn it would read
// exactly like a bucket outage and set off the same alarms. A read that ran
// past its deadline is a store fault and stays a Warn.
func logStoreReadFailure(ctx context.Context, logger entities.Logger, name string, err error) {
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		logger.Debug(ctx, "the caller canceled a read of an uploaded file from the store", "name", name, "error", err)
		return
	}
	logger.Warn(ctx, "could not read uploaded file from the store", "name", name, "error", err)
}

// openTempSpool opens an anonymous temporary file to spool a read that is
// served once and not kept. Its name is removed as soon as it is created: the
// open handle still reads and writes it, and a process that stops mid-copy
// leaves nothing on disk for anyone to find. Where an open file cannot be
// removed (Windows), the name is removed when the spool is discarded instead.
func openTempSpool() (*spool, error) {
	tmp, err := os.CreateTemp("", "weos-read-through-*")
	if err != nil {
		return nil, err
	}
	// A failed remove only means this platform keeps an open file's name;
	// discard retries it once the file is closed.
	unlinked := os.Remove(tmp.Name()) == nil
	return &spool{
		file: tmp,
		keep: func(time.Time) bool { return false },
		discard: func() {
			// The response is already written from tmp. A failed close or
			// remove leaves at most one temporary file for the OS to reap; it
			// is never served.
			_ = tmp.Close()
			if !unlinked {
				_ = os.Remove(tmp.Name())
			}
		},
	}, nil
}

// openCacheSpool creates a spool in the read-through folder of the account
// that owns key, accounts/<account>/.read-through. Every path is opened
// through a root at localPath, so a symlink planted in the upload directory
// cannot carry the write outside it. The account's folder, its read-through
// folder and its uploads folder must each be a folder, not a symlink, so none
// can carry the write to a place inside the upload directory that an erasure
// of the account does not remove. The spool sits inside the account's folder,
// so an erasure of the account removes it too, even one left by a read a crash
// cut short; and outside its uploads folder, so the read route never serves
// it.
//
// The account folders the spool is created in and renamed into are made
// here, before the copy, and never again by keep. An erasure of the account
// that runs while the copy does — the store had already begun sending —
// removes the folder, and the rename into it then fails, so the file does not
// come back behind the erasure. Made after the copy instead, the folder would
// come back for an erasure that ran at any point during it.
func openCacheSpool(
	ctx context.Context, localPath, key string, logger entities.Logger,
) (*spool, error) {
	segments := strings.Split(key, "/")
	if len(segments) != 4 {
		return nil, fmt.Errorf("upload key %q is not accounts/<account>/uploads/<name>", key)
	}
	root, err := os.OpenRoot(localPath)
	if err != nil {
		return nil, err
	}
	spoolDir := storage.AccountReadThroughFolder(segments[1])
	spoolName := path.Join(spoolDir, ksuid.New().String())
	var file *os.File
	err = root.MkdirAll(spoolDir, 0o750)
	if err == nil {
		err = root.MkdirAll(path.Dir(key), 0o750)
	}
	if err == nil {
		err = refuseLinkedFolders(root, path.Dir(spoolDir), spoolDir, path.Dir(key))
	}
	if err == nil {
		file, err = root.OpenFile(spoolName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	}
	if err != nil {
		// root was only opened to place the spool; closing it releases a
		// handle and writes nothing, so a failed close loses nothing.
		_ = root.Close()
		return nil, err
	}
	f := wrapCacheSpool(file)
	kept := false
	keep := func(modTime time.Time) bool {
		err := f.Sync()
		if err == nil && !modTime.IsZero() {
			// The first serve reports the store's modification time. The
			// cached copy keeps it, so a later serve reports the same time and
			// a client resuming with If-Range gets its range, not the whole
			// file again.
			err = root.Chtimes(spoolName, modTime, modTime)
		}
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
			return false
		}
		kept = true
		return true
	}
	discard := func() {
		// The response is already written from the spool. A failed close or
		// remove leaves at most one orphan in the account's read-through
		// folder, which is never served or counted, is removed by the sweep
		// at the next start, and goes with the account if it is erased.
		_ = f.Close()
		if !kept {
			_ = root.Remove(spoolName)
		}
		_ = root.Close()
	}
	return &spool{file: f, keep: keep, discard: discard}, nil
}

// refuseLinkedFolders fails unless every folder in names, under root, is a
// folder of its own and not a symlink. The root keeps a symlink from leading
// out of the upload directory, but not from leading to another place inside
// it. An erasure removes the account's folder and does not follow a symlink
// in it, so a spool or a cached file written through one would outlive the
// erasure. The caller spools to a temporary file instead.
func refuseLinkedFolders(root *os.Root, names ...string) error {
	for _, name := range names {
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is not a folder of its own (mode %s)", name, info.Mode())
		}
	}
	return nil
}

// SweepReadThroughSpools removes every spool in the accounts' read-through
// folders under localPath. Call it once at start, before the read route
// serves: a spool there belongs to a read a previous process did not finish
// (it crashed or was killed mid-copy), because a read that finishes renames or
// removes its own. Nothing else removes one short of the account's erasure, so
// without the sweep each crash leaves a file on the upload disk. A failure is
// logged and does not stop the start: a leftover spool costs disk space, never
// a wrong answer.
func SweepReadThroughSpools(ctx context.Context, localPath string, logger entities.Logger) {
	root, err := os.OpenRoot(localPath)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		logger.Warn(ctx, "could not sweep leftover read-through spools", "dir", localPath, "error", err)
		return
	}
	// root is only used to list and remove folders; closing it releases a
	// handle and writes nothing, so a failed close loses nothing.
	defer func() { _ = root.Close() }()
	accounts, err := listEntries(root, "accounts")
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		logger.Warn(ctx, "could not sweep leftover read-through spools", "dir", localPath, "error", err)
		return
	}
	removed := 0
	var failures []error
	for _, account := range accounts {
		if !account.IsDir() {
			continue
		}
		folder := storage.AccountReadThroughFolder(account.Name())
		leftovers, err := listEntries(root, folder)
		if errors.Is(err, fs.ErrNotExist) || (err == nil && len(leftovers) == 0) {
			continue
		}
		if err == nil {
			err = root.RemoveAll(folder)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", folder, err))
			continue
		}
		removed += len(leftovers)
	}
	if len(failures) > 0 {
		logger.Warn(ctx, "could not sweep leftover read-through spools",
			"dir", localPath, "error", errors.Join(failures...))
	}
	if removed > 0 {
		logger.Info(ctx, "removed leftover read-through spools", "dir", localPath, "count", removed)
	}
}

// listEntries lists what the folder name under root holds.
func listEntries(root *os.Root, name string) ([]fs.DirEntry, error) {
	dir, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	// The folder is only listed, so a failed close loses nothing.
	defer func() { _ = dir.Close() }()
	return dir.ReadDir(-1)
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
