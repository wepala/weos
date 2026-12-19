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
	"fmt"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
)

// SignInCell is the cell check of a sign-in (CELL_ID): the account a sign-in
// resolved is on this cell when the account -> cell record names this cell,
// and an account with no record at all is recorded here first, so the first
// cell it signs in on takes it (the repair; it logs one warning). A sign-in
// never moves an account another cell holds: that account is not on this
// cell, and the sign-in is refused with 421 before it creates anything.
//
// It answers the same two questions as AccountPartition (Cell and Holds), so
// a handler asks it through the same check. With no CELL_ID every account is
// on the cell and nothing is recorded.
type SignInCell struct {
	partition AccountPartition
	cells     repositories.AccountCells
	logger    entities.Logger
}

// ProvideSignInCell builds the sign-in check over the partition and the
// account -> cell record.
func ProvideSignInCell(partition AccountPartition, cells repositories.AccountCells, logger entities.Logger) *SignInCell {
	return &SignInCell{partition: partition, cells: cells, logger: logger}
}

// Cell is the partition's cell; "" when the instance is not partitioned.
func (s *SignInCell) Cell() string {
	if s == nil || s.partition == nil {
		return ""
	}
	return s.partition.Cell()
}

// Holds records an account that has no cell on this one, then says whether
// this cell holds the account.
func (s *SignInCell) Holds(ctx context.Context, accountID string) (bool, error) {
	cell := s.Cell()
	if cell == "" {
		return true, nil
	}
	held, err := s.partition.Holds(ctx, accountID)
	if err != nil || held {
		return held, err
	}
	recordedOn, found, err := s.cells.CellOf(ctx, accountID)
	if err != nil {
		return false, err
	}
	if found {
		return recordedOn == cell, nil
	}
	wrote, err := s.cells.Record(ctx, accountID, cell)
	if err != nil {
		return false, fmt.Errorf("record the account on this cell: %w", err)
	}
	if !wrote {
		// Another sign-in recorded it first, here or on another cell.
		recordedOn, _, err = s.cells.CellOf(ctx, accountID)
		return err == nil && recordedOn == cell, err
	}
	if s.logger != nil {
		s.logger.Warn(ctx, "the account had no cell record; this cell recorded it at sign-in",
			"account_id", accountID, "cell_id", cell)
	}
	if f, ok := s.partition.(interface{ Forget(accountID string) }); ok {
		f.Forget(accountID)
	}
	return true, nil
}

// HoldsWithoutRecording is Holds without the repair: it never writes. An
// account another cell holds is not on this cell; an account this cell holds
// is, and so is an account with no record at all, which a sign-in that
// succeeds may still record here. A handler asks it before it has validated
// the credential, so a refusal can come before anything is spent, and asks
// Holds once the credential is valid: a credential that is refused (expired,
// revoked, or for a person no longer in the account) never chooses an
// account's cell.
func (s *SignInCell) HoldsWithoutRecording(ctx context.Context, accountID string) (bool, error) {
	cell := s.Cell()
	if cell == "" {
		return true, nil
	}
	held, err := s.partition.Holds(ctx, accountID)
	if err != nil || held {
		return held, err
	}
	recordedOn, found, err := s.cells.CellOf(ctx, accountID)
	if err != nil {
		return false, err
	}
	return !found || recordedOn == cell, nil
}
