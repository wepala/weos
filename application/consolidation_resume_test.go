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

// durableHandler builds a consolidation handler over the given journal whose
// durable checkpoint is read from *checkpoint, so a test can hold it still or
// move it on.
func durableHandler(
	t *testing.T, ex entities.FactExtractor, store factStore, journal repositories.ConsolidationJournal,
	tx map[string][]domain.EventEnvelope[any], checkpoint *int64,
) func(context.Context, domain.EventEnvelope[any]) error {
	t.Helper()
	return (&consolidationPolicy{
		eventStore: &fakeEventStore{tx: tx}, extractor: ex, store: store, typeRepo: factTypeRepo(t),
		eligible: testEligible(), journal: journal, logger: noopLogger{},
		durable: func(context.Context) (int64, error) { return *checkpoint, nil },
	}).handle
}

// TestConsolidationHandler_CompletedEpisodeReplayedBeforeTheCheckpointLands is
// the second Copilot finding on wm-56nzax.5: an episode completes, its fact's
// projection never lands, and the checkpoint advance after it does not happen
// (it fails, or the process stops). The replay must not ask the model again or
// write the fact twice: the journal keeps a completion marker until the
// checkpoint is durably past the episode.
func TestConsolidationHandler_CompletedEpisodeReplayedBeforeTheCheckpointLands(t *testing.T) {
	t.Parallel()
	store := newStatefulFactStore(t)
	store.hideCreate = 1
	ex := &fakeExtractor{candidates: []entities.FactCandidate{{Statement: "Akeem bases PRs on the v3 branch"}}}
	published, tx := episode("note", "urn:note:1", "tx1", "ev1")
	published.Position = 12
	checkpoint := int64(11) // unchanged: the batch holding position 12 never committed
	h := durableHandler(t, ex, store, newMemoryConsolidationJournal(),
		map[string][]domain.EventEnvelope[any]{"tx1": tx}, &checkpoint)

	if err := h(context.Background(), published); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if got := store.statements("urn:note:1"); len(got) != 0 {
		t.Fatalf("read model shows %v; the test needs the fact's projection missing", got)
	}
	if err := h(context.Background(), published); err != nil {
		t.Fatalf("replay: %v", err)
	}
	if ex.calls != 1 || len(store.created) != 1 {
		t.Fatalf("replay of a completed episode: model calls=%d, facts written=%d; want 1 and 1",
			ex.calls, len(store.created))
	}
}

// TestConsolidationHandler_CompletionMarkersAreCollectedPastTheCheckpoint: a
// completion marker stays while the checkpoint is short of its episode, and is
// removed by the next completed episode once the checkpoint is durably past it.
func TestConsolidationHandler_CompletionMarkersAreCollectedPastTheCheckpoint(t *testing.T) {
	t.Parallel()
	store := newStatefulFactStore(t)
	ex := &fakeExtractor{candidates: []entities.FactCandidate{{Statement: "Akeem bases PRs on the v3 branch"}}}
	first, tx1 := episode("note", "urn:note:1", "tx1", "ev1")
	first.Position = 12
	second, tx2 := episode("note", "urn:note:2", "tx2", "ev2")
	second.Position = 14
	journal := newMemoryConsolidationJournal()
	checkpoint := int64(11)
	h := durableHandler(t, ex, store, journal,
		map[string][]domain.EventEnvelope[any]{"tx1": tx1, "tx2": tx2}, &checkpoint)
	ctx := context.Background()

	if err := h(ctx, first); err != nil {
		t.Fatalf("first episode: %v", err)
	}
	if e, ok, _ := journal.Lookup(ctx, first.ID); !ok || !e.Complete { //nolint:errcheck // memory journal
		t.Fatalf("first episode's entry = %+v, %v; want a completion marker", e, ok)
	}
	checkpoint = 13 // the first episode's batch committed
	if err := h(ctx, second); err != nil {
		t.Fatalf("second episode: %v", err)
	}
	if _, ok, _ := journal.Lookup(ctx, first.ID); ok { //nolint:errcheck // memory journal
		t.Fatal("the first episode's marker outlived a checkpoint durably past it")
	}
	if e, ok, _ := journal.Lookup(ctx, second.ID); !ok || !e.Complete { //nolint:errcheck // memory journal
		t.Fatalf("second episode's entry = %+v, %v; its batch has not committed, so its marker stays", e, ok)
	}
}

// TestConsolidationHandler_ParkedReplayKeepsItsCompletionMarker: a parked
// episode's checkpoint is already past it. Its replay must leave its own
// completion marker in place, so that if clearing the parked row fails and the
// fact's projection did not land, the next replay does not ask the model again
// or write the fact twice.
func TestConsolidationHandler_ParkedReplayKeepsItsCompletionMarker(t *testing.T) {
	t.Parallel()
	store := newStatefulFactStore(t)
	store.hideCreate = 1
	ex := &fakeExtractor{candidates: []entities.FactCandidate{{Statement: "Akeem bases PRs on the v3 branch"}}}
	published, tx := episode("note", "urn:note:1", "tx1", "ev1")
	published.Position = 12
	checkpoint := int64(40) // the episode was parked; the checkpoint moved on past it
	journal := newMemoryConsolidationJournal()
	h := durableHandler(t, ex, store, journal, map[string][]domain.EventEnvelope[any]{"tx1": tx}, &checkpoint)
	ctx := context.Background()

	if err := h(ctx, published); err != nil {
		t.Fatalf("parked replay: %v", err)
	}
	if e, ok, _ := journal.Lookup(ctx, published.ID); !ok || !e.Complete { //nolint:errcheck // memory journal
		t.Fatalf("after the parked replay the entry is %+v, %v; want its completion marker kept", e, ok)
	}
	if err := h(ctx, published); err != nil {
		t.Fatalf("second parked replay: %v", err)
	}
	if ex.calls != 1 || len(store.created) != 1 {
		t.Fatalf("second parked replay: model calls=%d, facts written=%d; want 1 and 1", ex.calls, len(store.created))
	}
}

// fakeErasureLocks reports the accounts whose erasure has begun.
type fakeErasureLocks struct {
	mu     sync.Mutex
	locked map[string]bool
}

func (f *fakeErasureLocks) Lock(_ context.Context, accountID, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.locked == nil {
		f.locked = map[string]bool{}
	}
	f.locked[accountID] = true
	return nil
}

func (f *fakeErasureLocks) IsLocked(_ context.Context, accountID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.locked[accountID], nil
}

// erasableEventStore is the episode's event store, whose events an account
// erasure can delete mid-episode.
type erasableEventStore struct {
	*fakeEventStore
	mu     sync.Mutex
	erased bool
}

func (e *erasableEventStore) GetEventsByTransactionID(
	ctx context.Context, txID string,
) ([]domain.EventEnvelope[any], error) {
	e.mu.Lock()
	erased := e.erased
	e.mu.Unlock()
	if erased {
		return nil, nil
	}
	return e.fakeEventStore.GetEventsByTransactionID(ctx, txID)
}

// erase deletes the episode's events, as account erasure does.
func (e *erasableEventStore) erase() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.erased = true
}

// erasureHandler builds a consolidation handler for a note written in account
// acct-dana, over an erasable event store and an erasure lock reader, for the
// wm-7gd5hn tests.
func erasureHandler(
	t *testing.T, ex entities.FactExtractor, store factStore, journal repositories.ConsolidationJournal,
	locks repositories.AccountErasureLocks,
) (func(context.Context, domain.EventEnvelope[any]) error, domain.EventEnvelope[any], *erasableEventStore) {
	t.Helper()
	published, tx := episode("note", "urn:note:1", "tx1", "ev1")
	tx[0].Payload.(map[string]any)["AccountID"] = "acct-dana"
	events := &erasableEventStore{fakeEventStore: &fakeEventStore{tx: map[string][]domain.EventEnvelope[any]{"tx1": tx}}}
	return (&consolidationPolicy{
		eventStore: events, extractor: ex, store: store, typeRepo: factTypeRepo(t), eligible: testEligible(),
		journal: journal, erasures: locks, logger: noopLogger{},
	}).handle, published, events
}

// TestConsolidationHandler_NoteErasedDuringTheModelCallWritesNothing is
// wm-7gd5hn: the note's account is erased while the model answers. The answer
// must not record a plan, a fact or a completion marker — nothing could find
// them again — and the episode succeeds, since there is nothing to retry.
func TestConsolidationHandler_NoteErasedDuringTheModelCallWritesNothing(t *testing.T) {
	t.Parallel()
	store := newStatefulFactStore(t)
	ex := &hookExtractor{
		fakeExtractor: fakeExtractor{candidates: []entities.FactCandidate{{Statement: "Dana keeps the key under the planter"}}},
	}
	journal := newMemoryConsolidationJournal()
	h, published, events := erasureHandler(t, ex, store, journal, nil)
	ex.during = events.erase
	if err := h(context.Background(), published); err != nil {
		t.Fatalf("handler: %v; a dropped episode has nothing to retry", err)
	}
	if len(store.created) != 0 {
		t.Fatalf("facts written for an erased note: %v", store.created)
	}
	if e, ok, _ := journal.Lookup(context.Background(), published.ID); ok { //nolint:errcheck // memory journal
		t.Fatalf("journal entry %+v left for an erased note", e)
	}
}

// TestConsolidationHandler_AccountErasureBegunDuringTheModelCallWritesNothing:
// the erasure has locked the account but not yet removed the note. The
// episode is dropped as well; the purge that follows removes the note.
func TestConsolidationHandler_AccountErasureBegunDuringTheModelCallWritesNothing(t *testing.T) {
	t.Parallel()
	store := newStatefulFactStore(t)
	locks := &fakeErasureLocks{}
	ex := &hookExtractor{
		fakeExtractor: fakeExtractor{candidates: []entities.FactCandidate{{Statement: "Dana keeps the key under the planter"}}},
		during: func() {
			if err := locks.Lock(context.Background(), "acct-dana", "agent-dana"); err != nil {
				t.Error(err)
			}
		},
	}
	journal := newMemoryConsolidationJournal()
	h, published, _ := erasureHandler(t, ex, store, journal, locks)
	if err := h(context.Background(), published); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if len(store.created) != 0 {
		t.Fatalf("facts written for an account being erased: %v", store.created)
	}
	if _, ok, _ := journal.Lookup(context.Background(), published.ID); ok { //nolint:errcheck // memory journal
		t.Fatal("journal entry left for an account being erased")
	}
}

// TestConsolidationHandler_NoteErasedBetweenFactWritesStopsAndDiscardsThePlan:
// the note goes after the first of two facts is written. The second is not
// written, and the plan is discarded rather than left in flight or completed.
func TestConsolidationHandler_NoteErasedBetweenFactWritesStopsAndDiscardsThePlan(t *testing.T) {
	t.Parallel()
	store := &erasingFactStore{statefulFactStore: newStatefulFactStore(t), eraseAfterCreate: 1}
	ex := &fakeExtractor{candidates: []entities.FactCandidate{
		{Statement: "Dana keeps the key under the planter"},
		{Statement: "Dana's alarm code is 4417"},
	}}
	journal := newMemoryConsolidationJournal()
	h, published, events := erasureHandler(t, ex, store, journal, nil)
	store.erase = events.erase
	if err := h(context.Background(), published); err != nil {
		t.Fatalf("handler: %v", err)
	}
	if len(store.created) != 1 {
		t.Fatalf("facts written = %v; want only the one written before the erasure", store.created)
	}
	if _, ok, _ := journal.Lookup(context.Background(), published.ID); ok { //nolint:errcheck // memory journal
		t.Fatal("the plan of an erased note was left in the journal")
	}
}

// erasingFactStore runs erase right after the Nth create.
type erasingFactStore struct {
	*statefulFactStore
	eraseAfterCreate int
	erase            func()
}

func (e *erasingFactStore) Create(ctx context.Context, cmd CreateResourceCommand) (*entities.Resource, error) {
	res, err := e.statefulFactStore.Create(ctx, cmd)
	e.mu.Lock()
	n := e.creates
	e.mu.Unlock()
	if n == e.eraseAfterCreate {
		e.erase()
	}
	return res, err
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
