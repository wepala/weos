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

package services

import (
	"context"
	"errors"
	"io"
	"time"
)

// UploadParams holds parameters for an upload operation.
// When ID is non-empty, backends must use it as the upload identifier
// instead of generating their own, ensuring correlation across replicas.
type UploadParams struct {
	Filename    string
	ContentType string
	// ID is an optional caller-supplied identifier. When set, backends use
	// this value as the upload ID to ensure consistent identification across
	// primary and secondary replicas.
	ID string
	// AccountID is the account that owns the upload. Backends store the file
	// under that account's folder and refuse an upload that names none.
	AccountID string
}

// UploadResult contains the metadata returned after a successful file upload.
type UploadResult struct {
	ID          string `json:"id"`
	URL         string `json:"url"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
}

// FileService defines the interface for uploading files to a storage backend.
type FileService interface {
	Upload(ctx context.Context, params UploadParams, reader io.Reader) (*UploadResult, error)

	// DeleteAccountFolder removes every file stored under the account's
	// folder, accounts/<accountID>/, as part of erasing the account. A folder
	// that does not exist is not an error, so a re-run after a failure is
	// safe. A backend that fans out to others reports every failure it met
	// rather than the first, and never treats one as best-effort: a file left
	// behind in any store is data that was promised gone.
	DeleteAccountFolder(ctx context.Context, accountID string) error
}

// AccountFileCounter is implemented by a FileService that can count the
// files stored under an account's folder, accounts/<accountID>/ — its
// uploads. The account adoption (wm-c7xehr) moves resources and not files:
// the upload route serves a file in an account's folder only to that account,
// and erasing the account deletes the folder. So the adoption refuses a
// source account that has any file stored. Like the repository's optional
// interfaces it is an interface of its own; a caller type-asserts for it.
type AccountFileCounter interface {
	// CountAccountFiles returns how many files are stored under the account's
	// folder. A folder that does not exist holds none. A backend that fans out
	// to others returns the largest count any of them reports, since they hold
	// copies of the same files, and fails when any of them cannot answer.
	CountAccountFiles(ctx context.Context, accountID string) (int, error)
}

// ErrFileNotFound is what a FileReader reports when the store holds no object
// under the key asked for. A caller tells it apart from a store it could not
// reach with errors.Is: the first is a missing file, the second is not.
var ErrFileNotFound = errors.New("stored file not found")

// StoredFile is an open read of a file a FileReader holds. The caller closes
// it.
type StoredFile struct {
	io.ReadCloser
	// Size is how many bytes the read will yield, or -1 when the store did
	// not say. A read that yields fewer was cut short.
	Size int64
	// ModTime is when the store last wrote the object; zero when it did not
	// say.
	ModTime time.Time
}

// FileReader is implemented by a FileService whose store of record is not the
// serving machine's own disk — a bucket — and that can read a file back from
// it (docs/decisions/uploads-bucket-is-store-of-record.md: the bucket is the
// store of record and the local upload directory is a cache in front of it).
// The read route uses it when the local directory has no copy. Like
// AccountFileCounter it is an interface of its own; a caller type-asserts for
// it. The local backend does not implement it: on a local-only instance the
// directory the read route already serves from is the store of record.
type FileReader interface {
	// Open reads the object stored under key, an upload's key as ObjectKey
	// builds it: accounts/<accountID>/uploads/<id>-<name>. A key of any other
	// shape is refused without asking the store. Both that refusal and a key
	// the store holds no object under answer an error wrapping
	// ErrFileNotFound — never an empty read.
	Open(ctx context.Context, key string) (*StoredFile, error)
}
