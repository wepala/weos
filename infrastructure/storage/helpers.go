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

package storage

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/segmentio/ksuid"
)

const maxFilenameLength = 200

var (
	unsafeChars = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)
	safeIDChars = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	// storedNameChars is every character ObjectKey's last segment can hold: a
	// validated ID, a hyphen, and a sanitized filename.
	storedNameChars = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// ValidateID checks that a caller-supplied ID contains only safe characters
// (alphanumeric, underscore, hyphen) and is non-empty. This prevents path
// traversal when the ID is used as part of a filesystem path or object key.
func ValidateID(id string) error {
	if id == "" {
		return fmt.Errorf("upload ID must not be empty")
	}
	if !safeIDChars.MatchString(id) {
		return fmt.Errorf("upload ID contains unsafe characters: %q", id)
	}
	return nil
}

// ValidateAccountID checks that an account ID is non-empty and holds only
// alphanumerics, underscores and hyphens — the rule the per-account knowledge
// graph store applies to the same ids — so it cannot climb out of the account's
// folder once it is part of a path or object key.
func ValidateAccountID(accountID string) error {
	if accountID == "" {
		return fmt.Errorf("account ID must not be empty")
	}
	if !safeIDChars.MatchString(accountID) {
		return fmt.Errorf("account ID contains unsafe characters: %q", accountID)
	}
	return nil
}

// ObjectKey returns the key an upload is stored under:
// accounts/<accountID>/uploads/<id>-<safeName>. The account prefix is the
// upload's ownership record, which the read route checks. Validate accountID
// and id, and sanitize the name, before calling it.
func ObjectKey(accountID, id, safeName string) string {
	return AccountFolder(accountID) + "/uploads/" + id + "-" + safeName
}

// ValidateUploadKey checks that key has the shape ObjectKey builds,
// accounts/<accountID>/uploads/<name>, with a valid account ID and a name
// made only of the characters an ID and a sanitized filename hold. A backend
// that reads by key checks it first, so a read can only ever reach an
// account's upload, never another object in the bucket.
func ValidateUploadKey(key string) error {
	segments := strings.Split(key, "/")
	if len(segments) != 4 || segments[0] != "accounts" || segments[2] != "uploads" {
		return fmt.Errorf("upload key %q is not accounts/<account>/uploads/<name>", key)
	}
	if err := ValidateAccountID(segments[1]); err != nil {
		return fmt.Errorf("upload key %q: %w", key, err)
	}
	if !isStoredName(segments[3]) {
		return fmt.Errorf("upload key %q names no stored file", key)
	}
	return nil
}

// isStoredName reports whether name has the shape of ObjectKey's last
// segment, <id>-<safeName>: an ID ValidateID accepts, a hyphen, and a
// nonempty sanitized filename. An ID may hold hyphens itself, even as its
// first character, so the separator is a hyphen after the first character,
// and the split is not unique; it is enough that one split exists. The first
// such hyphen gives the shortest ID and the longest filename, so when that
// split fails no later one can do better: a longer ID holds every character
// the shorter one did.
func isStoredName(name string) bool {
	if !storedNameChars.MatchString(name) {
		return false
	}
	sep := strings.IndexByte(name[1:], '-')
	if sep < 0 {
		return false
	}
	id, safeName := name[:sep+1], name[sep+2:]
	return safeName != "" && ValidateID(id) == nil
}

// ReadThroughFolder is the name of the folder, directly under an account's
// folder, that holds the spools of reads from the bucket still in progress:
// accounts/<accountID>/.read-through. It sits inside the account's folder so
// that erasing the account removes a spool a crashed read left behind, and
// outside its uploads folder so that the read route never serves one. It is
// not part of the account's stored files: CountAccountFiles skips it.
const ReadThroughFolder = ".read-through"

// AccountReadThroughFolder returns accounts/<accountID>/.read-through.
// Validate accountID before calling it.
func AccountReadThroughFolder(accountID string) string {
	return AccountFolder(accountID) + "/" + ReadThroughFolder
}

// AccountFolder returns the folder every one of an account's objects sits
// under: accounts/<accountID>. Erasing the account is a delete of everything
// below it, so the prefix has to be built in one place. Validate accountID
// before calling it.
func AccountFolder(accountID string) string {
	return "accounts/" + accountID
}

// AccountPrefix is AccountFolder with the trailing slash a bucket listing
// needs, so accounts/acct-1/ never matches accounts/acct-10/.
func AccountPrefix(accountID string) string {
	return AccountFolder(accountID) + "/"
}

// SanitizeFilename strips path separators, collapses unsafe characters,
// and truncates the result to a safe length.
func SanitizeFilename(name string) string {
	name = filepath.Base(name)
	name = unsafeChars.ReplaceAllString(name, "_")
	name = strings.Trim(name, "_")
	if len(name) > maxFilenameLength {
		name = name[:maxFilenameLength]
	}
	if name == "" || name == "." {
		name = "unnamed"
	}
	return name
}

// GenerateObjectKey produces a unique object key by prepending a KSUID
// to the sanitized original filename under the given prefix.
func GenerateObjectKey(prefix, originalName string) string {
	_, key := GenerateObjectKeyWithID(prefix, originalName)
	return key
}

// GenerateObjectKeyWithID is like GenerateObjectKey but also returns the bare
// KSUID so callers can use a consistent ID across all backends.
func GenerateObjectKeyWithID(prefix, originalName string) (id, key string) {
	id = ksuid.New().String()
	safe := SanitizeFilename(originalName)
	return id, prefix + "/" + id + "-" + safe
}
