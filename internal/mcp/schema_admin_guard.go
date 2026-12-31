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
	"context"
	"log/slog"
	"strings"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	authentities "github.com/akeemphilbert/pericarp/pkg/auth/domain/entities"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// schemaChangeTools are the tools that change what every account on the
// instance shares: resource types and presets. They are the MCP side of the
// REST routes api/middleware.RequireInstanceAdmin guards, and the two lists
// must stay the same.
//
// resource_type_behavior_set is not one of them: it writes the caller's own
// account's setting, and the service already requires an owner or admin of
// that account.
var schemaChangeTools = map[string]bool{
	"resource_type_create":         true,
	"resource_type_update":         true,
	"resource_type_delete":         true,
	"resource_type_preset_install": true,
}

// MsgSchemaAdminRequired answers a caller who may not change the instance's
// resource types. It names the way through, because the two common refusals of
// a real operator are acting in another account and an impersonation still
// running.
const MsgSchemaAdminRequired = "Only an owner or admin of this instance's admin account, acting in it, " +
	"may change resource types or install presets. If you run this instance, switch to the instance " +
	"admin account, end any impersonation, then call again."

// MsgSchemaAdminCheckFailed answers a call whose caller's role could not be
// read. Nothing was changed.
const MsgSchemaAdminCheckFailed = "The server could not check whether you may change resource types, " +
	"so nothing was changed. Try again."

// AccountRoles reads a person's role in an account: "" when they have none.
type AccountRoles interface {
	FindMemberRole(ctx context.Context, accountID, agentID string) (string, error)
}

// SchemaAdminGuard refuses a call to a schemaChangeTools tool unless the caller
// is an owner or admin of instanceAccountID, acting in it. It is the rule
// api/middleware.RequireInstanceAdmin applies to the same changes over REST:
// owning an account is not enough, because a first sign-in makes everyone the
// owner of one, and the role is read in the instance admin account itself.
//
// It guards the calls, not the service, because the instance's own startup work
// installs presets through the service with nobody signed in.
//
// A call with nobody signed in is refused, and a role that cannot be read
// refuses the call too. An empty instanceAccountID refuses nothing, so an
// instance that names no admin account keeps the behavior it had. The stdio
// server does not use this guard: it is a local process that already holds the
// instance's database.
func SchemaAdminGuard(instanceAccountID string, roles AccountRoles, logger *slog.Logger) gomcp.Middleware {
	instanceAccountID = strings.TrimSpace(instanceAccountID)
	return func(next gomcp.MethodHandler) gomcp.MethodHandler {
		if instanceAccountID == "" {
			return next
		}
		return func(ctx context.Context, method string, req gomcp.Request) (gomcp.Result, error) {
			call, ok := req.(*gomcp.CallToolRequest)
			if method != methodCallTool || !ok || call.Params == nil || !schemaChangeTools[call.Params.Name] {
				return next(ctx, method, req)
			}
			identity := auth.AgentFromCtx(ctx)
			if identity == nil {
				return refusal(MsgNoSignInForConnection), nil
			}
			refuse := func(reason string) (gomcp.Result, error) {
				logger.WarnContext(ctx, "instance admin required: refused a tool call that changes the instance's resource types",
					"reason", reason, "tool", call.Params.Name,
					"caller_agent_id", identity.AgentID, "account_id", identity.ActiveAccountID)
				return refusal(MsgSchemaAdminRequired), nil
			}
			if identity.ActiveAccountID != instanceAccountID {
				return refuse("the caller is not acting in the instance admin account")
			}
			role, err := roles.FindMemberRole(ctx, instanceAccountID, identity.AgentID)
			if err != nil {
				logger.ErrorContext(ctx, "instance admin required: failed to read the caller's role",
					"tool", call.Params.Name, "caller_agent_id", identity.AgentID, "error", err)
				return refusal(MsgSchemaAdminCheckFailed), nil
			}
			if role != authentities.RoleOwner && role != authentities.RoleAdmin {
				return refuse("the caller is not an owner or admin of the instance admin account")
			}
			return next(ctx, method, req)
		}
	}
}
