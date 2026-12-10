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

package graph

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"go.uber.org/fx"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/graph/oxigraph"
	"github.com/wepala/weos/v3/internal/config"
)

// KnowledgeGraphStoresParams is what the container hands
// ProvideKnowledgeGraphStoresFx. Migrations is the "graph_store_migrations"
// value group a flavor contributes to with application.AsGraphStoreMigration;
// it is empty for every flavor that registers none, and then nothing changes.
type KnowledgeGraphStoresParams struct {
	fx.In

	Config     config.Config
	Logger     entities.Logger
	Lifecycle  fx.Lifecycle
	Migrations []repositories.StoreMigration `group:"graph_store_migrations"`
}

// ProvideKnowledgeGraphStoresFx is the container's provider for the store
// resolver. It is ProvideKnowledgeGraphStores plus the registered store
// migrations, which it validates first: a migration with no positive version,
// or two for the same version, is a wiring mistake, and the container refuses
// to start rather than serve stores at a version nobody can name.
func ProvideKnowledgeGraphStoresFx(p KnowledgeGraphStoresParams) (repositories.KnowledgeGraphStores, error) {
	migrations, err := sortedMigrations(p.Migrations)
	if err != nil {
		return nil, err
	}
	if p.Config.Oxigraph.PerAccount() {
		return newPerAccountStores(p.Config.Oxigraph.AccountStorePath, p.Logger, p.Lifecycle, perAccountOptions{
			maxOpen:    p.Config.Oxigraph.AccountStoreMaxOpen,
			migrations: migrations,
		}), nil
	}
	if len(migrations) > 0 {
		p.Logger.Debug(context.Background(),
			"knowledge graph: store migrations are registered but per-account stores are off; they do not run",
			"count", len(migrations))
	}
	return repositories.NewSingleKnowledgeGraphStores(ProvideKnowledgeGraphStore(p.Config, p.Logger, p.Lifecycle)), nil
}

// ProvideKnowledgeGraphStores selects the knowledge-graph store resolver for the
// container. It is the single-tenant/per-account fork:
//
//   - PER-ACCOUNT (OXIGRAPH_ACCOUNT_STORE_PATH set): a resolver that lazily opens
//     one embedded store per account under the base directory, so kg_* queries
//     and projections are isolated to the caller's account.
//   - SINGLE-TENANT (Path / URL / nop): the existing single store, wrapped so the
//     account is ignored — behavior is byte-for-byte unchanged.
//
// It reuses ProvideKnowledgeGraphStore for the single-tenant branch so that
// path's selection, degradation, and shutdown semantics stay in one place. It
// registers no store migrations; the container uses ProvideKnowledgeGraphStoresFx,
// which does.
func ProvideKnowledgeGraphStores(
	cfg config.Config, logger entities.Logger, lc fx.Lifecycle,
) repositories.KnowledgeGraphStores {
	if cfg.Oxigraph.PerAccount() {
		return newPerAccountStores(cfg.Oxigraph.AccountStorePath, logger, lc, perAccountOptions{
			maxOpen: cfg.Oxigraph.AccountStoreMaxOpen,
		})
	}
	return repositories.NewSingleKnowledgeGraphStores(ProvideKnowledgeGraphStore(cfg, logger, lc))
}

// perAccountStores lazily opens and caches one embedded KnowledgeGraphStore per
// account beneath a base directory (<base>/<accountID>), and closes every open
// store on shutdown so its RocksDB directory lock is released and the process
// can restart cleanly.
//
// Lifecycle (wm-6h6rj9, voxel ADR 0001 D2), all of it off unless configured:
//
//   - LEASES. ForAccount returns a handle, not the store. Every operation on
//     the handle holds a lease on the account's store for exactly as long as
//     the operation runs, and reopens the store first if it was closed. A
//     store with a lease is never closed by the cap or by CloseAccount.
//   - LRU CAP. With maxOpen > 0 (OXIGRAPH_ACCOUNT_STORE_MAX_OPEN), once more
//     than maxOpen stores are open the least recently used store with no
//     lease is closed. When every open store is leased the cap is exceeded
//     until a lease is released, then enforced again. maxOpen 0 is unbounded:
//     growth is bounded by the number of accounts actually queried, as before.
//   - VERSION. The marker file in each store directory records the store's
//     version (no version line = version 0). On open, every registered
//     StoreMigration above that version runs, then the version is rewritten.
//     With no migrations registered the marker is written exactly as before.
//   - CloseAccount closes one idle store on demand (see AccountStoreCloser).
//
// Truncate, DropAccount and Close are unchanged: they close a store whether or
// not an operation is in flight, as before, and a handle taken before them
// keeps failing as the closed store it named did — it never quietly reopens
// (and so re-creates) a dropped or truncated account's store.
type perAccountStores struct {
	base       string
	logger     entities.Logger
	maxOpen    int
	migrations []repositories.StoreMigration // ascending To
	openStore  storeOpener

	mu   sync.Mutex
	open map[string]*accountEntry
	lru  *list.List // of *accountEntry; front = most recently used
	// generation is bumped by Truncate and Close, and drops[id] by
	// DropAccount; a handle minted before either is stale and fails.
	generation uint64
	drops      map[string]uint64
}

// storeOpener opens the embedded store in one account directory. It is a
// field so the lifecycle tests can run without the embedded backend.
type storeOpener func(dir string, logger entities.Logger) (repositories.KnowledgeGraphStore, error)

// perAccountOptions are the lifecycle settings of a perAccountStores.
type perAccountOptions struct {
	maxOpen    int
	migrations []repositories.StoreMigration
	openStore  storeOpener
}

// accountEntry is one open account store and the leases held on it.
type accountEntry struct {
	id     string
	store  repositories.KnowledgeGraphStore
	leases int
	elem   *list.Element
}

// newPerAccountStores builds the per-account resolver. If the binary lacks the
// oxigraph_embedded tag (per-account uses the embedded backend) or the base
// directory can't be created, it logs one ERROR and degrades to nop — the same
// soft-dependency contract the single-store provider uses for an unopenable
// path, so the twin still boots with the graph simply off.
func newPerAccountStores(
	base string, logger entities.Logger, lc fx.Lifecycle, opts perAccountOptions,
) repositories.KnowledgeGraphStores {
	if !oxigraph.EmbeddedAvailable() {
		logger.Error(context.Background(),
			"knowledge graph: per-account store path is set but this binary was not built with "+
				"the 'oxigraph_embedded' tag, using nop store", "path", base)
		return repositories.NewSingleKnowledgeGraphStores(NewNopStore())
	}
	// Refuse a base that could make Truncate destructive (root or the cwd): a
	// rebuild removes account-store dirs under the base, and pointing it at "/"
	// or "." would put unrelated data in blast range. Degrade to nop instead.
	if clean := filepath.Clean(base); clean == "/" || clean == "." || clean == "" {
		logger.Error(context.Background(),
			"knowledge graph: per-account store base is unsafe (root or cwd), using nop store", "path", base)
		return repositories.NewSingleKnowledgeGraphStores(NewNopStore())
	}
	if err := os.MkdirAll(base, 0o750); err != nil {
		logger.Error(context.Background(),
			"knowledge graph: failed to create per-account store base directory, falling back to nop",
			"path", base, "error", err)
		return repositories.NewSingleKnowledgeGraphStores(NewNopStore())
	}
	f, err := buildPerAccountStores(base, logger, opts)
	if err != nil {
		// Only invalid migrations fail here, and the Fx provider validates them
		// before it gets this far; degrade like any other unusable setting.
		logger.Error(context.Background(),
			"knowledge graph: invalid per-account store settings, using nop store", "path", base, "error", err)
		return repositories.NewSingleKnowledgeGraphStores(NewNopStore())
	}
	// Close every open account store on shutdown so directory locks are dropped
	// and the same base can be reopened (a restart, or the next test).
	lc.Append(fx.Hook{OnStop: func(context.Context) error { return f.Close() }})
	logger.Info(context.Background(),
		"knowledge graph: per-account embedded stores enabled", "path", base,
		"maxOpen", f.maxOpen, "storeVersion", f.targetVersion())
	return f
}

// buildPerAccountStores assembles the resolver with its lifecycle settings,
// without the environment checks newPerAccountStores makes. A negative maxOpen
// is treated as 0 (unbounded); a nil opener is the embedded backend.
func buildPerAccountStores(base string, logger entities.Logger, opts perAccountOptions) (*perAccountStores, error) {
	migrations, err := sortedMigrations(opts.migrations)
	if err != nil {
		return nil, err
	}
	opener := opts.openStore
	if opener == nil {
		opener = oxigraph.NewEmbeddedStore
	}
	return &perAccountStores{
		base:       base,
		logger:     logger,
		maxOpen:    max(opts.maxOpen, 0),
		migrations: migrations,
		openStore:  opener,
		open:       make(map[string]*accountEntry),
		lru:        list.New(),
		drops:      make(map[string]uint64),
	}, nil
}

// sortedMigrations returns a copy of migrations in ascending To order, and
// refuses a To below 1 or two migrations to the same version.
func sortedMigrations(migrations []repositories.StoreMigration) ([]repositories.StoreMigration, error) {
	out := append([]repositories.StoreMigration(nil), migrations...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].To < out[j].To })
	for i, m := range out {
		if m.To < 1 {
			return nil, fmt.Errorf("knowledge graph: store migration to version %d: a version must be 1 or more", m.To)
		}
		if i > 0 && out[i-1].To == m.To {
			return nil, fmt.Errorf("knowledge graph: two store migrations to version %d", m.To)
		}
	}
	return out, nil
}

// targetVersion is the version a store is migrated to: the highest To
// registered, or 0 with none.
func (f *perAccountStores) targetVersion() int {
	if len(f.migrations) == 0 {
		return 0
	}
	return f.migrations[len(f.migrations)-1].To
}

func (f *perAccountStores) Active() bool { return true }

func (f *perAccountStores) PerAccount() bool { return true }

// ForAccount returns a handle on the embedded store for accountID, opening the
// store (and migrating it) on first use, so an unopenable or unmigratable store
// is reported here as it was before handles existed. An empty accountID is
// ErrNoAccount: callers resolve the account (and choose fail-closed vs. the
// local graph) before asking, so an empty id here is a bug.
func (f *perAccountStores) ForAccount(
	ctx context.Context, accountID string,
) (repositories.KnowledgeGraphStore, error) {
	if accountID == "" {
		return nil, repositories.ErrNoAccount
	}
	if _, err := f.accountDir(accountID); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	e, err := f.entryLocked(ctx, accountID)
	if err != nil {
		return nil, err
	}
	// The store just asked for is the most recent; the cap closes others.
	f.evictLocked(e)
	return &accountHandle{f: f, id: accountID, generation: f.generation, drop: f.drops[accountID]}, nil
}

// entryLocked returns the open entry for accountID, opening and migrating the
// store if it is not open, and marks it most recently used. Caller holds f.mu.
func (f *perAccountStores) entryLocked(ctx context.Context, accountID string) (*accountEntry, error) {
	if e, ok := f.open[accountID]; ok {
		f.lru.MoveToFront(e.elem)
		return e, nil
	}
	dir, err := f.accountDir(accountID)
	if err != nil {
		return nil, err
	}
	st, err := f.openStore(dir, f.logger)
	if err != nil {
		return nil, fmt.Errorf("knowledge graph: open account store %q: %w", accountID, err)
	}
	if err := f.prepare(ctx, accountID, dir, st); err != nil {
		// Never serve a store that is not at a known, current version.
		if closer, ok := st.(io.Closer); ok {
			if closeErr := closer.Close(); closeErr != nil {
				f.logger.Error(ctx, "knowledge graph: could not close an account store after a failed open",
					"accountID", accountID, "error", closeErr)
			}
		}
		return nil, err
	}
	e := &accountEntry{id: accountID, store: st}
	e.elem = f.lru.PushFront(e)
	f.open[accountID] = e
	return e, nil
}

// prepare writes the store's marker and brings the store to the current
// version. Caller holds f.mu.
func (f *perAccountStores) prepare(
	ctx context.Context, accountID, dir string, st repositories.KnowledgeGraphStore,
) error {
	markerPath := filepath.Join(dir, accountMarkerFile)
	target := f.targetVersion()
	if target == 0 {
		// No migrations: the marker exactly as before versions existed. Drop
		// it so Truncate can tell a directory WE created from an unrelated
		// directory an operator may keep under a (mis)configured base.
		// Best-effort: a store without a marker simply won't be reaped on
		// rebuild — safe, not a leak.
		if _, statErr := os.Stat(markerPath); os.IsNotExist(statErr) {
			if writeErr := os.WriteFile(markerPath, []byte(accountMarkerContent), 0o600); writeErr != nil {
				f.logger.Warn(ctx, "knowledge graph: could not write account store marker",
					"accountID", accountID, "error", writeErr)
			}
		}
		return nil
	}

	stored, found, err := readStoreVersion(markerPath)
	if err != nil {
		return fmt.Errorf("knowledge graph: account store %q: %w", accountID, err)
	}
	if !found {
		// A new store, or one from before markers: mark it ours at version 0
		// first, so it stays reapable even if a migration below fails.
		if err := writeMarkerVersion(markerPath, 0); err != nil {
			return fmt.Errorf("knowledge graph: write account store marker %q: %w", accountID, err)
		}
	}
	if stored >= target {
		if stored > target {
			// A newer binary migrated it (a rollback). Serving it is safer than
			// refusing every account; its version is left as it is.
			f.logger.Warn(ctx, "knowledge graph: account store is newer than this binary knows; serving it unchanged",
				"accountID", accountID, "storeVersion", stored, "knownVersion", target)
		}
		return nil
	}
	for _, m := range f.migrations {
		if m.To <= stored || m.Apply == nil {
			continue
		}
		if err := m.Apply(ctx, st); err != nil {
			return fmt.Errorf("knowledge graph: migrate account store %q to version %d: %w", accountID, m.To, err)
		}
	}
	if err := writeMarkerVersion(markerPath, target); err != nil {
		return fmt.Errorf("knowledge graph: record version %d of account store %q: %w", target, accountID, err)
	}
	f.logger.Info(ctx, "knowledge graph: account store migrated",
		"accountID", accountID, "from", stored, "to", target)
	return nil
}

// acquire takes a lease on the store a handle names, reopening it if the cap
// or CloseAccount closed it. The returned release must be called exactly once.
func (f *perAccountStores) acquire(
	ctx context.Context, h *accountHandle,
) (repositories.KnowledgeGraphStore, func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if h.staleLocked() {
		return nil, nil, errAccountStoreClosed
	}
	e, err := f.entryLocked(ctx, h.id)
	if err != nil {
		return nil, nil, err
	}
	e.leases++
	var once sync.Once
	return e.store, func() {
		once.Do(func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			e.leases--
			f.evictLocked(nil)
		})
	}, nil
}

// evictLocked closes least-recently-used stores with no lease until no more
// than maxOpen are open, or none is left to close. keep is never closed.
// Caller holds f.mu.
func (f *perAccountStores) evictLocked(keep *accountEntry) {
	if f.maxOpen <= 0 {
		return
	}
	for el := f.lru.Back(); el != nil && f.lru.Len() > f.maxOpen; {
		prev := el.Prev()
		if e, _ := el.Value.(*accountEntry); e != nil && e != keep && e.leases == 0 {
			if err := f.closeEntryLocked(e); err != nil {
				f.logger.Error(context.Background(), "knowledge graph: could not close an idle account store",
					"accountID", e.id, "error", err)
			}
		}
		el = prev
	}
}

// closeEntryLocked forgets an open store and closes it. Caller holds f.mu.
func (f *perAccountStores) closeEntryLocked(e *accountEntry) error {
	delete(f.open, e.id)
	f.lru.Remove(e.elem)
	closer, ok := e.store.(io.Closer)
	if !ok {
		// Every account store is an embedded *EmbeddedStore (an io.Closer);
		// a non-closer here would strand its directory lock and break the
		// next restart, so surface it loudly rather than dropping silently.
		f.logger.Error(context.Background(),
			"knowledge graph: account store is not closable, its lock may be stranded", "accountID", e.id)
		return nil
	}
	return closer.Close()
}

// CloseAccount closes one account's store so its directory is consistent on
// disk and can be copied or removed. It refuses a store an operation holds a
// lease on (ErrAccountStoreInUse) and does nothing for a store that is not
// open. The store reopens on its next use. See repositories.AccountStoreCloser.
func (f *perAccountStores) CloseAccount(_ context.Context, accountID string) error {
	if _, err := f.accountDir(accountID); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.open[accountID]
	if !ok {
		return nil
	}
	if e.leases > 0 {
		return fmt.Errorf("%w: %q has %d operations in flight", repositories.ErrAccountStoreInUse, accountID, e.leases)
	}
	if err := f.closeEntryLocked(e); err != nil {
		return fmt.Errorf("knowledge graph: close account store %q: %w", accountID, err)
	}
	return nil
}

// Truncate closes every open account store and removes each account's graph
// directory, so a checkpoint-reset replay reopens each store empty and
// re-projects its account's events. The base directory itself is left in place.
func (f *perAccountStores) Truncate(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.generation++
	// Best-effort close so directory locks release before removal; a close error
	// shouldn't stop the truncate (removing the dir drops the lock anyway).
	_ = f.closeAllLocked()
	entries, err := os.ReadDir(f.base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("knowledge graph: read per-account base for truncate: %w", err)
	}
	for _, e := range entries {
		// Only reap a directory WE created — one carrying our marker file. A safe-
		// looking name isn't enough (account ids are opaque, so an unrelated dir
		// like "postgresql" would pass a name check), so a misconfigured base
		// can't delete operator data that we didn't create.
		dir := filepath.Join(f.base, e.Name())
		if !e.IsDir() || !isAccountStoreDir(dir) {
			continue
		}
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			return fmt.Errorf("knowledge graph: remove account graph %q: %w", e.Name(), rmErr)
		}
	}
	return nil
}

// DropAccount closes the account's store if it is open and removes its
// directory. The subjects are ignored: in per-account mode the whole store is
// the account's, so there is nothing to pick out of it. Only a directory
// carrying the marker this factory writes is removed — the same rule Truncate
// applies — so a base pointed at an operator's directory cannot lose it to an
// erasure. A directory that is not there is not an error, which is what a
// re-run after a failed deletion needs. A handle taken before the drop stays
// closed, so it cannot re-create the erased store.
func (f *perAccountStores) DropAccount(_ context.Context, accountID string, _ []string) error {
	dir, err := f.accountDir(accountID)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.drops[accountID]++
	if e, ok := f.open[accountID]; ok {
		if closeErr := f.closeEntryLocked(e); closeErr != nil {
			return fmt.Errorf("knowledge graph: close account store %q before dropping it: %w", accountID, closeErr)
		}
	}
	if _, statErr := os.Stat(dir); os.IsNotExist(statErr) {
		return nil
	}
	if !isAccountStoreDir(dir) {
		f.logger.Warn(context.Background(),
			"knowledge graph: account directory carries no marker, leaving it in place",
			"accountID", accountID, "path", dir)
		return nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("knowledge graph: remove account graph %q: %w", accountID, err)
	}
	return nil
}

// Close flushes and unlocks every open account store. Idempotent — the embedded
// store's own Close is a no-op after the first call.
func (f *perAccountStores) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.generation++
	return f.closeAllLocked()
}

// closeAllLocked closes every open store and empties the map. Caller holds f.mu.
// It closes all stores even if one errors, returning the first error seen.
func (f *perAccountStores) closeAllLocked() error {
	var firstErr error
	for id, e := range f.open {
		if err := f.closeEntryLocked(e); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("knowledge graph: close account store %q: %w", id, err)
		}
	}
	return firstErr
}

// accountDir maps an account id to its store directory, rejecting anything that
// isn't a plain id token. Account ids are KSUIDs (base62) and the reserved
// "local" sentinel, so restricting to [A-Za-z0-9_-] both matches every real id
// and closes the path-traversal hole a crafted id ("../other") would otherwise
// open when joined onto the base.
func (f *perAccountStores) accountDir(accountID string) (string, error) {
	if !isSafeAccountID(accountID) {
		return "", fmt.Errorf("knowledge graph: unsafe account id %q", accountID)
	}
	return filepath.Join(f.base, accountID), nil
}

// errAccountStoreClosed is what a handle returns once the store it was taken
// for has been dropped, truncated or shut down — the same condition a closed
// embedded store reports.
var errAccountStoreClosed = errors.New("knowledge graph: account store is closed")

// accountHandle is what ForAccount returns: the account's store as a
// KnowledgeGraphStore, with every call made under a lease. See perAccountStores.
type accountHandle struct {
	f          *perAccountStores
	id         string
	generation uint64
	drop       uint64
}

// staleLocked reports whether the store this handle was taken for has been
// dropped, truncated or shut down since. Caller holds h.f.mu.
func (h *accountHandle) staleLocked() bool {
	return h.generation != h.f.generation || h.drop != h.f.drops[h.id]
}

// with runs fn against the account's store under a lease.
func (h *accountHandle) with(ctx context.Context, fn func(repositories.KnowledgeGraphStore) error) error {
	st, release, err := h.f.acquire(ctx, h)
	if err != nil {
		return err
	}
	defer release()
	return fn(st)
}

// Active is true while the handle can still reach its store — through an LRU
// close and a CloseAccount, but not past a drop, a truncate or a shutdown.
func (h *accountHandle) Active() bool {
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	return !h.staleLocked()
}

func (h *accountHandle) AddTriples(ctx context.Context, triples []repositories.Triple) error {
	return h.with(ctx, func(s repositories.KnowledgeGraphStore) error { return s.AddTriples(ctx, triples) })
}

func (h *accountHandle) RemoveTriples(ctx context.Context, triples []repositories.Triple) error {
	return h.with(ctx, func(s repositories.KnowledgeGraphStore) error { return s.RemoveTriples(ctx, triples) })
}

func (h *accountHandle) RemoveSubject(ctx context.Context, subject string) error {
	return h.with(ctx, func(s repositories.KnowledgeGraphStore) error { return s.RemoveSubject(ctx, subject) })
}

func (h *accountHandle) Query(ctx context.Context, sparql string) (repositories.KGQueryResult, error) {
	var res repositories.KGQueryResult
	err := h.with(ctx, func(s repositories.KnowledgeGraphStore) error {
		var qerr error
		res, qerr = s.Query(ctx, sparql)
		return qerr
	})
	return res, err
}

func (h *accountHandle) Update(ctx context.Context, sparql string) error {
	return h.with(ctx, func(s repositories.KnowledgeGraphStore) error { return s.Update(ctx, sparql) })
}

func (h *accountHandle) LoadOntology(ctx context.Context, format string, body []byte) error {
	return h.with(ctx, func(s repositories.KnowledgeGraphStore) error { return s.LoadOntology(ctx, format, body) })
}

func (h *accountHandle) Clear(ctx context.Context) error {
	return h.with(ctx, func(s repositories.KnowledgeGraphStore) error { return s.Clear(ctx) })
}

func (h *accountHandle) IsEmpty(ctx context.Context) (bool, error) {
	var empty bool
	err := h.with(ctx, func(s repositories.KnowledgeGraphStore) error {
		var eerr error
		empty, eerr = s.IsEmpty(ctx)
		return eerr
	})
	return empty, err
}

// accountMarkerFile is written into every per-account store directory the
// factory creates. Truncate reaps only directories carrying it, so a
// misconfigured base can never delete a directory we didn't create. Its
// optional "version <n>" line is the store's version; no line is version 0.
const (
	accountMarkerFile    = ".weos-account-graph"
	accountMarkerContent = "weos per-account knowledge-graph store\n"
	markerVersionPrefix  = "version "
)

// readStoreVersion reads the version recorded in a store's marker. found is
// false when there is no marker at all.
func readStoreVersion(markerPath string) (version int, found bool, err error) {
	b, err := os.ReadFile(filepath.Clean(markerPath))
	if os.IsNotExist(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read store marker: %w", err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), markerVersionPrefix)
		if !ok {
			continue
		}
		n, convErr := strconv.Atoi(strings.TrimSpace(rest))
		if convErr != nil || n < 0 {
			return 0, true, fmt.Errorf("store marker has an unreadable version %q", strings.TrimSpace(rest))
		}
		return n, true, nil
	}
	return 0, true, nil
}

// writeMarkerVersion replaces a store's marker with one recording version
// (no version line for 0), through a rename so a crash never leaves a torn
// marker — a store with no marker can no longer be reaped.
func writeMarkerVersion(markerPath string, version int) error {
	content := accountMarkerContent
	if version > 0 {
		content += fmt.Sprintf("%s%d\n", markerVersionPrefix, version)
	}
	tmp, err := os.CreateTemp(filepath.Dir(markerPath), accountMarkerFile+".*.tmp")
	if err != nil {
		return err
	}
	// The discards below are cleanup on a path that already returns the real
	// error. The marker in place is untouched until the rename, so a leftover
	// temp file is litter, not a torn marker: it matches no marker name and is
	// never read.
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), markerPath); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

// isAccountStoreDir reports whether dir is a per-account store this factory
// created, identified by its marker file.
func isAccountStoreDir(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, accountMarkerFile))
	return err == nil && !info.IsDir()
}

func isSafeAccountID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}
