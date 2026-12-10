package graph

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/fx/fxtest"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"
)

// The tests in this file answer the review findings on wm-6h6rj9: store open,
// migration and close run outside the resolver's lock (wm-rmerl0), migrations
// run on their own context (wm-ri7yc3), a failed close keeps its store
// (wm-hosy19), an ignored cap is warned about (wm-5nnm9w), evictions are
// logged (wm-lclp64), a new empty store skips the migration bodies
// (wm-3445yi), the marker is synced (wm-41i0dm), and CloseAccount holds the
// store closed until the caller releases it (wm-mvbg7v).

// recordingLogger keeps every log line so a test can assert on one.
type recordingLogger struct {
	mu      sync.Mutex
	entries []logEntry
}

type logEntry struct {
	level, msg string
	kv         []interface{}
}

func (l *recordingLogger) add(level, msg string, kv []interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, logEntry{level: level, msg: msg, kv: kv})
}

func (l *recordingLogger) Debug(_ context.Context, msg string, kv ...interface{}) {
	l.add("debug", msg, kv)
}
func (l *recordingLogger) Info(_ context.Context, msg string, kv ...interface{}) {
	l.add("info", msg, kv)
}
func (l *recordingLogger) Warn(_ context.Context, msg string, kv ...interface{}) {
	l.add("warn", msg, kv)
}
func (l *recordingLogger) Error(_ context.Context, msg string, kv ...interface{}) {
	l.add("error", msg, kv)
}

// find returns the fields of the first line at level whose message contains
// msg.
func (l *recordingLogger) find(level, msg string) (map[string]interface{}, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.entries {
		if e.level != level || !strings.Contains(e.msg, msg) {
			continue
		}
		fields := map[string]interface{}{}
		for i := 0; i+1 < len(e.kv); i += 2 {
			if k, ok := e.kv[i].(string); ok {
				fields[k] = e.kv[i+1]
			}
		}
		return fields, true
	}
	return nil, false
}

func newLifecycleStoresWith(
	t *testing.T, logger *recordingLogger, opts perAccountOptions,
) (*perAccountStores, *fakeOpener) {
	t.Helper()
	o := newFakeOpener()
	opts.openStore = o.open
	var f *perAccountStores
	var err error
	if logger != nil {
		f, err = buildPerAccountStores(t.TempDir(), logger, opts)
	} else {
		f, err = buildPerAccountStores(t.TempDir(), provLogger{}, opts)
	}
	if err != nil {
		t.Fatalf("buildPerAccountStores: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f, o
}

// within fails the test when fn does not return inside d: the shape of a test
// that something is NOT blocked.
func within(t *testing.T, d time.Duration, what string, fn func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(d):
		t.Fatalf("%s did not return within %v: it is blocked", what, d)
	}
}

// blockingMigration is a migration whose Apply, for one account, signals
// entered and then waits for release. Other accounts pass straight through.
func blockingMigration(account string, entered, release chan struct{}) repositories.StoreMigration {
	return repositories.StoreMigration{To: 1, Apply: func(_ context.Context, st repositories.KnowledgeGraphStore) error {
		if ls, ok := st.(*lifecycleStore); ok && ls.id == account {
			entered <- struct{}{}
			<-release
		}
		return nil
	}}
}

// --- wm-rmerl0: open, migration and close run outside the lock -------------

func TestPerAccountStores_SlowMigrationOfOneAccountDoesNotBlockAnother(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{
		migrations: []repositories.StoreMigration{blockingMigration("slow", entered, release)},
	})
	harbor := addOne(t, f, "harbor")                // open before the slow migration starts
	writeMarker(t, f, "slow", accountMarkerContent) // an older store: it migrates

	slowErr := make(chan error, 1)
	go func() {
		_, err := f.ForAccount(context.Background(), "slow")
		slowErr <- err
	}()
	<-entered // slow's migration is running

	within(t, 2*time.Second, "a write to an open account during another account's migration", func() error {
		return harbor.AddTriples(context.Background(), []repositories.Triple{{Subject: "urn:x:during"}})
	})
	within(t, 2*time.Second, "opening a third account during another account's migration", func() error {
		_, err := f.ForAccount(context.Background(), "cedar")
		return err
	})
	within(t, 2*time.Second, "CloseAccount of an idle account during another account's migration", func() error {
		release, err := f.CloseAccount(context.Background(), "cedar")
		if err == nil {
			release()
		}
		return err
	})

	close(release)
	if err := <-slowErr; err != nil {
		t.Fatalf("the slow account's open failed: %v", err)
	}
	o.assertClean(t)
}

func TestPerAccountStores_ConcurrentOpensOfOneAccountOpenItOnce(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{
		migrations: []repositories.StoreMigration{blockingMigration("slow", entered, release)},
	})
	writeMarker(t, f, "slow", accountMarkerContent)

	const callers = 8
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		go func() {
			st, err := f.ForAccount(context.Background(), "slow")
			if err == nil {
				err = st.AddTriples(context.Background(), []repositories.Triple{{Subject: "urn:x:slow"}})
			}
			errs <- err
		}()
	}
	<-entered
	close(release)
	for i := 0; i < callers; i++ {
		if err := <-errs; err != nil {
			t.Errorf("caller %d: %v", i, err)
		}
	}
	if got := o.openCount("slow"); got != 1 {
		t.Errorf("slow was opened %d times, want once: callers wait on the open in progress", got)
	}
	o.assertClean(t)
}

// Callers waiting on an open that fails get its error; they do not each run
// the failing migration again.
func TestPerAccountStores_WaitersShareAFailedOpen(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	boom := errors.New("boom")
	runs := 0
	var runsMu sync.Mutex
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{
		migrations: []repositories.StoreMigration{{To: 1, Apply: func(context.Context, repositories.KnowledgeGraphStore) error {
			runsMu.Lock()
			runs++
			runsMu.Unlock()
			entered <- struct{}{}
			<-release
			return boom
		}}},
	})
	writeMarker(t, f, "slow", accountMarkerContent)

	first := make(chan error, 1)
	go func() {
		_, err := f.ForAccount(context.Background(), "slow")
		first <- err
	}()
	<-entered
	second := make(chan error, 1)
	go func() {
		_, err := f.ForAccount(context.Background(), "slow")
		second <- err
	}()
	// Give the second caller time to find the open in progress and wait on it.
	time.Sleep(50 * time.Millisecond)
	close(release)
	if err := <-first; !errors.Is(err, boom) {
		t.Errorf("first caller = %v, want the migration's error", err)
	}
	if err := <-second; !errors.Is(err, boom) {
		t.Errorf("waiting caller = %v, want the same migration error", err)
	}
	runsMu.Lock()
	defer runsMu.Unlock()
	if runs != 1 {
		t.Errorf("the failing migration ran %d times, want once", runs)
	}
	o.assertClean(t)
}

func TestPerAccountStores_SlowEvictionCloseDoesNotBlockAnotherAccount(t *testing.T) {
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{maxOpen: 2})
	closeEntered, closeHold := make(chan struct{}, 1), make(chan struct{})
	o.configure = func(s *lifecycleStore) {
		if s.id == "willow" {
			s.closeEntered, s.closeHold = closeEntered, closeHold
		}
	}
	addOne(t, f, "willow")
	harbor := addOne(t, f, "harbor")
	cedarErr := make(chan error, 1)
	go func() {
		// Over the cap: this evicts willow, whose close is stuck in its flush.
		_, err := f.ForAccount(context.Background(), "cedar")
		cedarErr <- err
	}()
	select {
	case <-closeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("the cap never closed willow")
	}
	within(t, 2*time.Second, "a write to another account while an evicted store closes", func() error {
		return harbor.AddTriples(context.Background(), []repositories.Triple{{Subject: "urn:x:during"}})
	})
	close(closeHold)
	if err := <-cedarErr; err != nil {
		t.Fatal(err)
	}
	if o.isLive("willow") {
		t.Error("willow should be closed once its flush finished")
	}
	o.assertClean(t)
}

// With no cap, releasing a lease takes no lock: an operation on a hot
// projection path finishes even while the resolver's lock is held.
func TestPerAccountStores_UnboundedReleaseTakesNoLock(t *testing.T) {
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{})
	hold, entered := make(chan struct{}), make(chan struct{}, 1)
	o.configure = func(s *lifecycleStore) { s.hold, s.entered = hold, entered }
	harbor, err := f.ForAccount(context.Background(), "harbor")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, qerr := harbor.Query(context.Background(), "ASK {}")
		done <- qerr
	}()
	<-entered
	f.mu.Lock()
	close(hold)
	select {
	case qerr := <-done:
		f.mu.Unlock()
		if qerr != nil {
			t.Fatal(qerr)
		}
	case <-time.After(2 * time.Second):
		f.mu.Unlock()
		t.Fatal("releasing a lease with no cap waited on the resolver's lock")
	}
}

// --- wm-ri7yc3: migrations run on their own context ------------------------

func TestPerAccountStores_CanceledRequestDoesNotAbortAMigration(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ran := false
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{
		migrations: []repositories.StoreMigration{{To: 1, Apply: func(mctx context.Context, _ repositories.KnowledgeGraphStore) error {
			cancel() // the request gives up mid-migration
			if err := mctx.Err(); err != nil {
				return err
			}
			ran = true
			return nil
		}}},
	})
	writeMarker(t, f, "harbor", accountMarkerContent)

	if _, err := f.ForAccount(ctx, "harbor"); err != nil {
		t.Fatalf("ForAccount = %v: a canceled request must not abort the migration", err)
	}
	if !ran {
		t.Error("the migration did not run to the end")
	}
	if got := readMarker(t, f, "harbor"); got != accountMarkerContent+"version 1\n" {
		t.Errorf("marker = %q, want version 1 recorded", got)
	}
	o.assertClean(t)
}

func TestPerAccountStores_MigrationHasItsOwnTimeout(t *testing.T) {
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{
		migrationTimeout: 50 * time.Millisecond,
		migrations: []repositories.StoreMigration{{To: 1, Apply: func(mctx context.Context, _ repositories.KnowledgeGraphStore) error {
			<-mctx.Done()
			return mctx.Err()
		}}},
	})
	writeMarker(t, f, "harbor", accountMarkerContent)
	_, err := f.ForAccount(context.Background(), "harbor")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ForAccount = %v, want the migration's own deadline", err)
	}
	o.assertClean(t)
}

// --- wm-hosy19: a failed close keeps its store ------------------------------

func TestPerAccountStores_FailedEvictionCloseKeepsServingTheStore(t *testing.T) {
	logger := &recordingLogger{}
	f, o := newLifecycleStoresWith(t, logger, perAccountOptions{maxOpen: 1})
	o.configure = func(s *lifecycleStore) {
		if s.id == "harbor" {
			s.closeErr = errors.New("flush failed")
		}
	}
	harbor := addOne(t, f, "harbor")
	addOne(t, f, "cedar") // the cap tries to close harbor; the close fails

	if !o.isLive("harbor") {
		t.Fatal("precondition: harbor's failed close should leave its lock held")
	}
	if _, ok := logger.find("error", "could not close"); !ok {
		t.Error("the failed close was not logged")
	}
	// harbor is still served from the store that holds the lock: no second open.
	if err := harbor.AddTriples(context.Background(), []repositories.Triple{{Subject: "urn:x:after"}}); err != nil {
		t.Fatalf("harbor after a failed close = %v, want the kept store to serve it", err)
	}
	if got := o.openCount("harbor"); got != 1 {
		t.Errorf("harbor opened %d times, want once: the failed close must not be forgotten", got)
	}
	// The cap no longer picks harbor; it closes cedar instead.
	addOne(t, f, "willow")
	if !o.isLive("harbor") {
		t.Error("harbor should stay open after its close failed")
	}
	if o.isLive("cedar") {
		t.Error("the cap should have closed cedar, the idle store it can close")
	}
	o.assertClean(t)
}

// A failed close that left the store unable to serve is dropped and opened
// afresh; if that open fails too, the error names the earlier close failure.
func TestPerAccountStores_FailedCloseOfADeadStoreIsNamedInTheOpenError(t *testing.T) {
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{maxOpen: 1})
	o.configure = func(s *lifecycleStore) {
		if s.id == "harbor" {
			s.closeErr, s.closeErrInactive = errors.New("flush failed"), true
		}
	}
	harbor := addOne(t, f, "harbor")
	addOne(t, f, "cedar")

	err := harbor.AddTriples(context.Background(), nil)
	if err == nil {
		t.Fatal("harbor's lock is still held, so its reopen should fail")
	}
	if !strings.Contains(err.Error(), "harbor") || !strings.Contains(err.Error(), "flush failed") {
		t.Errorf("open error = %q, want it to name the account and the earlier close failure", err)
	}
}

// --- wm-5nnm9w: an ignored cap is warned about ------------------------------

func TestProvideKnowledgeGraphStores_WarnsOnAnIgnoredMaxOpen(t *testing.T) {
	for _, provide := range []struct {
		name string
		fn   func(cfg config.Config, logger *recordingLogger)
	}{
		{"ProvideKnowledgeGraphStores", func(cfg config.Config, logger *recordingLogger) {
			ProvideKnowledgeGraphStores(cfg, logger, fxtest.NewLifecycle(t))
		}},
		{"ProvideKnowledgeGraphStoresFx", func(cfg config.Config, logger *recordingLogger) {
			if _, err := ProvideKnowledgeGraphStoresFx(KnowledgeGraphStoresParams{
				Config: cfg, Logger: logger, Lifecycle: fxtest.NewLifecycle(t),
			}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(provide.name, func(t *testing.T) {
			var cfg config.Config
			cfg.Oxigraph.AccountStorePath = t.TempDir()
			cfg.Oxigraph.AccountStoreMaxOpenIgnored = "1_000"
			logger := &recordingLogger{}
			provide.fn(cfg, logger)
			fields, ok := logger.find("warn", "OXIGRAPH_ACCOUNT_STORE_MAX_OPEN")
			if !ok {
				t.Fatal("no warning for an OXIGRAPH_ACCOUNT_STORE_MAX_OPEN value that did not take")
			}
			if fields["value"] != "1_000" {
				t.Errorf("warning value = %v, want the bad value 1_000", fields["value"])
			}
		})
	}
}

// --- wm-lclp64: evictions are logged ----------------------------------------

func TestPerAccountStores_EvictionIsLogged(t *testing.T) {
	logger := &recordingLogger{}
	f, o := newLifecycleStoresWith(t, logger, perAccountOptions{maxOpen: 1})
	addOne(t, f, "harbor")
	addOne(t, f, "cedar")
	fields, ok := logger.find("info", "closed an idle account store")
	if !ok {
		t.Fatal("the eviction of harbor was not logged")
	}
	if fields["accountID"] != "harbor" {
		t.Errorf("eviction log accountID = %v, want harbor", fields["accountID"])
	}
	if _, ok := fields["open"]; !ok {
		t.Error("eviction log carries no open-store count")
	}
	o.assertClean(t)
}

// --- wm-3445yi: a new empty store skips the migration bodies ----------------

func TestPerAccountStores_NewEmptyStoreIsStampedWithoutMigrating(t *testing.T) {
	var log migrationLog
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{
		migrations: []repositories.StoreMigration{log.migration(1, nil), log.migration(2, nil)},
	})
	addOne(t, f, "harbor") // never seen before: no directory, no data
	if got := log.runs(); got != "" {
		t.Errorf("migrations run on a brand-new store = %q, want none", got)
	}
	if got := readMarker(t, f, "harbor"); got != accountMarkerContent+"version 2\n" {
		t.Errorf("marker = %q, want the new store stamped at version 2", got)
	}
	o.assertClean(t)
}

func TestPerAccountStores_MarkerlessStoreHoldingDataStillMigrates(t *testing.T) {
	var log migrationLog
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{
		migrations: []repositories.StoreMigration{log.migration(1, nil), log.migration(2, nil)},
	})
	o.seed(t, f, "harbor", 3) // from before markers, holding data
	addOne(t, f, "harbor")
	if got := log.runs(); got != "v1,v2" {
		t.Errorf("migrations run on a pre-versioning store with data = %q, want v1,v2", got)
	}
	if got := readMarker(t, f, "harbor"); got != accountMarkerContent+"version 2\n" {
		t.Errorf("marker = %q, want version 2 recorded", got)
	}
	o.assertClean(t)
}

// --- wm-41i0dm: the marker write ---------------------------------------------

func TestWriteMarkerVersion_ReplacesTheMarkerAndLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, accountMarkerFile)
	for _, v := range []int{0, 3, 7} {
		if err := writeMarkerVersion(marker, v); err != nil {
			t.Fatalf("writeMarkerVersion(%d): %v", v, err)
		}
		got, found, err := readStoreVersion(marker)
		if err != nil || !found || got != v {
			t.Errorf("after writing %d read back (%d, %v, %v)", v, got, found, err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("directory holds %v, want only the marker", names)
	}
}

// --- wm-mvbg7v: CloseAccount holds the store closed --------------------------

func TestPerAccountStores_CloseAccountHoldsTheStoreClosedUntilReleased(t *testing.T) {
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{})
	harbor := addOne(t, f, "harbor")

	release, err := f.CloseAccount(context.Background(), "harbor")
	if err != nil {
		t.Fatalf("CloseAccount: %v", err)
	}
	if o.isLive("harbor") {
		t.Fatal("CloseAccount left harbor open")
	}

	// During the hold every way in is refused, and none reopens the store.
	if err := harbor.AddTriples(context.Background(), []repositories.Triple{{Subject: "urn:x:held"}}); !errors.Is(err, repositories.ErrAccountStoreHeld) {
		t.Errorf("write through an existing handle during the hold = %v, want ErrAccountStoreHeld", err)
	}
	if _, err := f.ForAccount(context.Background(), "harbor"); !errors.Is(err, repositories.ErrAccountStoreHeld) {
		t.Errorf("ForAccount during the hold = %v, want ErrAccountStoreHeld", err)
	}
	if _, err := f.CloseAccount(context.Background(), "harbor"); !errors.Is(err, repositories.ErrAccountStoreHeld) {
		t.Errorf("a second CloseAccount during the hold = %v, want ErrAccountStoreHeld", err)
	}
	if o.isLive("harbor") || o.openCount("harbor") != 1 {
		t.Fatalf("the store reopened during the hold (opens %d)", o.openCount("harbor"))
	}
	// The directory is the caller's to copy while held.
	if err := os.CopyFS(filepath.Join(t.TempDir(), "copy"), os.DirFS(filepath.Join(f.base, "harbor"))); err != nil {
		t.Fatalf("copy during the hold: %v", err)
	}
	// Another account is untouched by the hold.
	addOne(t, f, "cedar")

	release()
	release() // a second release is harmless
	if err := harbor.AddTriples(context.Background(), []repositories.Triple{{Subject: "urn:x:after"}}); err != nil {
		t.Fatalf("write after the hold was released = %v, want the store reopened", err)
	}
	if got := o.openCount("harbor"); got != 2 {
		t.Errorf("harbor opened %d times, want 2 (first use, then after the release)", got)
	}
	o.assertClean(t)
}

func TestPerAccountStores_CloseAccountHoldsAStoreThatWasNotOpen(t *testing.T) {
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{})
	release, err := f.CloseAccount(context.Background(), "harbor")
	if err != nil {
		t.Fatalf("CloseAccount of a store that is not open = %v, want nil", err)
	}
	if _, err := f.ForAccount(context.Background(), "harbor"); !errors.Is(err, repositories.ErrAccountStoreHeld) {
		t.Errorf("ForAccount during the hold = %v, want ErrAccountStoreHeld", err)
	}
	release()
	addOne(t, f, "harbor")
	o.assertClean(t)
}

// A CloseAccount that arrives while the store is still opening waits for the
// open, then closes and holds it.
func TestPerAccountStores_CloseAccountWaitsForAnOpenInProgress(t *testing.T) {
	entered, releaseMigration := make(chan struct{}, 1), make(chan struct{})
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{
		migrations: []repositories.StoreMigration{blockingMigration("harbor", entered, releaseMigration)},
	})
	writeMarker(t, f, "harbor", accountMarkerContent)
	opened := make(chan error, 1)
	go func() {
		_, err := f.ForAccount(context.Background(), "harbor")
		opened <- err
	}()
	<-entered
	closed := make(chan error, 1)
	var release func()
	go func() {
		var err error
		release, err = f.CloseAccount(context.Background(), "harbor")
		closed <- err
	}()
	time.Sleep(50 * time.Millisecond)
	close(releaseMigration)
	if err := <-opened; err != nil {
		t.Fatalf("open: %v", err)
	}
	// The open wakes CloseAccount before ForAccount drops its temporary
	// lease, so the close may legitimately find the store in use. The opener
	// has finished now, so one retry must close and hold it.
	err := <-closed
	if errors.Is(err, repositories.ErrAccountStoreInUse) {
		release, err = f.CloseAccount(context.Background(), "harbor")
	}
	if err != nil {
		t.Fatalf("CloseAccount after the open: %v", err)
	}
	if o.isLive("harbor") {
		t.Error("CloseAccount returned with the store still open")
	}
	release()
	o.assertClean(t)
}

// Many goroutines over more accounts than the cap while another goroutine
// takes and releases holds: no use after close, no close under a lease, no
// double open of a locked directory. Run with -race.
func TestPerAccountStores_HoldsUnderConcurrentLoad(t *testing.T) {
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{maxOpen: 2})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			release, err := f.CloseAccount(context.Background(), fmt.Sprintf("acct-%d", i%4))
			if err == nil {
				release()
			}
		}
	}()
	var users sync.WaitGroup
	for g := 0; g < 12; g++ {
		users.Add(1)
		go func(g int) {
			defer users.Done()
			for i := 0; i < 40; i++ {
				id := fmt.Sprintf("acct-%d", (g+i)%4)
				st, err := f.ForAccount(context.Background(), id)
				if err != nil {
					if !errors.Is(err, repositories.ErrAccountStoreHeld) {
						t.Errorf("ForAccount(%s): %v", id, err)
					}
					continue
				}
				err = st.AddTriples(context.Background(), []repositories.Triple{{Subject: "urn:x:" + id}})
				if err != nil && !errors.Is(err, repositories.ErrAccountStoreHeld) {
					t.Errorf("AddTriples(%s): %v", id, err)
				}
			}
		}(g)
	}
	users.Wait()
	close(stop)
	wg.Wait()
	o.assertClean(t)
}

// ForAccount's temporary lease is dropped the way an operation's is, so the
// cap runs again when it goes: a store ForAccount opened while every other
// store was busy is closed as soon as the call returns, instead of staying
// open over the cap with no later call to notice it (Copilot on PR #594).
func TestPerAccountStores_ForAccountReleaseEnforcesTheCap(t *testing.T) {
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{maxOpen: 1})
	hold := make(chan struct{})
	entered := make(chan struct{}, 1)
	o.configure = func(s *lifecycleStore) {
		if s.id == "harbor" {
			s.hold, s.entered = hold, entered
		}
	}
	harbor, err := f.ForAccount(context.Background(), "harbor")
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 1)
	go func() {
		_, qerr := harbor.Query(context.Background(), "SELECT * WHERE { ?s ?p ?o }")
		errs <- qerr
	}()
	<-entered // harbor is leased by an in-flight read

	// Opening cedar puts two stores over a cap of 1. harbor is leased, so
	// cedar — idle once ForAccount drops its lease — is the one to close.
	if _, err := f.ForAccount(context.Background(), "cedar"); err != nil {
		t.Fatalf("ForAccount(cedar): %v", err)
	}
	if o.isLive("cedar") {
		t.Error("cedar stayed open over the cap after ForAccount dropped its lease")
	}
	if got := o.liveCount(); got != 1 {
		t.Errorf("open stores after ForAccount returned = %d, want the cap of 1", got)
	}

	close(hold)
	if qerr := <-errs; qerr != nil {
		t.Fatalf("the leased read failed: %v", qerr)
	}
	o.assertClean(t)
}

// A store that fails to open is reported as ErrAccountStoreOpen, both on
// ForAccount and when a handle reopens a store the cap closed, so a caller
// can keep the detail server-side (Copilot on PR #594).
func TestPerAccountStores_OpenFailureIsErrAccountStoreOpen(t *testing.T) {
	f, o := newLifecycleStoresWith(t, nil, perAccountOptions{maxOpen: 1})
	cedar := addOne(t, f, "cedar")
	addOne(t, f, "harbor") // the cap closes cedar
	if o.isLive("cedar") {
		t.Fatal("precondition: the cap of 1 should have closed cedar")
	}

	boom := errors.New("fake: open /secret/path/cedar failed")
	f.openStore = func(dir string, l entities.Logger) (repositories.KnowledgeGraphStore, error) {
		if filepath.Base(dir) == "cedar" {
			return nil, boom
		}
		return o.open(dir, l)
	}
	err := cedar.AddTriples(context.Background(), []repositories.Triple{{Subject: "urn:x:again"}})
	if !errors.Is(err, repositories.ErrAccountStoreOpen) || !errors.Is(err, boom) {
		t.Errorf("reopen through a handle = %v, want ErrAccountStoreOpen wrapping the open error", err)
	}
	if _, err := f.ForAccount(context.Background(), "cedar"); !errors.Is(err, repositories.ErrAccountStoreOpen) {
		t.Errorf("ForAccount = %v, want ErrAccountStoreOpen", err)
	}
	o.assertClean(t)
}
