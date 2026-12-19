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
package repositories

import "context"

// AccountCells is the account -> cell record of a partitioned instance
// (CELL_ID): which cell holds each account. One cell asks it one question
// everywhere it needs a partition — is this account on my cell? — through
// application.AccountPartition. An instance with no CELL_ID never reads it.
type AccountCells interface {
	// CellOf answers the cell recorded for the account; found is false when
	// no cell is recorded for it.
	CellOf(ctx context.Context, accountID string) (cellID string, found bool, err error)
	// Record records the account on the cell when no cell is recorded for it
	// yet, and reports whether it wrote. An account already recorded keeps
	// its cell: only Move changes it.
	Record(ctx context.Context, accountID, cellID string) (bool, error)
	// Move records the account on another cell, and reports the cell it was
	// on ("" when none was recorded).
	Move(ctx context.Context, accountID, cellID string) (from string, err error)
	// RecordUnrecorded records every account in accountIDs that has no cell
	// yet on cellID, and answers how many it recorded.
	RecordUnrecorded(ctx context.Context, accountIDs []string, cellID string) (int, error)
	// AccountsOn answers the accounts recorded on the cell, in id order.
	AccountsOn(ctx context.Context, cellID string) ([]string, error)
	// Accounts answers every account of the instance, in id order, from the
	// accounts table: with or without members, recorded on a cell or not.
	Accounts(ctx context.Context) ([]string, error)
}
