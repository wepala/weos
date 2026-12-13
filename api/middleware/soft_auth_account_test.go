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
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	authentities "github.com/akeemphilbert/pericarp/pkg/auth/domain/entities"
	authrepos "github.com/akeemphilbert/pericarp/pkg/auth/domain/repositories"
	"github.com/labstack/echo/v4"
)

type softCreds struct{ authrepos.CredentialRepository }

func (softCreds) FindByEmail(context.Context, string) ([]*authentities.Credential, error) {
	cred, err := new(authentities.Credential).With("cred-mara", "agent-mara", "password", "mara", "mara@example.com", "Mara")
	if err != nil {
		return nil, err
	}
	return []*authentities.Credential{cred}, nil
}

type softAgents struct{ authrepos.AgentRepository }

func (softAgents) FindByID(context.Context, string) (*authentities.Agent, error) {
	return new(authentities.Agent).With("agent-mara", "Mara", authentities.AgentTypePerson)
}

type softAccounts struct{ authrepos.AccountRepository }

func (softAccounts) FindByMember(context.Context, string) ([]*authentities.Account, error) {
	own, err := new(authentities.Account).With("acct-mara", "Mara", authentities.AccountTypePersonal)
	if err != nil {
		return nil, err
	}
	dana, err := new(authentities.Account).With("acct-dana", "Dana", authentities.AccountTypePersonal)
	if err != nil {
		return nil, err
	}
	return []*authentities.Account{own, dana}, nil
}

// TestSoftAuth_ActsInTheAccountTheRequestNames pins dev mode's way to change
// the account a person works in: X-Dev-Account names one of her accounts, and
// an account she is not a member of is ignored.
func TestSoftAuth_ActsInTheAccountTheRequestNames(t *testing.T) {
	mw := SoftAuth(softCreds{}, softAgents{}, softAccounts{}, nopLogger{})
	for _, tc := range []struct{ header, want string }{
		{"", "acct-mara"},
		{"acct-dana", "acct-dana"},
		{"acct-someone-else", "acct-mara"},
	} {
		e := echo.New()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if tc.header != "" {
			req.Header.Set("X-Dev-Account", tc.header)
		}
		c := e.NewContext(req, httptest.NewRecorder())
		var got string
		if err := mw(func(c echo.Context) error {
			if id := auth.AgentFromCtx(c.Request().Context()); id != nil {
				got = id.ActiveAccountID
			}
			return nil
		})(c); err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("X-Dev-Account %q: acting in %q, want %q", tc.header, got, tc.want)
		}
	}
}

// warnLog keeps each Warn message.
type warnLog struct {
	nopLogger
	warns []string
}

func (l *warnLog) Warn(_ context.Context, msg string, _ ...any) { l.warns = append(l.warns, msg) }

// Finding wm-ezv5ob: an X-Dev-Account naming an account the dev user is not a
// member of was ignored silently, so a test or a developer acting "in" it read
// her own account's records and could not tell. The request still acts in her
// own account, and the ignored header is logged once per person and account,
// not once per request.
func TestSoftAuth_LogsAnAccountHeaderItIgnores(t *testing.T) {
	log := &warnLog{}
	mw := SoftAuth(softCreds{}, softAgents{}, softAccounts{}, log)
	for i := 0; i < 3; i++ {
		e := echo.New()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Dev-Account", "acct-someone-else")
		c := e.NewContext(req, httptest.NewRecorder())
		if err := mw(func(echo.Context) error { return nil })(c); err != nil {
			t.Fatal(err)
		}
	}
	if len(log.warns) != 1 {
		t.Fatalf("three requests naming an account she is not in logged %d warning(s) %q, want one", len(log.warns), log.warns)
	}
}
