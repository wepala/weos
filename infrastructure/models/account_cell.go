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
package models

// AccountCell is the account -> cell record (docs: shared-instance cells,
// decision 2B): which cell of a partitioned instance holds an account. The
// door keeps its own copy for routing; this one is the cell's fence. A row is
// written when the account is first recorded on a cell, changed only by an
// operator's move, never by hand, and deleted with the account by its purge.
type AccountCell struct {
	AccountID string `gorm:"primaryKey;type:varchar(255)"`
	CellID    string `gorm:"type:varchar(64);index"`
	// RecordedAt and MovedAt are Unix milliseconds; MovedAt is 0 until the
	// account is first moved.
	RecordedAt int64
	MovedAt    int64
}

func (AccountCell) TableName() string {
	return "account_cells"
}
