package gcs_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/wepala/weos/v3/domain/services"
	"github.com/wepala/weos/v3/infrastructure/storage/gcs"
)

// fakeReads answers object reads — the XML API's GET /<bucket>/<object> and
// the JSON API's ?alt=media — from a fixed set, 404 for anything else, and a
// 403 for every read when broken is set (a 403, not a 500: the client retries
// a 500 until its context ends). It records every name read.
type fakeReads struct {
	objects map[string]string
	broken  bool

	mu    sync.Mutex
	reads []string
}

func (f *fakeReads) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	name, ok := readObjectName(r)
	if !ok {
		http.Error(rw, "not an object read: "+r.URL.String(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.reads = append(f.reads, name)
	f.mu.Unlock()
	if f.broken {
		http.Error(rw, "the service account may not read this bucket", http.StatusForbidden)
		return
	}
	body, found := f.objects[name]
	if !found {
		http.Error(rw, "No such object", http.StatusNotFound)
		return
	}
	rw.Header().Set("Content-Type", "application/pdf")
	rw.Header().Set("Last-Modified", "Tue, 31 Mar 2026 12:00:00 GMT")
	_, _ = io.WriteString(rw, body)
}

// readObjectName pulls the object name out of either read shape.
func readObjectName(r *http.Request) (string, bool) {
	if r.Method != http.MethodGet {
		return "", false
	}
	escaped := r.URL.EscapedPath()
	if _, after, found := strings.Cut(escaped, "/b/"+testBucket+"/o/"); found {
		name, err := url.PathUnescape(after)
		return name, err == nil
	}
	if _, after, found := strings.Cut(escaped, "/"+testBucket+"/"); found {
		name, err := url.PathUnescape(after)
		return name, err == nil
	}
	return "", false
}

const storedKey = "accounts/acct_1/uploads/fixed-id-123-acme-checking-2026-03.pdf"

func TestOpen_ReadsTheObjectBack(t *testing.T) {
	fake := &fakeReads{objects: map[string]string{storedKey: "%PDF statement bytes"}}
	svc := gcs.New(newClient(t, fake), testBucket, nopLogger{})

	reader, ok := svc.(services.FileReader)
	if !ok {
		t.Fatal("the GCS backend cannot read a file back")
	}
	file, err := reader.Open(context.Background(), storedKey)
	if err != nil {
		t.Fatalf("Open() error: %v", err)
	}
	defer func() { _ = file.Close() }()
	body, err := io.ReadAll(file)
	if err != nil {
		t.Fatalf("read the object: %v", err)
	}
	if string(body) != "%PDF statement bytes" {
		t.Errorf("body = %q, want %q", body, "%PDF statement bytes")
	}
	if file.Size != int64(len(body)) {
		t.Errorf("Size = %d, want %d", file.Size, len(body))
	}
}

func TestOpen_AMissingObjectIsErrFileNotFound(t *testing.T) {
	fake := &fakeReads{objects: map[string]string{}}
	svc := gcs.New(newClient(t, fake), testBucket, nopLogger{}).(services.FileReader)

	file, err := svc.Open(context.Background(), storedKey)
	if !errors.Is(err, services.ErrFileNotFound) {
		t.Fatalf("Open() error = %v, want services.ErrFileNotFound", err)
	}
	if file != nil {
		t.Errorf("Open() handed back a file for a missing object")
	}
}

func TestOpen_ABucketThatFailsIsNotAMissingFile(t *testing.T) {
	fake := &fakeReads{broken: true}
	svc := gcs.New(newClient(t, fake), testBucket, nopLogger{}).(services.FileReader)

	_, err := svc.Open(context.Background(), storedKey)
	if err == nil || errors.Is(err, services.ErrFileNotFound) {
		t.Fatalf("Open() error = %v, want a failure that is not ErrFileNotFound", err)
	}
	// The route logs this error. A denied read names the permission it lacks,
	// which uploads and erasure never needed. Finding wm-g0sz4c.
	if !strings.Contains(err.Error(), "storage.objects.get") || !strings.Contains(err.Error(), testBucket) {
		t.Errorf("Open() error = %q, want it to name storage.objects.get and the bucket", err)
	}
}

func TestOpen_RefusesAKeyThatIsNotAnUploadWithoutAskingTheBucket(t *testing.T) {
	fake := &fakeReads{objects: map[string]string{"secrets/plaid.json": "tokens"}}
	svc := gcs.New(newClient(t, fake), testBucket, nopLogger{}).(services.FileReader)

	for _, key := range []string{"secrets/plaid.json", "accounts/../secrets/x", "accounts/acct_1/uploads/../../b", ""} {
		_, err := svc.Open(context.Background(), key)
		if !errors.Is(err, services.ErrFileNotFound) {
			t.Errorf("Open(%q) error = %v, want services.ErrFileNotFound", key, err)
		}
	}
	if len(fake.reads) != 0 {
		t.Errorf("the bucket was read for keys that are not uploads: %v", fake.reads)
	}
}
