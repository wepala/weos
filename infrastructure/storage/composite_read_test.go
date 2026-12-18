package storage_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wepala/weos/v3/domain/services"
	"github.com/wepala/weos/v3/infrastructure/storage"
	"github.com/wepala/weos/v3/infrastructure/storage/local"
)

// readableFileService is a primary that can read a file back: it holds one
// object and records which key it was asked for.
type readableFileService struct {
	capturingFileService
	key, body string
	askedFor  []string
}

func (r *readableFileService) Open(_ context.Context, key string) (*services.StoredFile, error) {
	r.askedFor = append(r.askedFor, key)
	if key != r.key {
		return nil, services.ErrFileNotFound
	}
	return &services.StoredFile{ReadCloser: io.NopCloser(strings.NewReader(r.body)), Size: int64(len(r.body))}, nil
}

const compositeKey = "accounts/acct_1/uploads/id-statement.pdf"

func TestComposite_OpenReadsThePrimary(t *testing.T) {
	primary := &readableFileService{key: compositeKey, body: "statement bytes"}
	secondary := &capturingFileService{}
	svc := storage.NewComposite(primary, []services.FileService{secondary}, nopLogger{})

	reader, ok := svc.(services.FileReader)
	if !ok {
		t.Fatal("the composite cannot read a file back")
	}
	file, err := reader.Open(context.Background(), compositeKey)
	if err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	body, _ := io.ReadAll(file)
	if string(body) != "statement bytes" {
		t.Errorf("body = %q, want the primary's %q", body, "statement bytes")
	}
	if _, err := reader.Open(context.Background(), "accounts/acct_1/uploads/id-gone.pdf"); !errors.Is(err, services.ErrFileNotFound) {
		t.Errorf("Open() of a missing key error = %v, want services.ErrFileNotFound", err)
	}
}

// A composite built with a primary that cannot read a file back — the local
// backend first, a cloud backend behind it — still satisfies FileReader, so
// the read route asks it. It holds nothing the route has not already looked
// for, so a missing file must stay the 404 a local-only instance gives, not
// the 502 of an unreachable store. Finding wm-vtv2a9.
func TestComposite_APrimaryThatCannotReadAnswersNotFound(t *testing.T) {
	svc := storage.NewComposite(&capturingFileService{}, []services.FileService{&readableFileService{}}, nopLogger{})

	file, err := svc.(services.FileReader).Open(context.Background(), compositeKey)
	if !errors.Is(err, services.ErrFileNotFound) {
		t.Fatalf("Open() error = %v, want services.ErrFileNotFound", err)
	}
	if file != nil {
		t.Error("Open() handed back a file")
	}
}

// The bucket is the store of record
// (docs/decisions/uploads-bucket-is-store-of-record.md), so an upload it refuses
// is not saved anywhere — the local directory is a cache in front of it and
// must not keep a copy the bucket never had.
func TestComposite_AnUploadThePrimaryRefusesKeepsNothingLocally(t *testing.T) {
	dir := t.TempDir()
	primary := &capturingFileService{err: errors.New("bucket refused the write")}
	svc := storage.NewComposite(primary, []services.FileService{local.New(dir, "/api/uploads/files", nopLogger{})}, nopLogger{})

	params := services.UploadParams{Filename: "acme-checking-2026-03.pdf", ContentType: "application/pdf", AccountID: "acct_1"}
	result, err := svc.Upload(context.Background(), params, strings.NewReader("%PDF statement"))
	if err == nil {
		t.Fatalf("Upload() = %+v, want an error: the store of record refused it", result)
	}
	var kept []string
	walkErr := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			kept = append(kept, p)
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, os.ErrNotExist) {
		t.Fatal(walkErr)
	}
	if len(kept) != 0 {
		t.Errorf("the local directory kept %v after the bucket refused the upload", kept)
	}
}
