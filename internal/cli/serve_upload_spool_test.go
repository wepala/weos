package cli

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A read-through spool a crashed process left behind in an account's
// read-through folder is removed when the server starts, and nothing else in
// the upload folder is touched. Finding wm-0ym608 (a).
func TestServe_StartSweepsLeftoverReadThroughSpools(t *testing.T) {
	cfg := erasureTestConfig(t)
	leftover := filepath.Join(cfg.Storage.LocalPath, "accounts", "acct_1", ".read-through", "2AbcHalfWritten")
	kept := filepath.Join(cfg.Storage.LocalPath, "accounts", "acct_1", "uploads", "id-statement.pdf")
	for _, file := range []string{leftover, kept} {
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("%PDF statement"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	_, app, err := buildServer(cfg)
	if err != nil {
		t.Fatalf("build the server: %v", err)
	}
	stopApp(t, app)

	if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the leftover spool survived the start (stat error %v)", err)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Errorf("an account's upload was removed by the start: %v", err)
	}
}
