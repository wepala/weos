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

package config

import "errors"

var (
	// ErrMissingDatabaseDSN is returned when DatabaseDSN is not set.
	ErrMissingDatabaseDSN = errors.New("database DSN is required")

	// ErrInvalidAccountMode is returned when AccountMode has an invalid value.
	ErrInvalidAccountMode = errors.New("invalid ACCOUNT_MODE, must be one of: off, single, shared")

	// ErrInvalidAccountVisibility is returned when AccountVisibility has an
	// invalid value.
	ErrInvalidAccountVisibility = errors.New("invalid ACCOUNT_VISIBILITY, must be one of: member, account")

	// ErrInstanceAdminAccountRequired is returned when ACCOUNT_MODE=shared
	// runs with sign-in on and INSTANCE_ADMIN_ACCOUNT unset (wm-fhaf6h).
	ErrInstanceAdminAccountRequired = errors.New("ACCOUNT_MODE=shared with sign-in needs INSTANCE_ADMIN_ACCOUNT: " +
		"set it to the id of the account whose owners and admins run the instance")

	// ErrCellNeedsPerAccountGraph is returned when CELL_ID is set with a
	// single-store knowledge graph (OXIGRAPH_STORE_PATH or OXIGRAPH_URL and no
	// OXIGRAPH_ACCOUNT_STORE_PATH). A cell projects only its own accounts, and
	// it can tell them apart only in per-account stores: a single store has no
	// account to check, so every cell would project every account into it.
	ErrCellNeedsPerAccountGraph = errors.New("CELL_ID needs the per-account knowledge graph: " +
		"set OXIGRAPH_ACCOUNT_STORE_PATH, or unset OXIGRAPH_STORE_PATH and OXIGRAPH_URL " +
		"(a single-store graph cannot be partitioned between cells)")

	// ErrInvalidLogLevel is returned when LogLevel has an invalid value.
	ErrInvalidLogLevel = errors.New("invalid log level, must be one of: debug, info, warn, error")
)
