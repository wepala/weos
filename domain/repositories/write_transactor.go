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

// WriteTransactor runs a group of writes in one transaction of the store that
// holds both the event log and the read models.
//
// It is the port behind the resource service's batch scope
// (application.ResourceBatchWriter): the service asks it for one transaction
// per chunk of writes, and every event append and every projection write made
// under the context it hands out joins that transaction.
//
// An implementation must be built on the same store connection as the event
// store and the repositories it is used with. One that is not gives no
// atomicity: writes that do not join its transaction commit on their own.
type WriteTransactor interface {
	// Available reports whether this store can run a group of writes in one
	// transaction while the group still reads through the store's ordinary
	// handle. A store that cannot — an in-memory SQLite database, or a SQLite
	// file that is not in WAL mode, where such a read would wait for the
	// group's own write lock; or a connection pool that allows one
	// connection, where it would wait for the connection the group holds —
	// answers false, and the caller writes one by one instead.
	//
	// The answer can change while the store is open: ask before each group of
	// writes, and do not keep it.
	Available() bool

	// InTransaction begins one transaction, calls fn with a context that
	// carries it, and commits when fn returns nil. When fn returns an error
	// or panics, the transaction is rolled back and the error is returned (a
	// panic is re-raised). Writes made under txCtx by the event store and by
	// the repositories join the transaction; reads do not, so they do not see
	// what fn has written. txCtx must not be used once InTransaction returns,
	// and fn must use it from one goroutine at a time.
	//
	// A ctx that already carries a transaction is refused: a group of writes
	// does not nest.
	InTransaction(ctx context.Context, fn func(txCtx context.Context) error) error
}

// WriteGroupLimiter is an OPTIONAL capability of a WriteTransactor: a store
// that should not hold more than a certain number of writes in one group.
// The resource service's batch scope keeps its chunks at or below the limit,
// whatever chunk size the caller asked for.
type WriteGroupLimiter interface {
	// MaxGroupWrites is the most writes one group should hold on this store,
	// or 0 when the store sets no limit of its own.
	MaxGroupWrites() int
}
