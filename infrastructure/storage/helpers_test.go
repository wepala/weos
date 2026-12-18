package storage_test

import (
	"strings"
	"testing"

	"github.com/wepala/weos/v3/infrastructure/storage"
)

func TestSanitizeFilename(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"simple", "photo.jpg", "photo.jpg"},
		{"path traversal", "../../etc/passwd", "passwd"},
		{"special chars", "hello world (1).txt", "hello_world_1_.txt"},
		{"empty", "", "unnamed"},
		{"dot only", ".", "unnamed"},
		{"long name", strings.Repeat("a", 300) + ".txt", strings.Repeat("a", 200)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := storage.SanitizeFilename(tt.in)
			if got != tt.want {
				t.Errorf("SanitizeFilename(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestValidateID(t *testing.T) {
	tests := []struct {
		name    string
		id      string
		wantErr bool
	}{
		{"valid ksuid", "2RpNqLbKz5dVfPjOmTgQhJnE123", false},
		{"alphanumeric", "abc123", false},
		{"with hyphens", "my-upload-id", false},
		{"with underscores", "my_upload_id", false},
		{"empty", "", true},
		{"path traversal dots", "../..", true},
		{"path traversal slash", "../../etc/passwd", true},
		{"absolute path", "/tmp/evil", true},
		{"backslash", `foo\bar`, true},
		{"spaces", "foo bar", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := storage.ValidateID(tt.id)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateID(%q) error = %v, wantErr %v", tt.id, err, tt.wantErr)
			}
		})
	}
}

func TestGenerateObjectKey(t *testing.T) {
	key := storage.GenerateObjectKey("uploads", "photo.jpg")
	if !strings.HasPrefix(key, "uploads/") {
		t.Errorf("key = %q, want prefix 'uploads/'", key)
	}
	if !strings.HasSuffix(key, "-photo.jpg") {
		t.Errorf("key = %q, want suffix '-photo.jpg'", key)
	}
	// KSUID is 27 chars
	parts := strings.SplitN(key, "/", 2)
	if len(parts[1]) < 28 {
		t.Errorf("key after prefix too short: %q", parts[1])
	}
}

func TestObjectKey(t *testing.T) {
	got := storage.ObjectKey("2RpNqLbKz5dVfPjOmTgQhJnE123", "2SxAbCdEfGhIjKlMnOpQrStUv45", "photo.jpg")
	want := "accounts/2RpNqLbKz5dVfPjOmTgQhJnE123/uploads/2SxAbCdEfGhIjKlMnOpQrStUv45-photo.jpg"
	if got != want {
		t.Errorf("ObjectKey() = %q, want %q", got, want)
	}
}

func TestValidateAccountID(t *testing.T) {
	tests := []struct {
		name      string
		accountID string
		wantErr   bool
	}{
		{"valid ksuid", "2RpNqLbKz5dVfPjOmTgQhJnE123", false},
		{"local sentinel", "local", false},
		{"with hyphens", "my-account", false},
		{"with underscores", "my_account", false},
		{"empty", "", true},
		{"dot", ".", true},
		{"dot-dot", "..", true},
		{"climbs out", "../other", true},
		{"nested", "a/b", true},
		{"backslash", `a\b`, true},
		{"dotted", "a.b", true},
		{"encoded traversal", "%2e%2e", true},
		{"spaces", "a b", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := storage.ValidateAccountID(tt.accountID)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateAccountID(%q) error = %v, wantErr %v", tt.accountID, err, tt.wantErr)
			}
		})
	}
}

func TestValidateUploadKey(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		wantErr bool
	}{
		{"what ObjectKey builds", storage.ObjectKey("acct_1", "fixed-id-123", storage.SanitizeFilename("My Photo.jpg")), false},
		{"empty", "", true},
		{"leading slash", "/accounts/acct_1/uploads/id-a.jpg", true},
		{"flat legacy name", "id-a.jpg", true},
		{"another prefix", "uploads/id-a.jpg", true},
		{"no uploads segment", "accounts/acct_1/id-a.jpg", true},
		{"nested name", "accounts/acct_1/uploads/x/id-a.jpg", true},
		{"unsafe account", "accounts/a.b/uploads/id-a.jpg", true},
		{"empty account", "accounts//uploads/id-a.jpg", true},
		{"dot-dot name", "accounts/acct_1/uploads/..", true},
		{"dot name", "accounts/acct_1/uploads/.", true},
		{"empty name", "accounts/acct_1/uploads/", true},
		{"unsafe name", "accounts/acct_1/uploads/id-a b.jpg", true},
		{"uppercase prefix", "ACCOUNTS/acct_1/uploads/id-a.jpg", true},
		{"an ID with hyphens", "accounts/acct_1/uploads/fixed-id-123-My_Photo.jpg", false},
		{"a name that starts with a hyphen", "accounts/acct_1/uploads/id--draft.jpg", false},
		{"no hyphen", "accounts/acct_1/uploads/manifest.json", true},
		{"no ID", "accounts/acct_1/uploads/-a.jpg", true},
		{"no filename", "accounts/acct_1/uploads/id-", true},
		{"a dot before the first hyphen", "accounts/acct_1/uploads/manifest.v2-a.json", true},
		{"the read-through folder", "accounts/acct_1/.read-through/2Abc", true},
		{"an ID that starts with a hyphen", "accounts/acct_1/uploads/-abc-photo.jpg", false},
		{"an ID that is one hyphen", "accounts/acct_1/uploads/--photo.jpg", false},
		{"only a hyphen and a name", "accounts/acct_1/uploads/-photo.jpg", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := storage.ValidateUploadKey(tt.key)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateUploadKey(%q) error = %v, wantErr %v", tt.key, err, tt.wantErr)
			}
		})
	}
}

// Every ID the write path accepts builds a key the read path accepts, so a
// file written under a caller-supplied ID can be read back from the bucket.
func TestValidateUploadKey_AcceptsEveryKeyTheWritePathBuilds(t *testing.T) {
	for _, id := range []string{"2Abc", "fixed-id-123", "-abc", "-", "--", "a-", "_x", "-a-b-"} {
		for _, original := range []string{"photo.jpg", "-draft.pdf", "My Photo.jpg", ".."} {
			if err := storage.ValidateID(id); err != nil {
				t.Fatalf("ValidateID(%q) = %v, want the write path to accept it", id, err)
			}
			key := storage.ObjectKey("acct_1", id, storage.SanitizeFilename(original))
			if err := storage.ValidateUploadKey(key); err != nil {
				t.Errorf("ValidateUploadKey(%q) = %v, want the key the write path built for ID %q accepted", key, err, id)
			}
		}
	}
}
