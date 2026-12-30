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

package mcp

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	authentities "github.com/akeemphilbert/pericarp/pkg/auth/domain/entities"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const schemaOps = "instance-ops"

// roles is an instance's members: account, then agent, then role.
type roles map[string]map[string]string

func (r roles) FindMemberRole(_ context.Context, account, agent string) (string, error) {
	return r[account][agent], nil
}

type brokenRoles struct{}

func (brokenRoles) FindMemberRole(context.Context, string, string) (string, error) {
	return "", errors.New("the store is down")
}

// schemaCall runs guard over a call to tool on ctx, and reports the refusal's
// text, or "" when the tool ran.
func schemaCall(t *testing.T, guard gomcp.Middleware, ctx context.Context, tool string) string {
	t.Helper()
	ran := false
	next := func(context.Context, string, gomcp.Request) (gomcp.Result, error) {
		ran = true
		return &gomcp.CallToolResult{}, nil
	}
	req := &gomcp.ServerRequest[*gomcp.CallToolParamsRaw]{Params: &gomcp.CallToolParamsRaw{Name: tool}}
	res, err := guard(next)(ctx, methodCallTool, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	r, _ := res.(*gomcp.CallToolResult)
	if r == nil || r.IsError == ran {
		t.Fatalf("the tool ran = %v and the answer is %#v; want exactly one of a run and a refusal", ran, res)
	}
	if ran {
		return ""
	}
	return r.Content[0].(*gomcp.TextContent).Text
}

func TestSchemaAdminGuard(t *testing.T) {
	members := roles{
		schemaOps: {"olive": authentities.RoleOwner, "ada": authentities.RoleAdmin, "mel": authentities.RoleMember},
		"home":    {"olive": authentities.RoleOwner, "sam": authentities.RoleOwner},
	}
	for name, tc := range map[string]struct {
		ctx    context.Context
		refuse string
	}{
		"the instance's owner":                      {person("olive", schemaOps), ""},
		"the instance's admin":                      {person("ada", schemaOps), ""},
		"a plain member of the admin account":       {person("mel", schemaOps), MsgSchemaAdminRequired},
		"the owner of another account":              {person("sam", "home"), MsgSchemaAdminRequired},
		"the instance's owner acting at home":       {person("olive", "home"), MsgSchemaAdminRequired},
		"a stranger naming the admin account":       {person("sam", schemaOps), MsgSchemaAdminRequired},
		"a signed-in person with no active account": {person("sam", ""), MsgSchemaAdminRequired},
		"nobody signed in":                          {context.Background(), MsgNoSignInForConnection},
	} {
		t.Run(name, func(t *testing.T) {
			guard := SchemaAdminGuard(schemaOps, members, slog.New(slog.DiscardHandler))
			for tool := range schemaChangeTools {
				if got := schemaCall(t, guard, tc.ctx, tool); got != tc.refuse {
					t.Errorf("%s answered %q, want %q", tool, got, tc.refuse)
				}
			}
			for _, tool := range []string{"resource_type_list", "resource_type_get", "resource_type_preset_list",
				"resource_type_behavior_set", "resource_create"} {
				if got := schemaCall(t, guard, tc.ctx, tool); got != "" {
					t.Errorf("%s was refused with %q; want it left alone", tool, got)
				}
			}
		})
	}
}

func TestSchemaAdminGuard_NamesNoAccountRefusesNothing(t *testing.T) {
	for _, account := range []string{"", "  "} {
		guard := SchemaAdminGuard(account, roles{}, slog.New(slog.DiscardHandler))
		if got := schemaCall(t, guard, person("sam", "home"), "resource_type_delete"); got != "" {
			t.Errorf("account %q refused with %q; want a pass-through", account, got)
		}
	}
}

func TestSchemaAdminGuard_FailsClosedWhenTheRoleCannotBeRead(t *testing.T) {
	var logs bytes.Buffer
	guard := SchemaAdminGuard(schemaOps, brokenRoles{}, slog.New(slog.NewTextHandler(&logs, nil)))
	if got := schemaCall(t, guard, person("olive", schemaOps), "resource_type_delete"); got != MsgSchemaAdminCheckFailed {
		t.Errorf("got %q, want %q", got, MsgSchemaAdminCheckFailed)
	}
	if !strings.Contains(logs.String(), "the store is down") {
		t.Errorf("the log %q does not carry the cause", logs.String())
	}
}

// Every resource-type tool that is not read-only is either guarded or named
// here as an account's own setting, so a tool added later cannot slip past.
func TestSchemaAdminGuard_CoversEveryResourceTypeToolThatChangesSomething(t *testing.T) {
	server, err := NewMCPServer(&stubResourceTypeService{}, &stubResourceService{}, nil, nil, nil, nil, nil,
		[]string{string(ServiceResourceType)})
	if err != nil {
		t.Fatal(err)
	}
	readOnly, err := ReadOnlyToolNames(context.Background(), server)
	if err != nil {
		t.Fatal(err)
	}
	reads := map[string]bool{}
	for _, name := range readOnly {
		reads[name] = true
	}
	perAccount := map[string]bool{"resource_type_behavior_set": true}
	known, err := KnownTools(server)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for name := range known {
		if !reads[name] && !perAccount[name] && !schemaChangeTools[name] {
			t.Errorf("%s changes resource types and is not guarded", name)
		}
	}
}
