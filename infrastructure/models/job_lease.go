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

// JobLease is one claim on a piece of background work, a (job, key) pair, and
// the record of its last run (repositories.JobLease). The lease is a
// Pessimistic Offline Lock with a timeout: a claim is one conditional write,
// so it holds across every process on the database.
type JobLease struct {
	Job       string `gorm:"primaryKey;type:varchar(191)"`
	LeaseKey  string `gorm:"primaryKey;type:varchar(191)"`
	AccountID string `gorm:"type:varchar(255);index"`
	Holder    string `gorm:"type:varchar(255)"`
	Instance  string `gorm:"type:varchar(255);index"`
	Outcome   string `gorm:"type:varchar(32)"`
	Error     string `gorm:"type:text"`
	// The times are Unix milliseconds, so a claim compares numbers on every
	// database rather than a driver's text form of a time. RenewedAt is the
	// holder's last claim or renewal (its heartbeat); FinishedAt is 0 until a
	// run finishes.
	ClaimedAt  int64
	RenewedAt  int64
	ExpiresAt  int64
	FinishedAt int64
	Runs       int
}

func (JobLease) TableName() string {
	return "job_leases"
}
