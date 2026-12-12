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
	"fmt"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/models"

	"gorm.io/gorm"
)

// AccountFenceReader reads what the account fence needs from the store. It
// reads pericarp's account_members table by name, as AccountMemberDirectory
// does: core reads that projection without owning its model.
type AccountFenceReader struct {
	db *gorm.DB
	// membersTable is set once the members table has been seen. The fence
	// lists the accounts on every write that names none, and a table that
	// exists does not go away, so the probe is made only until it succeeds.
	membersTable atomic.Bool
}

// ProvideAccountFenceReader returns the fence's reader over db.
func ProvideAccountFenceReader(db *gorm.DB) repositories.AccountFenceReader {
	return &AccountFenceReader{db: db}
}

func (r *AccountFenceReader) AccountsWithMembers(ctx context.Context) ([]string, error) {
	if !r.membersTable.Load() {
		if !r.db.Migrator().HasTable("account_members") {
			return nil, nil
		}
		r.membersTable.Store(true)
	}
	var ids []string
	err := r.db.WithContext(ctx).Table("account_members").
		Distinct("account_id").Where("account_id <> ''").Order("account_id").Pluck("account_id", &ids).Error
	if err != nil {
		return nil, err
	}
	return ids, nil
}

const ownerlessResource = "(account_id = '' OR account_id IS NULL) AND deleted_at IS NULL"

// CountOwnerless counts the live records with no account: the canonical
// records, and the projection rows of owned records that missed their owner.
// The read fence filters the projection tables, not the canonical one, so a
// projection row with no account would be hidden from its person once the
// fence armed; it holds the fence back exactly as a canonical record does. A
// projection row is any row of a table with an account_id whose id is a live
// resource's, which keeps the identity tables (whose ids are no resource's)
// out of the count.
func (r *AccountFenceReader) CountOwnerless(ctx context.Context) (int, error) {
	db := r.db.WithContext(ctx)
	var n int64
	if err := db.Model(&models.Resource{}).Where(ownerlessResource).Count(&n).Error; err != nil {
		return 0, err
	}
	tables, err := db.Migrator().GetTables()
	if err != nil {
		return 0, fmt.Errorf("list the tables: %w", err)
	}
	for _, table := range tables {
		if table == "resources" || strings.HasPrefix(table, "sqlite_") || strings.HasPrefix(table, "pg_") ||
			!db.Migrator().HasColumn(table, "account_id") || !db.Migrator().HasColumn(table, "id") {
			continue
		}
		var rows int64
		err := db.Table(table).
			Where("(account_id = '' OR account_id IS NULL)").
			Where(fmt.Sprintf("EXISTS (SELECT 1 FROM resources WHERE resources.id = %s.id "+
				"AND resources.account_id <> '' AND resources.account_id IS NOT NULL "+
				"AND resources.deleted_at IS NULL)", table)).
			Count(&rows).Error
		if err != nil {
			return 0, fmt.Errorf("count the rows with no account in %s: %w", table, err)
		}
		n += rows
	}
	return int(n), nil
}

func (r *AccountFenceReader) FindOwnerless(ctx context.Context, limit int) ([]repositories.OwnerlessResource, error) {
	var rows []repositories.OwnerlessResource
	q := r.db.WithContext(ctx).Model(&models.Resource{}).
		Select("id", "type_slug", "created_at").Where(ownerlessResource).Order("type_slug").Order("id")
	if limit > 0 {
		q = q.Limit(limit)
	}
	if err := q.Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("find the resources with no account: %w", err)
	}
	return rows, nil
}

func (r *AccountFenceReader) AccountTables(
	ctx context.Context, instanceAccountID string,
) ([]repositories.AccountTable, error) {
	db := r.db.WithContext(ctx)
	names, err := db.Migrator().GetTables()
	if err != nil {
		return nil, fmt.Errorf("list the tables: %w", err)
	}
	sort.Strings(names)
	out := make([]repositories.AccountTable, 0, len(names))
	for _, name := range names {
		if strings.HasPrefix(name, "sqlite_") || strings.HasPrefix(name, "pg_") {
			continue // the database's own bookkeeping, not the instance's records
		}
		t := repositories.AccountTable{Name: name, HasAccount: db.Migrator().HasColumn(name, "account_id")}
		var n int64
		if err := db.Table(name).Count(&n).Error; err != nil {
			// A virtual table's shadow (the search index's) may refuse a count;
			// the table is still listed, with the rows it could not count as 0.
			n = 0
		}
		t.Rows = int(n)
		if t.HasAccount {
			var ownerless, instance int64
			if err := db.Table(name).Where("account_id = '' OR account_id IS NULL").Count(&ownerless).Error; err != nil {
				return nil, fmt.Errorf("count the rows with no account in %s: %w", name, err)
			}
			if err := db.Table(name).Where("account_id = ?", instanceAccountID).Count(&instance).Error; err != nil {
				return nil, fmt.Errorf("count the instance's rows in %s: %w", name, err)
			}
			t.Ownerless, t.InstanceOwned = int(ownerless), int(instance)
		}
		out = append(out, t)
	}
	return out, nil
}
