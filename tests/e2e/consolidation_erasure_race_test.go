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

package e2e

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/wepala/weos/v3/application"

	authentities "github.com/akeemphilbert/pericarp/pkg/auth/domain/entities"
	authrepos "github.com/akeemphilbert/pericarp/pkg/auth/domain/repositories"
	"gorm.io/gorm"
)

// TestConsolidation_AccountErasedDuringTheModelCallLeavesNothingBehind is
// wm-7gd5hn: on SQLite the consolidation batch no longer holds the writer
// through the model call, so an account can be erased while one of its notes
// is being consolidated. The episode must not write its plan, its fact or a
// completion marker after the erasure: nothing would ever find them again.
//
// The erasure skips its drain here. That stands in for the path where the
// drain does not wait for the call: an erasure run from another process (the
// operator command) while the consolidation checkpoint row has not been
// written for longer than ACCOUNT_ERASURE_DRAIN_STALE_AFTER_SECONDS — the at-least-once store
// writes its row only when a batch commits, so an idle group's row goes stale
// and the drain sets it aside after its grace — or an operator's --skip-drain.
func TestConsolidation_AccountErasedDuringTheModelCallLeavesNothingBehind(t *testing.T) {
	ctx := context.Background()
	var (
		erasure  *application.AccountErasureService
		accounts authrepos.AccountRepository
		db       *gorm.DB
	)
	w := &consolidationWorld{extractor: newScriptedExtractor(), notes: map[string]string{}}
	w.populate = []any{&erasure, &accounts, &db}
	t.Cleanup(w.teardown)
	for _, step := range []func() error{
		w.aCleanInstance,
		func() error { return w.presetInstalled(ctx, "memory") },
		w.consolidationRunning,
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	w.extractor.set(func(s *scriptedExtractor) {
		s.answer = "Dana keeps the spare office key under the blue planter"
		s.delay = 3 * time.Second
	})

	const accountID, agentID = "acct-erased-during-call", "agent-erased-during-call"
	account, err := new(authentities.Account).With(accountID, "Dana's notes", authentities.AccountTypePersonal)
	if err != nil {
		t.Fatal(err)
	}
	if err := accounts.Save(ctx, account); err != nil {
		t.Fatalf("save account: %v", err)
	}
	raw, err := json.Marshal(map[string]any{"content": "Spare office key is under the blue planter"})
	if err != nil {
		t.Fatal(err)
	}
	head, err := w.eventStore.HeadPosition(ctx)
	if err != nil {
		t.Fatal(err)
	}
	w.headBeforeNote = head
	note, err := w.rs.Create(authIdentityContext(agentID, accountID),
		application.CreateResourceCommand{TypeSlug: "note", Data: raw})
	if err != nil {
		t.Fatalf("create note: %v", err)
	}
	noteID := note.GetID()
	noteHead, err := w.eventStore.HeadPosition(ctx)
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for !w.extractor.unanswered(noteID) {
		if time.Now().After(deadline) {
			t.Fatal("consolidation never entered the model call for the note")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := erasure.Erase(ctx, application.EraseAccountCommand{
		AccountID: accountID, RequestedBy: agentID, SkipDrain: true, SkipParticipants: true,
	}); err != nil {
		t.Fatalf("erase the account during the model call: %v", err)
	}
	if !w.extractor.unanswered(noteID) {
		t.Fatal("the model call ended before the erasure finished; the test did not exercise the race")
	}

	// The model answers; consolidation finishes the episode and its batch
	// commits past the note (whose events the erasure has since removed).
	deadline = time.Now().Add(30 * time.Second)
	for w.extractor.unanswered(noteID) {
		if time.Now().After(deadline) {
			t.Fatal("the model call never ended")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := w.waitCheckpoint(noteHead, 30*time.Second); err != nil {
		t.Fatal(err)
	}

	facts, err := w.facts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range facts {
		if f.about == noteID {
			t.Errorf("a fact about the erased note was written after the erasure: %q", f.statement)
		}
	}
	var journal int64
	if err := db.Table("consolidation_pending_episodes").Where("resource_id = ?", noteID).
		Count(&journal).Error; err != nil {
		t.Fatalf("count journal rows: %v", err)
	}
	if journal != 0 {
		t.Errorf("%d consolidation plan or completion-marker rows for the erased note outlived the erasure", journal)
	}
}
