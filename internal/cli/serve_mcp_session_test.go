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

package cli

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/internal/config"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/fx"
)

// withCookiesTransport sends every request with one person's cookies, as their
// MCP client does.
type withCookiesTransport []*http.Cookie

func (cookies withCookiesTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for _, c := range cookies {
		r.AddCookie(c)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// Copilot review 6489401807. The acceptance suites that reach MCP over HTTP
// mount the session stack themselves (tests/e2e/mcp_over_http_test.go). This
// boots serve's own wiring with the same sign-in settings, a password and a
// trusted issuer, and holds it to what those suites rely on: a call is
// answered as the person whose session carried it, in the account that session
// names, and a call with no session is refused.
func TestServe_MCPAnswersAsThePersonWhoseSessionCarriedIt(t *testing.T) {
	cfg := config.Default()
	cfg.SessionSecret = bootOwnSecret
	cfg.PasswordAuthEnabled = true
	cfg.PasswordRegistrationEnabled = true
	cfg.TrustedIssuer = newBootDoor(t).settings()
	var records application.ResourceService
	srv := bootServe(t, cfg, fx.Populate(&records))

	if got := serveCall(t, srv, http.MethodPost, "/api/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil); got.status != http.StatusUnauthorized {
		t.Fatalf("POST /api/mcp with no session answered %d %s, want 401", got.status, got.body)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, email := range []string{"ops@harborlegal.example", "counsel@cedarrealty.example"} {
		person := signUp(t, srv, email)
		client := gomcp.NewClient(&gomcp.Implementation{Name: "serve-test", Version: "0.1.0"}, nil)
		session, err := client.Connect(ctx, &gomcp.StreamableClientTransport{
			Endpoint:             srv.URL + "/api/mcp",
			HTTPClient:           &http.Client{Transport: withCookiesTransport(person.cookies)},
			DisableStandaloneSSE: true,
		}, nil)
		if err != nil {
			t.Fatalf("%s could not open an MCP conversation: %v", email, err)
		}
		t.Cleanup(func() { _ = session.Close() }) // the test is judged by now, so an error changes no result
		res, err := session.CallTool(ctx, &gomcp.CallToolParams{
			Name: "person_create",
			Arguments: map[string]any{
				"given_name": "Mara", "family_name": "Quinn", "email": "mara@harborlegal.example",
			},
		})
		if err != nil || res.IsError {
			t.Fatalf("%s could not create a record over MCP: %v %+v", email, err, res)
		}
		created, _ := res.StructuredContent.(map[string]any)
		id, _ := created["id"].(string)
		record, err := records.GetByID(context.Background(), id)
		if err != nil {
			t.Fatalf("read the record %q that %s created: %v", id, email, err)
		}
		if record.CreatedBy() != person.agentID || record.AccountID() != person.accountID {
			t.Errorf("the record %s created over MCP is %q's in account %q, want %q in %q",
				email, record.CreatedBy(), record.AccountID(), person.agentID, person.accountID)
		}
	}
}
