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

package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Copilot review 6490808923. An owner may change a member-private record they
// may not read. Neither the generic route nor the MCP tools show it to them in
// the answer, unless its creator has granted them the read; the change is made
// every time.
func TestMemberPrivateRecord_AChangeShowsItOnlyToAReader(t *testing.T) {
	const (
		account = "Harbor Legal"
		owner   = "ops@harborlegal.example"
		creator = "counsel@harborlegal.example"
	)
	w := newMemberPrivateWorld()
	t.Cleanup(w.close)
	w.accountMode = config.AccountModeShared
	w.memberPrivate = []string{"diary", "person"}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(w.accountOwnedBy(account, owner, aPassword))

	overAPI := func(email, name string) (shown bool) {
		t.Helper()
		a, err := w.api(email, http.MethodPut, w.recordPath(), `{"name":"`+name+`"}`)
		must(err)
		if a.status/100 != 2 {
			t.Fatalf("%s changing the diary over the API: %s", email, describe(a))
		}
		if a.status == http.StatusNoContent && a.body != "" {
			t.Errorf("%s: a 204 with a body: %s", email, a.body)
		}
		return strings.Contains(a.body, "created_at")
	}
	overMCP := func(email, tool string, args map[string]any) (shown bool) {
		t.Helper()
		client, err := w.mcpClient(email, account)
		must(err)
		args["id"] = w.recordID
		res, err := client.CallTool(context.Background(), &gomcp.CallToolParams{Name: tool, Arguments: args})
		must(err)
		raw, err := json.Marshal(res)
		must(err)
		if res.IsError {
			t.Fatalf("%s changing the record with %s: %s", email, tool, raw)
		}
		return strings.Contains(string(raw), "created_at")
	}
	check := func(who string, got, want bool) {
		t.Helper()
		if got != want {
			t.Errorf("%s: shown the record = %v, want %v", who, got, want)
		}
	}
	diary := func(name string) map[string]any { return map[string]any{"data": map[string]any{"name": name}} }

	must(w.hasRecord(creator, "diary", "Clinic notes", account))
	check("the owner over the API", overAPI(owner, "One"), false)
	must(w.listingShows(creator, "One"))
	check("the owner with resource_update", overMCP(owner, "resource_update", diary("Two")), false)
	must(w.listingShows(creator, "Two"))
	check("the creator over the API", overAPI(creator, "Three"), true)
	check("the creator with resource_update", overMCP(creator, "resource_update", diary("Four")), true)
	must(w.creatorGranted(creator, owner))
	check("the owner the creator let read, over the API", overAPI(owner, "Five"), true)
	check("the owner the creator let read, with resource_update", overMCP(owner, "resource_update", diary("Six")), true)

	id := w.accounts[account]
	person, err := w.resourceService.Create(auth.ContextWithAgent(context.Background(), &auth.Identity{
		AgentID: w.people[creator].agentID, AccountIDs: []string{id}, ActiveAccountID: id,
	}), application.CreateResourceCommand{
		TypeSlug: "person", Data: json.RawMessage(`{"givenName":"Mara","familyName":"Quinn"}`),
	})
	must(err)
	w.recordID = person.GetID()
	mara := func() map[string]any { return map[string]any{"given_name": "Mara", "family_name": "Quinn"} }
	check("the owner with person_update", overMCP(owner, "person_update", mara()), false)
	check("the creator with person_update", overMCP(creator, "person_update", mara()), true)
}
