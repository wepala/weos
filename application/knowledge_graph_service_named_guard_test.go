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
	"errors"
	"testing"

	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"
)

// namedGuardKG is a graph service over ONE store, whose resource service
// reads through a fence that is armed when armed is set. The resource
// repository answers only urn:task:mara-1 as readable, as an armed fence does
// for work named for acct-mara. Every record is acct-mara's or the
// instance's, so a free-form query reaches the guards below rather than the
// refusal of a store holding another account
// (knowledge_graph_service_shared_store_test.go).
func namedGuardKG(
	mode string, armed bool, stores repositories.KnowledgeGraphStores,
) KnowledgeGraphService {
	fence := NewAccountFence(mode, oneAccount(), &errorLog{}, nil)
	fence.armed.Store(armed)
	rsvc := &resourceService{
		repo:   &accessibleIDsRepo{allowed: []string{"urn:task:mara-1"}},
		fence:  fence,
		logger: &errorLog{},
	}
	return &knowledgeGraphService{stores: stores, resource: rsvc, logger: noopLogger{}}
}

// namedGuardStore answers every query with one literal-only row (an email,
// with no IRI the filter could remove), one row naming the account's own
// task, and true for an ASK.
func namedGuardStore() *queryRecordingStore {
	yes := true
	return &queryRecordingStore{active: true, response: repositories.KGQueryResult{
		Boolean: &yes,
		Bindings: []map[string]repositories.KGTerm{
			{"email": {Type: repositories.KGTermLiteral, Value: "dana@example.com"}},
			{"s": {Type: repositories.KGTermIRI, Value: "urn:task:mara-1"}},
		},
	}}
}

const namedGuardLiteralQuery = "SELECT ?email WHERE { ?s <https://schema.org/email> ?email }"

// TestKGService_ArmedNamedAccountIsGuardedOnASingleStore pins the Copilot
// finding on wepala/weos#598: armed, work named for an account with no person
// behind it (the stdio server started with --account) is guarded like a
// signed-in caller when one graph store holds every account. Without the
// guards, ASK and COUNT answer over the whole store and a literal-only
// projection returns another account's values.
func TestKGService_ArmedNamedAccountIsGuardedOnASingleStore(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{config.AccountModeSingle, config.AccountModeShared} {
		ctx := SystemForAccount(context.Background(), "acct-mara", "")
		for _, q := range []string{
			"ASK { ?s <https://schema.org/email> ?o }",
			"SELECT (COUNT(?s) AS ?n) WHERE { ?s <https://schema.org/email> ?o }",
			"SELECT ?p WHERE { <urn:task:dana-1> ?p ?o }",
		} {
			store := namedGuardStore()
			svc := namedGuardKG(mode, true, repositories.NewSingleKnowledgeGraphStores(store))
			if _, err := svc.Query(ctx, q); !errors.Is(err, ErrKGQueryNotPermitted) {
				t.Errorf("%s: Query(%q) = %v, want ErrKGQueryNotPermitted", mode, q, err)
			}
			if len(store.queries) != 0 {
				t.Errorf("%s: Query(%q) reached the store %d times, want none", mode, q, len(store.queries))
			}
		}

		store := namedGuardStore()
		svc := namedGuardKG(mode, true, repositories.NewSingleKnowledgeGraphStores(store))
		res, err := svc.Query(ctx, namedGuardLiteralQuery)
		if err != nil {
			t.Fatalf("%s: Query: %v", mode, err)
		}
		if len(res.Bindings) != 1 || res.Bindings[0]["s"].Value != "urn:task:mara-1" {
			t.Errorf("%s: rows = %+v, want only the row naming the account's own task", mode, res.Bindings)
		}
	}
}

// TestKGService_NamedAccountGuardKeepsWhatItDidElsewhere pins what the guard
// above leaves alone: an unarmed fence (ACCOUNT_MODE=off included), the true
// system (no identity and no account named), and per-account store mode,
// where the account's own store is the fence.
func TestKGService_NamedAccountGuardKeepsWhatItDidElsewhere(t *testing.T) {
	t.Parallel()
	named := SystemForAccount(context.Background(), "acct-mara", "")
	cases := []struct {
		name   string
		mode   string
		armed  bool
		ctx    context.Context
		perAcc bool
	}{
		{"unarmed single", config.AccountModeSingle, false, named, false},
		{"off", config.AccountModeOff, true, named, false},
		{"system, armed", config.AccountModeShared, true, context.Background(), false},
		{"per-account store, armed", config.AccountModeShared, true, named, true},
	}
	for _, c := range cases {
		newSvc := func(store *queryRecordingStore) KnowledgeGraphService {
			stores := repositories.NewSingleKnowledgeGraphStores(store)
			if c.perAcc {
				stores = &fakeStores{perAccount: true, active: true, store: store}
			}
			return namedGuardKG(c.mode, c.armed, stores)
		}

		store := namedGuardStore()
		res, err := newSvc(store).Query(c.ctx, "ASK { ?s <https://schema.org/email> ?o }")
		if err != nil || res.Boolean == nil || !*res.Boolean {
			t.Errorf("%s: ASK = %v, %v; want the store's answer", c.name, res.Boolean, err)
		}

		store = namedGuardStore()
		if _, err := newSvc(store).Query(c.ctx, "SELECT (COUNT(?s) AS ?n) WHERE { ?s ?p ?o }"); err != nil {
			t.Errorf("%s: COUNT = %v, want it to reach the store", c.name, err)
		}

		store = namedGuardStore()
		res, err = newSvc(store).Query(c.ctx, namedGuardLiteralQuery)
		if err != nil {
			t.Fatalf("%s: Query: %v", c.name, err)
		}
		if len(res.Bindings) != 2 {
			t.Errorf("%s: rows = %+v, want both rows (the literal-only row kept)", c.name, res.Bindings)
		}
	}
}
