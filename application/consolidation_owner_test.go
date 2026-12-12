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
	"sync"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
)

// accountFactStore records the account each fact was written for.
type accountFactStore struct {
	*statefulFactStore
	mu       sync.Mutex
	accounts []string
}

func (s *accountFactStore) Create(ctx context.Context, cmd CreateResourceCommand) (*entities.Resource, error) {
	s.mu.Lock()
	s.accounts = append(s.accounts, writeAccountFrom(ctx))
	s.mu.Unlock()
	return s.statefulFactStore.Create(ctx, cmd)
}

// ownerHistoryHandler builds a consolidation handler for a note whose
// transaction names createdIn, and whose later history is later.
func ownerHistoryHandler(
	t *testing.T, store factStore, locks *fakeErasureLocks, createdIn string, later ...domain.EventEnvelope[any],
) (func(context.Context, domain.EventEnvelope[any]) error, domain.EventEnvelope[any]) {
	t.Helper()
	published, tx := episode("note", "urn:note:1", "tx1", "ev1")
	if createdIn != "" {
		tx[0].Payload.(map[string]any)["AccountID"] = createdIn
	}
	history := append(append([]domain.EventEnvelope[any]{}, tx...), later...)
	events := &fakeEventStore{
		tx:          map[string][]domain.EventEnvelope[any]{"tx1": tx},
		byAggregate: map[string][]domain.EventEnvelope[any]{"urn:note:1": history},
	}
	policy := &consolidationPolicy{
		eventStore: events, store: store, typeRepo: factTypeRepo(t), eligible: testEligible(),
		journal: newMemoryConsolidationJournal(), logger: noopLogger{},
		extractor: &fakeExtractor{candidates: []entities.FactCandidate{{Statement: "Dana keeps the key under the planter"}}},
	}
	if locks != nil {
		policy.erasures = locks
	}
	return policy.handle, published
}

func ownerEvent(eventType string, seq int, payload any) domain.EventEnvelope[any] {
	return domain.EventEnvelope[any]{
		ID: "ev-" + eventType, EventType: eventType, AggregateID: "urn:note:1", SequenceNo: seq,
		TransactionID: "tx-" + eventType, Payload: payload,
	}
}

// Copilot 4898122452: the account a fact is written for was read from the
// note's own transaction alone. A note written with no account and adopted
// later (Resource.AccountAssigned), or moved to another account
// (Resource.AccountAdopted), was replayed under its first owner: refused in
// shared mode, or written into the account it left. The owner is the one the
// note's whole history ends with.
func TestConsolidationHandler_WritesTheFactForTheNotesCurrentOwner(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, createdIn string
		later           []domain.EventEnvelope[any]
		want            string
	}{
		{"written with no account, adopted later", "",
			[]domain.EventEnvelope[any]{ownerEvent("Resource.AccountAssigned", 3, map[string]any{"AccountID": "acct-dana"})},
			"acct-dana"},
		{"moved to another account", "acct-old",
			[]domain.EventEnvelope[any]{ownerEvent("Resource.AccountAdopted", 3,
				map[string]any{"FromAccountID": "acct-old", "AccountID": "acct-new"})},
			"acct-new"},
		{"an assignment never replaces an owner", "acct-old",
			[]domain.EventEnvelope[any]{ownerEvent("Resource.AccountAssigned", 3, map[string]any{"AccountID": "acct-other"})},
			"acct-old"},
		{"a typed payload, as a store may decode it", "",
			[]domain.EventEnvelope[any]{ownerEvent("Resource.AccountAssigned", 3,
				entities.ResourceAccountAssigned{AccountID: "acct-typed"})},
			"acct-typed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := &accountFactStore{statefulFactStore: newStatefulFactStore(t)}
			h, published := ownerHistoryHandler(t, store, nil, tc.createdIn, tc.later...)
			if err := h(context.Background(), published); err != nil {
				t.Fatal(err)
			}
			if len(store.accounts) != 1 || store.accounts[0] != tc.want {
				t.Fatalf("facts written for %v, want one for %q", store.accounts, tc.want)
			}
		})
	}
}

// The erasure lock that drops an episode is the current owner's: a note that
// moved out of an account being erased is not that account's to drop.
func TestConsolidationHandler_TheErasureLockReadIsTheCurrentOwners(t *testing.T) {
	t.Parallel()
	moved := ownerEvent("Resource.AccountAdopted", 3, map[string]any{"FromAccountID": "acct-old", "AccountID": "acct-new"})

	locks := &fakeErasureLocks{}
	if err := locks.Lock(context.Background(), "acct-old", "agent-old"); err != nil {
		t.Fatal(err)
	}
	store := &accountFactStore{statefulFactStore: newStatefulFactStore(t)}
	h, published := ownerHistoryHandler(t, store, locks, "acct-old", moved)
	if err := h(context.Background(), published); err != nil {
		t.Fatal(err)
	}
	if len(store.accounts) != 1 || store.accounts[0] != "acct-new" {
		t.Fatalf("the old account's erasure dropped a note that moved out of it: facts %v", store.accounts)
	}

	locks = &fakeErasureLocks{}
	if err := locks.Lock(context.Background(), "acct-new", "agent-new"); err != nil {
		t.Fatal(err)
	}
	store = &accountFactStore{statefulFactStore: newStatefulFactStore(t)}
	h, published = ownerHistoryHandler(t, store, locks, "acct-old", moved)
	if err := h(context.Background(), published); err != nil {
		t.Fatal(err)
	}
	if len(store.accounts) != 0 {
		t.Fatalf("facts written for a note whose current account is being erased: %v", store.accounts)
	}
}

// movingExtractor answers like fakeExtractor, after appending event to the
// note's history: an adoption committed while the model was answering.
type movingExtractor struct {
	events *fakeEventStore
	event  domain.EventEnvelope[any]
}

func (m *movingExtractor) ExtractFacts(
	_ context.Context, _ entities.EpisodeObservation, _ []entities.ExistingFact,
) ([]entities.FactCandidate, error) {
	m.events.byAggregate["urn:note:1"] = append(m.events.byAggregate["urn:note:1"], m.event)
	return []entities.FactCandidate{{Statement: "Dana keeps the key under the planter"}}, nil
}

// Copilot 4900615021: the owner was read once, before the model call. A note
// moved to another account during the call had its fact written into the
// account it left, and that account's erasure lock was the one read. The owner
// is read again before each fact write.
func TestConsolidationHandler_ANoteMovedDuringTheModelCallGetsItsFactInItsNewAccount(t *testing.T) {
	t.Parallel()
	published, tx := episode("note", "urn:note:1", "tx1", "ev1")
	tx[0].Payload.(map[string]any)["AccountID"] = "acct-old"
	events := &fakeEventStore{
		tx:          map[string][]domain.EventEnvelope[any]{"tx1": tx},
		byAggregate: map[string][]domain.EventEnvelope[any]{"urn:note:1": append([]domain.EventEnvelope[any]{}, tx...)},
	}
	store := &accountFactStore{statefulFactStore: newStatefulFactStore(t)}
	policy := &consolidationPolicy{
		eventStore: events, store: store, typeRepo: factTypeRepo(t), eligible: testEligible(),
		journal: newMemoryConsolidationJournal(), logger: noopLogger{},
		extractor: &movingExtractor{events: events, event: ownerEvent("Resource.AccountAdopted", 3,
			map[string]any{"FromAccountID": "acct-old", "AccountID": "acct-new"})},
	}
	if err := policy.handle(context.Background(), published); err != nil {
		t.Fatal(err)
	}
	if len(store.accounts) != 1 || store.accounts[0] != "acct-new" {
		t.Fatalf("facts written for %v, want one for the note's new account acct-new", store.accounts)
	}
}
