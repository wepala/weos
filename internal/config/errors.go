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

	// ErrInvalidAccountImpersonation is returned when AccountImpersonation has
	// an invalid value.
	ErrInvalidAccountImpersonation = errors.New("invalid ACCOUNT_IMPERSONATION, must be one of: on, off")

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

	// ErrCellNeedsSharedAccountMode is returned when CELL_ID is set with any
	// ACCOUNT_MODE other than shared. A cell holds many accounts by
	// definition. With the account fence off (ACCOUNT_MODE off or unset) a
	// read is filtered by creator and grants, not by account, so a person who
	// belongs to accounts on two cells could read the other cell's records
	// here. ACCOUNT_MODE=single is for an instance with one account: a
	// command-line write with no account is stored under that account, with
	// no check of the cell.
	ErrCellNeedsSharedAccountMode = errors.New("CELL_ID needs ACCOUNT_MODE=shared: a cell holds many accounts, " +
		"so a cell must run ACCOUNT_MODE=shared (with ACCOUNT_MODE off, reads are not fenced by account; with " +
		"ACCOUNT_MODE=single, a write with no account is stored under the instance's one account, with no check " +
		"of the cell)")

	// ErrCellFenceNotArmed is returned when a cell (CELL_ID) starts with an
	// account fence (ACCOUNT_MODE) that is not armed: records that name no
	// account remain, or they could not be counted, so reads are not fenced
	// by account yet.
	ErrCellFenceNotArmed = errors.New("CELL_ID needs an armed account fence: ACCOUNT_MODE is on, but records " +
		"with no account remain (or could not be counted), so reads are not fenced by account; give them an owner " +
		"with `weos maintenance assign-owner` (run it without CELL_ID), then start the cell again")

	// ErrCellNeedsSigningKey is returned when a cell (CELL_ID) with sign-in
	// runs with JWT_SIGNING_KEY unset or "auto". Each cell would then make its
	// own key at start, so a valid access token would be refused 401 on any
	// other cell, before that cell could answer 421 for the account, and every
	// token would stop working when its account moves to another cell.
	ErrCellNeedsSigningKey = errors.New("CELL_ID with sign-in needs JWT_SIGNING_KEY set to a PEM-encoded RSA " +
		"private key, the same key on every cell (unset or \"auto\" makes each cell sign with its own key, so a " +
		"token from one cell is refused on another)")

	// ErrInvalidLogLevel is returned when LogLevel has an invalid value.
	ErrInvalidLogLevel = errors.New("invalid log level, must be one of: debug, info, warn, error")
)
