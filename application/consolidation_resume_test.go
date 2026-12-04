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
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
)

// statefulFactStore is a fact store whose writes are visible to its reads, so
// a retry sees what an earlier attempt wrote. failCreate names the 1-based
// Create call that fails, once.
type statefulFactStore struct {
	t          *testing.T
	mu         sync.Mutex
	facts      map[string][]*entities.Resource // keyed by "about"
	flats      map[string]map[string]any       // keyed by fact ID
	creates    int
	failCreate int
	// hideCreate names the 1-based Create call that commits but never reaches
	// the read model, as when a projection dispatch fails after the commit.
	hideCreate int
	updates    []UpdateResourceCommand
	created    []map[string]any
}

func newStatefulFactStore(t *testing.T) *statefulFactStore {
	return &statefulFactStore{t: t, facts: map[string][]*entities.Resource{}, flats: map[string]map[string]any{}}
}

// put stores a fact as if someone else wrote it (a user edit, a second process).
func (s *statefulFactStore) put(id string, flat map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	about, _ := flat["about"].(string)
	res := testFact(s.t, id, flat)
	list := s.facts[about]
	for i, r := range list {
		if r.GetID() == id {
			list[i] = res
			s.flats[id] = flat
			return
		}
	}
	s.facts[about] = append(list, res)
	s.flats[id] = flat
}

func (s *statefulFactStore) Create(_ context.Context, cmd CreateResourceCommand) (*entities.Resource, error) {
	s.mu.Lock()
	s.creates++
	n := s.creates
	s.mu.Unlock()
	if n == s.failCreate {
		return nil, errors.New("injected: fact write failed")
	}
	var flat map[string]any
	if err := json.Unmarshal(cmd.Data, &flat); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.created = append(s.created, flat)
	s.mu.Unlock()
	if n == s.hideCreate {
		return nil, nil
	}
	s.put(fmt.Sprintf("urn:fact:new-%d", n), flat)
	return nil, nil
}

func (s *statefulFactStore) Update(_ context.Context, cmd UpdateResourceCommand) (*entities.Resource, error) {
	var flat map[string]any
	if err := json.Unmarshal(cmd.Data, &flat); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.updates = append(s.updates, cmd)
	s.mu.Unlock()
	s.put(cmd.ID, flat)
	return nil, nil
}

func (s *statefulFactStore) ListByField(
	_ context.Context, _, _, value string,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return repositories.PaginatedResponse[*entities.Resource]{Data: append([]*entities.Resource(nil), s.facts[value]...)}, nil
}

func (s *statefulFactStore) statements(about string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.facts[about] {
		if st, ok := s.flats[r.GetID()]["statement"].(string); ok {
			out = append(out, st)
		}
	}
	return out
}

// hookExtractor runs a hook while "the model is answering", then answers.
type hookExtractor struct {
	fakeExtractor
	during func()
}

func (h *hookExtractor) ExtractFacts(
	ctx context.Context, obs entities.EpisodeObservation, related []entities.ExistingFact,
) ([]entities.FactCandidate, error) {
	if h.during != nil {
		h.during()
	}
	return h.fakeExtractor.ExtractFacts(ctx, obs, related)
}

func noteHandler(t *testing.T, ex entities.FactExtractor, store factStore) (
	func(context.Context, domain.EventEnvelope[any]) error, domain.EventEnvelope[any],
) {
	t.Helper()
	published, tx := episode("note", "urn:note:1", "tx1", "ev1")
	h := consolidationHandler(&fakeEventStore{tx: map[string][]domain.EventEnvelope[any]{"tx1": tx}},
		ex, store, factTypeRepo(t), testEligible(), 0, noopLogger{})
	return h, published
}

// TestConsolidationHandler_EpisodeCutBetweenWritesFinishesOnRetry is finding
// wm-0ctmud: a two-fact episode whose second write fails once must end with
// both facts, from the recorded plan — no second model call — and a replay
// after that writes nothing more.
func TestConsolidationHandler_EpisodeCutBetweenWritesFinishesOnRetry(t *testing.T) {
	t.Parallel()
	store := newStatefulFactStore(t)
	store.failCreate = 2
	ex := &fakeExtractor{candidates: []entities.FactCandidate{
		{Statement: "Akeem bases PRs on the v3 branch"},
		{Statement: "Akeem reviews the ledger on Fridays"},
	}}
	h, published := noteHandler(t, ex, store)

	if err := h(context.Background(), published); err == nil {
		t.Fatal("the first attempt must fail when the second fact write fails")
	}
	if got := store.statements("urn:note:1"); len(got) != 1 {
		t.Fatalf("after the cut, facts = %v; want the first one only", got)
	}
	if err := h(context.Background(), published); err != nil {
		t.Fatalf("retry: %v", err)
	}
	got := store.statements("urn:note:1")
	if len(got) != 2 || got[0] == got[1] {
		t.Fatalf("after the retry, facts = %v; want both facts, once each", got)
	}
	if ex.calls != 1 {
		t.Fatalf("model called %d times; the retry must finish from the recorded plan", ex.calls)
	}
	if err := h(context.Background(), published); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if n := len(store.statements("urn:note:1")); n != 2 || ex.calls != 1 {
		t.Fatalf("replay of a complete episode wrote facts=%d, model calls=%d; want 2 and 1", n, ex.calls)
	}
}

// TestConsolidationHandler_ResumeDoesNotRewriteAFactTheReadModelMissed: the
// first fact commits but its projection never lands, and the second write
// fails. The retry must not write the first fact again: the plan, not the
// lagging read model, records that it was written.
func TestConsolidationHandler_ResumeDoesNotRewriteAFactTheReadModelMissed(t *testing.T) {
	t.Parallel()
	store := newStatefulFactStore(t)
	store.hideCreate = 1
	store.failCreate = 2
	ex := &fakeExtractor{candidates: []entities.FactCandidate{
		{Statement: "Akeem bases PRs on the v3 branch"},
		{Statement: "Akeem reviews the ledger on Fridays"},
	}}
	h, published := noteHandler(t, ex, store)

	if err := h(context.Background(), published); err == nil {
		t.Fatal("the first attempt must fail when the second fact write fails")
	}
	if err := h(context.Background(), published); err != nil {
		t.Fatalf("retry: %v", err)
	}
	counts := map[any]int{}
	for _, c := range store.created {
		counts[c["statement"]]++
	}
	if len(store.created) != 2 || counts["Akeem bases PRs on the v3 branch"] != 1 {
		t.Fatalf("facts written = %v; want each planned fact written once", store.created)
	}
}

// TestConsolidationHandler_SupersessionCutAfterInvalidationLandsTheSuccessor:
// the predecessor is retired, the successor write fails; the retry must write
// the successor (with its revision link) and not retire the predecessor again.
func TestConsolidationHandler_SupersessionCutAfterInvalidationLandsTheSuccessor(t *testing.T) {
	t.Parallel()
	store := newStatefulFactStore(t)
	store.put("urn:fact:old", map[string]any{
		"statement": "Akeem works Mondays from home", "about": "urn:note:1",
		"wasDerivedFrom": []any{"urn:event:ev0"},
	})
	store.failCreate = 1
	ex := &fakeExtractor{candidates: []entities.FactCandidate{{
		Statement: "Akeem works Mondays from the office", SupersedesID: "urn:fact:old",
	}}}
	h, published := noteHandler(t, ex, store)

	if err := h(context.Background(), published); err == nil {
		t.Fatal("the first attempt must fail when the successor write fails")
	}
	if err := h(context.Background(), published); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if len(store.updates) != 1 {
		t.Fatalf("predecessor retired %d times; want once", len(store.updates))
	}
	if len(store.created) != 1 || store.created[0]["wasRevisionOf"] != "urn:fact:old" {
		t.Fatalf("successor = %v; want one fact naming urn:fact:old as its revision", store.created)
	}
}

// TestConsolidationHandler_FactEditedDuringTheCallIsNotOverwritten is finding
// wm-ar5l2h: a superseded fact edited while the model answered is neither
// overwritten nor retired; the new fact is recorded without a revision link.
func TestConsolidationHandler_FactEditedDuringTheCallIsNotOverwritten(t *testing.T) {
	t.Parallel()
	store := newStatefulFactStore(t)
	store.put("urn:fact:old", map[string]any{
		"statement": "Akeem works Mondays from home", "about": "urn:note:1",
		"wasDerivedFrom": []any{"urn:event:ev0"},
	})
	ex := &hookExtractor{
		fakeExtractor: fakeExtractor{candidates: []entities.FactCandidate{{
			Statement: "Akeem works Mondays from the office", SupersedesID: "urn:fact:old",
		}}},
		during: func() {
			store.put("urn:fact:old", map[string]any{
				"statement": "Akeem works Mondays and Tuesdays from home", "about": "urn:note:1",
				"wasDerivedFrom": []any{"urn:event:ev0"},
			})
		},
	}
	h, published := noteHandler(t, ex, store)
	if err := h(context.Background(), published); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if len(store.updates) != 0 {
		t.Fatalf("the edited fact was written over: %+v", store.updates)
	}
	if len(store.created) != 1 || store.created[0]["wasRevisionOf"] != nil {
		t.Fatalf("new fact = %v; want one, with no revision link", store.created)
	}
}

// TestConsolidationHandler_EpisodeConsolidatedElsewhereDuringTheCall is
// finding wm-sangth: when another writer consolidates the episode while the
// model is answering, this answer is discarded rather than written twice.
func TestConsolidationHandler_EpisodeConsolidatedElsewhereDuringTheCall(t *testing.T) {
	t.Parallel()
	store := newStatefulFactStore(t)
	ex := &hookExtractor{
		fakeExtractor: fakeExtractor{candidates: []entities.FactCandidate{
			{Statement: "Akeem bases PRs on the v3 branch"},
		}},
		during: func() {
			store.put("urn:fact:other-process", map[string]any{
				"statement": "Akeem bases PRs on the v3 branch", "about": "urn:note:1",
				"wasDerivedFrom": []any{"urn:event:ev1"},
			})
		},
	}
	h, published := noteHandler(t, ex, store)
	if err := h(context.Background(), published); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if len(store.created) != 0 {
		t.Fatalf("a second fact was written for an episode already consolidated: %v", store.created)
	}
}
