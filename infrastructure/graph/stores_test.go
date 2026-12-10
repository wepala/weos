package graph

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/fx/fxtest"

	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/graph/oxigraph"
	"github.com/wepala/weos/v3/internal/config"
)

func newTestPerAccountStores(t *testing.T) *perAccountStores {
	t.Helper()
	f, err := buildPerAccountStores(t.TempDir(), provLogger{}, perAccountOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// adopt puts store in f as the open store of accountID, as ForAccount would.
func adopt(f *perAccountStores, accountID string, store repositories.KnowledgeGraphStore) {
	e := &accountEntry{id: accountID, store: store}
	e.elem = f.lru.PushFront(e)
	f.open[accountID] = e
}

func TestIsSafeAccountID(t *testing.T) {
	cases := []struct {
		id   string
		safe bool
	}{
		{"local", true},
		{"2Nq8y3kFq9zK1abcDEF456ghijk", true}, // KSUID-shaped
		{"acct-01", true},
		{"a_b", true},
		{"", false},
		{"..", false},
		{"../other", false},
		{"a/b", false},
		{"a.b", false}, // dots are not in the allowed set
		{"a b", false},
		{"a\x00b", false},
		{"acct/../escape", false},
	}
	for _, c := range cases {
		if got := isSafeAccountID(c.id); got != c.safe {
			t.Errorf("isSafeAccountID(%q) = %v, want %v", c.id, got, c.safe)
		}
	}
}

func TestPerAccountStores_ForAccountEmptyIsErrNoAccount(t *testing.T) {
	f := newTestPerAccountStores(t)
	_, err := f.ForAccount(context.Background(), "")
	if !errors.Is(err, repositories.ErrNoAccount) {
		t.Fatalf("ForAccount(\"\") = %v, want ErrNoAccount", err)
	}
}

func TestPerAccountStores_ForAccountRejectsUnsafeID(t *testing.T) {
	f := newTestPerAccountStores(t)
	// A traversal id must be rejected before any store/dir is opened.
	if _, err := f.ForAccount(context.Background(), "../escape"); err == nil {
		t.Fatal("ForAccount with a traversal id should error")
	}
	if entries, _ := os.ReadDir(f.base); len(entries) != 0 {
		t.Fatalf("unsafe id must not create anything under base, found %d entries", len(entries))
	}
}

func TestPerAccountStores_TruncateRemovesOnlyMarkedAccountDirs(t *testing.T) {
	f := newTestPerAccountStores(t)
	// Account stores we created carry the marker file.
	for _, id := range []string{"harbor", "cedar"} {
		dir := filepath.Join(f.base, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, accountMarkerFile), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// An unrelated directory an operator keeps under a misconfigured base — with
	// a perfectly account-id-shaped name — must NOT be wiped, because we didn't
	// create it (no marker). This is Copilot's "postgresql" case.
	unrelatedDir := filepath.Join(f.base, "postgresql")
	if err := os.MkdirAll(unrelatedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unrelatedDir, "data"), []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	keepFile := filepath.Join(f.base, "operator-notes.txt")
	if err := os.WriteFile(keepFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := f.Truncate(context.Background()); err != nil {
		t.Fatalf("Truncate: %v", err)
	}

	if _, err := os.Stat(f.base); err != nil {
		t.Fatalf("base dir must survive Truncate: %v", err)
	}
	for _, id := range []string{"harbor", "cedar"} {
		if _, err := os.Stat(filepath.Join(f.base, id)); !os.IsNotExist(err) {
			t.Errorf("marked account dir %q should be removed by Truncate", id)
		}
	}
	if _, err := os.Stat(unrelatedDir); err != nil {
		t.Errorf("an unmarked directory (not ours) must survive Truncate, got %v", err)
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Errorf("a non-account file must survive Truncate: %v", err)
	}
}

func TestPerAccountStores_TruncateMissingBaseIsNil(t *testing.T) {
	f, err := buildPerAccountStores(filepath.Join(t.TempDir(), "does-not-exist"), provLogger{}, perAccountOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(context.Background()); err != nil {
		t.Fatalf("Truncate on missing base should be nil, got %v", err)
	}
}

func TestPerAccountStores_CloseEmptyIsNil(t *testing.T) {
	f := newTestPerAccountStores(t)
	if err := f.Close(); err != nil {
		t.Fatalf("Close on empty resolver should be nil, got %v", err)
	}
}

// TestProvideKnowledgeGraphStores_PerAccountMode pins the per-account boot in
// both builds: with the embedded backend it activates per-account isolation;
// without it (no oxigraph_embedded tag) it fail-safe degrades to an inactive nop
// store — the graph is off, not a crash — rather than silently running
// per-account against a missing backend.
func TestProvideKnowledgeGraphStores_PerAccountMode(t *testing.T) {
	cfg := config.Config{}
	cfg.Oxigraph.AccountStorePath = t.TempDir()
	stores := ProvideKnowledgeGraphStores(cfg, provLogger{}, fxtest.NewLifecycle(t))
	if oxigraph.EmbeddedAvailable() {
		if !stores.Active() {
			t.Error("with the embedded backend, per-account mode must be active")
		}
		if !stores.PerAccount() {
			t.Error("with the embedded backend, per-account mode must report PerAccount()")
		}
		return
	}
	if stores.Active() {
		t.Error("without the embedded backend, per-account mode must degrade to an inactive store")
	}
	if stores.PerAccount() {
		t.Error("a degraded nop fallback must not report per-account mode")
	}
}

func TestProvideKnowledgeGraphStores_SingleTenantUnchanged(t *testing.T) {
	// No AccountStorePath, no URL, no Path -> nop single store, PerAccount false.
	stores := ProvideKnowledgeGraphStores(config.Config{}, provLogger{}, fxtest.NewLifecycle(t))
	if stores.PerAccount() {
		t.Error("single-tenant config must not report per-account mode")
	}
	if stores.Active() {
		t.Error("unconfigured graph must be inactive")
	}
	// ForAccount ignores the account and returns the one store in single-tenant.
	got, err := stores.ForAccount(context.Background(), "ignored")
	if err != nil {
		t.Fatalf("single-tenant ForAccount should not error: %v", err)
	}
	if got == nil || got.Active() {
		t.Error("single-tenant ForAccount should return the (inactive nop) process store")
	}
}

// closableStore stands in for an embedded account store: DropAccount must
// close it before removing its directory, and forget it, so a later
// ForAccount cannot hand back a handle onto a directory that is gone.
type closableStore struct {
	nopStore
	closed bool
}

func (s *closableStore) Close() error { s.closed = true; return nil }

func TestPerAccountStores_DropAccountClosesAndRemovesOnlyThatAccount(t *testing.T) {
	f := newTestPerAccountStores(t)
	for _, id := range []string{"harbor", "cedar"} {
		dir := filepath.Join(f.base, id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, accountMarkerFile), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	open := &closableStore{}
	adopt(f, "harbor", open)

	if err := f.DropAccount(context.Background(), "harbor", []string{"urn:project:1"}); err != nil {
		t.Fatalf("DropAccount: %v", err)
	}
	if !open.closed {
		t.Error("the open store was not closed before its directory was removed")
	}
	if _, still := f.open["harbor"]; still {
		t.Error("the dropped store is still cached, so a later request would reopen a removed directory")
	}
	if _, err := os.Stat(filepath.Join(f.base, "harbor")); !os.IsNotExist(err) {
		t.Errorf("harbor's directory survived DropAccount (stat err %v)", err)
	}
	if _, err := os.Stat(filepath.Join(f.base, "cedar", accountMarkerFile)); err != nil {
		t.Errorf("cedar's directory was touched: %v", err)
	}
}

func TestPerAccountStores_DropAccountLeavesUnmarkedAndMissingDirs(t *testing.T) {
	f := newTestPerAccountStores(t)
	unmarked := filepath.Join(f.base, "postgresql")
	if err := os.MkdirAll(unmarked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unmarked, "data"), []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.DropAccount(context.Background(), "postgresql", nil); err != nil {
		t.Fatalf("DropAccount on an unmarked directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unmarked, "data")); err != nil {
		t.Errorf("an unmarked directory (not ours) must survive DropAccount, got %v", err)
	}
	if err := f.DropAccount(context.Background(), "never-opened", nil); err != nil {
		t.Fatalf("DropAccount on a missing directory must be nil, got %v", err)
	}
	if err := f.DropAccount(context.Background(), "../escape", nil); err == nil {
		t.Fatal("DropAccount accepted an unsafe account id")
	}
}
