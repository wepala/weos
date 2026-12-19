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
package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	authapp "github.com/akeemphilbert/pericarp/pkg/auth/application"
	"github.com/akeemphilbert/pericarp/pkg/auth/infrastructure/session"
	"github.com/labstack/echo/v4"
)

type cellOf struct {
	cell    string
	holds   map[string]bool
	readErr error
}

func (c cellOf) Cell() string { return c.cell }
func (c cellOf) Holds(_ context.Context, account string) (bool, error) {
	if c.readErr != nil {
		return false, c.readErr
	}
	return c.holds[account], nil
}

type cellErrorLines struct {
	nopLogger
	n int
}

func (l *cellErrorLines) Error(context.Context, string, ...any) { l.n++ }

// serveCellChecked runs one request through authn, then the cell check, then
// a handler, and reports whether the handler ran.
func serveCellChecked(t *testing.T, authn, check echo.MiddlewareFunc, req *http.Request) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	e := echo.New()
	ran := false
	e.GET("/api/resources", func(c echo.Context) error { ran = true; return c.NoContent(http.StatusOK) }, authn, check)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec, ran
}

// resolvedIn stands for a route's authentication that resolved account.
func resolvedIn(account string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			ctx := auth.ContextWithAgent(c.Request().Context(),
				&auth.Identity{AgentID: "agent-1", AccountIDs: []string{account}, ActiveAccountID: account})
			c.SetRequest(c.Request().WithContext(ctx))
			return next(c)
		}
	}
}

func anonymous() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc { return next }
}

var mayasCell = cellOf{cell: "n4h7k2qd", holds: map[string]bool{"acct-maya": true}}

func TestACellRefusesAForeignEffectiveAccountBeforeTheHandlerRuns(t *testing.T) {
	log := &cellErrorLines{}
	rec, ran := serveCellChecked(t, resolvedIn("acct-tomas"), CellPartition(mayasCell, log),
		httptest.NewRequest(http.MethodGet, "/api/resources", nil))
	if ran {
		t.Fatal("the handler ran for an account the cell does not hold")
	}
	if rec.Code != http.StatusMisdirectedRequest {
		t.Fatalf("status = %d, want 421", rec.Code)
	}
	if got := rec.Header().Get(MisdirectedAccountHeader); got != "acct-tomas" {
		t.Fatalf("%s = %q, want acct-tomas", MisdirectedAccountHeader, got)
	}
	if log.n != 1 {
		t.Fatalf("the refusal was logged %d times at error level, want once", log.n)
	}
}

func TestACellServesItsOwnEffectiveAccount(t *testing.T) {
	if rec, ran := serveCellChecked(t, resolvedIn("acct-maya"), CellPartition(mayasCell, nopLogger{}),
		httptest.NewRequest(http.MethodGet, "/api/resources", nil)); !ran || rec.Code != http.StatusOK {
		t.Fatalf("own account: ran=%v status=%d", ran, rec.Code)
	}
}

// The check reads the identity the route resolved, not the raw request: a
// foreign session cookie beside an identity for the cell's own account is
// served, because the handler acts in the identity's account.
func TestACellChecksTheResolvedIdentityNotTheRawRequest(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/resources", nil)
	req.AddCookie(&http.Cookie{Name: "weos-session", Value: "x"})
	if rec, ran := serveCellChecked(t, resolvedIn("acct-maya"), CellPartition(mayasCell, nopLogger{}), req); !ran || rec.Code != http.StatusOK {
		t.Fatalf("resolved own account: ran=%v status=%d", ran, rec.Code)
	}
}

func TestARequestWithNoIdentityIsLeftToItsRoute(t *testing.T) {
	if _, ran := serveCellChecked(t, anonymous(), CellPartition(mayasCell, nopLogger{}),
		httptest.NewRequest(http.MethodGet, "/api/resources", nil)); !ran {
		t.Fatal("a request with no identity must reach the route")
	}
}

func TestACellThatCannotReadItsRecordRefusesWithRetry(t *testing.T) {
	cell := cellOf{cell: "n4h7k2qd", readErr: errors.New("db down")}
	rec, ran := serveCellChecked(t, resolvedIn("acct-maya"), CellPartition(cell, nopLogger{}),
		httptest.NewRequest(http.MethodGet, "/api/resources", nil))
	if ran || rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("unreadable record: ran=%v status=%d retry=%q", ran, rec.Code, rec.Header().Get("Retry-After"))
	}
}

// OptionalAuth resolves the session's account, and the check after it refuses
// a foreign one and serves the cell's own.
func TestACellChecksTheAccountOptionalAuthResolved(t *testing.T) {
	for account, want := range map[string]int{"acct-tomas": http.StatusMisdirectedRequest, "acct-maya": http.StatusOK} {
		sm := cookieSessions{data: &session.SessionData{SessionID: "s1", AccountID: account}}
		as := validating{info: &authapp.SessionInfo{AgentID: "agent-1", AccountID: account}}
		req := httptest.NewRequest(http.MethodGet, "/api/resources", nil)
		req.AddCookie(&http.Cookie{Name: "weos-session", Value: "x"})
		rec, _ := serveCellChecked(t, echo.WrapMiddleware(OptionalAuth(sm, as)), CellPartition(mayasCell, nopLogger{}), req)
		if rec.Code != want {
			t.Fatalf("OptionalAuth session in %s: status = %d, want %d", account, rec.Code, want)
		}
	}
}

// SoftAuth resolves the dev person's account, and the check after it refuses
// that account on a cell that does not hold it.
func TestACellChecksTheAccountSoftAuthResolved(t *testing.T) {
	soft := SoftAuth(softCreds{}, softAgents{}, softAccounts{}, nopLogger{})
	rec, ran := serveCellChecked(t, soft, CellPartition(mayasCell, nopLogger{}),
		httptest.NewRequest(http.MethodGet, "/api/resources", nil))
	if ran || rec.Code != http.StatusMisdirectedRequest || rec.Header().Get(MisdirectedAccountHeader) != "acct-mara" {
		t.Fatalf("SoftAuth foreign account: ran=%v status=%d header=%q", ran, rec.Code, rec.Header().Get(MisdirectedAccountHeader))
	}
	maras := cellOf{cell: "n4h7k2qd", holds: map[string]bool{"acct-mara": true}}
	if rec, ran := serveCellChecked(t, soft, CellPartition(maras, nopLogger{}),
		httptest.NewRequest(http.MethodGet, "/api/resources", nil)); !ran || rec.Code != http.StatusOK {
		t.Fatalf("SoftAuth own account: ran=%v status=%d", ran, rec.Code)
	}
}

// A handler that reads the session itself is checked against that session's
// validated account; an identity a token put on the context wins.
func TestTheSessionCheckUsesTheValidatedSessionUnlessATokenResolved(t *testing.T) {
	sm := cookieSessions{data: &session.SessionData{SessionID: "s1", AccountID: "acct-tomas"}}
	as := validating{info: &authapp.SessionInfo{AgentID: "agent-1", AccountID: "acct-tomas"}}
	check := CellPartitionBySession(mayasCell, sm, as, nopLogger{})
	withCookie := func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/api/resources", nil)
		req.AddCookie(&http.Cookie{Name: "weos-session", Value: "x"})
		return req
	}
	if rec, ran := serveCellChecked(t, anonymous(), check, withCookie()); ran || rec.Code != http.StatusMisdirectedRequest {
		t.Fatalf("foreign session: ran=%v status=%d, want 421", ran, rec.Code)
	}
	if rec, ran := serveCellChecked(t, resolvedIn("acct-maya"), check, withCookie()); !ran || rec.Code != http.StatusOK {
		t.Fatalf("own token beside a foreign session: ran=%v status=%d, want served", ran, rec.Code)
	}
	if _, ran := serveCellChecked(t, anonymous(), check, httptest.NewRequest(http.MethodGet, "/api/resources", nil)); !ran {
		t.Fatal("no session: the handler must answer")
	}
	refused := CellPartitionBySession(mayasCell, sm, validating{err: errors.New("revoked")}, nopLogger{})
	if _, ran := serveCellChecked(t, anonymous(), refused, withCookie()); !ran {
		t.Fatal("a session that does not validate is the handler's to refuse")
	}
}
