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
	"slices"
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
	// accountsTable is set once the accounts table has been seen, on the
	// same terms: HoldsOtherAccounts is asked on every guarded free-form
	// graph query.
	accountsTable atomic.Bool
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

// The records the account fence counts as having no account (finding
// wm-zmp5op) are exactly the ones a sole-account adoption gives one:
//
//   - a live canonical record that names no account, and
//   - a live record that names one while a row of it in a projection table —
//     the table of a stored resource type, the set the adoption fills — names
//     none. The read fence filters those rows, so arming over one would hide
//     the record from its person.
//
// A table that is no type's projection (the search index, the instance's own
// settings, the identity tables) is never adopted, so it is never counted: one
// old row there would hold the fence unarmed forever while the adoption
// reported nothing left.

// projectionTables returns the projection tables of the stored resource
// types, in name order: the tables the read fence filters and an adoption
// fills, leaving out the canonical one. It reads them from the store, as
// ResourceRepository.ownerProjectionTables does without a projection manager,
// so a read-only planner sees the same set. Each id there is a resource's,
// which is text on every dialect.
func (r *AccountFenceReader) projectionTables(ctx context.Context) ([]string, error) {
	db := r.db.WithContext(ctx)
	var slugs []string
	if err := db.Table("resource_types").Where("deleted_at IS NULL").
		Distinct("slug").Order("slug").Pluck("slug", &slugs).Error; err != nil {
		return nil, fmt.Errorf("list the resource types: %w", err)
	}
	seen := map[string]bool{}
	var tables []string
	for _, slug := range slugs {
		table := slugToTableName(slug)
		if seen[table] || isCanonicalTable(table) {
			continue
		}
		seen[table] = true
		if !db.Migrator().HasTable(table) || !columnExists(ctx, r.db, nil, table, "account_id") {
			continue
		}
		tables = append(tables, table)
	}
	sort.Strings(tables)
	return tables, nil
}

// ownerlessRows selects, from one projection table, the rows with no account
// whose live record names one, joined to that record.
func (r *AccountFenceReader) ownerlessRows(ctx context.Context, table string) *gorm.DB {
	db := r.db.WithContext(ctx)
	q := db.Statement.Quote(table)
	return db.Table(table).
		Joins("JOIN resources ON resources.id = " + q + ".id").
		Where("(" + q + ".account_id = '' OR " + q + ".account_id IS NULL)").
		Where("resources.account_id <> '' AND resources.account_id IS NOT NULL AND resources.deleted_at IS NULL")
}

// HasOwnerless reports whether any record counts as having no account, by
// one existence probe per table rather than a count: the fence's start asks
// it on every boot, and needs only the answer.
func (r *AccountFenceReader) HasOwnerless(ctx context.Context) (bool, error) {
	var ids []string
	if err := r.db.WithContext(ctx).Model(&models.Resource{}).Where(ownerlessResource).
		Limit(1).Pluck("id", &ids).Error; err != nil {
		return false, fmt.Errorf("probe for the records with no account: %w", err)
	}
	if len(ids) > 0 {
		return true, nil
	}
	tables, err := r.projectionTables(ctx)
	if err != nil {
		return false, err
	}
	for _, table := range tables {
		var hit []string
		if err := r.ownerlessRows(ctx, table).Limit(1).Pluck("resources.id", &hit).Error; err != nil {
			return false, fmt.Errorf("probe for the rows with no account in %s: %w", table, err)
		}
		if len(hit) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// CountOwnerless counts the resources with no account, each once: the
// canonical records that name none, and the owned records with a projection
// row that names none. It is the length of FindOwnerless with no limit.
func (r *AccountFenceReader) CountOwnerless(ctx context.Context) (int, error) {
	var n int64
	if err := r.db.WithContext(ctx).Model(&models.Resource{}).Where(ownerlessResource).Count(&n).Error; err != nil {
		return 0, err
	}
	gaps, err := r.findRowGaps(ctx)
	if err != nil {
		return 0, err
	}
	return int(n) + len(gaps), nil
}

// findRowGaps lists the owned records with a projection row that names no
// account, each once, with the record's owner in RecordAccountID.
func (r *AccountFenceReader) findRowGaps(ctx context.Context) ([]repositories.OwnerlessResource, error) {
	tables, err := r.projectionTables(ctx)
	if err != nil {
		return nil, err
	}
	listed := map[string]bool{}
	var out []repositories.OwnerlessResource
	for _, table := range tables {
		var found []repositories.OwnerlessResource
		if err := r.ownerlessRows(ctx, table).Select(ownerColumns).Scan(&found).Error; err != nil {
			return nil, fmt.Errorf("find the rows with no account in %s: %w", table, err)
		}
		for _, f := range found {
			if !listed[f.ID] {
				listed[f.ID] = true
				out = append(out, f)
			}
		}
	}
	return out, nil
}

// FindOwnerless lists the resources CountOwnerless counts, in type and then id
// order: the canonical records that name no account, and the owned records
// with a projection row that names none, which carry their record's owner in
// RecordAccountID. An adoption gives the first an account and fills the
// second's rows from its record.
func (r *AccountFenceReader) FindOwnerless(ctx context.Context, limit int) ([]repositories.OwnerlessResource, error) {
	var rows []repositories.OwnerlessResource
	if err := r.db.WithContext(ctx).Model(&models.Resource{}).
		Select("id", "type_slug", "created_at").Where(ownerlessResource).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("find the resources with no account: %w", err)
	}
	gaps, err := r.findRowGaps(ctx)
	if err != nil {
		return nil, err
	}
	rows = append(rows, gaps...)
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].TypeSlug != rows[j].TypeSlug {
			return rows[i].TypeSlug < rows[j].TypeSlug
		}
		return rows[i].ID < rows[j].ID
	})
	if limit > 0 && len(rows) > limit {
		rows = rows[:limit]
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

// HoldsRecordsOfOtherAccounts reports whether any record names an account
// outside accounts: an owned record of another account, live or deleted, or a
// live record that names no account (whose account cannot be told). The graph
// service asks it to learn whether one graph store holds facts of an account
// other than its caller's (Copilot review 6319277737 on wepala/weos#598).
//
// A soft-deleted record of another account counts: its facts leave the graph
// only when the graph's projection has applied the delete. A deleted record
// that names no account does not: it predates the account fence, an adoption
// never gives it an account, and counting it would refuse an instance's own
// owner forever. ResourceRepository.Delete removes a row outright, though, so
// once an account's last record is deleted this probe no longer sees it while
// the graph may still hold its facts; HoldsOtherAccounts is the probe that
// covers that gap (Copilot review 6319607464 on wepala/weos#598).
//
// Each probe is a range on the indexed account column with LIMIT 1, so the
// answer costs a few index seeks, not a scan: the ranges are the gaps between
// the sorted accounts. A collation that orders two accounts differently from
// Go's sort can only make a gap cover an allowed account, which answers true,
// the safe direction.
func (r *AccountFenceReader) HoldsRecordsOfOtherAccounts(ctx context.Context, accounts []string) (bool, error) {
	probe := func(where string, args ...any) (bool, error) {
		var ids []string
		if err := r.db.WithContext(ctx).Model(&models.Resource{}).Where(where, args...).
			Limit(1).Pluck("id", &ids).Error; err != nil {
			return false, fmt.Errorf("probe for the records of other accounts: %w", err)
		}
		return len(ids) > 0, nil
	}
	if hit, err := probe(ownerlessResource); err != nil || hit {
		return hit, err
	}
	allowed := make([]string, 0, len(accounts))
	for _, a := range accounts {
		if a != "" && !slices.Contains(allowed, a) {
			allowed = append(allowed, a)
		}
	}
	sort.Strings(allowed)
	lower := ""
	for _, a := range allowed {
		if hit, err := probe("account_id > ? AND account_id < ?", lower, a); err != nil || hit {
			return hit, err
		}
		lower = a
	}
	return probe("account_id > ?", lower)
}

// HoldsOtherAccounts reports whether an account outside accounts exists: a row
// in the accounts table, or an account a member belongs to. The graph service
// asks it beside HoldsRecordsOfOtherAccounts (Copilot review 6319607464 on
// wepala/weos#598): ResourceRepository.Delete removes an account's last record
// at once while the graph's projection removes its facts later, so the records
// alone cannot say that one graph store holds no other account's facts. An
// account's row outlives its graph facts — an account erasure drops the
// account's graph before it removes the account row — so while another account
// exists, the store may hold its facts.
//
// A table that does not exist holds no account. Each probe is a range on the
// table's primary key with LIMIT 1, as in HoldsRecordsOfOtherAccounts.
func (r *AccountFenceReader) HoldsOtherAccounts(ctx context.Context, accounts []string) (bool, error) {
	allowed := make([]string, 0, len(accounts))
	for _, a := range accounts {
		if a != "" && !slices.Contains(allowed, a) {
			allowed = append(allowed, a)
		}
	}
	sort.Strings(allowed)
	for _, t := range []struct {
		table, column string
		seen          *atomic.Bool
	}{{"accounts", "id", &r.accountsTable}, {"account_members", "account_id", &r.membersTable}} {
		if !t.seen.Load() {
			if !r.db.Migrator().HasTable(t.table) {
				continue
			}
			t.seen.Store(true)
		}
		probe := func(where string, args ...any) (bool, error) {
			var ids []string
			if err := r.db.WithContext(ctx).Table(t.table).Where(where, args...).
				Limit(1).Pluck(t.column, &ids).Error; err != nil {
				return false, fmt.Errorf("probe %s for other accounts: %w", t.table, err)
			}
			return len(ids) > 0, nil
		}
		lower := ""
		for _, a := range allowed {
			if hit, err := probe(t.column+" > ? AND "+t.column+" < ?", lower, a); err != nil || hit {
				return hit, err
			}
			lower = a
		}
		if hit, err := probe(t.column+" > ?", lower); err != nil || hit {
			return hit, err
		}
	}
	return false, nil
}
