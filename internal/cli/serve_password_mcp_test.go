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
	"net/http"
	"testing"
)

// A password is a sign-in like any other, so the assistant's routes on an
// instance whose only sign-in is a password answer a session or a token and
// nothing else. The dev headers name a person without proving it, and count
// only where no sign-in is configured.

const mcpDeleteType = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"resource_type_delete","arguments":{"id":"`

func TestServe_PasswordOnlyAssistantRoutesRefuseACallerWithNoSession(t *testing.T) {
	s := newSchemaScope(t, schemaAdminAccount)
	typeID := s.createType(t, "Harbor Ledger", "harbor-ledger")

	for name, headers := range map[string]map[string]string{
		"no header": {},
		"the operator named in the dev headers": {
			"X-Dev-Agent": s.operator.email, "X-Dev-Account": schemaAdminAccount,
		},
	} {
		t.Run(name, func(t *testing.T) {
			sent := map[string]string{"Accept": "application/json, text/event-stream"}
			for k, v := range headers {
				sent[k] = v
			}
			for path, body := range map[string]string{
				"/api/mcp": mcpDeleteType + typeID + `"}}}`,
				"/api/agent/conversations/harbor/messages": `{"content":"delete the harbor ledger type"}`,
			} {
				if got := serveCallWithHeaders(t, s.srv, path, body, sent); got.status != http.StatusUnauthorized {
					t.Errorf("POST %s answered %d %s, want 401", path, got.status, got.body)
				}
			}
			if got := s.typeName(t, typeID); got != "Harbor Ledger" {
				t.Errorf("the type is named %q, want it unchanged as Harbor Ledger", got)
			}
		})
	}
}

func TestServe_PasswordOnlyAssistantsRunAsTheSignedInPerson(t *testing.T) {
	s := newSchemaScope(t, schemaAdminAccount)
	typeID := s.createType(t, "Harbor Ledger", "harbor-ledger")
	call := schemaToolCall{"resource_type_delete", map[string]any{"id": typeID}}

	if refused, text := callTool(t, s.assistant(t, s.outsider), call); !refused {
		t.Errorf("the outsider's assistant deleted the type: %s", text)
	}
	if refused, text := callTool(t, s.assistant(t, s.operator), call); refused {
		t.Errorf("the operator's assistant was refused with %q", text)
	}
}
