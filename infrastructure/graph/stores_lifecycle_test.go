package graph

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
)

// The tests in this file cover the store lifecycle of wm-6h6rj9 (ADR 0001 D2
// in the voxel repo): an LRU cap with leases, a per-store version with lazy
// migrations, and CloseAccount. They run without the embedded backend: a fake
// opener stands in for oxigraph and behaves like it where it matters — one
// open handle per directory (RocksDB's lock), and no use after Close.

// lifecycleStore is a fake account store. It records a use after Close and a
// Close while an operation is in flight, the two failures a lease exists to
// prevent.
type lifecycleStore struct {
	nopStore
	id       string
	opener   *fakeOpener
	mu       sync.Mutex
	closed   bool
	inFlight atomic.Int32
	triples  *atomic.Int32 // shared across reopens of one account: the "disk"
	hold     chan struct{} // when set, Query waits on it (a long read)
	entered  chan struct{} // when set, Query signals it on entry
	// closeHold, when set, makes Close wait on it (a slow flush), after
	// signaling closeEntered when that is set too.
	closeHold    chan struct{}
	closeEntered chan struct{}
	// closeErr, when set, makes Close fail and keep the directory lock, as a
	// RocksDB close that could not flush may.
	closeErr error
	// closeErrInactive, with closeErr, makes the failed Close drop the
	// store's handle (it no longer serves) while the lock stays held.
	closeErrInactive bool
}

func (s *lifecycleStore) IsEmpty(_ context.Context) (bool, error) {
	if err := s.use(); err != nil {
		return false, err
	}
	defer s.done()
	return s.triples.Load() == 0, nil
}

func (s *lifecycleStore) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed
}

func (s *lifecycleStore) use() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		s.opener.violation(fmt.Sprintf("use of %s after Close", s.id))
		return errors.New("fake: store is closed")
	}
	s.inFlight.Add(1)
	return nil
}

func (s *lifecycleStore) done() {
	// Yield so a Close racing this operation has its chance to land mid-use.
	runtime.Gosched()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		s.opener.violation(fmt.Sprintf("%s closed under an in-flight operation", s.id))
	}
	s.inFlight.Add(-1)
}

func (s *lifecycleStore) AddTriples(_ context.Context, triples []repositories.Triple) error {
	if err := s.use(); err != nil {
		return err
	}
	defer s.done()
	s.triples.Add(int32(len(triples)))
	return nil
}

func (s *lifecycleStore) Query(_ context.Context, _ string) (repositories.KGQueryResult, error) {
	if err := s.use(); err != nil {
		return repositories.KGQueryResult{}, err
	}
	defer s.done()
	if s.entered != nil {
		s.entered <- struct{}{}
	}
	if s.hold != nil {
		<-s.hold
	}
	return repositories.KGQueryResult{}, nil
}

func (s *lifecycleStore) Close() error {
	if s.closeEntered != nil {
		s.closeEntered <- struct{}{}
	}
	if s.closeHold != nil {
		<-s.closeHold
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closeErr != nil {
		if s.closeErrInactive {
			s.closed = true
		}
		return s.closeErr
	}
	if s.inFlight.Load() > 0 {
		s.opener.violation(fmt.Sprintf("Close of %s with %d operations in flight", s.id, s.inFlight.Load()))
	}
	if !s.closed {
		s.closed = true
		s.opener.released(s.id)
	}
	return nil
}

// fakeOpener opens lifecycleStores and enforces one live handle per account
// directory, as RocksDB's directory lock does.
type fakeOpener struct {
	mu         sync.Mutex
	live       map[string]*lifecycleStore
	opens      map[string]int
	disks      map[string]*atomic.Int32
	violations []string
	// configure, when set, is applied to each store as it opens.
	configure func(*lifecycleStore)
	// beforeOpen, when set, runs before each open takes the directory lock
	// (a slow RocksDB open).
	beforeOpen func(id string)
}

// seed gives an account directory with no marker n triples on "disk": a
// store from before markers existed that holds data.
func (o *fakeOpener) seed(t *testing.T, f *perAccountStores, id string, n int32) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(f.base, id), 0o750); err != nil {
		t.Fatal(err)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	disk := &atomic.Int32{}
	disk.Store(n)
	o.disks[id] = disk
}

func newFakeOpener() *fakeOpener {
	return &fakeOpener{
		live:  map[string]*lifecycleStore{},
		opens: map[string]int{},
		disks: map[string]*atomic.Int32{},
	}
}

func (o *fakeOpener) open(dir string, _ entities.Logger) (repositories.KnowledgeGraphStore, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	id := filepath.Base(dir)
	if o.beforeOpen != nil {
		o.beforeOpen(id)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, locked := o.live[id]; locked {
		o.violations = append(o.violations, "second open of "+id+" while the first still holds the lock")
		return nil, errors.New("fake: directory is locked")
	}
	disk, ok := o.disks[id]
	if !ok {
		disk = &atomic.Int32{}
		o.disks[id] = disk
	}
	s := &lifecycleStore{id: id, opener: o, triples: disk}
	if o.configure != nil {
		o.configure(s)
	}
	o.live[id] = s
	o.opens[id]++
	return s, nil
}

func (o *fakeOpener) released(id string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.live, id)
}

func (o *fakeOpener) violation(msg string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.violations = append(o.violations, msg)
}

func (o *fakeOpener) liveCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.live)
}

func (o *fakeOpener) isLive(id string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.live[id]
	return ok
}

func (o *fakeOpener) openCount(id string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.opens[id]
}

func (o *fakeOpener) assertClean(t *testing.T) {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, v := range o.violations {
		t.Error(v)
	}
}

func newLifecycleStores(
	t *testing.T, maxOpen int, migrations ...repositories.StoreMigration,
) (*perAccountStores, *fakeOpener) {
	t.Helper()
	o := newFakeOpener()
	f, err := buildPerAccountStores(t.TempDir(), provLogger{}, perAccountOptions{
		maxOpen:    maxOpen,
		migrations: migrations,
		openStore:  o.open,
	})
	if err != nil {
		t.Fatalf("buildPerAccountStores: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f, o
}

func addOne(t *testing.T, f *perAccountStores, id string) repositories.KnowledgeGraphStore {
	t.Helper()
	st, err := f.ForAccount(context.Background(), id)
	if err != nil {
		t.Fatalf("ForAccount(%s): %v", id, err)
	}
	if err := st.AddTriples(context.Background(), []repositories.Triple{{Subject: "urn:x:" + id}}); err != nil {
		t.Fatalf("AddTriples(%s): %v", id, err)
	}
	return st
}

// --- LRU close -------------------------------------------------------------

func TestPerAccountStores_CapClosesTheLeastRecentlyUsedIdleStore(t *testing.T) {
	f, o := newLifecycleStores(t, 2)
	addOne(t, f, "harbor")
	addOne(t, f, "cedar")
	addOne(t, f, "harbor") // harbor is now the most recent; cedar the least
	addOne(t, f, "willow")

	if o.isLive("cedar") {
		t.Error("cedar was the least recently used idle store, so the cap should have closed it")
	}
	if !o.isLive("harbor") || !o.isLive("willow") {
		t.Error("the two most recently used stores should still be open")
	}
	if got := o.liveCount(); got != 2 {
		t.Errorf("open stores = %d, want the cap of 2", got)
	}
	o.assertClean(t)
}

func TestPerAccountStores_ClosedStoreReopensTransparently(t *testing.T) {
	f, o := newLifecycleStores(t, 1)
	cedar := addOne(t, f, "cedar")
	addOne(t, f, "harbor") // closes cedar

	if o.isLive("cedar") {
		t.Fatal("precondition: the cap of 1 should have closed cedar")
	}
	// The handle cedar's caller already holds keeps working: it reopens the store.
	if err := cedar.AddTriples(context.Background(), []repositories.Triple{{Subject: "urn:x:again"}}); err != nil {
		t.Fatalf("a handle on a closed store must reopen it, got %v", err)
	}
	if !cedar.Active() {
		t.Error("a handle on an LRU-closed store must still report Active")
	}
	if got := o.openCount("cedar"); got != 2 {
		t.Errorf("cedar opened %d times, want 2 (first use, then the reopen)", got)
	}
	if got := o.disks["cedar"].Load(); got != 2 {
		t.Errorf("cedar holds %d triples, want 2 across the close and reopen", got)
	}
	o.assertClean(t)
}

func TestPerAccountStores_LeasedStoreIsNeverClosedMidUse(t *testing.T) {
	f, o := newLifecycleStores(t, 1)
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
	<-entered // harbor's read is in flight and holds a lease

	addOne(t, f, "cedar") // over the cap, but harbor is leased
	if !o.isLive("harbor") {
		t.Fatal("harbor was closed under an in-flight read")
	}

	close(hold)
	if qerr := <-errs; qerr != nil {
		t.Fatalf("the leased read failed: %v", qerr)
	}
	// Once the lease is released the cap is enforced again.
	if got := o.liveCount(); got != 1 {
		t.Errorf("open stores after the lease was released = %d, want the cap of 1", got)
	}
	o.assertClean(t)
}

// TestPerAccountStores_LeasesUnderConcurrentLoad is the race test the bead
// asks for: many goroutines over more accounts than the cap, every operation
// through a handle. The fake records any use after Close, any Close under an
// in-flight operation, and any second open of a locked directory. Run it with
// -race.
func TestPerAccountStores_LeasesUnderConcurrentLoad(t *testing.T) {
	const (
		maxOpen    = 2
		accounts   = 6
		goroutines = 24
		opsEach    = 60
	)
	f, o := newLifecycleStores(t, maxOpen)
	var wg sync.WaitGroup
	var failures atomic.Int32
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < opsEach; i++ {
				id := fmt.Sprintf("acct-%d", (g+i)%accounts)
				st, err := f.ForAccount(context.Background(), id)
				if err != nil {
					failures.Add(1)
					continue
				}
				if i%2 == 0 {
					err = st.AddTriples(context.Background(), []repositories.Triple{{Subject: "urn:x:" + id}})
				} else {
					_, err = st.Query(context.Background(), "ASK {}")
				}
				if err != nil {
					failures.Add(1)
				}
			}
		}(g)
	}
	wg.Wait()

	if n := failures.Load(); n != 0 {
		t.Errorf("%d operations failed under load", n)
	}
	if got := o.liveCount(); got > maxOpen {
		t.Errorf("open stores after the load = %d, want at most the cap of %d", got, maxOpen)
	}
	var total int32
	for i := 0; i < accounts; i++ {
		total += o.disks[fmt.Sprintf("acct-%d", i)].Load()
	}
	if want := int32(goroutines * opsEach / 2); total != want {
		t.Errorf("writes that reached a store = %d, want %d", total, want)
	}
	o.assertClean(t)
}

func TestPerAccountStores_UnboundedNeverClosesOnItsOwn(t *testing.T) {
	f, o := newLifecycleStores(t, 0)
	for i := 0; i < 10; i++ {
		addOne(t, f, fmt.Sprintf("acct-%d", i))
	}
	if got := o.liveCount(); got != 10 {
		t.Errorf("open stores = %d, want all 10: a cap of 0 is today's unbounded behavior", got)
	}
	o.assertClean(t)
}

// --- Store version and lazy migrations ------------------------------------

func readMarker(t *testing.T, f *perAccountStores, id string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.base, id, accountMarkerFile))
	if err != nil {
		t.Fatalf("read marker of %s: %v", id, err)
	}
	return string(b)
}

func writeMarker(t *testing.T, f *perAccountStores, id, content string) {
	t.Helper()
	dir := filepath.Join(f.base, id)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, accountMarkerFile), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

type migrationLog struct {
	mu  sync.Mutex
	ran []string
}

func (l *migrationLog) migration(to int, fail error) repositories.StoreMigration {
	return repositories.StoreMigration{To: to, Apply: func(ctx context.Context, store repositories.KnowledgeGraphStore) error {
		l.mu.Lock()
		l.ran = append(l.ran, fmt.Sprintf("v%d", to))
		l.mu.Unlock()
		if fail != nil {
			return fail
		}
		// A migration works on the store it is given.
		return store.AddTriples(ctx, []repositories.Triple{{Subject: fmt.Sprintf("urn:migration:%d", to)}})
	}}
}

func (l *migrationLog) runs() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.ran, ",")
}

func TestPerAccountStores_NoMigrationsWritesTodaysMarker(t *testing.T) {
	f, o := newLifecycleStores(t, 0)
	addOne(t, f, "harbor")
	if got := readMarker(t, f, "harbor"); got != accountMarkerContent {
		t.Errorf("marker = %q, want today's %q byte for byte", got, accountMarkerContent)
	}
	o.assertClean(t)
}

func TestPerAccountStores_OlderStoreRunsItsMigrationsOnceAndRecordsTheVersion(t *testing.T) {
	var log migrationLog
	// Registered out of order: they must run in ascending To order.
	f, o := newLifecycleStores(t, 0, log.migration(3, nil), log.migration(2, nil), log.migration(1, nil))
	writeMarker(t, f, "harbor", accountMarkerContent+"version 1\n")

	addOne(t, f, "harbor")
	if got := log.runs(); got != "v2,v3" {
		t.Errorf("migrations run = %q, want v2,v3 (only those above the stored version 1, in order)", got)
	}
	if got := readMarker(t, f, "harbor"); got != accountMarkerContent+"version 3\n" {
		t.Errorf("marker = %q, want version 3 recorded", got)
	}
	// Close and reopen: the store is current now, so nothing runs again.
	release, err := f.CloseAccount(context.Background(), "harbor")
	if err != nil {
		t.Fatal(err)
	}
	release()
	addOne(t, f, "harbor")
	if got := log.runs(); got != "v2,v3" {
		t.Errorf("migrations run after a reopen = %q, want still v2,v3 (once only)", got)
	}
	if got := o.disks["harbor"].Load(); got != 4 {
		t.Errorf("harbor holds %d triples, want 4 (2 migrations + 2 writes)", got)
	}
	o.assertClean(t)
}

func TestPerAccountStores_LegacyMarkerIsVersionZero(t *testing.T) {
	var log migrationLog
	f, o := newLifecycleStores(t, 0, log.migration(1, nil))
	writeMarker(t, f, "harbor", accountMarkerContent) // a store from before versions existed

	addOne(t, f, "harbor")
	if got := log.runs(); got != "v1" {
		t.Errorf("migrations run = %q, want v1 for a marker with no version line", got)
	}
	if got := readMarker(t, f, "harbor"); got != accountMarkerContent+"version 1\n" {
		t.Errorf("marker = %q, want version 1 recorded", got)
	}
	o.assertClean(t)
}

func TestPerAccountStores_NilApplyStampsTheVersion(t *testing.T) {
	f, o := newLifecycleStores(t, 0, repositories.StoreMigration{To: 1})
	addOne(t, f, "harbor")
	if got := readMarker(t, f, "harbor"); got != accountMarkerContent+"version 1\n" {
		t.Errorf("marker = %q, want version 1 stamped by a migration with no Apply", got)
	}
	o.assertClean(t)
}

func TestPerAccountStores_FailedMigrationLeavesTheVersionAndServesNothing(t *testing.T) {
	var log migrationLog
	boom := errors.New("boom")
	f, o := newLifecycleStores(t, 0, log.migration(1, nil), log.migration(2, boom))
	// A store from before versions existed; a brand-new one would only be stamped.
	writeMarker(t, f, "harbor", accountMarkerContent)

	_, err := f.ForAccount(context.Background(), "harbor")
	if !errors.Is(err, boom) {
		t.Fatalf("ForAccount = %v, want the migration's error", err)
	}
	if o.isLive("harbor") {
		t.Error("a store whose migration failed must be closed, not served half-migrated")
	}
	if got := readMarker(t, f, "harbor"); got != accountMarkerContent {
		t.Errorf("marker = %q, want the version untouched (no version line)", got)
	}
	// The next use tries again from the stored version.
	if _, err := f.ForAccount(context.Background(), "harbor"); !errors.Is(err, boom) {
		t.Fatalf("second ForAccount = %v, want the migration to run and fail again", err)
	}
	if got := log.runs(); got != "v1,v2,v1,v2" {
		t.Errorf("migrations run = %q, want v1,v2 twice", got)
	}
	o.assertClean(t)
}

func TestPerAccountStores_NewerStoreIsServedAndLeftAlone(t *testing.T) {
	var log migrationLog
	f, o := newLifecycleStores(t, 0, log.migration(1, nil))
	writeMarker(t, f, "harbor", accountMarkerContent+"version 5\n")

	addOne(t, f, "harbor")
	if got := log.runs(); got != "" {
		t.Errorf("migrations run = %q, want none for a store newer than this binary", got)
	}
	if got := readMarker(t, f, "harbor"); got != accountMarkerContent+"version 5\n" {
		t.Errorf("marker = %q, want version 5 left as it was", got)
	}
	o.assertClean(t)
}

func TestPerAccountStores_UnreadableVersionIsAnError(t *testing.T) {
	f, o := newLifecycleStores(t, 0, repositories.StoreMigration{To: 1})
	writeMarker(t, f, "harbor", accountMarkerContent+"version banana\n")
	if _, err := f.ForAccount(context.Background(), "harbor"); err == nil {
		t.Fatal("ForAccount served a store whose version line cannot be read")
	}
	if o.isLive("harbor") {
		t.Error("the unreadable store must be closed again")
	}
	o.assertClean(t)
}

func TestValidateStoreMigrations(t *testing.T) {
	cases := []struct {
		name string
		in   []repositories.StoreMigration
		ok   bool
	}{
		{"none", nil, true},
		{"ascending", []repositories.StoreMigration{{To: 1}, {To: 2}}, true},
		{"zero", []repositories.StoreMigration{{To: 0}}, false},
		{"negative", []repositories.StoreMigration{{To: -1}}, false},
		{"duplicate", []repositories.StoreMigration{{To: 2}, {To: 2}}, false},
	}
	for _, c := range cases {
		_, err := sortedMigrations(c.in)
		if (err == nil) != c.ok {
			t.Errorf("%s: sortedMigrations err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// --- CloseAccount ----------------------------------------------------------

func TestPerAccountStores_CloseAccountReleasesOneIdleStore(t *testing.T) {
	f, o := newLifecycleStores(t, 0)
	harbor := addOne(t, f, "harbor")
	addOne(t, f, "cedar")

	release, err := f.CloseAccount(context.Background(), "harbor")
	if err != nil {
		t.Fatalf("CloseAccount: %v", err)
	}
	if o.isLive("harbor") {
		t.Error("CloseAccount left harbor open, so its directory cannot be copied")
	}
	if !o.isLive("cedar") {
		t.Error("CloseAccount closed another account's store")
	}
	// The directory is now free: copy it, as an export does.
	copied := filepath.Join(t.TempDir(), "harbor-copy")
	if err := os.CopyFS(copied, os.DirFS(filepath.Join(f.base, "harbor"))); err != nil {
		t.Fatalf("copy the closed store's directory: %v", err)
	}
	// Once the hold is released, the next use reopens it.
	release()
	if err := harbor.AddTriples(context.Background(), []repositories.Triple{{Subject: "urn:x:after"}}); err != nil {
		t.Fatalf("use after CloseAccount should reopen the store, got %v", err)
	}
	o.assertClean(t)
}

func TestPerAccountStores_CloseAccountRefusesALeasedStore(t *testing.T) {
	f, o := newLifecycleStores(t, 0)
	hold := make(chan struct{})
	entered := make(chan struct{}, 1)
	o.configure = func(s *lifecycleStore) { s.hold, s.entered = hold, entered }
	harbor, err := f.ForAccount(context.Background(), "harbor")
	if err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 1)
	go func() {
		_, qerr := harbor.Query(context.Background(), "ASK {}")
		errs <- qerr
	}()
	<-entered

	if _, err := f.CloseAccount(context.Background(), "harbor"); !errors.Is(err, repositories.ErrAccountStoreInUse) {
		t.Errorf("CloseAccount on a leased store = %v, want ErrAccountStoreInUse", err)
	}
	if !o.isLive("harbor") {
		t.Error("CloseAccount closed a store under an in-flight read")
	}
	close(hold)
	if qerr := <-errs; qerr != nil {
		t.Fatalf("leased read: %v", qerr)
	}
	release, err := f.CloseAccount(context.Background(), "harbor")
	if err != nil {
		t.Errorf("CloseAccount once the lease is released = %v, want nil", err)
	} else {
		release()
	}
	o.assertClean(t)
}

func TestPerAccountStores_CloseAccountOfAStoreNotOpenIsNil(t *testing.T) {
	f, _ := newLifecycleStores(t, 0)
	release, err := f.CloseAccount(context.Background(), "never-opened")
	if err != nil {
		t.Errorf("CloseAccount of a store that is not open = %v, want nil", err)
	} else {
		release()
	}
	if _, err := f.CloseAccount(context.Background(), "../escape"); err == nil {
		t.Error("CloseAccount accepted an unsafe account id")
	}
}

func TestStores_CloseAccountIsAnOptionalCapability(t *testing.T) {
	var _ repositories.AccountStoreCloser = (*perAccountStores)(nil)
	single := repositories.NewSingleKnowledgeGraphStores(NewNopStore())
	closer, ok := single.(repositories.AccountStoreCloser)
	if !ok {
		t.Fatal("single-tenant stores should implement AccountStoreCloser too")
	}
	release, err := closer.CloseAccount(context.Background(), "harbor")
	if err != nil {
		t.Errorf("single-tenant CloseAccount = %v, want nil: there is no per-account store to close", err)
	} else {
		release()
	}
}

// --- Handles after a drop, a truncate, a shutdown --------------------------

// A handle taken before an erasure must not re-create the erased account's
// directory: today it errors on the closed store, and it still does.
func TestPerAccountStores_HandleAfterDropAccountDoesNotRecreateTheStore(t *testing.T) {
	f, o := newLifecycleStores(t, 0)
	harbor := addOne(t, f, "harbor")
	if err := f.DropAccount(context.Background(), "harbor", nil); err != nil {
		t.Fatalf("DropAccount: %v", err)
	}
	if err := harbor.AddTriples(context.Background(), []repositories.Triple{{Subject: "urn:x:late"}}); err == nil {
		t.Error("a write through a handle taken before the drop succeeded")
	}
	if harbor.Active() {
		t.Error("a handle on a dropped store must report inactive, as a closed store does today")
	}
	if _, err := os.Stat(filepath.Join(f.base, "harbor")); !os.IsNotExist(err) {
		t.Errorf("the dropped directory came back (stat err %v)", err)
	}
	// A fresh ForAccount is a new store, as it is today.
	addOne(t, f, "harbor")
	o.assertClean(t)
}

func TestPerAccountStores_HandleAfterTruncateOrCloseErrors(t *testing.T) {
	f, o := newLifecycleStores(t, 0)
	harbor := addOne(t, f, "harbor")
	if err := f.Truncate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := harbor.AddTriples(context.Background(), nil); err == nil {
		t.Error("a handle taken before Truncate still worked; today the store it named is closed")
	}
	cedar := addOne(t, f, "cedar")
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := cedar.Query(context.Background(), "ASK {}"); err == nil {
		t.Error("a handle taken before Close still worked after shutdown")
	}
	if got := o.liveCount(); got != 0 {
		t.Errorf("open stores after Close = %d, want 0", got)
	}
	o.assertClean(t)
}

// --- TruncateAccounts --------------------------------------------------------

// markOnDisk gives id a marked store directory that no store has open: a
// graph copied in from another host.
func markOnDisk(t *testing.T, f *perAccountStores, id string) string {
	t.Helper()
	dir := filepath.Join(f.base, id)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, accountMarkerFile), []byte(accountMarkerContent), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A cell's rebuild clears only the stores of the accounts it is told to, open
// or on disk. Another account's store, open or only on disk, is left in place,
// and a handle to it keeps working.
func TestPerAccountStores_TruncateAccountsClearsOnlyTheChosenAccounts(t *testing.T) {
	f, o := newLifecycleStores(t, 0)
	harbor := addOne(t, f, "harbor")
	cedar := addOne(t, f, "cedar")
	markOnDisk(t, f, "maple")
	copied := markOnDisk(t, f, "willow")

	var asked []string
	err := f.TruncateAccounts(context.Background(), func(_ context.Context, id string) (bool, error) {
		asked = append(asked, id)
		return id == "harbor" || id == "maple", nil
	})
	if err != nil {
		t.Fatalf("TruncateAccounts: %v", err)
	}
	if strings.Join(asked, ",") != "cedar,harbor,maple,willow" {
		t.Errorf("asked about %v, want every account with a store, open or on disk", asked)
	}
	for _, id := range []string{"harbor", "maple"} {
		if _, err := os.Stat(filepath.Join(f.base, id)); !os.IsNotExist(err) {
			t.Errorf("the chosen account %s still has its directory (stat err %v)", id, err)
		}
	}
	if err := harbor.AddTriples(context.Background(), nil); err == nil {
		t.Error("a handle to a cleared store still worked")
	}
	if _, err := os.Stat(copied); err != nil {
		t.Errorf("the copied graph of an account not chosen was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.base, "cedar")); err != nil {
		t.Errorf("the open store of an account not chosen lost its directory: %v", err)
	}
	if err := cedar.AddTriples(context.Background(), nil); err != nil {
		t.Errorf("a handle to a store not chosen stopped working: %v", err)
	}
	if !o.isLive("cedar") {
		t.Error("the open store of an account not chosen was closed")
	}
	o.assertClean(t)
}

// An error from the decision removes nothing: no account is cleared on a
// partial answer.
func TestPerAccountStores_TruncateAccountsRemovesNothingOnAnError(t *testing.T) {
	f, o := newLifecycleStores(t, 0)
	harbor := addOne(t, f, "harbor")
	maple := markOnDisk(t, f, "maple")
	boom := errors.New("the record could not be read")
	err := f.TruncateAccounts(context.Background(), func(_ context.Context, id string) (bool, error) {
		if id == "maple" {
			return false, boom
		}
		return true, nil
	})
	if !errors.Is(err, boom) {
		t.Fatalf("TruncateAccounts = %v, want the decision's error", err)
	}
	if _, err := os.Stat(maple); err != nil {
		t.Errorf("a failed truncate removed a directory: %v", err)
	}
	if err := harbor.AddTriples(context.Background(), nil); err != nil {
		t.Errorf("a failed truncate closed a store: %v", err)
	}
	o.assertClean(t)
}
