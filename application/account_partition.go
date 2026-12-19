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
package application

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.uber.org/fx"

	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/graph"
	"github.com/wepala/weos/v3/internal/config"
)

// AccountPartition answers the one question a cell of a partitioned instance
// asks everywhere it needs a partition (CELL_ID; docs: shared-instance cells,
// decision 2B): is this account on my cell? The knowledge-graph projector, the
// background jobs and the request guard all ask it. It is a Strategy: an
// instance with no CELL_ID gets the all-accounts strategy and sees no change;
// a cell gets the recorded-cell strategy over the account -> cell record.
type AccountPartition interface {
	// Cell is this process's cell id; "" when the instance is not
	// partitioned.
	Cell() string
	// Holds says whether the account is on this cell. The empty account, the
	// instance's own local account and the instance's records
	// (InstanceAccountID) are on every cell.
	Holds(ctx context.Context, accountID string) (bool, error)
}

// ProvideAccountPartition picks the strategy from CELL_ID. A cell whose
// knowledge graph is a single store, or whose ACCOUNT_MODE is not shared, is
// refused (config.ValidateCell), so every process that would run as a cell, a
// server or a worker, fails to start rather than project, or read, every
// account, or write for an instance's one account with no check of the cell.
//
// A cell also refuses to start while its account fence is not armed
// (config.ErrCellFenceNotArmed): records with no account remain, so a read is
// not fenced by account. The fence counts them when the application starts,
// so the check is a start hook, appended after the fence's own (the fence is
// built first, as this provider's dependency). With no lifecycle (a caller
// that builds the partition by hand) it is checked here and now.
func ProvideAccountPartition(
	cfg config.Config, cells repositories.AccountCells, fence *AccountFence, lc fx.Lifecycle,
) (AccountPartition, error) {
	if cfg.CellID == "" {
		return allAccounts{}, nil
	}
	if err := cfg.ValidateCell(); err != nil {
		return nil, err
	}
	if mode := fence.Mode(); mode != config.AccountModeShared {
		return nil, fmt.Errorf("%w (CELL_ID=%s, ACCOUNT_MODE=%s)", config.ErrCellNeedsSharedAccountMode, cfg.CellID, mode)
	}
	refuseUnarmed := func() error {
		if !fence.Armed() {
			return fmt.Errorf("%w (cell %s, ACCOUNT_MODE=%s)", config.ErrCellFenceNotArmed, cfg.CellID, fence.Mode())
		}
		return nil
	}
	if lc == nil {
		if err := refuseUnarmed(); err != nil {
			return nil, err
		}
	} else {
		lc.Append(fx.Hook{OnStart: func(context.Context) error { return refuseUnarmed() }})
	}
	return NewRecordedCellPartition(cfg.CellID, cells, partitionCacheTTL), nil
}

// partitionCacheTTL bounds how long a cell trusts what the record said about
// one account. A move changes the record; within this the old cell may still
// answer the account once more, which the move's hold covers. Only the request
// path reads through the cache: the graph projector reads the record each time
// (recordedCell.HoldsNow).
const partitionCacheTTL = 2 * time.Second

// allAccounts is the strategy of an instance with no partition.
type allAccounts struct{}

func (allAccounts) Cell() string                                { return "" }
func (allAccounts) Holds(context.Context, string) (bool, error) { return true, nil }

// recordedCell is the strategy of a cell: an account is on it when the
// account -> cell record names it, read through a short cache.
type recordedCell struct {
	cell  string
	cells repositories.AccountCells
	ttl   time.Duration
	now   func() time.Time

	mu    sync.Mutex
	cache map[string]partitionEntry
}

type partitionEntry struct {
	holds bool
	until time.Time
}

// NewRecordedCellPartition is the strategy of the cell named cell.
func NewRecordedCellPartition(cell string, cells repositories.AccountCells, ttl time.Duration) AccountPartition {
	return &recordedCell{cell: cell, cells: cells, ttl: ttl, now: time.Now, cache: map[string]partitionEntry{}}
}

func (r *recordedCell) Cell() string { return r.cell }

func (r *recordedCell) Holds(ctx context.Context, accountID string) (bool, error) {
	if onEveryCell(accountID) {
		return true, nil
	}
	now := r.now()
	r.mu.Lock()
	if e, ok := r.cache[accountID]; ok && now.Before(e.until) {
		r.mu.Unlock()
		return e.holds, nil
	}
	r.mu.Unlock()
	holds, err := r.read(ctx, accountID)
	if err != nil {
		return false, err
	}
	if r.ttl > 0 {
		r.mu.Lock()
		r.cache[accountID] = partitionEntry{holds: holds, until: now.Add(r.ttl)}
		r.mu.Unlock()
	}
	return holds, nil
}

// HoldsNow is Holds read from the record every time, never from the cache.
// The graph projector asks it: a projector that skips an event moves its
// checkpoint past it, and nothing replays the event later. An answer cached
// before a move ("not on this cell") would make the new cell skip the
// account's events for the rest of the cache's life, and lose them from its
// graph. A request refused on a stale answer is only sent again, so the
// request path keeps the cache.
func (r *recordedCell) HoldsNow(ctx context.Context, accountID string) (bool, error) {
	if onEveryCell(accountID) {
		return true, nil
	}
	return r.read(ctx, accountID)
}

// read asks the account -> cell record whether it names this cell.
func (r *recordedCell) read(ctx context.Context, accountID string) (bool, error) {
	cell, found, err := r.cells.CellOf(ctx, accountID)
	if err != nil {
		return false, err
	}
	return found && cell == r.cell, nil
}

// holdsNow asks partition whether it holds the account now, past any cache,
// when the partition can tell (recordedCell.HoldsNow), and its Holds
// otherwise.
func holdsNow(ctx context.Context, partition AccountPartition, accountID string) (bool, error) {
	if p, ok := partition.(interface {
		HoldsNow(ctx context.Context, accountID string) (bool, error)
	}); ok {
		return p.HoldsNow(ctx, accountID)
	}
	return partition.Holds(ctx, accountID)
}

// onEveryCell says whether accountID names no account that a cell record
// could hold: the empty account, the instance's own local account, and the
// owner of the records that belong to the instance (InstanceAccountID). The
// account -> cell record never names these, and every cell serves and
// projects them, so they are never treated as another cell's.
func onEveryCell(accountID string) bool {
	return accountID == "" || accountID == LocalAccountID || accountID == InstanceAccountID
}

// Forget drops what the cache holds for the account, so the next question
// reads the record (a move on this process calls it).
func (r *recordedCell) Forget(accountID string) {
	r.mu.Lock()
	delete(r.cache, accountID)
	r.mu.Unlock()
}

// OxigraphGroupName is the knowledge-graph subscriber's name: "oxigraph",
// and "oxigraph@<cell>" on a cell, so every cell keeps its own place in the
// history (decision 3B) instead of splitting one stream between them.
func OxigraphGroupName(cell string) string {
	if cell == "" {
		return "oxigraph"
	}
	return "oxigraph@" + cell
}

// partitionedStores is the graph as a cell's projector sees it: an account
// the cell does not hold gets a store that keeps nothing, so the cell builds
// only its own accounts' graphs and never opens a store in a foreign
// account's name (decision 3B, QA4/QA5).
type partitionedStores struct {
	repositories.KnowledgeGraphStores
	partition AccountPartition
}

// partitionStores wraps stores for a cell; with no partition it is stores.
func partitionStores(stores repositories.KnowledgeGraphStores, partition AccountPartition) repositories.KnowledgeGraphStores {
	if partition == nil || partition.Cell() == "" {
		return stores
	}
	return partitionedStores{KnowledgeGraphStores: stores, partition: partition}
}

// ForAccount answers a store that keeps nothing for an account this cell does
// not hold. A cell always has per-account stores or none (config.ValidateCell
// refuses a single store), so with no per-account stores there is nothing to
// partition and the call passes through.
//
// It reads the record, not the partition's cache (holdsNow): an event this
// store skips is never projected again, so an account that moved here a moment
// ago must not be read as another cell's.
func (s partitionedStores) ForAccount(ctx context.Context, accountID string) (repositories.KnowledgeGraphStore, error) {
	if s.PerAccount() {
		holds, err := holdsNow(ctx, s.partition, accountID)
		if err != nil {
			return nil, err
		}
		if !holds {
			return graph.NewNopStore(), nil
		}
	}
	return s.KnowledgeGraphStores.ForAccount(ctx, accountID)
}

// ErrCellTruncateUnsupported refuses a cell's graph rebuild (checkpoint reset
// oxigraph@<cell> --truncate) over per-account stores that cannot clear only
// some accounts: clearing every one would remove the graphs this cell does not
// hold, such as a copy made ahead of a move.
var ErrCellTruncateUnsupported = errors.New(
	"the per-account graph stores cannot clear only this cell's accounts, so a cell does not truncate them")

// Truncate clears, for a checkpoint-reset rebuild of this cell's graph, only
// the stores of the accounts this cell holds now, and the stores on every
// cell (the local account's and the instance's, onEveryCell). The graph of an
// account another cell holds stays on disk: it may be a copy made ahead of a
// move (weos account move-cell), and the rebuild would not re-create it,
// because the replay skips that account's events here.
//
// It reads the record, not the partition's cache (holdsNow), for the reason
// ForAccount does. With no per-account stores there is nothing to partition
// and the call passes through.
func (s partitionedStores) Truncate(ctx context.Context) error {
	if !s.PerAccount() {
		return s.KnowledgeGraphStores.Truncate(ctx)
	}
	t, ok := s.KnowledgeGraphStores.(repositories.AccountTruncater)
	if !ok {
		return fmt.Errorf("%w (cell %s)", ErrCellTruncateUnsupported, s.partition.Cell())
	}
	return t.TruncateAccounts(ctx, func(ctx context.Context, accountID string) (bool, error) {
		return holdsNow(ctx, s.partition, accountID)
	})
}

// ErrAccountOnAnotherCell is an operator command's refusal of an account the
// account -> cell record puts on another cell.
var ErrAccountOnAnotherCell = errors.New("the account is held by another cell")

// ErrAccountHasNoCell is an operator command's refusal, on a cell, of an
// account the account -> cell record does not hold at all.
var ErrAccountHasNoCell = errors.New("the account has no cell yet")

// RefuseOperatorAccountOffCell is the cell check of an operator command (a
// CLI, not a request) that acts for one account: the stdio MCP server's
// session account, an erasure, a maintenance repair. On a cell it refuses an
// account another cell holds (ErrAccountOnAnotherCell), and an account with no
// cell record (ErrAccountHasNoCell): a command is not a sign-in, so it never
// chooses the account's cell, and the operator records it first with
// "weos account seed-cell" or "weos account move-cell". The errors name the
// account and the cell, so the operator knows where to run the command.
//
// It reads the record, not the partition's cache: a command acts once, and an
// answer cached before a move would let it act for an account that left.
//
// With no partition, an instance with no CELL_ID, or an account that is on
// every cell (onEveryCell), it refuses nothing.
func RefuseOperatorAccountOffCell(ctx context.Context, partition AccountPartition, accountID string) error {
	if partition == nil || partition.Cell() == "" || onEveryCell(accountID) {
		return nil
	}
	r, ok := partition.(*recordedCell)
	if !ok {
		held, err := holdsNow(ctx, partition, accountID)
		if err != nil {
			return fmt.Errorf("read which cell holds account %s: %w", accountID, err)
		}
		if !held {
			return fmt.Errorf("%w: account %s is not held by this cell (%s); run the command on the cell that holds it",
				ErrAccountOnAnotherCell, accountID, partition.Cell())
		}
		return nil
	}
	cell, found, err := r.cells.CellOf(ctx, accountID)
	if err != nil {
		return fmt.Errorf("read which cell holds account %s: %w", accountID, err)
	}
	if !found {
		return fmt.Errorf("%w: account %s is recorded on no cell, so this cell (%s) does not act for it; "+
			"record it first with \"weos account seed-cell <cell-id>\" or \"weos account move-cell %s <cell-id>\", "+
			"then run the command on that cell", ErrAccountHasNoCell, accountID, r.cell, accountID)
	}
	if cell != r.cell {
		return fmt.Errorf("%w: account %s is held by cell %s, not by this cell (%s); run the command on cell %s",
			ErrAccountOnAnotherCell, accountID, cell, r.cell, cell)
	}
	return nil
}
