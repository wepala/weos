package handlers_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wepala/weos/v3/api/handlers"
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/services"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	"github.com/labstack/echo/v4"
)

// fakeStore stands in for the bucket behind the local upload directory: it
// holds objects by key, and can be told to fail every read or to send fewer
// bytes than it promised.
type fakeStore struct {
	mu      sync.Mutex
	objects map[string]string
	fail    error // every Open answers this
	short   bool  // a read promises the object's size and sends half
	readErr error // every Read of an opened object answers this
	// stall makes Open, or every Read of an opened object, wait until the
	// read's context ends and answer its error: a bucket that stops
	// answering.
	stallOpen, stallRead bool
	// duringRead runs once, at the first Read of an opened object: while the
	// route is copying it.
	duringRead func()
	opened     []string
}

// hookedReader runs hook once, before its first Read, and answers err from
// every Read when err is set. With stall set, every Read waits until stall is
// done and answers its error.
type hookedReader struct {
	io.Reader
	hook  func()
	err   error
	stall context.Context
	once  sync.Once
}

func (r *hookedReader) Read(p []byte) (int, error) {
	if r.hook != nil {
		r.once.Do(r.hook)
	}
	if r.stall != nil {
		<-r.stall.Done()
		return 0, r.stall.Err()
	}
	if r.err != nil {
		return 0, r.err
	}
	return r.Reader.Read(p)
}

// levelLogger records every line logged, with its level.
type levelLogger struct {
	mu    sync.Mutex
	lines []string
}

func (l *levelLogger) log(level, msg string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, level+" "+msg)
}

func (l *levelLogger) Debug(_ context.Context, msg string, _ ...any) { l.log("DEBUG", msg) }
func (l *levelLogger) Info(_ context.Context, msg string, _ ...any)  { l.log("INFO", msg) }
func (l *levelLogger) Warn(_ context.Context, msg string, _ ...any)  { l.log("WARN", msg) }
func (l *levelLogger) Error(_ context.Context, msg string, _ ...any) { l.log("ERROR", msg) }

// at returns the messages logged at level.
func (l *levelLogger) at(level string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, line := range l.lines {
		if msg, ok := strings.CutPrefix(line, level+" "); ok {
			out = append(out, msg)
		}
	}
	return out
}

func (f *fakeStore) Open(ctx context.Context, key string) (*services.StoredFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened = append(f.opened, key)
	if f.stallOpen {
		<-ctx.Done()
		return nil, fmt.Errorf("open object: %w", ctx.Err())
	}
	if f.fail != nil {
		return nil, f.fail
	}
	body, ok := f.objects[key]
	if !ok {
		return nil, fmt.Errorf("%w: %s", services.ErrFileNotFound, key)
	}
	sent := body
	if f.short {
		sent = body[:len(body)/2]
	}
	reader := &hookedReader{Reader: strings.NewReader(sent), hook: f.duringRead, err: f.readErr}
	if f.stallRead {
		reader.stall = ctx
	}
	return &services.StoredFile{
		ReadCloser: io.NopCloser(reader),
		Size:       int64(len(body)),
		ModTime:    storedModTime,
	}, nil
}

// storedModTime is when the fake store says it last wrote every object.
var storedModTime = time.Date(2026, 3, 31, 12, 0, 0, 0, time.UTC)

func (f *fakeStore) opens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.opened...)
}

const (
	statement    = "%PDF-1.7 acme checking statement, March 2026"
	statementKey = "accounts/acctA/uploads/idS-acme-checking-2026-03.pdf"
)

// readThroughAs requests target from a read route backed by store, as a
// caller acting in accountID.
func readThroughAs(
	t *testing.T, dir string, store services.FileReader, accountID, target string,
) *httptest.ResponseRecorder {
	t.Helper()
	return readThroughLogged(t, dir, store, nopLogger{}, accountID, target)
}

// readThroughLogged is readThroughAs with the route logging to logger.
func readThroughLogged(
	t *testing.T, dir string, store services.FileReader, logger entities.Logger, accountID, target string,
) *httptest.ResponseRecorder {
	t.Helper()
	return readThroughRequest(t, readThroughRoute(dir, store, logger, 0, accountID),
		httptest.NewRequest(http.MethodGet, target, nil))
}

// readThroughRoute is a read route backed by store, with readTimeout bounding
// its reads from the store, that treats every caller as acting in accountID.
func readThroughRoute(
	dir string, store services.FileReader, logger entities.Logger, readTimeout time.Duration, accountID string,
) *echo.Echo {
	e := echo.New()
	const route = "/api/uploads/files/"
	e.GET(route+"*", handlers.ServeUploadedFiles(route, dir, store, readTimeout, logger),
		func(next echo.HandlerFunc) echo.HandlerFunc {
			return func(c echo.Context) error {
				ctx := auth.ContextWithAgent(c.Request().Context(), &auth.Identity{
					AgentID:         "agent-" + accountID,
					AccountIDs:      []string{accountID},
					ActiveAccountID: accountID,
				})
				c.SetRequest(c.Request().WithContext(ctx))
				return next(c)
			}
		})
	return e
}

// readThroughRequest sends req to route and returns the response.
func readThroughRequest(t *testing.T, route *echo.Echo, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	route.ServeHTTP(rec, req)
	return rec
}

// spoolsLeft lists what the read-through folders of acctA and the upload
// directory's root hold: a read that finished leaves nothing in either.
func spoolsLeft(dir string) []os.DirEntry {
	var left []os.DirEntry
	for _, folder := range []string{
		filepath.Join(dir, "accounts", "acctA", ".read-through"),
		filepath.Join(dir, ".read-through"),
	} {
		entries, _ := os.ReadDir(folder)
		left = append(left, entries...)
	}
	return left
}

// assertNothingCached fails when the upload directory holds the file at key
// or any spool left behind by a read.
func assertNothingCached(t *testing.T, dir, key string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(key))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the upload directory holds %s after a failed read (stat error %v)", key, err)
	}
	if left := spoolsLeft(dir); len(left) != 0 {
		t.Errorf("a spool was left behind: %v", left)
	}
}

func TestServeUploadedFiles_ReadsThroughToTheStoreWhenTheLocalCopyIsGone(t *testing.T) {
	dir := t.TempDir()
	store := &fakeStore{objects: map[string]string{statementKey: statement}}

	rec := readThroughAs(t, dir, store, "acctA", "/api/uploads/files/"+statementKey)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (body %q)", rec.Code, http.StatusOK, rec.Body.String())
	}
	if rec.Body.String() != statement {
		t.Errorf("body = %q, want the stored file byte for byte %q", rec.Body.String(), statement)
	}
	assertSecurityHeaders(t, rec)
	if got := store.opens(); len(got) != 1 || got[0] != statementKey {
		t.Errorf("store reads = %v, want exactly [%s]", got, statementKey)
	}
}

func TestServeUploadedFiles_AReadThroughRefillsTheLocalCache(t *testing.T) {
	dir := t.TempDir()
	store := &fakeStore{objects: map[string]string{statementKey: statement}}

	if rec := readThroughAs(t, dir, store, "acctA", "/api/uploads/files/"+statementKey); rec.Code != http.StatusOK {
		t.Fatalf("first read status = %d, want %d", rec.Code, http.StatusOK)
	}
	cached, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(statementKey)))
	if err != nil {
		t.Fatalf("the read did not leave a local copy: %v", err)
	}
	if string(cached) != statement {
		t.Errorf("local copy = %q, want %q", cached, statement)
	}

	again := readThroughAs(t, dir, store, "acctA", "/api/uploads/files/"+statementKey)
	if again.Code != http.StatusOK || again.Body.String() != statement {
		t.Fatalf("second read = %d %q, want 200 with the file", again.Code, again.Body.String())
	}
	if got := store.opens(); len(got) != 1 {
		t.Errorf("the store was read %d times, want once: the second read is the cache's", len(got))
	}
	if left := spoolsLeft(dir); len(left) != 0 {
		t.Errorf("a spool was left behind: %v", left)
	}
}

func TestServeUploadedFiles_TheLocalCopyIsServedWithoutAskingTheStore(t *testing.T) {
	dir := stageUploadDir(t)
	store := &fakeStore{objects: map[string]string{"accounts/acctA/uploads/idA-lasagna.jpg": "the bucket's copy"}}

	rec := readThroughAs(t, dir, store, "acctA", "/api/uploads/files/accounts/acctA/uploads/idA-lasagna.jpg")

	if rec.Code != http.StatusOK || rec.Body.String() != photoOfA {
		t.Fatalf("read = %d %q, want 200 with the local copy %q", rec.Code, rec.Body.String(), photoOfA)
	}
	if got := store.opens(); len(got) != 0 {
		t.Errorf("the store was read for a file the cache holds: %v", got)
	}
}

func TestServeUploadedFiles_AnotherAccountsFileIsNotReadFromTheStore(t *testing.T) {
	dir := t.TempDir()
	store := &fakeStore{objects: map[string]string{statementKey: statement}}
	missing := readThroughAs(t, dir, &fakeStore{}, "acctB", "/api/uploads/files/accounts/acctB/uploads/idX-none.pdf")

	targets := map[string]string{
		"direct":          statementKey,
		"literal dot-dot": "accounts/acctB/uploads/../../acctA/uploads/idS-acme-checking-2026-03.pdf",
		"encoded dot-dot": "accounts/acctB/uploads/%2e%2e%2f%2e%2e%2facctA/uploads/idS-acme-checking-2026-03.pdf",
		"uppercase":       "ACCOUNTS/acctA/uploads/idS-acme-checking-2026-03.pdf",
	}
	for name, target := range targets {
		t.Run(name, func(t *testing.T) {
			rec := readThroughAs(t, dir, store, "acctB", "/api/uploads/files/"+target)
			if rec.Code != http.StatusNotFound {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
			}
			if strings.Contains(rec.Body.String(), statement) {
				t.Errorf("body carries account A's statement: %q", rec.Body.String())
			}
			if rec.Body.String() != missing.Body.String() {
				t.Errorf("body = %q, want the missing file's %q", rec.Body.String(), missing.Body.String())
			}
		})
	}
	if got := store.opens(); len(got) != 0 {
		t.Errorf("the store was read for another account's file: %v", got)
	}
	assertNothingCached(t, dir, statementKey)
}

func TestServeUploadedFiles_AFileTheStoreDoesNotHoldIsNotFoundNotEmpty(t *testing.T) {
	dir := t.TempDir()
	store := &fakeStore{objects: map[string]string{}}
	localOnlyMissing := serveAs(t, dir, "acctA", "/api/uploads/files/"+statementKey)

	rec := readThroughAs(t, dir, store, "acctA", "/api/uploads/files/"+statementKey)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
	if rec.Body.String() != localOnlyMissing.Body.String() {
		t.Errorf("body = %q, want the same answer as any missing file %q", rec.Body.String(), localOnlyMissing.Body.String())
	}
	if got := store.opens(); len(got) != 1 {
		t.Errorf("store reads = %v, want one", got)
	}
	assertNothingCached(t, dir, statementKey)
}

func TestServeUploadedFiles_AStoreThatCannotBeReadIsNeitherAFileNorMissing(t *testing.T) {
	dir := t.TempDir()
	store := &fakeStore{fail: errors.New("bucket unreachable")}

	rec := readThroughAs(t, dir, store, "acctA", "/api/uploads/files/"+statementKey)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
	if rec.Header().Get("Content-Disposition") == "attachment" {
		t.Error("an unreadable store was answered as a file download")
	}
	assertNothingCached(t, dir, statementKey)
}

func TestServeUploadedFiles_AReadTheStoreCutsShortIsNeverHandedOver(t *testing.T) {
	dir := t.TempDir()
	store := &fakeStore{short: true, objects: map[string]string{statementKey: statement}}

	rec := readThroughAs(t, dir, store, "acctA", "/api/uploads/files/"+statementKey)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d (body %q)", rec.Code, http.StatusBadGateway, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), statement[:len(statement)/2]) {
		t.Errorf("the partial file was handed over: %q", rec.Body.String())
	}
	assertNothingCached(t, dir, statementKey)
}

func TestServeUploadedFiles_AFlatNameIsNeverReadThrough(t *testing.T) {
	dir := t.TempDir()
	store := &fakeStore{objects: map[string]string{"idL-old-menu.jpg": "flat photo"}}

	rec := readThroughAs(t, dir, store, "acctA", "/api/uploads/files/idL-old-menu.jpg")

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
	if got := store.opens(); len(got) != 0 {
		t.Errorf("the store was read for a flat name: %v", got)
	}
}

func TestServeUploadedFiles_ARangeIsServedFromAReadThrough(t *testing.T) {
	dir := t.TempDir()
	store := &fakeStore{objects: map[string]string{statementKey: statement}}
	req := httptest.NewRequest(http.MethodGet, "/api/uploads/files/"+statementKey, nil)
	req.Header.Set("Range", "bytes=0-7")
	rec := readThroughRequest(t, readThroughRoute(dir, store, nopLogger{}, 0, "acctA"), req)

	if rec.Code != http.StatusPartialContent || rec.Body.String() != statement[:8] {
		t.Errorf("range read = %d %q, want %d %q", rec.Code, rec.Body.String(), http.StatusPartialContent, statement[:8])
	}
}

func TestServeUploadedFiles_AReadThroughIsServedWhenTheCacheCannotBeWritten(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permissions do not stop writes on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root writes through directory permissions")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	store := &fakeStore{objects: map[string]string{statementKey: statement}}

	rec := readThroughAs(t, dir, store, "acctA", "/api/uploads/files/"+statementKey)

	if rec.Code != http.StatusOK || rec.Body.String() != statement {
		t.Fatalf("read = %d %q, want 200 with the file", rec.Code, rec.Body.String())
	}
	assertSecurityHeaders(t, rec)
}

// An erasure of the account can run while a read-through copies the file from
// the store: the store had already begun sending it. The erasure removes the
// account's local folder; the read must not put the folder and the file back
// behind it. The folder is made before the copy, so the erasure removes it and
// the rename into it fails. Finding wm-ojalfw: a folder made after the copy
// would come back for any erasure that ran during it.
func TestServeUploadedFiles_AnAccountErasedDuringTheCopyIsNotPutBack(t *testing.T) {
	dir := t.TempDir()
	logger := &levelLogger{}
	store := &fakeStore{objects: map[string]string{statementKey: statement}}
	store.duringRead = func() {
		// What the local backend's DeleteAccountFolder does.
		if err := os.RemoveAll(filepath.Join(dir, "accounts", "acctA")); err != nil {
			t.Errorf("erase the account folder: %v", err)
		}
	}

	rec := readThroughLogged(t, dir, store, logger, "acctA", "/api/uploads/files/"+statementKey)

	if rec.Code != http.StatusOK || rec.Body.String() != statement {
		t.Fatalf("read = %d %q, want 200 with the file: the read began before the erasure", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "accounts", "acctA")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the erased account's folder is back after the read (stat error %v)", err)
	}
	assertNothingCached(t, dir, statementKey)
	// Finding wm-0ym608 (b): a cache write that fails is logged.
	if warns := logger.at("WARN"); len(warns) != 1 || !strings.Contains(warns[0], "could not cache") {
		t.Errorf("WARN lines = %q, want one saying the upload could not be cached", warns)
	}
}

// A cache that cannot be written sends every read of the file to the store,
// so the failure is logged with its reason (Article XI). Finding wm-0ym608 (b).
func TestServeUploadedFiles_ACacheWriteThatFailsIsLogged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permissions do not stop writes on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root writes through directory permissions")
	}
	dir := t.TempDir()
	uploads := filepath.Join(dir, "accounts", "acctA", "uploads")
	if err := os.MkdirAll(uploads, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(uploads, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(uploads, 0o700) })
	logger := &levelLogger{}
	store := &fakeStore{objects: map[string]string{statementKey: statement}}

	rec := readThroughLogged(t, dir, store, logger, "acctA", "/api/uploads/files/"+statementKey)

	if rec.Code != http.StatusOK || rec.Body.String() != statement {
		t.Fatalf("read = %d %q, want 200 with the file", rec.Code, rec.Body.String())
	}
	if warns := logger.at("WARN"); len(warns) != 1 || !strings.Contains(warns[0], "could not cache") {
		t.Errorf("WARN lines = %q, want one saying the upload could not be cached", warns)
	}
	if left := spoolsLeft(dir); len(left) != 0 {
		t.Errorf("a spool was left behind: %v", left)
	}
}

// A person who closes the tab mid-read cancels the request. That is not a
// store fault, so it must not be logged like one. Finding wm-4f1zq3.
func TestServeUploadedFiles_ACanceledReadIsNotLoggedAsAStoreFault(t *testing.T) {
	cases := map[string]*fakeStore{
		"canceled while opening": {fail: fmt.Errorf("read GCS object: %w", context.Canceled)},
		"canceled while copying": {
			objects: map[string]string{statementKey: statement},
			readErr: fmt.Errorf("read: %w", context.Canceled),
		},
	}
	for name, store := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			logger := &levelLogger{}

			rec := readThroughLogged(t, dir, store, logger, "acctA", "/api/uploads/files/"+statementKey)

			if rec.Code == http.StatusOK {
				t.Fatalf("a canceled read answered 200 (body %q)", rec.Body.String())
			}
			if warns := logger.at("WARN"); len(warns) != 0 {
				t.Errorf("WARN lines = %q, want none for a read the caller canceled", warns)
			}
			if debugs := logger.at("DEBUG"); len(debugs) != 1 {
				t.Errorf("DEBUG lines = %q, want the canceled read recorded once", debugs)
			}
			assertNothingCached(t, dir, statementKey)
		})
	}
}

// A store that fails for any other reason is still a WARN. Finding wm-4f1zq3
// must not hide a real outage.
func TestServeUploadedFiles_AStoreFaultIsStillAWarning(t *testing.T) {
	logger := &levelLogger{}
	store := &fakeStore{fail: errors.New("bucket unreachable")}

	rec := readThroughLogged(t, t.TempDir(), store, logger, "acctA", "/api/uploads/files/"+statementKey)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
	if warns := logger.at("WARN"); len(warns) != 1 {
		t.Errorf("WARN lines = %q, want the store fault logged once", warns)
	}
}

// A crash mid-copy leaves a spool in an account's read-through folder that no
// request will ever remove. The start sweeps them, in every account, and
// leaves every account's files alone. Finding wm-0ym608 (a).
func TestSweepReadThroughSpools_RemovesWhatACrashLeftAndNothingElse(t *testing.T) {
	dir := stageUploadDir(t)
	leftovers := map[string]string{
		"acctA": "2Abc",
		"acctB": "nested/2Def",
	}
	for account, name := range leftovers {
		spool := filepath.Join(dir, "accounts", account, ".read-through", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(spool), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(spool, []byte("half a statement"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	logger := &levelLogger{}

	handlers.SweepReadThroughSpools(context.Background(), dir, logger)

	for account := range leftovers {
		spools := filepath.Join(dir, "accounts", account, ".read-through")
		if entries, err := os.ReadDir(spools); err == nil && len(entries) != 0 {
			t.Errorf("%s's read-through folder still holds %v", account, entries)
		}
	}
	if body, err := os.ReadFile(filepath.Join(dir, "accounts", "acctA", "uploads", "idA-lasagna.jpg")); err != nil || string(body) != photoOfA {
		t.Errorf("an account's file was touched by the sweep: %q, %v", body, err)
	}
	if infos := logger.at("INFO"); len(infos) != 1 {
		t.Errorf("INFO lines = %q, want one saying the spools were removed", infos)
	}
	if warns := logger.at("WARN"); len(warns) != 0 {
		t.Errorf("WARN lines = %q, want none", warns)
	}
}

func TestSweepReadThroughSpools_NothingToSweepIsQuiet(t *testing.T) {
	emptyReadThrough := func() string {
		d := t.TempDir()
		_ = os.MkdirAll(filepath.Join(d, "accounts", "acctA", ".read-through"), 0o750)
		return d
	}
	for name, dir := range map[string]string{
		"no upload folder yet":  filepath.Join(t.TempDir(), "uploads"),
		"no accounts yet":       t.TempDir(),
		"no read-through yet":   stageUploadDir(t),
		"an empty read-through": emptyReadThrough(),
	} {
		t.Run(name, func(t *testing.T) {
			logger := &levelLogger{}
			handlers.SweepReadThroughSpools(context.Background(), dir, logger)
			if len(logger.lines) != 0 {
				t.Errorf("logged %q for nothing to sweep", logger.lines)
			}
		})
	}
}

// A client that resumes a download sends the Last-Modified it was first given
// in If-Range. The first serve comes from the store and the next from the
// cache, so the cache must keep the store's time: a different time makes the
// resume answer 200 with the whole file instead of 206 with the rest.
func TestServeUploadedFiles_AResumeAcrossTheReadThroughAndTheCacheGetsItsRange(t *testing.T) {
	dir := t.TempDir()
	store := &fakeStore{objects: map[string]string{statementKey: statement}}
	route := readThroughRoute(dir, store, nopLogger{}, 0, "acctA")

	first := readThroughRequest(t, route, httptest.NewRequest(http.MethodGet, "/api/uploads/files/"+statementKey, nil))
	if first.Code != http.StatusOK {
		t.Fatalf("first read status = %d, want %d", first.Code, http.StatusOK)
	}
	lastModified := first.Header().Get("Last-Modified")
	if lastModified != storedModTime.Format(http.TimeFormat) {
		t.Fatalf("first read Last-Modified = %q, want the store's %q", lastModified, storedModTime.Format(http.TimeFormat))
	}

	resume := httptest.NewRequest(http.MethodGet, "/api/uploads/files/"+statementKey, nil)
	resume.Header.Set("Range", "bytes=8-")
	resume.Header.Set("If-Range", lastModified)
	rec := readThroughRequest(t, route, resume)

	if got := store.opens(); len(got) != 1 {
		t.Fatalf("the store was read %d times, want once: the resume is the cache's", len(got))
	}
	if rec.Code != http.StatusPartialContent || rec.Body.String() != statement[8:] {
		t.Errorf("resume = %d %q, want %d %q", rec.Code, rec.Body.String(), http.StatusPartialContent, statement[8:])
	}
	if got := rec.Header().Get("Last-Modified"); got != lastModified {
		t.Errorf("cached Last-Modified = %q, want the first read's %q", got, lastModified)
	}
}

// When the cache cannot be written, the file is spooled to a temporary file
// and served once. A process that stops mid-copy must not leave the account's
// bytes under a name in the temporary directory, where neither the start's
// sweep nor an erasure looks.
func TestServeUploadedFiles_AServeOnceSpoolHasNoNameOnDisk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("an open file keeps its name on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root writes through directory permissions")
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	var named []os.DirEntry
	store := &fakeStore{objects: map[string]string{statementKey: statement}}
	store.duringRead = func() {
		// While the copy runs, as a crash would find it.
		named, _ = os.ReadDir(tmp)
	}

	rec := readThroughAs(t, dir, store, "acctA", "/api/uploads/files/"+statementKey)

	if rec.Code != http.StatusOK || rec.Body.String() != statement {
		t.Fatalf("read = %d %q, want 200 with the file", rec.Code, rec.Body.String())
	}
	if len(named) != 0 {
		t.Errorf("the temporary directory named %v during the copy, want nothing", named)
	}
	if left, _ := os.ReadDir(tmp); len(left) != 0 {
		t.Errorf("the temporary directory holds %v after the read", left)
	}
}

// A cache volume that fails mid-copy (it ran out of space) is a fault of the
// local disk, not of the store. The read is not a 502: the file is read again
// into a temporary file and served once.
func TestServeUploadedFiles_ACacheDiskThatFailsMidCopyIsServedFromATemporaryFile(t *testing.T) {
	restore := handlers.FailCacheSpoolWrites(errors.New("no space left on device"))
	defer restore()
	t.Setenv("TMPDIR", t.TempDir())
	dir := t.TempDir()
	logger := &levelLogger{}
	store := &fakeStore{objects: map[string]string{statementKey: statement}}

	rec := readThroughLogged(t, dir, store, logger, "acctA", "/api/uploads/files/"+statementKey)

	if rec.Code != http.StatusOK || rec.Body.String() != statement {
		t.Fatalf("read = %d %q, want 200 with the file", rec.Code, rec.Body.String())
	}
	if got := store.opens(); len(got) != 2 {
		t.Errorf("store reads = %v, want two: the first copy was spent on the failed cache", got)
	}
	warns := logger.at("WARN")
	if len(warns) != 1 || !strings.Contains(warns[0], "could not cache") {
		t.Errorf("WARN lines = %q, want one saying the upload could not be cached", warns)
	}
	for _, line := range warns {
		if strings.Contains(line, "from the store") && !strings.Contains(line, "could not cache") {
			t.Errorf("a local disk fault was logged as a store fault: %q", line)
		}
	}
	assertNothingCached(t, dir, statementKey)
}

// When no local spool can take the file either, the answer is a local
// storage error, 500, not the 502 that says the store could not be read.
func TestServeUploadedFiles_NoLocalSpoolIsALocalErrorNotAStoreError(t *testing.T) {
	restore := handlers.FailCacheSpoolWrites(errors.New("no space left on device"))
	defer restore()
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "gone"))
	dir := t.TempDir()
	logger := &levelLogger{}
	store := &fakeStore{objects: map[string]string{statementKey: statement}}

	rec := readThroughLogged(t, dir, store, logger, "acctA", "/api/uploads/files/"+statementKey)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d (body %q)", rec.Code, http.StatusInternalServerError, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "file storage unavailable") {
		t.Errorf("body = %q, a local disk fault reported as the store's", rec.Body.String())
	}
	assertNothingCached(t, dir, statementKey)
}

// A store that stops answering must not hold the request open until the
// caller gives up: the read is bounded, and past the bound it is the same 502
// as any store fault, logged as one.
func TestServeUploadedFiles_AStalledStoreAnswers502AtTheDeadline(t *testing.T) {
	cases := map[string]*fakeStore{
		"stalled while opening": {stallOpen: true, objects: map[string]string{statementKey: statement}},
		"stalled while copying": {stallRead: true, objects: map[string]string{statementKey: statement}},
	}
	for name, store := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			logger := &levelLogger{}
			route := readThroughRoute(dir, store, logger, 50*time.Millisecond, "acctA")

			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- readThroughRequest(t, route, httptest.NewRequest(http.MethodGet, "/api/uploads/files/"+statementKey, nil))
			}()
			var rec *httptest.ResponseRecorder
			select {
			case rec = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the read was still open 10s after a 50ms deadline")
			}

			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, http.StatusBadGateway, rec.Body.String())
			}
			if warns := logger.at("WARN"); len(warns) != 1 {
				t.Errorf("WARN lines = %q, want the stalled store logged once", warns)
			}
			assertNothingCached(t, dir, statementKey)
		})
	}
}

// The deadline bounds only the read from the store. A file the cache holds is
// served however short it is.
func TestServeUploadedFiles_TheDeadlineDoesNotBoundALocalRead(t *testing.T) {
	dir := stageUploadDir(t)
	store := &fakeStore{objects: map[string]string{}}
	route := readThroughRoute(dir, store, nopLogger{}, time.Nanosecond, "acctA")

	rec := readThroughRequest(t, route,
		httptest.NewRequest(http.MethodGet, "/api/uploads/files/accounts/acctA/uploads/idA-lasagna.jpg", nil))

	if rec.Code != http.StatusOK || rec.Body.String() != photoOfA {
		t.Errorf("read = %d %q, want 200 with the local copy", rec.Code, rec.Body.String())
	}
}

// A spool sits in its account's folder while the copy runs, so an erasure of
// the account removes it with everything else: a crash mid-copy cannot leave
// the account's bytes where the erasure does not look.
func TestServeUploadedFiles_ASpoolInProgressIsInsideTheAccountFolder(t *testing.T) {
	dir := t.TempDir()
	var inAccount []os.DirEntry
	store := &fakeStore{objects: map[string]string{statementKey: statement}}
	store.duringRead = func() {
		inAccount, _ = os.ReadDir(filepath.Join(dir, "accounts", "acctA", ".read-through"))
	}

	rec := readThroughAs(t, dir, store, "acctA", "/api/uploads/files/"+statementKey)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if len(inAccount) != 1 {
		t.Errorf("the account's read-through folder held %v during the copy, want the one spool", inAccount)
	}
	if _, err := os.Stat(filepath.Join(dir, ".read-through")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a read-through folder exists outside every account folder (stat error %v)", err)
	}
}

// Each read from the store spools a whole object before it serves a byte, so
// reads that run at once must be bounded, or a burst of them fills the upload
// disk. A read past the bound waits for a slot within the read timeout, and
// is refused with a 503 when none comes free: it never reaches the store.
func TestServeUploadedFiles_ReadsFromTheStoreAreBounded(t *testing.T) {
	restore := handlers.LimitStoreReads(1)
	defer restore()
	const otherKey = "accounts/acctA/uploads/idT-acme-checking-2026-04.pdf"
	dir := t.TempDir()
	logger := &levelLogger{}
	store := &fakeStore{objects: map[string]string{statementKey: statement, otherKey: statement}}
	copying, release := make(chan struct{}), make(chan struct{})
	// Only the first copy is held. A sync.Once would hold every later copy
	// too, until the first finished.
	var reads atomic.Int32
	store.duringRead = func() {
		if reads.Add(1) == 1 {
			close(copying)
			<-release
		}
	}
	route := readThroughRoute(dir, store, logger, 100*time.Millisecond, "acctA")

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- readThroughRequest(t, route, httptest.NewRequest(http.MethodGet, "/api/uploads/files/"+statementKey, nil))
	}()
	<-copying
	busy := readThroughRequest(t, route, httptest.NewRequest(http.MethodGet, "/api/uploads/files/"+otherKey, nil))
	close(release)
	held := <-done

	if busy.Code != http.StatusServiceUnavailable {
		t.Fatalf("a read past the bound = %d %q, want %d", busy.Code, busy.Body.String(), http.StatusServiceUnavailable)
	}
	if busy.Header().Get("Retry-After") == "" {
		t.Error("the 503 carries no Retry-After")
	}
	if got := store.opens(); len(got) != 1 || got[0] != statementKey {
		t.Errorf("store reads = %v, want only the read that held the slot", got)
	}
	if held.Code != http.StatusOK || held.Body.String() != statement {
		t.Errorf("the read that held the slot = %d %q, want 200 with the file", held.Code, held.Body.String())
	}
	if warns := logger.at("WARN"); len(warns) != 1 || !strings.Contains(warns[0], "too many reads") {
		t.Errorf("WARN lines = %q, want one saying a read was refused", warns)
	}
	// The slot is free again once the first read is done.
	if again := readThroughRequest(t, route,
		httptest.NewRequest(http.MethodGet, "/api/uploads/files/"+otherKey, nil)); again.Code != http.StatusOK {
		t.Errorf("a read after the slot came free = %d, want 200", again.Code)
	}
}

// A symlink inside the upload directory is not refused by the root it is
// opened through. When the account's folder, its read-through folder or its
// uploads folder is one, a spool or a cached file written through it lands
// where an erasure of the account does not look. The read is served from a
// temporary file instead, and nothing is written through the link.
func TestServeUploadedFiles_NothingIsCachedThroughALinkedAccountFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need a privilege on Windows")
	}
	cases := map[string]string{
		"the account folder":      filepath.Join("accounts", "acctA"),
		"the read-through folder": filepath.Join("accounts", "acctA", ".read-through"),
		"the uploads folder":      filepath.Join("accounts", "acctA", "uploads"),
	}
	for name, linked := range cases {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TMPDIR", t.TempDir())
			dir := t.TempDir()
			elsewhere := filepath.Join(dir, "elsewhere")
			if err := os.MkdirAll(elsewhere, 0o750); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(dir, linked)
			if err := os.MkdirAll(filepath.Dir(link), 0o750); err != nil {
				t.Fatal(err)
			}
			// Relative, so the link stays inside the root and the root follows it.
			target, err := filepath.Rel(filepath.Dir(link), elsewhere)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			logger := &levelLogger{}
			store := &fakeStore{objects: map[string]string{statementKey: statement}}
			var duringCopy []string
			store.duringRead = func() { duringCopy = filesUnder(t, elsewhere) }

			rec := readThroughLogged(t, dir, store, logger, "acctA", "/api/uploads/files/"+statementKey)

			if rec.Code != http.StatusOK || rec.Body.String() != statement {
				t.Fatalf("read = %d %q, want 200 with the file", rec.Code, rec.Body.String())
			}
			if len(duringCopy) != 0 {
				t.Errorf("the link's target held %v during the copy, want nothing", duringCopy)
			}
			if after := filesUnder(t, elsewhere); len(after) != 0 {
				t.Errorf("the link's target holds %v after the read, want nothing", after)
			}
			if warns := logger.at("WARN"); len(warns) != 1 || !strings.Contains(warns[0], "could not cache") {
				t.Errorf("WARN lines = %q, want one saying the upload could not be cached", warns)
			}
		})
	}
}

// filesUnder lists every file that is not a folder under dir.
func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		t.Errorf("list %s: %v", dir, err)
	}
	return files
}

// When the cache disk fails mid-copy, the object is read again into a
// temporary file. When that second read fails too, the disk's failure is still
// logged: otherwise a missing object leaves no line at all, and a store fault
// reads as if the bucket were the only problem.
func TestServeUploadedFiles_ACacheFailureIsLoggedWhenTheSecondReadFails(t *testing.T) {
	cases := map[string]struct {
		secondRead func(*fakeStore)
		status     int
		warns      int
	}{
		"the object is gone": {
			secondRead: func(f *fakeStore) { delete(f.objects, statementKey) },
			status:     http.StatusNotFound,
			warns:      1,
		},
		"the store fails": {
			secondRead: func(f *fakeStore) { f.fail = errors.New("connection reset by peer") },
			status:     http.StatusBadGateway,
			warns:      2,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			restore := handlers.FailCacheSpoolWrites(errors.New("no space left on device"))
			defer restore()
			dir := t.TempDir()
			logger := &levelLogger{}
			store := &fakeStore{objects: map[string]string{statementKey: statement}}
			store.duringRead = func() {
				store.mu.Lock()
				defer store.mu.Unlock()
				tc.secondRead(store)
			}

			rec := readThroughLogged(t, dir, store, logger, "acctA", "/api/uploads/files/"+statementKey)

			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.status, rec.Body.String())
			}
			warns := logger.at("WARN")
			if len(warns) != tc.warns || !strings.Contains(warns[0], "could not cache") {
				t.Errorf("WARN lines = %q, want %d, the first saying the upload could not be cached", warns, tc.warns)
			}
			assertNothingCached(t, dir, statementKey)
		})
	}
}

// slowClient is a response writer whose body writes wait until release is
// closed: a client that reads its download slowly, or not at all. writing is
// closed at the first body write. A deadline set on it ends a write still
// waiting the way a connection's write deadline does.
type slowClient struct {
	*httptest.ResponseRecorder
	writing, release chan struct{}
	once             sync.Once
	mu               sync.Mutex
	deadlines        []time.Time
}

func newSlowClient() *slowClient {
	return &slowClient{
		ResponseRecorder: httptest.NewRecorder(),
		writing:          make(chan struct{}),
		release:          make(chan struct{}),
	}
}

func (s *slowClient) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.writing) })
	s.mu.Lock()
	var deadline time.Time
	if n := len(s.deadlines); n > 0 {
		deadline = s.deadlines[n-1]
	}
	s.mu.Unlock()
	var expired <-chan time.Time
	if !deadline.IsZero() {
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		expired = timer.C
	}
	select {
	case <-s.release:
		return s.ResponseRecorder.Write(p)
	case <-expired:
		return 0, os.ErrDeadlineExceeded
	}
}

// SetWriteDeadline records d, as http.ResponseController sets it on a
// connection.
func (s *slowClient) SetWriteDeadline(d time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deadlines = append(s.deadlines, d)
	return nil
}

func (s *slowClient) deadlinesSet() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Time(nil), s.deadlines...)
}

// sendSlowly sends req to route through client in the background, and
// returns once the route has begun to write the body. done is closed when the
// route returns.
func sendSlowly(t *testing.T, route *echo.Echo, client *slowClient, target string) (done chan struct{}) {
	t.Helper()
	done = make(chan struct{})
	go func() {
		defer close(done)
		route.ServeHTTP(client, httptest.NewRequest(http.MethodGet, target, nil))
	}()
	select {
	case <-client.writing:
	case <-done:
		t.Fatalf("the read finished without writing a body: %d %q", client.Code, client.Body.String())
	case <-time.After(10 * time.Second):
		t.Fatal("the read wrote no body within 10s")
	}
	return done
}

// A read from the store holds its slot to bound the staging disk its spool
// takes. Once the spool is moved into the cache it takes none, so the slot is
// free while the file is sent: a slow download cannot keep every other read
// from the store waiting, as the server has no write timeout. The cached
// file's download is not cut off either.
func TestServeUploadedFiles_ASlowDownloadOfACachedReadDoesNotHoldItsSlot(t *testing.T) {
	restore := handlers.LimitStoreReads(1)
	defer restore()
	const otherKey = "accounts/acctA/uploads/idT-acme-checking-2026-04.pdf"
	dir := t.TempDir()
	logger := &levelLogger{}
	store := &fakeStore{objects: map[string]string{statementKey: statement, otherKey: statement}}
	route := readThroughRoute(dir, store, logger, 100*time.Millisecond, "acctA")
	slow := newSlowClient()

	done := sendSlowly(t, route, slow, "/api/uploads/files/"+statementKey)
	next := readThroughRequest(t, route, httptest.NewRequest(http.MethodGet, "/api/uploads/files/"+otherKey, nil))
	close(slow.release)
	<-done

	if next.Code != http.StatusOK || next.Body.String() != statement {
		t.Fatalf("a read while another is still being sent = %d %q, want 200 with the file",
			next.Code, next.Body.String())
	}
	if slow.Code != http.StatusOK || slow.Body.String() != statement {
		t.Errorf("the slow download = %d %q, want 200 with the file", slow.Code, slow.Body.String())
	}
	if got := slow.deadlinesSet(); len(got) != 0 {
		t.Errorf("the download of a cached file got write deadlines %v, want none", got)
	}
	if got := store.opens(); len(got) != 2 {
		t.Errorf("store reads = %v, want one for each file", got)
	}
	if warns := logger.at("WARN"); len(warns) != 0 {
		t.Errorf("WARN lines = %q, want none", warns)
	}
}

// A spool that is not kept is served once and holds its disk until the
// response is sent, so it keeps its slot until then: the bound on the disk
// the spools take holds. The response gets a write deadline, so a client that
// does not read cannot hold the slot for good, and the deadline is taken off
// again so a kept-alive connection does not carry it into its next request.
func TestServeUploadedFiles_AServeOnceSpoolHoldsItsSlotOnlyUntilItsWriteDeadline(t *testing.T) {
	const otherKey = "accounts/acctA/uploads/idT-acme-checking-2026-04.pdf"
	cases := map[string]struct {
		deadline    time.Duration
		readTimeout time.Duration
		want        int
	}{
		"held while it is sent":      {deadline: time.Hour, readTimeout: 100 * time.Millisecond, want: http.StatusServiceUnavailable},
		"given back at the deadline": {deadline: 50 * time.Millisecond, readTimeout: 5 * time.Second, want: http.StatusOK},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			restoreReads := handlers.LimitStoreReads(1)
			defer restoreReads()
			restoreWrites := handlers.LimitServeOnceWrites(tc.deadline)
			defer restoreWrites()
			// The cache volume is full, so every read is served once from a
			// temporary file.
			restoreSpools := handlers.FailCacheSpoolWrites(errors.New("no space left on device"))
			defer restoreSpools()
			t.Setenv("TMPDIR", t.TempDir())
			dir := t.TempDir()
			store := &fakeStore{objects: map[string]string{statementKey: statement, otherKey: statement}}
			route := readThroughRoute(dir, store, &levelLogger{}, tc.readTimeout, "acctA")
			slow := newSlowClient()

			done := sendSlowly(t, route, slow, "/api/uploads/files/"+statementKey)
			next := readThroughRequest(t, route, httptest.NewRequest(http.MethodGet, "/api/uploads/files/"+otherKey, nil))
			close(slow.release)
			<-done

			if next.Code != tc.want {
				t.Fatalf("a read while a serve-once spool is sent = %d %q, want %d",
					next.Code, next.Body.String(), tc.want)
			}
			got := slow.deadlinesSet()
			if len(got) != 2 || got[0].IsZero() || !got[1].IsZero() {
				t.Errorf("write deadlines = %v, want one set and then taken off", got)
			}
			assertNothingCached(t, dir, statementKey)
		})
	}
}
