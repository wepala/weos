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

// AccountFenceReader is what the account fence reads from the store: which
// accounts people can sign in to, which records name no account, and which
// tables can name one at all.
type AccountFenceReader interface {
	// AccountsWithMembers returns the ids of the accounts that have at least
	// one member, in id order. An account with no member cannot be signed in
	// to, so it does not count as an account the instance holds.
	AccountsWithMembers(ctx context.Context) ([]string, error)
	// CountOwnerless returns how many live resources name no account.
	CountOwnerless(ctx context.Context) (int, error)
	// FindOwnerless returns the live resources that name no account, whoever
	// created them, in type and then id order. limit bounds the result; zero
	// or less means no bound.
	FindOwnerless(ctx context.Context, limit int) ([]OwnerlessResource, error)
	// AccountTables returns every table of the store, in name order, with
	// whether it has an account column, how many of its rows name no
	// account, and how many name the instance as their owner.
	AccountTables(ctx context.Context, instanceAccountID string) ([]AccountTable, error)
}

// AccountTable is one table of the store, as the account fence sees it.
type AccountTable struct {
	Name string
	// HasAccount says the table has an account_id column, so a row can name
	// the account that owns it.
	HasAccount bool
	// Rows is how many rows the table holds.
	Rows int
	// Ownerless is how many rows have an empty account_id. Always 0 when the
	// table has no such column.
	Ownerless int
	// InstanceOwned is how many rows name the instance as their owner.
	InstanceOwned int
}
