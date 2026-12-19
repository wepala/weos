package repositories

import (
	"context"
	"errors"
)

// ErrAccountStoreInUse is returned by AccountStoreCloser.CloseAccount when an
// operation still holds a lease on the account's store. Nothing is closed;
// the caller retries once the in-flight work is done.
var ErrAccountStoreInUse = errors.New("knowledge graph: account store is in use")

// ErrAccountStoreHeld is returned by every operation on an account's store —
// and by ForAccount and a second CloseAccount — while a CloseAccount hold on
// that account is in force. The store is NOT reopened; the operation may be
// retried once the holder releases it.
var ErrAccountStoreHeld = errors.New("knowledge graph: account store is held closed")

// ErrAccountStoreOpen wraps a failure to open or migrate an account's store,
// whether on ForAccount or when a handle reopens a store the cap or a
// CloseAccount closed. The wrapped detail can name filesystem paths, so a
// caller that serves a remote client logs it and returns a generic error.
var ErrAccountStoreOpen = errors.New("knowledge graph: account store could not be opened")

// AccountStoreCloser is the optional capability of a KnowledgeGraphStores to
// close ONE account's store on demand and keep it closed, so its directory is
// consistent on disk and can be copied (an export) or removed. A RocksDB
// directory is not consistent while it is open.
//
// It is a separate interface, not a method on KnowledgeGraphStores, so that
// adding it breaks no implementation outside core. Resolve it with a type
// assertion:
//
//	c, ok := stores.(repositories.AccountStoreCloser)
//	if !ok { ... }
//	release, err := c.CloseAccount(ctx, accountID)
//	if err != nil { return err }
//	defer release()
//	// copy or remove the account's directory here
//
// In per-account mode CloseAccount closes the store when no lease holds it
// (ErrAccountStoreInUse when one does) and then HOLDS it closed: until the
// caller calls release, every operation on that account fails with
// ErrAccountStoreHeld instead of reopening the store, so nothing writes to the
// directory while the caller copies or removes it. A store that is not open is
// held the same way. release is safe to call more than once; after it, the
// store reopens on its next use. Other accounts are not affected.
//
// In single-tenant mode there is no per-account store: CloseAccount does
// nothing and release is a no-op.
type AccountStoreCloser interface {
	CloseAccount(ctx context.Context, accountID string) (release func(), err error)
}

// AccountTruncater is the optional capability of a per-account
// KnowledgeGraphStores to clear SOME account stores for a checkpoint-reset
// rebuild, where Truncate clears every one. A cell of a partitioned instance
// uses it: its store root can hold the graph of an account another cell holds
// (a copy made ahead of a move), and a rebuild of this cell's graph must not
// remove it.
//
// TruncateAccounts asks shouldClear about every account store it has, open or on
// disk, and removes the stores of the accounts shouldClear answers true for, as
// Truncate would. It asks every account before it removes anything, so an
// error from shouldClear removes nothing and is returned. A store it does not
// remove is not closed, and a handle to it keeps working. Resolve it with a
// type assertion, as AccountStoreCloser.
type AccountTruncater interface {
	TruncateAccounts(ctx context.Context, shouldClear func(ctx context.Context, accountID string) (bool, error)) error
}

// StoreMigration upgrades one per-account knowledge-graph store to version To.
// Flavors register them in the "graph_store_migrations" fx value group
// (application.AsGraphStoreMigration). The highest To registered is the
// current store version; with none registered it is 0 and nothing changes.
//
// When a per-account store is opened, every registered migration whose To is
// above the version recorded in the store's directory runs, in ascending To
// order, against that store; then the new version is recorded. A failure
// leaves the recorded version as it was, closes the store, and returns the
// error, so a store is never served half-migrated — the next use tries again.
// A migration must therefore be safe to run again after a partial run.
//
// A brand-new store — no marker and no data — runs no migration: it is
// stamped at the current version directly. A migration therefore changes
// data an older store already holds; anything every store needs from birth
// belongs in the code that writes it. A store from before versions existed
// (a marker with no version line, or data with no marker) still migrates.
//
// Migrations run on a context that the triggering request's cancellation and
// deadline do not reach, bounded by the resolver's own migration timeout, so
// a short request deadline cannot cut one off part-way.
//
// Apply must not call back into KnowledgeGraphStores (ForAccount,
// CloseAccount, DropAccount, Truncate, Close): it runs while its account's
// store is being opened, and a call for that account waits on the very open
// it is part of. Work only on the store Apply is given.
//
// Apply may be nil: such a migration only stamps the version, which is how a
// flavor declares a version that needs no data change.
type StoreMigration struct {
	To    int
	Apply func(ctx context.Context, store KnowledgeGraphStore) error
}
