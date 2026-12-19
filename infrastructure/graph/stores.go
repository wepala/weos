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
	"sync/atomic"
	"time"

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
	warnIgnoredMaxOpen(p.Config, p.Logger)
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
	warnIgnoredMaxOpen(cfg, logger)
	if cfg.Oxigraph.PerAccount() {
		return newPerAccountStores(cfg.Oxigraph.AccountStorePath, logger, lc, perAccountOptions{
			maxOpen: cfg.Oxigraph.AccountStoreMaxOpen,
		})
	}
	return repositories.NewSingleKnowledgeGraphStores(ProvideKnowledgeGraphStore(cfg, logger, lc))
}

// maxOpenIgnoredMessage is the boot warning for an
// OXIGRAPH_ACCOUNT_STORE_MAX_OPEN value that is not a whole number of 0 or
// more. Without it a typo such as "1_000" silently leaves the cap unbounded —
// the file-descriptor exhaustion the cap exists to prevent (Article XI).
const maxOpenIgnoredMessage = "knowledge graph: OXIGRAPH_ACCOUNT_STORE_MAX_OPEN ignored: " +
	"not a whole number of 0 or more; the per-account store cap keeps its value"

// warnIgnoredMaxOpen logs maxOpenIgnoredMessage when LoadFromEnvironment
// ignored an OXIGRAPH_ACCOUNT_STORE_MAX_OPEN value.
func warnIgnoredMaxOpen(cfg config.Config, logger entities.Logger) {
	if v := cfg.Oxigraph.AccountStoreMaxOpenIgnored; v != "" {
		logger.Warn(context.Background(), maxOpenIgnoredMessage,
			"value", v, "kept", cfg.Oxigraph.AccountStoreMaxOpen)
	}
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
//     lease is closed, and the close is logged. When every open store is
//     leased the cap is exceeded until a lease is released, then enforced
//     again. maxOpen 0 is unbounded: growth is bounded by the number of
//     accounts actually queried, as before. A store whose close FAILED stays
//     in the map and keeps serving — its directory lock may still be held, so
//     forgetting it would make the account unopenable — and the cap skips it.
//   - VERSION. The marker file in each store directory records the store's
//     version (no version line = version 0). On open, every registered
//     StoreMigration above that version runs, then the version is rewritten.
//     A brand-new empty store is stamped at the current version without
//     running any. Migrations run on a context the request cannot cancel,
//     bounded by migrationTimeout. With no migrations registered the marker is
//     written exactly as before.
//   - CloseAccount closes one idle store and HOLDS it closed until the caller
//     releases the hold (see AccountStoreCloser).
//
// LOCKING. f.mu guards the map, the LRU, the holds and the counters, and
// nothing slow: a store is opened, migrated and closed with f.mu RELEASED.
// While that happens its entry sits in the map in the opening or closing
// state with a settled channel, and anyone who wants that account waits on
// the channel — never on f.mu — so a slow open, migration or close of one
// account never stalls another. A lease count is atomic, so with no cap a
// release takes no lock at all.
//
// Truncate, DropAccount and Close are unchanged: they close a store whether or
// not an operation is in flight, as before, and a handle taken before them
// keeps failing as the closed store it named did — it never quietly reopens
// (and so re-creates) a dropped or truncated account's store. Truncate and
// DropAccount wait for an open or close in progress on the stores they remove.
type perAccountStores struct {
	base             string
	logger           entities.Logger
	maxOpen          int
	migrations       []repositories.StoreMigration // ascending To
	migrationTimeout time.Duration
	openStore        storeOpener

	mu   sync.Mutex
	open map[string]*accountEntry
	lru  *list.List // of *accountEntry in entryOpen; front = most recently used
	// held names the accounts a CloseAccount hold keeps closed.
	held map[string]struct{}
	// generation is bumped by Truncate and Close, and drops[id] by
	// DropAccount; a handle minted before either is stale and fails.
	generation uint64
	drops      map[string]uint64
}

// defaultMigrationTimeout bounds one store's migrations when the resolver is
// given no other bound. It is generous on purpose: it exists so a wedged
// migration cannot hold an account forever, not to hurry a slow one.
const defaultMigrationTimeout = 30 * time.Minute

// storeOpener opens the embedded store in one account directory. It is a
// field so the lifecycle tests can run without the embedded backend.
type storeOpener func(dir string, logger entities.Logger) (repositories.KnowledgeGraphStore, error)

// perAccountOptions are the lifecycle settings of a perAccountStores.
type perAccountOptions struct {
	maxOpen          int
	migrations       []repositories.StoreMigration
	migrationTimeout time.Duration // 0 = defaultMigrationTimeout
	openStore        storeOpener
}

// entryState is where an account's store is in its life.
type entryState int

const (
	// entryOpen: the store is open and served. The zero value.
	entryOpen entryState = iota
	// entryOpening: the store is being opened and migrated, outside f.mu.
	entryOpening
	// entryClosing: the store is being closed, outside f.mu.
	entryClosing
)

// accountEntry is one account's store and the leases held on it. Every field
// but leases is guarded by f.mu; store is set once, before the entry is
// first served, and never changes after.
type accountEntry struct {
	id     string
	store  repositories.KnowledgeGraphStore
	state  entryState
	leases atomic.Int32
	elem   *list.Element // in f.lru while entryOpen, else nil
	// settled is closed when an opening or closing entry settles. nil while
	// entryOpen.
	settled chan struct{}
	// openErr is why an open failed; waiters on settled return it.
	openErr error
	// closeErr is the last failed close of this store. While it is set the
	// cap leaves the entry alone: the store may still hold its lock.
	closeErr error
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
	timeout := opts.migrationTimeout
	if timeout <= 0 {
		timeout = defaultMigrationTimeout
	}
	return &perAccountStores{
		base:             base,
		logger:           logger,
		maxOpen:          max(opts.maxOpen, 0),
		migrations:       migrations,
		migrationTimeout: timeout,
		openStore:        opener,
		open:             make(map[string]*accountEntry),
		lru:              list.New(),
		held:             make(map[string]struct{}),
		drops:            make(map[string]uint64),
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
// local graph) before asking, so an empty id here is a bug. While a
// CloseAccount hold is in force on the account it is ErrAccountStoreHeld.
func (f *perAccountStores) ForAccount(
	ctx context.Context, accountID string,
) (repositories.KnowledgeGraphStore, error) {
	if accountID == "" {
		return nil, repositories.ErrNoAccount
	}
	if _, err := f.accountDir(accountID); err != nil {
		return nil, err
	}
	// The lease keeps the store just asked for open while the cap closes others.
	e, snap, err := f.lease(ctx, accountID, nil)
	if err != nil {
		return nil, err
	}
	// Drop it the way an operation does, so the cap runs again: two
	// ForAccount calls racing each other's temporary lease must not leave
	// idle stores over the cap with nothing left to close them.
	f.releaseLease(e)
	return &accountHandle{f: f, id: accountID, generation: snap.generation, drop: snap.drop}, nil
}

// leaseSnapshot is the handle-staleness counters as they were when a lease
// was taken.
type leaseSnapshot struct {
	generation uint64
	drop       uint64
}

// lease returns accountID's open entry with one lease taken on it, opening and
// migrating the store first if it is not open — with f.mu released, so other
// accounts are not held up. A caller that finds the account opening or closing
// waits for that to settle (or for its ctx). stale, when set, is checked under
// f.mu before anything else. With a cap, the stores the cap closes are closed
// before lease returns, also with f.mu released.
func (f *perAccountStores) lease(
	ctx context.Context, accountID string, stale func() bool,
) (*accountEntry, leaseSnapshot, error) {
	var priorCloseErr error
	f.mu.Lock()
	for {
		if stale != nil && stale() {
			f.mu.Unlock()
			return nil, leaseSnapshot{}, errAccountStoreClosed
		}
		if _, held := f.held[accountID]; held {
			f.mu.Unlock()
			return nil, leaseSnapshot{}, fmt.Errorf("%w: %q", repositories.ErrAccountStoreHeld, accountID)
		}
		e, ok := f.open[accountID]
		if !ok {
			break
		}
		if e.state != entryOpen {
			if err := f.awaitSettledLocked(ctx, e); err != nil {
				f.mu.Unlock()
				return nil, leaseSnapshot{}, err
			}
			if e.openErr != nil {
				f.mu.Unlock()
				return nil, leaseSnapshot{}, e.openErr
			}
			continue
		}
		if e.closeErr != nil && !e.store.Active() {
			// A failed close left a store that no longer serves: forget it
			// and open afresh. If its lock is still held that open fails, and
			// its error names the close that failed.
			priorCloseErr = e.closeErr
			f.forgetLocked(e)
			break
		}
		e.leases.Add(1)
		f.lru.MoveToFront(e.elem)
		victims := f.evictLocked()
		snap := f.snapshotLocked(accountID)
		f.mu.Unlock()
		f.closeEvicted(victims)
		return e, snap, nil
	}

	// Not open: claim the open, then do it with f.mu released.
	e := &accountEntry{id: accountID, state: entryOpening, settled: make(chan struct{})}
	f.open[accountID] = e
	before := f.snapshotLocked(accountID)
	f.mu.Unlock()

	st, err := f.openAndPrepare(ctx, accountID)
	if err != nil {
		if priorCloseErr != nil {
			err = fmt.Errorf("%w (an earlier close of this store failed: %v)", err, priorCloseErr)
		}
		// Mark it as an open failure, so a caller that reaches it through a
		// handle — a reopen after the cap or a CloseAccount closed the store —
		// can tell it apart and keep its detail (paths) server-side.
		err = fmt.Errorf("%w: %w", repositories.ErrAccountStoreOpen, err)
	}

	f.mu.Lock()
	var orphan repositories.KnowledgeGraphStore
	if err == nil && (f.open[accountID] != e || f.snapshotLocked(accountID) != before) {
		// Truncated, dropped or shut down while it opened: never publish it.
		orphan, err = st, errAccountStoreClosed
	}
	if err != nil {
		e.openErr = err
		if f.open[accountID] == e {
			delete(f.open, accountID)
		}
		f.settleLocked(e)
		f.mu.Unlock()
		if orphan != nil {
			if closeErr := closeStore(orphan); closeErr != nil {
				f.logger.Error(ctx, "knowledge graph: could not close an account store opened during a shutdown or drop",
					"accountID", accountID, "error", closeErr)
			}
		}
		return nil, leaseSnapshot{}, err
	}
	e.store = st
	e.state = entryOpen
	e.elem = f.lru.PushFront(e)
	e.leases.Add(1)
	f.settleLocked(e)
	victims := f.evictLocked()
	snap := f.snapshotLocked(accountID)
	f.mu.Unlock()
	f.closeEvicted(victims)
	return e, snap, nil
}

// snapshotLocked reads the staleness counters for accountID. Caller holds f.mu.
func (f *perAccountStores) snapshotLocked(accountID string) leaseSnapshot {
	return leaseSnapshot{generation: f.generation, drop: f.drops[accountID]}
}

// awaitSettledLocked waits, with f.mu released, for an opening or closing
// entry to settle, or for ctx to end. It returns with f.mu held.
func (f *perAccountStores) awaitSettledLocked(ctx context.Context, e *accountEntry) error {
	settled := e.settled
	f.mu.Unlock()
	defer f.mu.Lock()
	select {
	case <-settled:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// settleLocked wakes everyone waiting on an opening or closing entry. Caller
// holds f.mu.
func (f *perAccountStores) settleLocked(e *accountEntry) {
	if e.settled != nil {
		close(e.settled)
		e.settled = nil
	}
}

// forgetLocked takes an open entry out of the map and the LRU without closing
// its store. Caller holds f.mu.
func (f *perAccountStores) forgetLocked(e *accountEntry) {
	if f.open[e.id] == e {
		delete(f.open, e.id)
	}
	if e.elem != nil {
		f.lru.Remove(e.elem)
		e.elem = nil
	}
}

// startClosingLocked moves an open entry to the closing state, out of the LRU,
// so its store can be closed with f.mu released. Caller holds f.mu.
func (f *perAccountStores) startClosingLocked(e *accountEntry) {
	if e.elem != nil {
		f.lru.Remove(e.elem)
		e.elem = nil
	}
	e.state = entryClosing
	e.settled = make(chan struct{})
}

// finishClosingLocked settles a closing entry: gone on success; back in the
// map, still serving and skipped by the cap, when the close failed (its lock
// may still be held, so forgetting it would strand the account). Caller holds
// f.mu.
func (f *perAccountStores) finishClosingLocked(e *accountEntry, closeErr error) {
	if closeErr == nil {
		if f.open[e.id] == e {
			delete(f.open, e.id)
		}
	} else if f.open[e.id] == e {
		e.state = entryOpen
		e.closeErr = closeErr
		e.elem = f.lru.PushBack(e)
	}
	f.settleLocked(e)
}

// openAndPrepare opens accountID's store and brings it to the current version.
// It runs with f.mu released. Migrations run on a context the request's
// cancellation and deadline do not reach, bounded by f.migrationTimeout, so a
// short request cannot cut a migration off part-way and leave the account to
// restart it on every request.
func (f *perAccountStores) openAndPrepare(
	ctx context.Context, accountID string,
) (repositories.KnowledgeGraphStore, error) {
	dir, err := f.accountDir(accountID)
	if err != nil {
		return nil, err
	}
	st, err := f.openStore(dir, f.logger)
	if err != nil {
		return nil, fmt.Errorf("knowledge graph: open account store %q: %w", accountID, err)
	}
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), f.migrationTimeout)
	defer cancel()
	if err := f.prepare(mctx, accountID, dir, st); err != nil {
		// Never serve a store that is not at a known, current version.
		if closeErr := closeStore(st); closeErr != nil {
			f.logger.Error(ctx, "knowledge graph: could not close an account store after a failed open",
				"accountID", accountID, "error", closeErr)
		}
		return nil, err
	}
	return st, nil
}

// prepare writes the store's marker and brings the store to the current
// version. It runs with f.mu released, on the migration context.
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
		// No marker: a brand-new store, or one from before markers. A new
		// store is empty and has nothing to migrate, so it is stamped at the
		// current version directly; one holding data from before markers
		// migrates from version 0 like any older store.
		empty, emptyErr := st.IsEmpty(ctx)
		if emptyErr != nil {
			return fmt.Errorf("knowledge graph: account store %q: tell a new store from an old one: %w", accountID, emptyErr)
		}
		if empty {
			if err := writeMarkerVersion(markerPath, target); err != nil {
				return fmt.Errorf("knowledge graph: write account store marker %q: %w", accountID, err)
			}
			return nil
		}
		// Mark it ours at version 0 first, so it stays reapable even if a
		// migration below fails.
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
// With no cap, release takes no lock.
func (f *perAccountStores) acquire(
	ctx context.Context, h *accountHandle,
) (repositories.KnowledgeGraphStore, func(), error) {
	e, _, err := f.lease(ctx, h.id, h.staleLocked)
	if err != nil {
		return nil, nil, err
	}
	var once sync.Once
	return e.store, func() {
		once.Do(func() { f.releaseLease(e) })
	}, nil
}

// releaseLease drops one lease on e and, with a cap, closes the idle stores
// that are over it. Every lease that lease hands out is dropped here — the
// temporary one ForAccount takes as much as an operation's — because a lease
// dropped without this check can leave idle stores over the cap that no later
// call notices. With no cap it takes no lock.
func (f *perAccountStores) releaseLease(e *accountEntry) {
	e.leases.Add(-1)
	if f.maxOpen <= 0 {
		return
	}
	f.mu.Lock()
	victims := f.evictLocked()
	f.mu.Unlock()
	f.closeEvicted(victims)
}

// evictLocked picks the least recently used stores with no lease until no more
// than maxOpen are open, or none is left to pick, and moves them to the
// closing state. The caller closes them with closeEvicted once f.mu is
// released. A store whose close failed before is skipped. Caller holds f.mu.
func (f *perAccountStores) evictLocked() []*accountEntry {
	if f.maxOpen <= 0 {
		return nil
	}
	var victims []*accountEntry
	for el := f.lru.Back(); el != nil && f.lru.Len() > f.maxOpen; {
		prev := el.Prev()
		if e, _ := el.Value.(*accountEntry); e != nil && e.leases.Load() == 0 && e.closeErr == nil {
			f.startClosingLocked(e)
			victims = append(victims, e)
		}
		el = prev
	}
	return victims
}

// closeEvicted closes the stores evictLocked picked, with f.mu released, and
// logs each one. A store whose close fails is kept (finishClosingLocked).
func (f *perAccountStores) closeEvicted(victims []*accountEntry) {
	for _, e := range victims {
		err := closeStore(e.store)
		f.mu.Lock()
		f.finishClosingLocked(e, err)
		open := f.lru.Len()
		f.mu.Unlock()
		if err != nil {
			f.logger.Error(context.Background(),
				"knowledge graph: could not close an idle account store; it stays open and the cap no longer closes it",
				"accountID", e.id, "open", open, "error", err)
			continue
		}
		f.logger.Info(context.Background(), "knowledge graph: closed an idle account store to stay under the cap",
			"accountID", e.id, "open", open, "maxOpen", f.maxOpen)
	}
}

// closeStore closes an account store.
func closeStore(st repositories.KnowledgeGraphStore) error {
	closer, ok := st.(io.Closer)
	if !ok {
		// Every account store is an embedded *EmbeddedStore (an io.Closer);
		// a non-closer would strand its directory lock and break the next
		// restart, so surface it rather than dropping it silently.
		return errors.New("knowledge graph: account store is not closable, its lock may be stranded")
	}
	return closer.Close()
}

// closeEntryLocked forgets an open store and closes it, with f.mu HELD. Only
// Truncate, DropAccount and Close use it: they are rare, and must not let
// anything reopen the store mid-way. Caller holds f.mu.
func (f *perAccountStores) closeEntryLocked(e *accountEntry) error {
	f.forgetLocked(e)
	if e.store == nil {
		return nil
	}
	return closeStore(e.store)
}

// CloseAccount closes one account's store so its directory is consistent on
// disk, and holds it closed until the caller calls release: meanwhile every
// operation on the account fails with ErrAccountStoreHeld and nothing reopens
// the store, so the directory can be copied or removed. It refuses a store an
// operation holds a lease on (ErrAccountStoreInUse) and a store already held
// (ErrAccountStoreHeld), and waits for an open or close in progress. A store
// that is not open is held all the same. See repositories.AccountStoreCloser.
func (f *perAccountStores) CloseAccount(ctx context.Context, accountID string) (func(), error) {
	if _, err := f.accountDir(accountID); err != nil {
		return nil, err
	}
	f.mu.Lock()
	for {
		if _, held := f.held[accountID]; held {
			f.mu.Unlock()
			return nil, fmt.Errorf("%w: %q", repositories.ErrAccountStoreHeld, accountID)
		}
		e, ok := f.open[accountID]
		if !ok {
			f.held[accountID] = struct{}{}
			f.mu.Unlock()
			return f.releaseHold(accountID), nil
		}
		if e.state != entryOpen {
			if err := f.awaitSettledLocked(ctx, e); err != nil {
				f.mu.Unlock()
				return nil, err
			}
			continue
		}
		if n := e.leases.Load(); n > 0 {
			f.mu.Unlock()
			return nil, fmt.Errorf("%w: %q has %d operations in flight", repositories.ErrAccountStoreInUse, accountID, n)
		}
		// Hold first, so an operation arriving during the close is refused
		// rather than waiting to reopen the store.
		f.held[accountID] = struct{}{}
		f.startClosingLocked(e)
		f.mu.Unlock()

		err := closeStore(e.store)

		f.mu.Lock()
		f.finishClosingLocked(e, err)
		if err != nil {
			delete(f.held, accountID)
			f.mu.Unlock()
			return nil, fmt.Errorf("knowledge graph: close account store %q: %w", accountID, err)
		}
		f.mu.Unlock()
		return f.releaseHold(accountID), nil
	}
}

// releaseHold returns the release func of a CloseAccount hold. Calling it more
// than once releases once.
func (f *perAccountStores) releaseHold(accountID string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			f.mu.Lock()
			delete(f.held, accountID)
			f.mu.Unlock()
		})
	}
}

// awaitAllSettledLocked waits until no entry that match selects is opening or
// closing. It returns with f.mu held and no such entry in flight.
func (f *perAccountStores) awaitAllSettledLocked(match func(id string) bool) {
	for {
		var busy *accountEntry
		for id, e := range f.open {
			if e.state != entryOpen && match(id) {
				busy = e
				break
			}
		}
		if busy == nil {
			return
		}
		// Background: Truncate and DropAccount must not leave a store half
		// opened in a directory they are about to remove.
		_ = f.awaitSettledLocked(context.Background(), busy) // never errors: its ctx never ends
	}
}

// Truncate closes every open account store and removes each account's graph
// directory, so a checkpoint-reset replay reopens each store empty and
// re-projects its account's events. The base directory itself is left in place.
func (f *perAccountStores) Truncate(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.awaitAllSettledLocked(func(string) bool { return true })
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

// TruncateAccounts clears the stores of the accounts shouldClear answers true for,
// as Truncate clears every one: each is closed if open, its directory removed
// when it carries the marker, and a handle taken before stays closed. The
// other accounts' stores are not touched: they stay open, on disk, and
// served. See repositories.AccountTruncater.
//
// shouldClear is asked once for each account with an open store or a marked
// directory, with f.mu released, and before anything is removed, so an error
// removes nothing.
func (f *perAccountStores) TruncateAccounts(
	ctx context.Context, shouldClear func(ctx context.Context, accountID string) (bool, error),
) error {
	ids, err := f.storeAccounts()
	if err != nil {
		return err
	}
	chosen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		yes, err := shouldClear(ctx, id)
		if err != nil {
			return fmt.Errorf("knowledge graph: decide whether to clear account graph %q: %w", id, err)
		}
		if yes {
			chosen[id] = struct{}{}
		}
	}
	if len(chosen) == 0 {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.awaitAllSettledLocked(func(id string) bool { _, ok := chosen[id]; return ok })
	for id := range chosen {
		f.drops[id]++
		if e, ok := f.open[id]; ok {
			// Best-effort, as Truncate: removing the directory drops the lock.
			_ = f.closeEntryLocked(e)
		}
		dir := filepath.Join(f.base, id)
		if !isAccountStoreDir(dir) {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("knowledge graph: remove account graph %q: %w", id, err)
		}
	}
	return nil
}

// storeAccounts lists the accounts that have a store: an open one, or a
// directory under the base that carries the marker.
func (f *perAccountStores) storeAccounts() ([]string, error) {
	seen := map[string]struct{}{}
	f.mu.Lock()
	for id := range f.open {
		seen[id] = struct{}{}
	}
	f.mu.Unlock()
	entries, err := os.ReadDir(f.base)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("knowledge graph: read per-account base: %w", err)
	}
	for _, e := range entries {
		if e.IsDir() && isSafeAccountID(e.Name()) && isAccountStoreDir(filepath.Join(f.base, e.Name())) {
			seen[e.Name()] = struct{}{}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

// DropAccount closes the account's store if it is open and removes its
// directory. The subjects are ignored: in per-account mode the whole store is
// the account's, so there is nothing to pick out of it. Only a directory
// carrying the marker this factory writes is removed — the same rule Truncate
// applies — so a base pointed at an operator's directory cannot lose it to an
// erasure. A directory that is not there is not an error, which is what a
// re-run after a failed deletion needs. A handle taken before the drop stays
// closed, so it cannot re-create the erased store. A CloseAccount hold does not
// stop a drop, and stays in force until its holder releases it.
func (f *perAccountStores) DropAccount(_ context.Context, accountID string, _ []string) error {
	dir, err := f.accountDir(accountID)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.awaitAllSettledLocked(func(id string) bool { return id == accountID })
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
// store's own Close is a no-op after the first call. It does not wait for an
// open in progress: that open sees the shutdown when it finishes and closes
// its own store instead of serving it.
func (f *perAccountStores) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.generation++
	return f.closeAllLocked()
}

// closeAllLocked closes every open store and empties the map. An entry being
// opened or closed elsewhere is only forgotten: its opener sees it is gone and
// closes the store itself, and its closer is already closing it. Caller holds
// f.mu. It closes all stores even if one errors, returning the first error.
func (f *perAccountStores) closeAllLocked() error {
	var firstErr error
	for id, e := range f.open {
		if e.state != entryOpen {
			delete(f.open, id)
			continue
		}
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
// (no version line for 0). It writes a temp file, syncs it to disk, then
// renames it over the marker, so a crash or power loss leaves either the old
// marker or the complete new one — never a torn or empty one, which would
// read as version 0 (or as no marker, so a store that can no longer be
// reaped). The directory entry is not synced: a power loss straight after the
// rename can bring the OLD marker back, which only means the migrations since
// it run again, as they must be able to.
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
	if err := tmp.Sync(); err != nil {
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
