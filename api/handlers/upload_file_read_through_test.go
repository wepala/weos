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
	// duringRead runs once, at the first Read of an opened object: while the
	// route is copying it.
	duringRead func()
	opened     []string
}

// hookedReader runs hook once, before its first Read, and answers err from
// every Read when err is set.
type hookedReader struct {
	io.Reader
	hook func()
	err  error
	once sync.Once
}

func (r *hookedReader) Read(p []byte) (int, error) {
	if r.hook != nil {
		r.once.Do(r.hook)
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

func (f *fakeStore) Open(_ context.Context, key string) (*services.StoredFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened = append(f.opened, key)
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
	return &services.StoredFile{
		ReadCloser: io.NopCloser(&hookedReader{Reader: strings.NewReader(sent), hook: f.duringRead, err: f.readErr}),
		Size:       int64(len(body)),
		ModTime:    time.Date(2026, 3, 31, 12, 0, 0, 0, time.UTC),
	}, nil
}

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
	e := echo.New()
	const route = "/api/uploads/files/"
	e.GET(route+"*", handlers.ServeUploadedFiles(route, dir, store, logger),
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
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

// assertNothingCached fails when the upload directory holds the file at key
// or any spool left behind by a read.
func assertNothingCached(t *testing.T, dir, key string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(key))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the upload directory holds %s after a failed read (stat error %v)", key, err)
	}
	spools, _ := os.ReadDir(filepath.Join(dir, ".read-through"))
	if len(spools) != 0 {
		t.Errorf("a spool was left behind: %v", spools)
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
	spools, _ := os.ReadDir(filepath.Join(dir, ".read-through"))
	if len(spools) != 0 {
		t.Errorf("a spool was left behind: %v", spools)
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
	e := echo.New()
	const route = "/api/uploads/files/"
	e.GET(route+"*", handlers.ServeUploadedFiles(route, dir, store, nopLogger{}),
		func(next echo.HandlerFunc) echo.HandlerFunc {
			return func(c echo.Context) error {
				ctx := auth.ContextWithAgent(c.Request().Context(), &auth.Identity{
					AgentID: "agent-acctA", AccountIDs: []string{"acctA"}, ActiveAccountID: "acctA",
				})
				c.SetRequest(c.Request().WithContext(ctx))
				return next(c)
			}
		})
	req := httptest.NewRequest(http.MethodGet, route+statementKey, nil)
	req.Header.Set("Range", "bytes=0-7")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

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
	spools, _ := os.ReadDir(filepath.Join(dir, ".read-through"))
	if len(spools) != 0 {
		t.Errorf("a spool was left behind: %v", spools)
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

// A crash mid-copy leaves a spool in the read-through folder that no request
// will ever remove. The start sweeps them, and leaves every account's files
// alone. Finding wm-0ym608 (a).
func TestSweepReadThroughSpools_RemovesWhatACrashLeftAndNothingElse(t *testing.T) {
	dir := stageUploadDir(t)
	spools := filepath.Join(dir, ".read-through")
	if err := os.MkdirAll(filepath.Join(spools, "nested"), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"2Abc", "nested/2Def"} {
		if err := os.WriteFile(filepath.Join(spools, filepath.FromSlash(name)), []byte("half a statement"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	logger := &levelLogger{}

	handlers.SweepReadThroughSpools(context.Background(), dir, logger)

	if entries, err := os.ReadDir(spools); err == nil && len(entries) != 0 {
		t.Errorf("the read-through folder still holds %v", entries)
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
	for name, dir := range map[string]string{
		"no upload folder yet":  filepath.Join(t.TempDir(), "uploads"),
		"no read-through yet":   t.TempDir(),
		"an empty read-through": func() string { d := t.TempDir(); _ = os.Mkdir(filepath.Join(d, ".read-through"), 0o750); return d }(),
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
