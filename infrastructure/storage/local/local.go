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

package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/services"
	"github.com/wepala/weos/v3/infrastructure/storage"

	"github.com/segmentio/ksuid"
)

type localFileService struct {
	basePath string
	baseURL  string
	logger   entities.Logger
}

// New creates a FileService that stores files on the local filesystem.
// basePath is the directory to write files into; baseURL is the URL prefix
// used to construct the public URL for each uploaded file.
func New(basePath, baseURL string, logger entities.Logger) services.FileService {
	return &localFileService{
		basePath: basePath,
		baseURL:  baseURL,
		logger:   logger,
	}
}

func (s *localFileService) Upload(
	ctx context.Context, params services.UploadParams, reader io.Reader,
) (*services.UploadResult, error) {
	id := params.ID
	if id == "" {
		id = ksuid.New().String()
	}
	if err := storage.ValidateID(id); err != nil {
		return nil, fmt.Errorf("invalid upload ID: %w", err)
	}
	if err := storage.ValidateAccountID(params.AccountID); err != nil {
		return nil, fmt.Errorf("invalid account ID: %w", err)
	}
	safeName := storage.SanitizeFilename(params.Filename)
	key := storage.ObjectKey(params.AccountID, id, safeName)
	fullPath := filepath.Join(s.basePath, filepath.FromSlash(key))

	if err := os.MkdirAll(filepath.Dir(fullPath), 0o750); err != nil {
		return nil, fmt.Errorf("create upload directory: %w", err)
	}

	// G304: fullPath is basePath joined with a validated account ID, a validated
	// ID and a sanitized filename, so it cannot escape the upload directory.
	f, err := os.Create(fullPath) //nolint:gosec // path is validated above
	if err != nil {
		return nil, fmt.Errorf("create file: %w", err)
	}

	written, err := io.Copy(f, reader)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(fullPath)
		return nil, fmt.Errorf("write file: %w", err)
	}

	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(fullPath)
		return nil, fmt.Errorf("sync file to disk: %w", err)
	}

	if err := f.Close(); err != nil {
		_ = os.Remove(fullPath)
		return nil, fmt.Errorf("close file: %w", err)
	}

	s.logger.Info(ctx, "file uploaded to local storage",
		"path", fullPath, "size", written)

	return &services.UploadResult{
		ID:          id,
		URL:         s.baseURL + "/" + key,
		Filename:    safeName,
		ContentType: params.ContentType,
		Size:        written,
	}, nil
}

// DeleteAccountFolder removes <basePath>/accounts/<accountID> and everything
// under it. The account id is validated first, so the folder removed is always
// one this backend could have written, never a path a crafted id climbs to.
func (s *localFileService) DeleteAccountFolder(ctx context.Context, accountID string) error {
	if err := storage.ValidateAccountID(accountID); err != nil {
		return fmt.Errorf("invalid account ID: %w", err)
	}
	folder := filepath.Join(s.basePath, filepath.FromSlash(storage.AccountFolder(accountID)))
	// RemoveAll reports nothing for a folder that is not there, which is what
	// a re-run after a failed deletion needs.
	if err := os.RemoveAll(folder); err != nil {
		return fmt.Errorf("remove account folder: %w", err)
	}
	s.logger.Info(ctx, "account folder removed from local storage", "path", folder)
	return nil
}

// CountAccountFiles counts every file below <basePath>/accounts/<accountID>.
// A folder that is not there holds none. Anything that is not a directory
// counts, a symlink included: it is something stored in the account's folder.
// The account's read-through folder is skipped: it holds only copies from the
// bucket still in progress, never a file of the account's own.
func (s *localFileService) CountAccountFiles(_ context.Context, accountID string) (int, error) {
	if err := storage.ValidateAccountID(accountID); err != nil {
		return 0, fmt.Errorf("invalid account ID: %w", err)
	}
	folder := filepath.Join(s.basePath, filepath.FromSlash(storage.AccountFolder(accountID)))
	spools := filepath.Join(folder, storage.ReadThroughFolder)
	n := 0
	err := filepath.WalkDir(folder, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && p == spools {
			return fs.SkipDir
		}
		if !d.IsDir() {
			n++
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("count the files in %s: %w", folder, err)
	}
	return n, nil
}
