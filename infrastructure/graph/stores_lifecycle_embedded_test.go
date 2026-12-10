//go:build oxigraph_embedded

package graph

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/graph/oxigraph"
)

// The lifecycle of wm-6h6rj9 against real embedded stores, where a store that
// is still open holds a RocksDB lock on its directory and the directory is not
// consistent on disk until the store closes.

func newEmbeddedLifecycleStores(
	t *testing.T, maxOpen int, migrations ...repositories.StoreMigration,
) *perAccountStores {
	t.Helper()
	f, err := buildPerAccountStores(t.TempDir(), provLogger{}, perAccountOptions{maxOpen: maxOpen, migrations: migrations})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func countTriples(t *testing.T, store repositories.KnowledgeGraphStore) string {
	t.Helper()
	res, err := store.Query(context.Background(), "SELECT (COUNT(*) AS ?n) WHERE { ?s ?p ?o }")
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if len(res.Bindings) != 1 {
		t.Fatalf("count returned %d rows", len(res.Bindings))
	}
	return res.Bindings[0]["n"].Value
}

func addTriple(t *testing.T, store repositories.KnowledgeGraphStore, subject string) {
	t.Helper()
	err := store.AddTriples(context.Background(), []repositories.Triple{{
		Subject: subject, Predicate: "https://schema.org/name", Object: `"x"`,
	}})
	if err != nil {
		t.Fatalf("add %s: %v", subject, err)
	}
}

// The export path of ADR D2: close, copy the directory, open the copy, and get
// the same answer.
func TestEmbeddedPerAccountStores_CloseAccountGivesACopyableDirectory(t *testing.T) {
	f := newEmbeddedLifecycleStores(t, 0)
	harbor, err := f.ForAccount(context.Background(), "harbor")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		addTriple(t, harbor, fmt.Sprintf("urn:recipe:%d", i))
	}
	want := countTriples(t, harbor)

	release, err := f.CloseAccount(context.Background(), "harbor")
	if err != nil {
		t.Fatalf("CloseAccount: %v", err)
	}
	// While held, a write is refused instead of reopening the directory.
	if err := harbor.AddTriples(context.Background(), []repositories.Triple{{
		Subject: "urn:recipe:held", Predicate: "https://schema.org/name", Object: `"x"`,
	}}); !errors.Is(err, repositories.ErrAccountStoreHeld) {
		t.Errorf("write during the hold = %v, want ErrAccountStoreHeld", err)
	}
	copied := filepath.Join(t.TempDir(), "harbor-export")
	if err := os.CopyFS(copied, os.DirFS(filepath.Join(f.base, "harbor"))); err != nil {
		t.Fatalf("copy: %v", err)
	}
	release()
	copyStore, err := oxigraph.NewEmbeddedStore(copied, provLogger{})
	if err != nil {
		t.Fatalf("open the copy: %v", err)
	}
	t.Cleanup(func() { _ = copyStore.(interface{ Close() error }).Close() })
	if got := countTriples(t, copyStore); got != want {
		t.Errorf("the copy counts %s triples, the original %s", got, want)
	}
	// The original reopens on its next use and still holds its data.
	if got := countTriples(t, harbor); got != want {
		t.Errorf("after the reopen the original counts %s, want %s", got, want)
	}
}

// With a cap of 1, two accounts written in turn close and reopen each other's
// stores through the RocksDB lock, concurrently, and lose nothing.
func TestEmbeddedPerAccountStores_CapOfOneUnderConcurrentWrites(t *testing.T) {
	f := newEmbeddedLifecycleStores(t, 1)
	const writes = 20
	var wg sync.WaitGroup
	errs := make(chan error, 2*writes)
	for _, id := range []string{"harbor", "cedar"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			for i := 0; i < writes; i++ {
				st, err := f.ForAccount(context.Background(), id)
				if err != nil {
					errs <- err
					continue
				}
				if err := st.AddTriples(context.Background(), []repositories.Triple{{
					Subject: fmt.Sprintf("urn:%s:%d", id, i), Predicate: "https://schema.org/name", Object: `"x"`,
				}}); err != nil {
					errs <- err
				}
			}
		}(id)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("write under the cap failed: %v", err)
	}
	for _, id := range []string{"harbor", "cedar"} {
		st, err := f.ForAccount(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if got := countTriples(t, st); got != fmt.Sprint(writes) {
			t.Errorf("%s counts %s triples, want %d", id, got, writes)
		}
	}
	f.mu.Lock()
	open := len(f.open)
	f.mu.Unlock()
	if open > 1 {
		t.Errorf("open stores = %d, want at most the cap of 1", open)
	}
}

// A real store opened at an older version runs its migration once.
func TestEmbeddedPerAccountStores_MigrationRunsOnceOnARealStore(t *testing.T) {
	runs := 0
	f := newEmbeddedLifecycleStores(t, 0, repositories.StoreMigration{To: 1,
		Apply: func(ctx context.Context, store repositories.KnowledgeGraphStore) error {
			runs++
			return store.AddTriples(ctx, []repositories.Triple{{
				Subject: "urn:migration:1", Predicate: "https://schema.org/name", Object: `"v1"`,
			}})
		}})
	// An older store: a brand-new empty one is stamped without migrating.
	dir := filepath.Join(f.base, "harbor")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, accountMarkerFile), []byte(accountMarkerContent), 0o600); err != nil {
		t.Fatal(err)
	}
	harbor, err := f.ForAccount(context.Background(), "harbor")
	if err != nil {
		t.Fatal(err)
	}
	if got := countTriples(t, harbor); got != "1" {
		t.Errorf("after the migration the store counts %s triples, want 1", got)
	}
	release, err := f.CloseAccount(context.Background(), "harbor")
	if err != nil {
		t.Fatal(err)
	}
	release()
	if got := countTriples(t, harbor); got != "1" {
		t.Errorf("after a reopen the store counts %s triples, want 1 (no second run)", got)
	}
	if runs != 1 {
		t.Errorf("the migration ran %d times, want once", runs)
	}
	b, err := os.ReadFile(filepath.Join(f.base, "harbor", accountMarkerFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != accountMarkerContent+"version 1\n" {
		t.Errorf("marker = %q, want version 1", b)
	}
}
