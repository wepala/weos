package repositories

import (
	"context"
	"errors"
)

// ErrAccountStoreInUse is returned by AccountStoreCloser.CloseAccount when an
// operation still holds a lease on the account's store. Nothing is closed;
// the caller retries once the in-flight work is done.
var ErrAccountStoreInUse = errors.New("knowledge graph: account store is in use")

// AccountStoreCloser is the optional capability of a KnowledgeGraphStores to
// close ONE account's store on demand, so its directory is consistent on disk
// and can be copied (an export) or removed. A RocksDB directory is not
// consistent while it is open.
//
// It is a separate interface, not a method on KnowledgeGraphStores, so that
// adding it breaks no implementation outside core. Resolve it with a type
// assertion:
//
//	if c, ok := stores.(repositories.AccountStoreCloser); ok {
//		err = c.CloseAccount(ctx, accountID)
//	}
//
// In per-account mode CloseAccount closes the store when no lease holds it,
// and returns ErrAccountStoreInUse when one does; a store that is not open is
// not an error. The store reopens on its next use, so a caller that needs it
// to stay closed (while it copies the directory) must stop the writers first.
// In single-tenant mode there is no per-account store and CloseAccount does
// nothing.
type AccountStoreCloser interface {
	CloseAccount(ctx context.Context, accountID string) error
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
// Apply may be nil: such a migration only stamps the version, which is how a
// flavor declares a version that needs no data change.
type StoreMigration struct {
	To    int
	Apply func(ctx context.Context, store KnowledgeGraphStore) error
}
