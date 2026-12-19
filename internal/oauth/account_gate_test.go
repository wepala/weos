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

package oauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	authapp "github.com/akeemphilbert/pericarp/pkg/auth/application"
	authentities "github.com/akeemphilbert/pericarp/pkg/auth/domain/entities"
	"github.com/labstack/echo/v4"
)

// signingInAuthService resolves every callback to one person and account.
type signingInAuthService struct {
	fakeGateAuthService
	agent   *authentities.Agent
	account *authentities.Account
}

func (f *signingInAuthService) FindOrCreateAgent(context.Context, authapp.UserInfo) (*authentities.Agent, *authentities.Credential, *authentities.Account, error) {
	f.findOrCreateCalls++
	return f.agent, nil, f.account, nil
}

// misdirectGate refuses one account the way a cell does, and records every
// account it was asked about.
type misdirectGate struct {
	foreign string
	asked   []string
}

func (g *misdirectGate) gate(c echo.Context, accountID string) (bool, error) {
	g.asked = append(g.asked, accountID)
	if accountID != g.foreign {
		return false, nil
	}
	c.Response().Header().Set("X-Weos-Misdirected-Account", accountID)
	return true, c.JSON(http.StatusMisdirectedRequest, map[string]string{"code": "misdirected"})
}

// On a cell, the callback checks the account the sign-in resolved before the
// pending code takes its identity: an account another cell holds is refused
// with 421 naming it, and the code stays pending, with no identity, so no
// token can be exchanged for it here. The cell's own account gets its code.
func TestCallbackChecksTheResolvedAccountBeforeTheCodeTakesIt(t *testing.T) {
	agent, err := new(authentities.Agent).With("agent-dana", "Dana Whitfield", authentities.AgentTypePerson)
	mustNoErr(t, err, "agent")
	for _, tc := range []struct {
		name, account string
		refused       bool
	}{
		{"another cell's account", "acct-elsewhere", true},
		{"this cell's account", "acct-here", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account, err := new(authentities.Account).With(tc.account, "Dana's account", authentities.AccountTypePersonal)
			mustNoErr(t, err, "account")
			db := setupTestDB(t)
			codeRepo := NewAuthCodeRepository(db)
			code := &OAuthAuthorizationCode{ClientID: "client-1", RedirectURI: "https://client.example/cb",
				CodeChallenge: "challenge", CodeChallengeMethod: "S256", Status: StatusPending}
			mustNoErr(t, codeRepo.Create(context.Background(), code), "create pending code")
			auth := &signingInAuthService{agent: agent, account: account}
			auth.userInfo = authapp.UserInfo{Provider: "google", ProviderUserID: "google-sub-1",
				Email: "dana@harborlegal.example", EmailVerified: true}
			gate := &misdirectGate{foreign: "acct-elsewhere"}
			h := Callback(auth, &gateSessionStore{code: code.Code, state: "state-123"}, codeRepo, nil, noopLogger{},
				"https://twin.example", nil, WithAccountGate(gate.gate))

			req := httptest.NewRequest(http.MethodGet, "/oauth/callback?state=state-123&code=google-code", nil)
			rec := httptest.NewRecorder()
			if err := h(echo.New().NewContext(req, rec)); err != nil {
				t.Fatalf("callback: %v", err)
			}
			if len(gate.asked) != 1 || gate.asked[0] != tc.account {
				t.Fatalf("the gate was asked about %v, want [%s]", gate.asked, tc.account)
			}
			stored, err := codeRepo.FindByCode(context.Background(), code.Code)
			mustNoErr(t, err, "read the code")
			if tc.refused {
				if rec.Code != http.StatusMisdirectedRequest || rec.Header().Get("X-Weos-Misdirected-Account") != tc.account {
					t.Fatalf("answered %d (header %q), want 421 naming %s", rec.Code,
						rec.Header().Get("X-Weos-Misdirected-Account"), tc.account)
				}
				if stored.Status != StatusPending || stored.AccountID != "" || stored.AgentID != "" {
					t.Fatalf("the refused callback wrote the code: status %s, account %q, agent %q",
						stored.Status, stored.AccountID, stored.AgentID)
				}
				return
			}
			if rec.Code != http.StatusFound || stored.AccountID != tc.account {
				t.Fatalf("answered %d with the code on account %q, want 302 and the code on %s",
					rec.Code, stored.AccountID, tc.account)
			}
		})
	}
}

// With no gate (an instance that is not a cell) the callback answers as it
// always has.
func TestCallbackWithNoGateIssuesTheCode(t *testing.T) {
	agent, err := new(authentities.Agent).With("agent-dana", "Dana Whitfield", authentities.AgentTypePerson)
	mustNoErr(t, err, "agent")
	account, err := new(authentities.Account).With("acct-elsewhere", "Dana's account", authentities.AccountTypePersonal)
	mustNoErr(t, err, "account")
	db := setupTestDB(t)
	codeRepo := NewAuthCodeRepository(db)
	code := &OAuthAuthorizationCode{ClientID: "client-1", RedirectURI: "https://client.example/cb",
		CodeChallenge: "challenge", CodeChallengeMethod: "S256", Status: StatusPending}
	mustNoErr(t, codeRepo.Create(context.Background(), code), "create pending code")
	auth := &signingInAuthService{agent: agent, account: account}
	auth.userInfo = authapp.UserInfo{Provider: "google", ProviderUserID: "google-sub-1",
		Email: "dana@harborlegal.example", EmailVerified: true}
	h := Callback(auth, &gateSessionStore{code: code.Code, state: "state-123"}, codeRepo, nil, noopLogger{},
		"https://twin.example", nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/oauth/callback?state=state-123&code=google-code", nil)
	if err := h(echo.New().NewContext(req, rec)); err != nil {
		t.Fatalf("callback: %v", err)
	}
	if rec.Code != http.StatusFound {
		t.Fatalf("answered %d, want 302", rec.Code)
	}
}
