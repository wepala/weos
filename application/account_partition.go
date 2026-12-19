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
	"sync"
	"time"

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
	// Holds says whether the account is on this cell. The empty account and
	// the instance's own local account are on every cell.
	Holds(ctx context.Context, accountID string) (bool, error)
}

// ProvideAccountPartition picks the strategy from CELL_ID. A cell whose
// knowledge graph is a single store is refused (config.ValidateCell), so every
// process that would run as a cell, a server or a worker, fails to start
// rather than project every account.
func ProvideAccountPartition(cfg config.Config, cells repositories.AccountCells) (AccountPartition, error) {
	if cfg.CellID == "" {
		return allAccounts{}, nil
	}
	if err := cfg.ValidateCell(); err != nil {
		return nil, err
	}
	return NewRecordedCellPartition(cfg.CellID, cells, partitionCacheTTL), nil
}

// partitionCacheTTL bounds how long a cell trusts what the record said about
// one account. A move changes the record; within this the old cell may still
// answer the account once more, which the move's hold covers.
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
	if accountID == "" || accountID == LocalAccountID {
		return true, nil
	}
	now := r.now()
	r.mu.Lock()
	if e, ok := r.cache[accountID]; ok && now.Before(e.until) {
		r.mu.Unlock()
		return e.holds, nil
	}
	r.mu.Unlock()
	cell, found, err := r.cells.CellOf(ctx, accountID)
	if err != nil {
		return false, err
	}
	holds := found && cell == r.cell
	if r.ttl > 0 {
		r.mu.Lock()
		r.cache[accountID] = partitionEntry{holds: holds, until: now.Add(r.ttl)}
		r.mu.Unlock()
	}
	return holds, nil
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
func (s partitionedStores) ForAccount(ctx context.Context, accountID string) (repositories.KnowledgeGraphStore, error) {
	if s.PerAccount() {
		holds, err := s.partition.Holds(ctx, accountID)
		if err != nil {
			return nil, err
		}
		if !holds {
			return graph.NewNopStore(), nil
		}
	}
	return s.KnowledgeGraphStores.ForAccount(ctx, accountID)
}
