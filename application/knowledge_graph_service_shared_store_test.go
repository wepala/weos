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
	"slices"
	"strings"
	"testing"

	"github.com/wepala/weos/v3/domain/repositories"
	weosgorm "github.com/wepala/weos/v3/infrastructure/database/gorm"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
)

// The store's fence reader is one the graph guard can ask; without this the
// guard would refuse every free-form query on an armed shared store.
var _ otherAccountsProber = (*weosgorm.AccountFenceReader)(nil)

// ownersReader is a fence reader that knows which accounts own records and
// which accounts exist, and answers HoldsRecordsOfOtherAccounts and
// HoldsOtherAccounts from them.
type ownersReader struct {
	fenceReader
	owners   []string
	existing []string
	err      error
	asked    [][]string
}

func (r *ownersReader) HoldsOtherAccounts(_ context.Context, accounts []string) (bool, error) {
	if r.err != nil {
		return false, r.err
	}
	for _, a := range r.existing {
		if !slices.Contains(accounts, a) {
			return true, nil
		}
	}
	return false, nil
}

func (r *ownersReader) HoldsRecordsOfOtherAccounts(_ context.Context, accounts []string) (bool, error) {
	r.asked = append(r.asked, append([]string(nil), accounts...))
	if r.err != nil {
		return false, r.err
	}
	for _, o := range r.owners {
		if !slices.Contains(accounts, o) {
			return true, nil
		}
	}
	return false, nil
}

// twoAccounts holds the accounts acct-mara and acct-dana, which own records
// beside the instance's.
func twoAccounts() *ownersReader {
	return &ownersReader{
		owners:   []string{"acct-mara", "acct-dana", InstanceAccountID},
		existing: []string{"acct-mara", "acct-dana"},
	}
}

// oneAccount holds the one account acct-mara, which owns records beside the
// instance's.
func oneAccount() *ownersReader {
	return &ownersReader{owners: []string{"acct-mara", InstanceAccountID}, existing: []string{"acct-mara"}}
}

// danaRecordsDeleted holds acct-mara and acct-dana, but every record of
// acct-dana is gone: ResourceRepository.Delete removes a row at once, and the
// graph's projection removes its facts later.
func danaRecordsDeleted() *ownersReader {
	return &ownersReader{owners: []string{"acct-mara", InstanceAccountID}, existing: []string{"acct-mara", "acct-dana"}}
}

// sharedStoreKG is a graph service whose resource service reads through a
// fence with the given mode, armed state and reader. The resource repository
// answers only Mara's task and fact as readable, as an armed fence does for
// Mara.
func sharedStoreKG(
	mode string, armed bool, reader repositories.AccountFenceReader, stores repositories.KnowledgeGraphStores,
) KnowledgeGraphService {
	fence := NewAccountFence(mode, reader, &errorLog{}, nil)
	fence.armed.Store(armed)
	rsvc := &resourceService{
		repo:   &accessibleIDsRepo{allowed: []string{"urn:task:mara-1", "urn:fact:mara-2"}},
		fence:  fence,
		logger: &errorLog{},
	}
	return &knowledgeGraphService{stores: stores, resource: rsvc, logger: noopLogger{}}
}

// crossAccountQuery is the query of Copilot review 6319277737 on
// wepala/weos#598: it names a task the caller may read, and joins it to
// another account's email through ?other, which it does not return.
const crossAccountQuery = "SELECT ?s ?email WHERE { VALUES ?s { <urn:task:mara-1> } " +
	"?other <https://schema.org/email> ?email }"

// crossAccountStore answers as a store holding both accounts' facts would
// answer crossAccountQuery: Mara's task beside Dana's email.
func crossAccountStore() *queryRecordingStore {
	return &queryRecordingStore{active: true, response: repositories.KGQueryResult{
		Vars: []string{"s", "email"},
		Bindings: []map[string]repositories.KGTerm{{
			"s":     {Type: repositories.KGTermIRI, Value: "urn:task:mara-1"},
			"email": {Type: repositories.KGTermLiteral, Value: "dana@example.com"},
		}},
	}}
}

// guardedCallers are the two kinds of guarded caller: work named for an
// account with nobody behind it (the stdio server started with --account),
// and a member signed in to the account.
func guardedCallers() map[string]context.Context {
	return map[string]context.Context{
		"named for an account": SystemForAccount(context.Background(), "acct-mara", ""),
		"signed-in member": auth.ContextWithAgent(context.Background(), &auth.Identity{
			AgentID: "mara", AccountIDs: []string{"acct-mara"}, ActiveAccountID: "acct-mara",
		}),
	}
}

// TestKGService_FreeFormQueryRefusedWhenTheStoreHoldsAnotherAccount pins
// Copilot review 6319277737 on wepala/weos#598. Armed, on one graph store
// that holds more than one account's facts, the row filter cannot make a
// free-form query safe: a variable the query does not return can join to any
// account's facts. So a guarded caller's free-form query is refused before it
// reaches the store, and the refusal names the structured tools to use.
func TestKGService_FreeFormQueryRefusedWhenTheStoreHoldsAnotherAccount(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{config.AccountModeSingle, config.AccountModeShared} {
		for name, ctx := range guardedCallers() {
			store := crossAccountStore()
			svc := sharedStoreKG(mode, true, twoAccounts(), repositories.NewSingleKnowledgeGraphStores(store))
			res, err := svc.Query(ctx, crossAccountQuery)
			if !errors.Is(err, ErrKGQueryNotPermitted) {
				t.Errorf("%s, %s: Query = %+v, %v; want ErrKGQueryNotPermitted", mode, name, res.Bindings, err)
				continue
			}
			if len(store.queries) != 0 {
				t.Errorf("%s, %s: the query reached the store %d times, want none", mode, name, len(store.queries))
			}
			for _, tool := range []string{"kg_search_entities", "kg_expand_entity", "kg_find_path", "kg_describe_class"} {
				if !strings.Contains(err.Error(), tool) {
					t.Errorf("%s, %s: the refusal does not name %s: %q", mode, name, tool, err)
				}
			}
		}
	}
}

// TestKGService_FreeFormQueryRefusedWhileAnotherAccountExists pins Copilot
// review 6319607464 on wepala/weos#598. ResourceRepository.Delete removes the
// last record of another account at once, while the graph's projection
// removes its facts later; in that gap no record names the other account, but
// the store still holds its facts. An account that exists counts as one the
// store may hold facts of — an account erasure drops its graph before it
// removes the account row — so the query is refused while it exists.
func TestKGService_FreeFormQueryRefusedWhileAnotherAccountExists(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{config.AccountModeSingle, config.AccountModeShared} {
		for name, ctx := range guardedCallers() {
			store := crossAccountStore()
			svc := sharedStoreKG(mode, true, danaRecordsDeleted(), repositories.NewSingleKnowledgeGraphStores(store))
			res, err := svc.Query(ctx, crossAccountQuery)
			if !errors.Is(err, ErrKGQueryNotPermitted) {
				t.Errorf("%s, %s: Query = %+v, %v; want ErrKGQueryNotPermitted", mode, name, res.Bindings, err)
				continue
			}
			if len(store.queries) != 0 {
				t.Errorf("%s, %s: the query reached the store %d times, want none", mode, name, len(store.queries))
			}
		}
	}
}

// TestKGService_FreeFormQueryRefusedForAMemberOfAnotherAccount pins that the
// exception below is for the caller's own account: a member of a new account
// on an instance whose records are all another account's is refused too.
func TestKGService_FreeFormQueryRefusedForAMemberOfAnotherAccount(t *testing.T) {
	t.Parallel()
	ctx := auth.ContextWithAgent(context.Background(), &auth.Identity{
		AgentID: "dana", AccountIDs: []string{"acct-dana"}, ActiveAccountID: "acct-dana",
	})
	store := crossAccountStore()
	svc := sharedStoreKG(config.AccountModeShared, true, oneAccount(), repositories.NewSingleKnowledgeGraphStores(store))
	if _, err := svc.Query(ctx, crossAccountQuery); !errors.Is(err, ErrKGQueryNotPermitted) {
		t.Errorf("Query = %v, want ErrKGQueryNotPermitted", err)
	}
	if len(store.queries) != 0 {
		t.Errorf("the query reached the store %d times, want none", len(store.queries))
	}
}

// TestKGService_FreeFormQueryKeptWhenTheStoreHoldsOnlyTheCallersAccount pins
// the exception: when no other account exists and no record names an account
// other than the caller's and the instance's, the one store holds only facts
// the caller's account may hold, and its owner keeps free-form queries.
func TestKGService_FreeFormQueryKeptWhenTheStoreHoldsOnlyTheCallersAccount(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{config.AccountModeSingle, config.AccountModeShared} {
		for name, ctx := range guardedCallers() {
			reader := oneAccount()
			store := crossAccountStore()
			svc := sharedStoreKG(mode, true, reader, repositories.NewSingleKnowledgeGraphStores(store))
			res, err := svc.Query(ctx, crossAccountQuery)
			if err != nil {
				t.Errorf("%s, %s: Query = %v, want the store's answer", mode, name, err)
				continue
			}
			if len(res.Bindings) != 1 || len(store.queries) != 1 {
				t.Errorf("%s, %s: rows = %+v, queries = %d; want the one row from one query",
					mode, name, res.Bindings, len(store.queries))
			}
			if len(reader.asked) != 1 || !slices.Equal(reader.asked[0], []string{"acct-mara", InstanceAccountID}) {
				t.Errorf("%s, %s: asked = %v, want the caller's account and the instance's", mode, name, reader.asked)
			}
		}
	}
}

// TestKGService_FreeFormQueryRefusedWhenTheOwnersCannotBeRead pins that the
// guard fails closed: a reader that cannot answer, or a fence with no reader
// that can, refuses rather than guesses. A failed read is not passed on.
func TestKGService_FreeFormQueryRefusedWhenTheOwnersCannotBeRead(t *testing.T) {
	t.Parallel()
	failing := &ownersReader{err: errors.New("sql: no such table: resources at /var/db/weos.db")}
	for name, reader := range map[string]repositories.AccountFenceReader{
		"failing reader":   failing,
		"reader can't say": &fenceReader{accounts: []string{"acct-mara"}},
	} {
		for caller, ctx := range guardedCallers() {
			store := crossAccountStore()
			svc := sharedStoreKG(config.AccountModeSingle, true, reader, repositories.NewSingleKnowledgeGraphStores(store))
			_, err := svc.Query(ctx, crossAccountQuery)
			if err == nil {
				t.Errorf("%s, %s: Query answered, want a refusal", name, caller)
				continue
			}
			if strings.Contains(err.Error(), "/var/db") {
				t.Errorf("%s, %s: the error carries the store's detail: %q", name, caller, err)
			}
			if len(store.queries) != 0 {
				t.Errorf("%s, %s: the query reached the store %d times, want none", name, caller, len(store.queries))
			}
		}
	}
}

// TestKGService_FreeFormQueryUnchangedOutsideAnArmedSharedStore pins what the
// refusal leaves alone, on an instance whose records name two accounts: an
// unarmed fence, ACCOUNT_MODE=off, the true system (no identity and no
// account named), and per-account store mode, where the store is the fence.
func TestKGService_FreeFormQueryUnchangedOutsideAnArmedSharedStore(t *testing.T) {
	t.Parallel()
	signedIn := guardedCallers()["signed-in member"]
	named := guardedCallers()["named for an account"]
	cases := []struct {
		name   string
		mode   string
		armed  bool
		ctx    context.Context
		perAcc bool
	}{
		{"unarmed single, named", config.AccountModeSingle, false, named, false},
		{"unarmed shared, signed in", config.AccountModeShared, false, signedIn, false},
		{"off, named", config.AccountModeOff, true, named, false},
		{"off, signed in", config.AccountModeOff, true, signedIn, false},
		{"system, armed", config.AccountModeShared, true, context.Background(), false},
		{"per-account store, armed, named", config.AccountModeShared, true, named, true},
		{"per-account store, armed, signed in", config.AccountModeShared, true, signedIn, true},
	}
	for _, c := range cases {
		store := crossAccountStore()
		stores := repositories.NewSingleKnowledgeGraphStores(store)
		if c.perAcc {
			stores = &fakeStores{perAccount: true, active: true, store: store}
		}
		reader := twoAccounts()
		res, err := sharedStoreKG(c.mode, c.armed, reader, stores).Query(c.ctx, crossAccountQuery)
		if err != nil || len(res.Bindings) != 1 {
			t.Errorf("%s: Query = %+v, %v; want the store's row", c.name, res.Bindings, err)
		}
		if len(reader.asked) != 0 {
			t.Errorf("%s: the owners were read %d times, want none", c.name, len(reader.asked))
		}
	}
}

// TestKGService_StructuredToolsKeepWorkingOnAStoreHoldingTwoAccounts pins
// that the refusal is of free-form queries only: the structured tools build
// their own shapes and go through FilterAccessibleResourceIDs.
func TestKGService_StructuredToolsKeepWorkingOnAStoreHoldingTwoAccounts(t *testing.T) {
	t.Parallel()
	mara := repositories.KGTerm{Type: repositories.KGTermIRI, Value: "urn:task:mara-1"}
	for name, ctx := range guardedCallers() {
		store := &queryRecordingStore{active: true, response: repositories.KGQueryResult{
			Triples: []repositories.Triple{{
				Subject: "urn:task:mara-1", Predicate: "https://schema.org/name", Object: "Plan the trip",
			}},
			Bindings: []map[string]repositories.KGTerm{{
				"s": mara, "p": {Type: repositories.KGTermIRI, Value: "https://schema.org/name"},
			}},
		}}
		svc := sharedStoreKG(config.AccountModeShared, true, twoAccounts(), repositories.NewSingleKnowledgeGraphStores(store))
		if triples, err := svc.ExpandEntity(ctx, "urn:task:mara-1", 1); err != nil || len(triples) != 1 {
			t.Errorf("%s: ExpandEntity = %v, %v", name, triples, err)
		}
		if found, err := svc.SearchEntities(ctx, "trip", "", 10); err != nil || len(found) != 1 {
			t.Errorf("%s: SearchEntities = %v, %v", name, found, err)
		}
		if path, err := svc.FindPath(ctx, "urn:task:mara-1", "https://schema.org/Thing", 2); err != nil || len(path) != 1 {
			t.Errorf("%s: FindPath = %v, %v", name, path, err)
		}
		if desc, err := svc.DescribeClass(ctx, "https://schema.org/Action", 1); err != nil || len(desc.Predicates) != 1 {
			t.Errorf("%s: DescribeClass = %+v, %v", name, desc, err)
		}
	}
}

// TestKGService_RecallKeepsWorkingOnAStoreHoldingTwoAccounts pins that memory
// recall and lexical search's supersession check, which build their own
// shapes over the free-form entry point, are not refused with it: each row
// they read carries the fact's IRI, which the row filter checks.
func TestKGService_RecallKeepsWorkingOnAStoreHoldingTwoAccounts(t *testing.T) {
	t.Parallel()
	for name, ctx := range guardedCallers() {
		store := &queryRecordingStore{active: true, response: repositories.KGQueryResult{
			Vars: []string{"fact", "statement"},
			Bindings: []map[string]repositories.KGTerm{{
				"fact":      {Type: repositories.KGTermIRI, Value: "urn:task:mara-1"},
				"statement": {Type: repositories.KGTermLiteral, Value: "Mara likes window seats"},
			}},
		}}
		svc := sharedStoreKG(config.AccountModeShared, true, twoAccounts(), repositories.NewSingleKnowledgeGraphStores(store))
		facts, err := NewMemoryRecall(svc, &fakeWorkingMemory{}).Recall(ctx, RecallQuery{})
		if err != nil || len(facts) != 1 {
			t.Errorf("%s: Recall = %+v, %v; want the one fact", name, facts, err)
		}
		hits, err := (&lexicalSearch{kg: svc}).dropSupersededFacts(ctx, []repositories.LexicalHit{{ID: "urn:fact:mara-2"}})
		if err != nil || len(hits) != 1 {
			t.Errorf("%s: dropSupersededFacts = %+v, %v; want the hit kept", name, hits, err)
		}
	}
}
