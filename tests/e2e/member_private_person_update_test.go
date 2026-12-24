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
	"fmt"
	"net/http"
	"testing"

	"github.com/wepala/weos/v3/api/handlers"
	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	"github.com/labstack/echo/v4"
)

// Copilot review 6489401807. An owner or admin may change a member-private
// person they may not read, whether or not the request names a status, and a
// request that names none leaves the stored one as it was.
func TestMemberPrivatePerson_ARoleUpdatesWithAndWithoutAStatus(t *testing.T) {
	const (
		account = "Harbor Legal"
		owner   = "ops@harborlegal.example"
		admin   = "clerk@harborlegal.example"
		creator = "counsel@harborlegal.example"
		other   = "intern@harborlegal.example"
	)
	w := newMemberPrivateWorld()
	t.Cleanup(w.close)
	w.accountMode = config.AccountModeShared
	w.memberPrivate = []string{"person"}
	w.mountAlso = func(api *echo.Group, guards []echo.MiddlewareFunc) {
		people := handlers.NewPersonHandler(w.resourceService)
		api.GET("/persons/:id", people.Get, guards...)
		api.PUT("/persons/:id", people.Update, guards...)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(w.accountOwnedBy(account, owner, aPassword))
	must(w.addMember(admin, account, "admin"))
	must(w.addMember(creator, account, "member"))
	must(w.addMember(other, account, "member"))

	id := w.accounts[account]
	record, err := w.resourceService.Create(auth.ContextWithAgent(context.Background(), &auth.Identity{
		AgentID: w.people[creator].agentID, AccountIDs: []string{id}, ActiveAccountID: id,
	}), application.CreateResourceCommand{
		TypeSlug: "person", Data: json.RawMessage(`{"givenName":"Mara","familyName":"Quinn","status":"active"}`),
	})
	must(err)
	path := "/api/persons/" + record.GetID()

	call := func(email, method, body string) *capturedAnswer {
		t.Helper()
		a, err := w.api(email, method, path, body)
		must(err)
		return a
	}
	// stored is the person as their creator reads them.
	stored := func() (given, status string) {
		t.Helper()
		a := call(creator, http.MethodGet, "")
		var body struct {
			Data struct {
				GivenName string `json:"given_name"`
				Status    string `json:"status"`
			} `json:"data"`
		}
		if a.status != http.StatusOK {
			t.Fatalf("the creator could not read the person: %s", describe(a))
		}
		must(json.Unmarshal([]byte(a.body), &body))
		return body.Data.GivenName, body.Data.Status
	}

	for _, step := range []struct {
		email, given, status, wantStatus string
	}{
		{owner, "Ann", "archived", "archived"},
		{owner, "Bea", "", "archived"},
		{admin, "Cat", "", "archived"},
		{admin, "Dot", "active", "active"},
	} {
		if a := call(step.email, http.MethodGet, ""); a.status != http.StatusNotFound {
			t.Errorf("%s reading the person: %s, want 404", step.email, describe(a))
		}
		body := fmt.Sprintf(`{"given_name":%q,"family_name":"Quinn"}`, step.given)
		if step.status != "" {
			body = fmt.Sprintf(`{"given_name":%q,"family_name":"Quinn","status":%q}`, step.given, step.status)
		}
		if a := call(step.email, http.MethodPut, body); a.status != http.StatusOK {
			t.Errorf("%s changing the person with %s: %s, want 200", step.email, body, describe(a))
		}
		if given, status := stored(); given != step.given || status != step.wantStatus {
			t.Errorf("after %s sent %s the person is %q, %q; want %q, %q",
				step.email, body, given, status, step.given, step.wantStatus)
		}
	}

	// A plain member may do neither, and is not told the person exists.
	for _, body := range []string{`{"given_name":"Eve"}`, `{"given_name":"Eve","status":"archived"}`} {
		if a := call(other, http.MethodPut, body); a.status != http.StatusNotFound {
			t.Errorf("a member changing the person with %s: %s, want 404", body, describe(a))
		}
	}
	if given, status := stored(); given != "Dot" || status != "active" {
		t.Errorf("a refused change left the person %q, %q", given, status)
	}
}
