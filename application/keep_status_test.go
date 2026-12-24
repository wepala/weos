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

package application

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
)

// Copilot review 6489401807. UpdateResourceCommand.KeepStatus carries the
// stored status inside the update, so nobody has to read the record first.
func TestWithStoredStatus(t *testing.T) {
	t.Parallel()
	const (
		withStatus    = `{"@graph":[{"@id":"urn:person:1","@type":"Person","status":"archived"}]}`
		withoutStatus = `{"@graph":[{"@id":"urn:person:1","@type":"Person"}]}`
	)
	for name, tc := range map[string]struct {
		stored, column, sent, want string
	}{
		"the document's status is carried":    {withStatus, "active", `{"n":1}`, `{"n":1,"status":"archived"}`},
		"the record's own, when it has none":  {withoutStatus, "active", `{"n":1}`, `{"n":1,"status":"active"}`},
		"a status that was sent stands":       {withStatus, "active", `{"status":"active"}`, `{"status":"active"}`},
		"a status that was sent empty stands": {withStatus, "active", `{"status":""}`, `{"status":""}`},
		"no fields were sent":                 {withStatus, "active", `null`, `{"status":"archived"}`},
	} {
		t.Run(name, func(t *testing.T) {
			record := &entities.Resource{}
			if err := record.Restore("urn:person:1", "person", tc.column, json.RawMessage(tc.stored),
				"", "", time.Unix(0, 0), 1); err != nil {
				t.Fatal(err)
			}
			got, err := withStoredStatus(record, json.RawMessage(tc.sent))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
	if _, err := withStoredStatus(&entities.Resource{}, json.RawMessage(`[1]`)); err == nil {
		t.Error("data that is not an object was accepted")
	}
}
