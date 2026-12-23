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
	"fmt"
	"log/slog"
	"net/http"
	"os"

	"github.com/wepala/weos/v3/application"
	mcpserver "github.com/wepala/weos/v3/internal/mcp"

	"github.com/labstack/echo/v4"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/open-feature/go-sdk/openfeature"
	"go.uber.org/fx"
)

// mcpOverHTTPWorld is the instance of accountScopedWorld with the MCP server
// mounted on it as serve.go mounts it: Streamable HTTP at /api/mcp, behind the
// session guards, answering each call as the person whose session carried it.
type mcpOverHTTPWorld struct {
	*accountScopedWorld

	fence          *application.AccountFence
	featureAdmin   *application.FeatureAdminService
	featureClient  *openfeature.Client
	episodicRecall application.EpisodicRecall

	// clients holds each person's open MCP conversation, by email.
	clients map[string]*gomcp.ClientSession
}

func newMCPOverHTTPWorld() *mcpOverHTTPWorld {
	w := &mcpOverHTTPWorld{
		accountScopedWorld: &accountScopedWorld{
			accounts: map[string]string{},
			people:   map[string]*person{},
		},
		clients: map[string]*gomcp.ClientSession{},
	}
	w.extraOptions = []fx.Option{
		fx.Populate(&w.fence, &w.featureAdmin, &w.featureClient, &w.episodicRecall),
	}
	return w
}

// mountMCP mounts the MCP server the way serve.go does.
func (w *mcpOverHTTPWorld) mountMCP(api *echo.Group, guards []echo.MiddlewareFunc) error {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	server, err := mcpserver.NewConfiguredServer(
		w.resourceTypeService, w.resourceService, nil, nil, w.episodicRecall, w.featureAdmin,
		application.ToolFeatureGate(w.featureClient), log,
	)
	if err != nil {
		return fmt.Errorf("could not build the MCP server: %w", err)
	}
	server.AddReceivingMiddleware(mcpserver.AccountGuard(w.fence))
	handler := echo.WrapHandler(mcpserver.HandlerForServer(server, log))
	api.Any("/mcp", handler, guards...)
	api.Any("/mcp/*", handler, guards...)
	return nil
}

// cookieTransport sends every request with one person's session cookie, as
// their MCP client does.
type cookieTransport struct{ cookie string }

func (t cookieTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Cookie", t.cookie)
	return http.DefaultTransport.RoundTrip(r)
}

// signedInTo gives a person a session that acts in the named account.
func (w *mcpOverHTTPWorld) signedInTo(email, account string) (*person, error) {
	id, ok := w.accounts[account]
	if !ok {
		return nil, fmt.Errorf("no account named %q has been staged", account)
	}
	if err := w.stageSession(email, id); err != nil {
		return nil, err
	}
	return w.people[email], nil
}

// mcpClient returns the person's MCP conversation with the instance, opening
// it over HTTP when they have none.
func (w *mcpOverHTTPWorld) mcpClient(email, account string) (*gomcp.ClientSession, error) {
	if c, ok := w.clients[email]; ok {
		return c, nil
	}
	p, err := w.signedInTo(email, account)
	if err != nil {
		return nil, err
	}
	client := gomcp.NewClient(&gomcp.Implementation{Name: "acceptance", Version: "0.1.0"}, nil)
	session, err := client.Connect(context.Background(), &gomcp.StreamableClientTransport{
		Endpoint:             w.server.URL + "/api/mcp",
		HTTPClient:           &http.Client{Transport: cookieTransport{cookie: p.cookie}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("%q could not open an MCP conversation: %w", email, err)
	}
	w.clients[email] = session
	return session, nil
}

// addMember makes a person a member of an account with the given role,
// registering them first when the scenario has not met them.
func (w *mcpOverHTTPWorld) addMember(email, account, role string) error {
	p, err := w.personFor(email, aPassword)
	if err != nil {
		return err
	}
	id, ok := w.accounts[account]
	if !ok {
		return fmt.Errorf("no account named %q has been staged", account)
	}
	if err := w.accountRepo.SaveMember(context.Background(), id, p.agentID, role); err != nil {
		return fmt.Errorf("could not add %q to %q as %s: %w", email, account, role, err)
	}
	return nil
}

func (w *mcpOverHTTPWorld) close() {
	for _, c := range w.clients {
		_ = c.Close() // the conversation ends with the instance either way
	}
	w.teardown()
	if w.tmpDir != "" {
		_ = os.RemoveAll(w.tmpDir) // a leftover temp directory changes no result
	}
}
