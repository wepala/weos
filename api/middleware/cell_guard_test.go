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

func serveCellGuarded(t *testing.T, guard echo.MiddlewareFunc, req *http.Request) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	e := echo.New()
	ran := false
	e.GET("/api/resources", func(c echo.Context) error { ran = true; return c.NoContent(http.StatusOK) }, guard)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec, ran
}

func TestACellRefusesAForeignAccountBeforeAnyHandlerRuns(t *testing.T) {
	sm := cookieSessions{data: &session.SessionData{AccountID: "acct-tomas"}}
	log := &cellErrorLines{}
	guard := CellGuard(cellOf{cell: "n4h7k2qd", holds: map[string]bool{"acct-maya": true}}, sm, nil, log)
	req := httptest.NewRequest(http.MethodGet, "/api/resources", nil)
	req.AddCookie(&http.Cookie{Name: "weos-session", Value: "x"})
	rec, ran := serveCellGuarded(t, guard, req)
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

func TestACellServesItsOwnAccount(t *testing.T) {
	sm := cookieSessions{data: &session.SessionData{AccountID: "acct-maya"}}
	guard := CellGuard(cellOf{cell: "n4h7k2qd", holds: map[string]bool{"acct-maya": true}}, sm, nil, nopLogger{})
	req := httptest.NewRequest(http.MethodGet, "/api/resources", nil)
	req.AddCookie(&http.Cookie{Name: "weos-session", Value: "x"})
	if rec, ran := serveCellGuarded(t, guard, req); !ran || rec.Code != http.StatusOK {
		t.Fatalf("own account: ran=%v status=%d", ran, rec.Code)
	}
}

func TestACellRefusesAForeignBearerToken(t *testing.T) {
	jwt := claimsFor{claims: &authapp.PericarpClaims{AgentID: "ops", ActiveAccountID: "acct-tomas"}}
	guard := CellGuard(cellOf{cell: "n4h7k2qd"}, cookieSessions{}, jwt, nopLogger{})
	req := httptest.NewRequest(http.MethodGet, "/api/resources", nil)
	req.Header.Set("Authorization", "Bearer tok")
	if rec, ran := serveCellGuarded(t, guard, req); ran || rec.Code != http.StatusMisdirectedRequest {
		t.Fatalf("foreign token: ran=%v status=%d, want 421", ran, rec.Code)
	}
}

func TestAnUnauthenticatedRequestIsLeftToTheRoutesOwnAuthentication(t *testing.T) {
	guard := CellGuard(cellOf{cell: "n4h7k2qd"}, cookieSessions{}, claimsFor{}, nopLogger{})
	req := httptest.NewRequest(http.MethodGet, "/api/resources", nil)
	if _, ran := serveCellGuarded(t, guard, req); !ran {
		t.Fatal("a request with no session or token must reach the route")
	}
}

func TestACellThatCannotReadItsRecordRefusesWithRetry(t *testing.T) {
	sm := cookieSessions{data: &session.SessionData{AccountID: "acct-maya"}}
	guard := CellGuard(cellOf{cell: "n4h7k2qd", readErr: errors.New("db down")}, sm, nil, nopLogger{})
	req := httptest.NewRequest(http.MethodGet, "/api/resources", nil)
	req.AddCookie(&http.Cookie{Name: "weos-session", Value: "x"})
	rec, ran := serveCellGuarded(t, guard, req)
	if ran || rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("unreadable record: ran=%v status=%d retry=%q", ran, rec.Code, rec.Header().Get("Retry-After"))
	}
}
