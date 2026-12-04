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
	"testing"
)

// TestConsolidationJournal_BeginKeepsTheFirstPlan: a second Begin for the same
// episode gets the plan already on record, so two writers follow one plan;
// Finish clears it, and a second Finish is not an error.
func TestConsolidationJournal_BeginKeepsTheFirstPlan(t *testing.T) {
	db := openGatedTestDB(t)
	j, err := NewConsolidationJournal(db)
	if err != nil {
		t.Fatalf("new journal: %v", err)
	}
	ctx := context.Background()

	if _, ok, err := j.Pending(ctx, "ev1-pub"); err != nil || ok {
		t.Fatalf("pending before begin: ok=%v err=%v", ok, err)
	}
	got, err := j.Begin(ctx, "ev1-pub", "urn:note:1", []byte(`[{"statement":"first"}]`))
	if err != nil || string(got) != `[{"statement":"first"}]` {
		t.Fatalf("begin = %s, %v", got, err)
	}
	got, err = j.Begin(ctx, "ev1-pub", "urn:note:1", []byte(`[{"statement":"second"}]`))
	if err != nil || string(got) != `[{"statement":"first"}]` {
		t.Fatalf("second begin = %s, %v; want the plan already on record", got, err)
	}
	if plan, ok, err := j.Pending(ctx, "ev1-pub"); err != nil || !ok || string(plan) != `[{"statement":"first"}]` {
		t.Fatalf("pending = %s, %v, %v", plan, ok, err)
	}
	if err := j.Finish(ctx, "ev1-pub"); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if err := j.Finish(ctx, "ev1-pub"); err != nil {
		t.Fatalf("second finish: %v", err)
	}
	if _, ok, err := j.Pending(ctx, "ev1-pub"); err != nil || ok {
		t.Fatalf("pending after finish: ok=%v err=%v", ok, err)
	}
}

// TestConsolidationJournal_AdvanceReplacesThePlanOnRecord: Advance records a
// plan's progress over the plan on record, and is a no-op once it is gone.
func TestConsolidationJournal_AdvanceReplacesThePlanOnRecord(t *testing.T) {
	db := openGatedTestDB(t)
	j, err := NewConsolidationJournal(db)
	if err != nil {
		t.Fatalf("new journal: %v", err)
	}
	ctx := context.Background()
	if _, err := j.Begin(ctx, "ev1-pub", "urn:note:1", []byte(`[{"statement":"first"}]`)); err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := j.Advance(ctx, "ev1-pub", []byte(`[{"statement":"first","written":true}]`)); err != nil {
		t.Fatalf("advance: %v", err)
	}
	if plan, ok, err := j.Pending(ctx, "ev1-pub"); err != nil || !ok || string(plan) != `[{"statement":"first","written":true}]` {
		t.Fatalf("pending after advance = %s, %v, %v", plan, ok, err)
	}
	if err := j.Finish(ctx, "ev1-pub"); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if err := j.Advance(ctx, "ev1-pub", []byte(`[]`)); err != nil {
		t.Fatalf("advance after finish: %v", err)
	}
	if _, ok, err := j.Pending(ctx, "ev1-pub"); err != nil || ok {
		t.Fatalf("advance after finish re-created the plan: ok=%v err=%v", ok, err)
	}
}
