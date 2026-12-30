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
	"strings"
	"testing"

	mcpserver "github.com/wepala/weos/v3/internal/mcp"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The MCP tools that change resource types and presets answer to the same
// people as the REST routes in serve_instance_admin_test.go. These tests boot
// buildServer and call the tools over /api/mcp, because the property under
// test is serve's own wiring of the guard.

// newAssistantScope is a schemaScope on an instance that signs people in through
// a trusted issuer, as a Mini Me cell does. /api/mcp reads the caller's session
// or token only with one, or with OAuth; a password-only instance's does not.
func newAssistantScope(t *testing.T, configured string) *schemaScope {
	t.Helper()
	cfg := connectorConfig(newBootDoor(t))
	cfg.InstanceAdminAccountID = configured
	return newSchemaScopeOn(t, cfg)
}

// cookieTransport sends every request with one person's session cookies.
type cookieTransport struct{ cookies []*http.Cookie }

func (c cookieTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for _, cookie := range c.cookies {
		r.AddCookie(cookie)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// assistant connects an MCP client as person.
func (s *schemaScope) assistant(t *testing.T, as usersPerson) *gomcp.ClientSession {
	t.Helper()
	client := gomcp.NewClient(&gomcp.Implementation{Name: "an-assistant", Version: "test"}, nil)
	session, err := client.Connect(context.Background(), &gomcp.StreamableClientTransport{
		Endpoint:             s.url + "/api/mcp",
		HTTPClient:           &http.Client{Transport: cookieTransport{as.cookies}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("connect %s's assistant: %v", as.email, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

type schemaToolCall struct {
	tool string
	args map[string]any
}

// schemaToolCalls are the MCP side of schemaMutations.
func schemaToolCalls(typeID string) []schemaToolCall {
	return []schemaToolCall{
		{"resource_type_create", map[string]any{"name": "Cedar Listing", "slug": "cedar-listing"}},
		{"resource_type_update", map[string]any{"id": typeID, "name": "Renamed By Someone Else"}},
		{"resource_type_preset_install", map[string]any{"name": "website"}},
		{"resource_type_delete", map[string]any{"id": typeID}},
	}
}

// callTool calls one tool and reports whether it was refused, and its text.
func callTool(t *testing.T, session *gomcp.ClientSession, call schemaToolCall) (bool, string) {
	t.Helper()
	res, err := session.CallTool(context.Background(), &gomcp.CallToolParams{Name: call.tool, Arguments: call.args})
	if err != nil {
		t.Fatalf("call %s: %v", call.tool, err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*gomcp.TextContent); ok {
			text.WriteString(tc.Text)
		}
	}
	return res.IsError, text.String()
}

func TestServe_AssistantsOfOtherPeopleCannotChangeTheInstancesResourceTypes(t *testing.T) {
	s := newAssistantScope(t, schemaAdminAccount)
	typeID := s.createType(t, "Harbor Ledger", "harbor-ledger")

	for name, as := range map[string]usersPerson{
		"the owner of another account":        s.outsider,
		"a plain member of the admin account": s.member,
		"the operator acting at home":         s.operatorAtHome,
	} {
		t.Run(name, func(t *testing.T) {
			session := s.assistant(t, as)
			for _, call := range schemaToolCalls(typeID) {
				refused, text := callTool(t, session, call)
				if !refused || text != mcpserver.MsgSchemaAdminRequired {
					t.Errorf("%s: refused = %v, text = %q; want the instance admin refusal", call.tool, refused, text)
				}
			}
			if got := s.typeName(t, typeID); got != "Harbor Ledger" {
				t.Errorf("the type is named %q, want it unchanged as Harbor Ledger", got)
			}
			if got := s.typeName(t, "urn:type:cedar-listing"); got != "" {
				t.Errorf("the refused create left a type named %q", got)
			}
			if refused, text := callTool(t, session, schemaToolCall{"resource_type_list", nil}); refused {
				t.Errorf("resource_type_list was refused with %q; reads stay open", text)
			}
		})
	}
}

func TestServe_AssistantsOfTheInstancesOwnerAndAdminStillChangeResourceTypes(t *testing.T) {
	s := newAssistantScope(t, schemaAdminAccount)
	for name, as := range map[string]usersPerson{"owner": s.operator, "admin": s.admin} {
		t.Run(name, func(t *testing.T) {
			typeID := s.createType(t, "Harbor "+name, "harbor-"+name)
			session := s.assistant(t, as)
			calls := schemaToolCalls(typeID)
			calls[0].args["slug"] = "cedar-" + name
			for _, call := range calls {
				if refused, text := callTool(t, session, call); refused {
					t.Errorf("%s was refused with %q", call.tool, text)
				}
			}
			if got := s.typeName(t, "urn:type:cedar-"+name); got != "Cedar Listing" {
				t.Errorf("the created type is named %q, want Cedar Listing", got)
			}
		})
	}
}

// An instance that names no admin account keeps the behavior it had.
func TestServe_AssistantsAreNotGuardedWhenNoInstanceAdminAccountIsNamed(t *testing.T) {
	s := newAssistantScope(t, "")
	session := s.assistant(t, s.outsider)
	if refused, text := callTool(t, session, schemaToolCall{
		"resource_type_create", map[string]any{"name": "Cedar Listing", "slug": "cedar-listing"},
	}); refused {
		t.Errorf("resource_type_create was refused with %q; want it to pass", text)
	}
}
