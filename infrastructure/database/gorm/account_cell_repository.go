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
package gorm

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/models"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// AccountCellRepository implements repositories.AccountCells over the
// account_cells table.
type AccountCellRepository struct {
	db  *gorm.DB
	now func() time.Time
}

// ProvideAccountCellRepository returns the account -> cell record over db.
func ProvideAccountCellRepository(db *gorm.DB) repositories.AccountCells {
	return &AccountCellRepository{db: db, now: time.Now}
}

// CellOf answers the cell recorded for the account.
func (r *AccountCellRepository) CellOf(ctx context.Context, accountID string) (string, bool, error) {
	var row models.AccountCell
	err := r.db.WithContext(ctx).Where("account_id = ?", accountID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read the account's cell: %w", err)
	}
	return row.CellID, true, nil
}

// Record records the account on the cell when it has no cell yet: one
// INSERT ... ON CONFLICT DO NOTHING, so two writers never both record it.
func (r *AccountCellRepository) Record(ctx context.Context, accountID, cellID string) (bool, error) {
	if accountID == "" || cellID == "" {
		return false, errors.New("record an account's cell: the account and the cell are both required")
	}
	res := r.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).
		Create(&models.AccountCell{AccountID: accountID, CellID: cellID, RecordedAt: r.now().UnixMilli()})
	if res.Error != nil {
		return false, fmt.Errorf("record the account's cell: %w", res.Error)
	}
	return res.RowsAffected == 1, nil
}

// Move records the account on another cell.
func (r *AccountCellRepository) Move(ctx context.Context, accountID, cellID string) (string, error) {
	if accountID == "" || cellID == "" {
		return "", errors.New("move an account: the account and the cell are both required")
	}
	var from string
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row models.AccountCell
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("account_id = ?", accountID).Take(&row).Error
		now := r.now().UnixMilli()
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			return tx.Create(&models.AccountCell{AccountID: accountID, CellID: cellID, RecordedAt: now, MovedAt: now}).Error
		case err != nil:
			return err
		}
		from = row.CellID
		return tx.Model(&models.AccountCell{}).Where("account_id = ?", accountID).
			Updates(map[string]any{"cell_id": cellID, "moved_at": now}).Error
	})
	if err != nil {
		return "", fmt.Errorf("move the account's cell: %w", err)
	}
	return from, nil
}

// RecordUnrecorded records each account with no cell yet on cellID.
func (r *AccountCellRepository) RecordUnrecorded(ctx context.Context, accountIDs []string, cellID string) (int, error) {
	n := 0
	for _, id := range accountIDs {
		wrote, err := r.Record(ctx, id, cellID)
		if err != nil {
			return n, err
		}
		if wrote {
			n++
		}
	}
	return n, nil
}

// AccountsOn answers the accounts recorded on the cell.
func (r *AccountCellRepository) AccountsOn(ctx context.Context, cellID string) ([]string, error) {
	var ids []string
	err := r.db.WithContext(ctx).Model(&models.AccountCell{}).Where("cell_id = ?", cellID).
		Order("account_id").Pluck("account_id", &ids).Error
	if err != nil {
		return nil, fmt.Errorf("list the cell's accounts: %w", err)
	}
	return ids, nil
}

// Accounts answers every account of the instance from the accounts table,
// whether or not it has members; none when the table does not exist yet.
func (r *AccountCellRepository) Accounts(ctx context.Context) ([]string, error) {
	if !r.db.Migrator().HasTable("accounts") {
		return nil, nil
	}
	var ids []string
	err := r.db.WithContext(ctx).Table("accounts").Where("id <> ''").Order("id").Pluck("id", &ids).Error
	if err != nil {
		return nil, fmt.Errorf("list the instance's accounts: %w", err)
	}
	return ids, nil
}
