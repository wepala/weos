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
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	apimw "github.com/wepala/weos/v3/api/middleware"
	"github.com/wepala/weos/v3/application"

	authapp "github.com/akeemphilbert/pericarp/pkg/auth/application"
	authentities "github.com/akeemphilbert/pericarp/pkg/auth/domain/entities"
	authhttp "github.com/akeemphilbert/pericarp/pkg/auth/infrastructure/http"
	"github.com/akeemphilbert/pericarp/pkg/auth/infrastructure/session"
)

// callbackCells is an in-memory account -> cell record.
type callbackCells struct {
	mu    sync.Mutex
	cells map[string]string
}

func newCallbackCells(records map[string]string) *callbackCells {
	c := &callbackCells{cells: map[string]string{}}
	for k, v := range records {
		c.cells[k] = v
	}
	return c
}

func (c *callbackCells) CellOf(_ context.Context, account string) (string, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cell, ok := c.cells[account]
	return cell, ok, nil
}

func (c *callbackCells) Record(_ context.Context, account, cell string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.cells[account]; ok {
		return false, nil
	}
	c.cells[account] = cell
	return true, nil
}

func (c *callbackCells) Move(_ context.Context, account, cell string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	from := c.cells[account]
	c.cells[account] = cell
	return from, nil
}

func (c *callbackCells) RecordUnrecorded(ctx context.Context, accounts []string, cell string) (int, error) {
	n := 0
	for _, a := range accounts {
		if wrote, _ := c.Record(ctx, a, cell); wrote {
			n++
		}
	}
	return n, nil
}

func (c *callbackCells) AccountsOn(_ context.Context, cell string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for a, on := range c.cells {
		if on == cell {
			out = append(out, a)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (c *callbackCells) Accounts(ctx context.Context) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for a := range c.cells {
		out = append(out, a)
	}
	sort.Strings(out)
	return out, nil
}

// signedInAuthService is the AuthenticationService pericarp's callback reaches
// for a sign-in that resolves account: it counts the sessions it creates.
type signedInAuthService struct {
	authapp.AuthenticationService
	account  string
	sessions int
}

func (s *signedInAuthService) ValidateState(context.Context, string, string) error { return nil }

func (s *signedInAuthService) ExchangeCode(context.Context, string, string, string, string) (*authapp.AuthResult, error) {
	return &authapp.AuthResult{UserInfo: authapp.UserInfo{Provider: "google", ProviderUserID: "google-sub-5120",
		Email: "nadia.okafor@example.com", EmailVerified: true}}, nil
}

func (s *signedInAuthService) FindOrCreateAgent(context.Context, authapp.UserInfo) (*authentities.Agent, *authentities.Credential, *authentities.Account, error) {
	agent, err := (&authentities.Agent{}).With("agent-nadia", "Nadia Okafor", authentities.AgentTypePerson)
	if err != nil {
		return nil, nil, nil, err
	}
	cred, err := (&authentities.Credential{}).With("cred-nadia", "agent-nadia", "google", "google-sub-5120",
		"nadia.okafor@example.com", "Nadia Okafor")
	if err != nil {
		return nil, nil, nil, err
	}
	account, err := (&authentities.Account{}).With(s.account, "Okafor Studio", authentities.AccountTypePersonal)
	if err != nil {
		return nil, nil, nil, err
	}
	return agent, cred, account, nil
}

func (s *signedInAuthService) CreateSession(_ context.Context, agentID, accountID, credentialID, ip, ua string,
	d time.Duration, _ ...authapp.AccountTrustOption) (*authentities.AuthSession, error) {
	s.sessions++
	return (&authentities.AuthSession{}).With("session-1", agentID, accountID, credentialID, ip, ua, time.Now().Add(d+time.Hour))
}

func (s *signedInAuthService) IssueIdentityToken(context.Context, *authentities.Agent, string, ...authapp.AccountTrustOption) (string, error) {
	return "", nil
}

// cookieSessionManager hands the callback a pending flow and counts the
// session cookies it sets.
type cookieSessionManager struct {
	session.SessionManager
	cookies int
}

func (m *cookieSessionManager) GetFlowData(http.ResponseWriter, *http.Request) (*session.FlowData, error) {
	return &session.FlowData{State: "state-42", CodeVerifier: "verifier", Provider: "google"}, nil
}

func (m *cookieSessionManager) CreateHTTPSession(w http.ResponseWriter, _ *http.Request, _ session.SessionData) error {
	m.cookies++
	http.SetCookie(w, &http.Cookie{Name: "weos-session", Value: "signed"})
	return nil
}

// runCellCallback drives pericarp's callback for a sign-in that resolves
// account, through the wrapper and the decorated service serve mounts on the
// cell thisCell.
func runCellCallback(t *testing.T, cells *callbackCells, logs *bootLogCapture, account string) (*httptest.ResponseRecorder, *signedInAuthService, *cookieSessionManager) {
	t.Helper()
	check := application.ProvideSignInCell(application.NewRecordedCellPartition(thisCell, cells, time.Minute), cells, logs)
	var cell apimw.CellHolds = check
	auth := &signedInAuthService{account: account}
	sm := &cookieSessionManager{}
	handlers := authhttp.NewAuthHandlers(authhttp.HandlerConfig{
		AuthService:    withCallbackCellCheck(auth, cell),
		SessionManager: sm,
	})
	req := httptest.NewRequest(http.MethodGet, "/api/auth/callback?code=provider-code&state=state-42", nil)
	rec := httptest.NewRecorder()
	if err := authCallbackHandler(handlers.Callback, cell, logs)(echo.New().NewContext(req, rec)); err != nil {
		t.Fatalf("handler returned error: %v", err)
	}
	return rec, auth, sm
}

// The browser OAuth callback on a cell checks the account the sign-in resolved
// before any session exists: an account another cell holds gets 421 naming it,
// with no session and no cookie, and stays on that cell; the cell's own
// account signs in; an account with no record is recorded here with one
// warning.
func TestAuthCallback_OnACellChecksTheResolvedAccountBeforeASession(t *testing.T) {
	cells := newCallbackCells(map[string]string{"acct-own": thisCell, "acct-foreign": otherCell})

	t.Run("another cell's account", func(t *testing.T) {
		logs := &bootLogCapture{}
		rec, auth, sm := runCellCallback(t, cells, logs, "acct-foreign")
		if rec.Code != http.StatusMisdirectedRequest {
			t.Fatalf("status = %d, want 421; body=%s", rec.Code, rec.Body.String())
		}
		if h := rec.Header().Get(apimw.MisdirectedAccountHeader); h != "acct-foreign" {
			t.Fatalf("%s = %q, want acct-foreign", apimw.MisdirectedAccountHeader, h)
		}
		if auth.sessions != 0 || sm.cookies != 0 || len(rec.Result().Cookies()) != 0 {
			t.Fatalf("a refused sign-in made %d session(s), %d session cookie(s), and answered %d cookie(s); want none",
				auth.sessions, sm.cookies, len(rec.Result().Cookies()))
		}
		if cell, _, _ := cells.CellOf(context.Background(), "acct-foreign"); cell != otherCell {
			t.Fatalf("the sign-in moved acct-foreign to %q", cell)
		}
	})

	t.Run("the cell's own account", func(t *testing.T) {
		rec, auth, sm := runCellCallback(t, cells, &bootLogCapture{}, "acct-own")
		if rec.Code != http.StatusFound || auth.sessions != 1 || sm.cookies != 1 {
			t.Fatalf("status = %d with %d session(s) and %d cookie(s), want 302 with one of each; body=%s",
				rec.Code, auth.sessions, sm.cookies, rec.Body.String())
		}
	})

	t.Run("an account with no record", func(t *testing.T) {
		logs := &bootLogCapture{}
		rec, auth, _ := runCellCallback(t, cells, logs, "acct-unrecorded")
		if rec.Code != http.StatusFound || auth.sessions != 1 {
			t.Fatalf("status = %d with %d session(s), want 302 and a session; body=%s", rec.Code, auth.sessions, rec.Body.String())
		}
		if cell, found, _ := cells.CellOf(context.Background(), "acct-unrecorded"); !found || cell != thisCell {
			t.Fatalf("acct-unrecorded is on %q (%v), want %s", cell, found, thisCell)
		}
		if w := logs.mentioning("this cell recorded it at sign-in"); len(w) != 1 {
			t.Fatalf("the repair logged %d warning(s), want 1: %v", len(w), logs.lines)
		}
	})
}

// With no cell the callback is pericarp's, unchanged.
func TestAuthCallback_WithNoCellChecksNothing(t *testing.T) {
	auth := &signedInAuthService{account: "acct-foreign"}
	sm := &cookieSessionManager{}
	handlers := authhttp.NewAuthHandlers(authhttp.HandlerConfig{
		AuthService:    withCallbackCellCheck(auth, nil),
		SessionManager: sm,
	})
	req := httptest.NewRequest(http.MethodGet, "/api/auth/callback?code=provider-code&state=state-42", nil)
	rec := httptest.NewRecorder()
	if err := authCallbackHandler(handlers.Callback, nil, nil)(echo.New().NewContext(req, rec)); err != nil {
		t.Fatalf("handler returned error: %v", err)
	}
	if rec.Code != http.StatusFound || auth.sessions != 1 || sm.cookies != 1 {
		t.Fatalf("status = %d with %d session(s), want 302 and a session", rec.Code, auth.sessions)
	}
}
