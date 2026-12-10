package repositories

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// ErrNoAccount is returned by KnowledgeGraphStores.ForAccount when per-account
// mode is enabled but the caller passed an empty account id. Callers resolve
// the account (and decide fail-closed vs. the local graph) before asking for a
// store, so an empty id reaching the factory is a programming error, not a
// routing decision.
var ErrNoAccount = errors.New("knowledge graph: no account for per-account store")

// KnowledgeGraphStores resolves which KnowledgeGraphStore a caller or a
// projected event should use. It is the seam that makes many-accounts-in-one-
// process isolation possible without changing the KnowledgeGraphStore interface:
//
//   - In SINGLE-TENANT mode (one embedded Path, one HTTP URL, or nop) it always
//     returns the one process store, ignoring the account — behavior is
//     identical to before per-account mode existed.
//   - In PER-ACCOUNT mode it lazily opens and caches one embedded store per
//     account under a base directory, so a query for account A can never see
//     account B's graph.
type KnowledgeGraphStores interface {
	// Active reports whether any real backend is wired (false for pure nop),
	// so registration can skip the projector/tools entirely when the graph is
	// off.
	Active() bool

	// PerAccount reports whether per-account isolation is enabled. Call sites
	// use it to decide whether to resolve an account before querying and how to
	// handle a missing one (fail closed vs. the local graph).
	PerAccount() bool

	// ForAccount returns the store for accountID, opening it lazily in
	// per-account mode. In single-tenant mode accountID is ignored and the one
	// process store is returned. In per-account mode an empty accountID returns
	// ErrNoAccount (fail closed) — callers must resolve the account first.
	ForAccount(ctx context.Context, accountID string) (KnowledgeGraphStore, error)

	// Truncate clears every graph for a checkpoint-reset rebuild: the single
	// store in single-tenant mode, every account store (open or on disk) in
	// per-account mode. The subsequent replay re-projects each event into the
	// owning account's store.
	Truncate(ctx context.Context) error

	// DropAccount removes everything the graph holds for one account, as part
	// of erasing it. In per-account mode that is the account's store: it is
	// closed if open and its directory removed, but only when the directory
	// carries the marker this package writes, so a misconfigured base can
	// never delete a directory it did not create. In single-tenant mode the
	// account has no store of its own, so each of subjects — the account's
	// resource URNs — is removed from the shared graph instead. A store that
	// is not active drops nothing and reports no error.
	DropAccount(ctx context.Context, accountID string, subjects []string) error

	// Close releases every open store (flush + unlock). Registered on the fx
	// OnStop hook so restarts reopen cleanly without stale directory locks.
	Close() error
}

// NewSingleKnowledgeGraphStores adapts one KnowledgeGraphStore to the
// KnowledgeGraphStores interface for single-tenant mode: ForAccount ignores the
// account and always returns the wrapped store, Truncate clears it, and Close is
// a no-op (the wrapped store's own closer is registered separately by the
// provider that built it). Kept here — rather than in the infrastructure graph
// package — so both the provider and the application/service unit tests can wrap
// a store without importing the embedded backend.
func NewSingleKnowledgeGraphStores(store KnowledgeGraphStore) KnowledgeGraphStores {
	return singleStores{store: store}
}

type singleStores struct {
	store KnowledgeGraphStore
}

func (s singleStores) Active() bool { return s.store != nil && s.store.Active() }

func (s singleStores) PerAccount() bool { return false }

func (s singleStores) ForAccount(_ context.Context, _ string) (KnowledgeGraphStore, error) {
	return s.store, nil
}

func (s singleStores) Truncate(ctx context.Context) error {
	if s.store == nil {
		return nil
	}
	return s.store.Clear(ctx)
}

// DropAccount removes each subject from the one shared store. The account id
// is not needed: a single-tenant graph keys nothing by account, so the
// account's resource URNs are the only handle on what it holds.
//
// A resource is projected as a JSON-LD document, so what the graph holds for
// it is more than the triples off its own URN: an ingredient list, a
// nutrition block, a step — anything nested without an @id of its own — is a
// blank node reachable only from that URN, and another resource may point at
// the URN as an object. Both go with it (wm-fo2f9): the blank nodes reachable
// through blank nodes only, deepest first so each level is still reachable
// when its turn comes, then every triple with the URN as object, then the
// URN's own triples. A nested node that carries an @id of its own is an IRI
// and cannot be told from a link to another resource, so it is left.
func (s singleStores) DropAccount(ctx context.Context, _ string, subjects []string) error {
	if s.store == nil || !s.store.Active() {
		return nil
	}
	for _, subject := range subjects {
		if !safeIRI(subject) {
			return fmt.Errorf("knowledge graph: refusing to drop %q, which is not a plain IRI", subject)
		}
		if err := RemoveNestedNodes(ctx, s.store, subject); err != nil {
			return err
		}
		if err := s.store.Update(ctx, fmt.Sprintf("DELETE WHERE { ?s ?p <%s> }", subject)); err != nil {
			return fmt.Errorf("knowledge graph: remove the triples pointing at %s: %w", subject, err)
		}
		if err := s.store.RemoveSubject(ctx, subject); err != nil {
			return err
		}
	}
	return nil
}

// RemoveNestedNodes removes from store the blank nodes nested below
// subject: every blank node reachable from it through blank nodes only,
// deepest first so each level is still reachable when its turn comes. These
// are the parts of a resource's JSON-LD document that carry no @id of their
// own — an ingredient list, a nutrition block, a step — and that nothing but
// the resource reaches. The resource's own triples, the triples of other
// resources that point at it, and a nested node with an @id of its own (an
// IRI, which cannot be told from a link to another resource) are left.
// Callers remove the subject itself afterwards.
func RemoveNestedNodes(ctx context.Context, store KnowledgeGraphStore, subject string) error {
	if !safeIRI(subject) {
		return fmt.Errorf("knowledge graph: refusing to remove the nested nodes of %q, which is not a plain IRI", subject)
	}
	for depth := nestedNodeDepth; depth >= 1; depth-- {
		if err := store.Update(ctx, deleteNestedNodes(subject, depth)); err != nil {
			return fmt.Errorf("knowledge graph: remove the nested nodes of %s: %w", subject, err)
		}
	}
	return nil
}

// nestedNodeDepth is how many levels of blank nodes below a resource the drop
// reaches. A resource document nests a few levels at most; anything deeper
// than this is left, and documented as such.
const nestedNodeDepth = 8

// deleteNestedNodes is the SPARQL update that removes the outgoing triples of
// every blank node exactly depth hops below subject, where every hop lands on
// a blank node. SPARQL cannot name a blank node from a query result, so the
// nodes are reached by pattern rather than by label.
func deleteNestedNodes(subject string, depth int) string {
	var where strings.Builder
	fmt.Fprintf(&where, "<%s> ?q1 ?b1 . FILTER(isBlank(?b1))", subject)
	for i := 2; i <= depth; i++ {
		fmt.Fprintf(&where, " ?b%d ?q%d ?b%d . FILTER(isBlank(?b%d))", i-1, i, i, i)
	}
	return fmt.Sprintf("DELETE { ?b%d ?p ?o } WHERE { %s ?b%d ?p ?o }", depth, where.String(), depth)
}

// safeIRI reports whether the subject can be written between angle brackets
// in a SPARQL update without changing its meaning.
func safeIRI(subject string) bool {
	return subject != "" && !strings.ContainsAny(subject, "<>\"{}|^`\\ \t\n\r")
}

// Close is a no-op: the wrapped store's io.Closer (if any) is registered on the
// fx lifecycle by the provider that opened it, so closing here would double-close.
func (s singleStores) Close() error {
	return nil
}

// CloseAccount is a no-op: a single-tenant graph has no store of its own per
// account, so there is nothing to close or hold for one account, and release
// does nothing. See AccountStoreCloser.
func (s singleStores) CloseAccount(_ context.Context, _ string) (func(), error) {
	return func() {}, nil
}

// KnowledgeGraphStore is the storage-agnostic interface used by the optional
// knowledge-graph projection and the `knowledge-graph` MCP tool group. The
// active implementation is Oxigraph over HTTP, but the interface intentionally
// avoids any Oxigraph-specific types so a future swap (Jena Fuseki, GraphDB,
// in-memory) is a provider change, not a rewrite.
//
// All terms (subjects, predicates, objects) are passed as already-formatted
// strings — IRIs as-is, literals as their lexical form. Callers that need
// typed/language-tagged literals should serialize them in N-Triples form
// (e.g. `"foo"@en`, `"42"^^<http://www.w3.org/2001/XMLSchema#integer>`).
type KnowledgeGraphStore interface {
	// Active reports whether the store is wired to a real backend. The nop
	// implementation returns false so call sites can short-circuit work
	// (e.g. skip building triples) without nil-checks.
	Active() bool

	// AddTriples inserts triples into the default graph. Idempotent: re-adding
	// an existing triple is a no-op. Empty input is a no-op.
	AddTriples(ctx context.Context, triples []Triple) error

	// RemoveTriples removes the given triples from the default graph. Missing
	// triples are tolerated.
	RemoveTriples(ctx context.Context, triples []Triple) error

	// RemoveSubject removes every triple whose subject matches `subject`.
	// Used by the Resource.Deleted projector to drop a whole resource at once.
	RemoveSubject(ctx context.Context, subject string) error

	// Query executes a SPARQL SELECT, ASK, CONSTRUCT, or DESCRIBE query.
	Query(ctx context.Context, sparql string) (KGQueryResult, error)

	// Update executes a SPARQL UPDATE (INSERT/DELETE/CLEAR/etc.). Used
	// internally by ontology-loading and backfill paths; not exposed to the
	// LLM through MCP.
	Update(ctx context.Context, sparql string) error

	// LoadOntology bulk-loads serialized RDF data (e.g. a JSON-LD `@context`
	// or a Turtle ontology) into the default graph. format is the IANA media
	// type, e.g. "text/turtle", "application/n-triples", "application/ld+json".
	LoadOntology(ctx context.Context, format string, body []byte) error

	// Clear removes every triple in the default graph. Used by the oxigraph
	// subscriber's checkpoint-reset rebuild path (worker checkpoint reset
	// --truncate / OXIGRAPH_REBUILD) to clear the graph before replay.
	Clear(ctx context.Context) error

	// IsEmpty reports whether the default graph has zero triples.
	IsEmpty(ctx context.Context) (bool, error)
}

// KGTermType enumerates the kind of an RDF term in a binding.
type KGTermType string

const (
	KGTermIRI     KGTermType = "uri"
	KGTermLiteral KGTermType = "literal"
	KGTermBlank   KGTermType = "bnode"
)

// KGTerm is a single RDF term in a query binding. Datatype/Lang are populated
// only for literals and only when present in the underlying response.
type KGTerm struct {
	Type     KGTermType
	Value    string
	Datatype string
	Lang     string
}

// KGQueryResult is the shape of a SPARQL query response, normalized across
// SELECT/ASK/CONSTRUCT/DESCRIBE.
type KGQueryResult struct {
	// Vars lists the projected variable names for SELECT queries (in order).
	Vars []string
	// Bindings is the row set for SELECT queries: each map keys the variable
	// name (without leading `?`) to its bound term.
	Bindings []map[string]KGTerm
	// Boolean is set for ASK queries; nil for other forms.
	Boolean *bool
	// Triples is set for CONSTRUCT/DESCRIBE queries; nil for other forms.
	Triples []Triple
}
