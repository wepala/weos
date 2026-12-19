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
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/models"
	"github.com/wepala/weos/v3/internal/config"
	weosoauth "github.com/wepala/weos/v3/internal/oauth"

	authapp "github.com/akeemphilbert/pericarp/pkg/auth/application"
	"github.com/glebarez/sqlite"
	"go.uber.org/fx"
	gormlib "gorm.io/gorm"
)

// These tests boot serve as a cell (CELL_ID) and check that every route
// family refuses, 421, a request whose EFFECTIVE account — the one the
// route's own authentication resolved — is on another cell, and serves the
// cell's own account. The routes are the ones a pre-routing guess missed: a
// group whose session is read by OptionalAuth (/api/features, invite accept),
// a SoftAuth group in dev mode, and /oauth/authorize, which the OAuth
// dispatcher runs before routing.

const (
	thisCell  = "cell-a"
	otherCell = "cell-b"
)

// cellServe is a booted cell with the handles a test needs to move an account
// between cells.
type cellServe struct {
	srv       *httptest.Server
	cells     repositories.AccountCells
	partition application.AccountPartition
	auth      authapp.AuthenticationService
	db        *gormlib.DB
}

// cellInstanceAdmin is the account that runs a test cell's instance: a cell
// runs ACCOUNT_MODE=shared, which with a sign-in names one.
const cellInstanceAdmin = "acct-instance-admin"

// bootCell boots serve for cfg as the cell thisCell, with the account fence
// on (ACCOUNT_MODE=shared) and, when cfg has sign-in, a configured signing
// key, as a cell needs.
func bootCell(t *testing.T, cfg config.Config, extra ...fx.Option) (*cellServe, func(method, path, body string, cookies []*http.Cookie) serveAnswer) {
	t.Helper()
	cfg.CellID = thisCell
	cfg.AccountMode = config.AccountModeShared
	if cfg.InstanceAdminAccountID == "" {
		cfg.InstanceAdminAccountID = cellInstanceAdmin
	}
	if cfg.AuthEnabled() && cfg.OAuth.JWTSigningKey == "" {
		cfg.OAuth.JWTSigningKey = bootSigningKeyPEM(t)
	}
	c := &cellServe{}
	c.srv = bootServe(t, cfg, append(extra, fx.Populate(&c.cells, &c.partition, &c.auth, &c.db))...)
	call := func(method, path, body string, cookies []*http.Cookie) serveAnswer {
		return serveCall(t, c.srv, method, path, body, cookies)
	}
	return c, call
}

// moveAway records account on the other cell and drops what this cell's
// partition cached about it, as a move run on this process would.
func (c *cellServe) moveAway(t *testing.T, account string) {
	t.Helper()
	if _, err := c.cells.Move(context.Background(), account, otherCell); err != nil {
		t.Fatalf("move %s to %s: %v", account, otherCell, err)
	}
	if f, ok := c.partition.(interface{ Forget(string) }); ok {
		f.Forget(account)
	}
}

// moveHere records account on this cell again, as a move back would.
func (c *cellServe) moveHere(t *testing.T, account string) {
	t.Helper()
	if _, err := c.cells.Move(context.Background(), account, thisCell); err != nil {
		t.Fatalf("move %s to %s: %v", account, thisCell, err)
	}
	if f, ok := c.partition.(interface{ Forget(string) }); ok {
		f.Forget(account)
	}
}

// unrecord deletes the account's cell record, as an account the seed missed
// would have none.
func (c *cellServe) unrecord(t *testing.T, account string) {
	t.Helper()
	if err := c.db.Exec("DELETE FROM account_cells WHERE account_id = ?", account).Error; err != nil {
		t.Fatalf("delete the cell record of %s: %v", account, err)
	}
	if f, ok := c.partition.(interface{ Forget(string) }); ok {
		f.Forget(account)
	}
}

// requireCellOf fails unless the record names cell for account.
func (c *cellServe) requireCellOf(t *testing.T, account, cell string) {
	t.Helper()
	got, found, err := c.cells.CellOf(context.Background(), account)
	if err != nil || !found || got != cell {
		t.Fatalf("account %s is recorded on %q (found %v, err %v), want %s", account, got, found, err, cell)
	}
}

// signInAtTheDoor signs a person in through the trusted issuer and answers the
// session cookies and the account the session acts in.
func signInAtTheDoor(t *testing.T, call func(string, string, string, []*http.Cookie) serveAnswer,
	door *bootDoor, email, subject, name string) ([]*http.Cookie, string) {
	t.Helper()
	signIn := call(http.MethodPost, "/api/auth/assert", door.assertionBodyFor(t, email, subject, name), nil)
	if signIn.status != http.StatusOK || len(signIn.cookies) == 0 {
		t.Fatalf("POST /api/auth/assert for %s answered %d with %d cookies, want 200 and a session",
			email, signIn.status, len(signIn.cookies))
	}
	me := call(http.MethodGet, "/api/auth/me", "", signIn.cookies)
	var body struct {
		Data struct {
			AccountID string `json:"account_id"`
		} `json:"data"`
	}
	if me.status != http.StatusOK || json.Unmarshal([]byte(me.body), &body) != nil || body.Data.AccountID == "" {
		t.Fatalf("GET /api/auth/me for %s answered %d %s, want 200 naming the account", email, me.status, me.body)
	}
	return signIn.cookies, body.Data.AccountID
}

func requireMisdirected(t *testing.T, what string, got serveAnswer, account string) {
	t.Helper()
	if got.status != http.StatusMisdirectedRequest {
		t.Fatalf("%s for an account on another cell answered %d %s, want 421", what, got.status, got.body)
	}
	if h := got.header.Get("X-Weos-Misdirected-Account"); h != account {
		t.Fatalf("%s: X-Weos-Misdirected-Account = %q, want %q", what, h, account)
	}
}

func requireServed(t *testing.T, what string, got serveAnswer) {
	t.Helper()
	if got.status == http.StatusMisdirectedRequest || got.header.Get("X-Weos-Misdirected-Account") != "" {
		t.Fatalf("%s for the cell's own account answered %d %s, want it served", what, got.status, got.body)
	}
}

// doorCell is a cell whose only sign-in is a trusted issuer, so the
// invite-accept and feature-listing groups read the session with OptionalAuth.
func doorCell(t *testing.T) (*bootDoor, config.Config) {
	t.Helper()
	door := newBootDoor(t)
	cfg := config.Default()
	cfg.SessionSecret = bootOwnSecret
	cfg.TrustedIssuer = door.settings()
	cfg.OAuth.DynamicRegistration = true
	return door, cfg
}

func TestCell_OptionalAuthRoutesCheckTheSessionsAccount(t *testing.T) {
	door, cfg := doorCell(t)
	c, call := bootCell(t, cfg)

	own, _ := signInAtTheDoor(t, call, door, bootOwnerEmail, "108234567890", "Dana Whitfield")
	foreign, foreignAccount := signInAtTheDoor(t, call, door, "tomas.reyes@harborlegal.example", "108234567891", "Tomas Reyes")
	c.moveAway(t, foreignAccount)

	requireMisdirected(t, "GET /api/features", call(http.MethodGet, "/api/features", "", foreign), foreignAccount)

	if got := call(http.MethodGet, "/api/features", "", own); got.status != http.StatusOK {
		t.Fatalf("GET /api/features for the cell's own account answered %d %s, want 200", got.status, got.body)
	}
	if got := call(http.MethodGet, "/api/features", "", nil); got.status != http.StatusOK {
		t.Fatalf("GET /api/features with no session answered %d %s, want 200", got.status, got.body)
	}
}

// The case a check made before authentication missed: a bearer token that does
// not validate made it skip the session, and OptionalAuth then served the
// session's account anyway.
func TestCell_FeatureListingChecksTheSessionBesideAnInvalidToken(t *testing.T) {
	door, cfg := doorCell(t)
	c, call := bootCell(t, cfg)
	foreign, foreignAccount := signInAtTheDoor(t, call, door, bootOwnerEmail, "108234567890", "Dana Whitfield")
	c.moveAway(t, foreignAccount)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, c.srv.URL+"/api/features", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer not-a-token")
	for _, ck := range foreign {
		req.AddCookie(ck)
	}
	requireMisdirected(t, "GET /api/features with an invalid token and a foreign session", serveSend(t, req), foreignAccount)
}

func TestCell_SoftAuthRoutesCheckTheDevAccount(t *testing.T) {
	c, call := bootCell(t, config.Default())
	_, _, account, err := c.auth.FindOrCreateAgent(context.Background(), authapp.UserInfo{
		ProviderUserID: "dev-admin-001", Email: "admin@weos.dev", DisplayName: "Admin User", Provider: "dev",
	})
	if err != nil {
		t.Fatalf("create the dev user: %v", err)
	}

	for _, path := range []string{"/api/resource-types", "/api/features", "/api/auth/me"} {
		requireServed(t, "GET "+path, call(http.MethodGet, path, "", nil))
	}

	c.moveAway(t, account.GetID())
	for _, path := range []string{"/api/resource-types", "/api/features", "/api/auth/me"} {
		requireMisdirected(t, "GET "+path, call(http.MethodGet, path, "", nil), account.GetID())
	}
}

func TestCell_OAuthAuthorizeIssuesNoCodeForAForeignSession(t *testing.T) {
	door, cfg := doorCell(t)
	c, call := bootCell(t, cfg)

	const redirect = "http://127.0.0.1:9/callback"
	reg := call(http.MethodPost, "/oauth/register",
		`{"client_name":"Cell probe","redirect_uris":["`+redirect+`"],"token_endpoint_auth_method":"none"}`, nil)
	var client struct {
		ClientID string `json:"client_id"`
	}
	if reg.status != http.StatusCreated || json.Unmarshal([]byte(reg.body), &client) != nil || client.ClientID == "" {
		t.Fatalf("POST /oauth/register answered %d %s, want 201 with a client id", reg.status, reg.body)
	}
	q := url.Values{
		"client_id": {client.ClientID}, "redirect_uri": {redirect}, "response_type": {"code"},
		"code_challenge": {"E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"}, "code_challenge_method": {"S256"},
		"state": {"s1"},
	}
	authorize := "/oauth/authorize?" + q.Encode()

	own, _ := signInAtTheDoor(t, call, door, bootOwnerEmail, "108234567890", "Dana Whitfield")
	foreign, foreignAccount := signInAtTheDoor(t, call, door, "tomas.reyes@harborlegal.example", "108234567891", "Tomas Reyes")
	c.moveAway(t, foreignAccount)

	got := call(http.MethodGet, authorize, "", foreign)
	requireMisdirected(t, "GET /oauth/authorize", got, foreignAccount)
	if loc := got.header.Get("Location"); strings.Contains(loc, "code=") {
		t.Fatalf("GET /oauth/authorize for a foreign session redirected to %s, want no code", loc)
	}

	ownGot := call(http.MethodGet, authorize, "", own)
	if ownGot.status != http.StatusFound || !strings.Contains(ownGot.header.Get("Location"), "code=") {
		t.Fatalf("GET /oauth/authorize for the cell's own account answered %d (Location %q), want a code",
			ownGot.status, ownGot.header.Get("Location"))
	}
}

// A cell needs per-account graph stores, so serve refuses to start one whose
// graph is a single store, and the refusal names the settings to change.
func TestCell_ServeRefusesASingleStoreGraph(t *testing.T) {
	for name, configure := range map[string]func(*config.Config){
		"OXIGRAPH_STORE_PATH": func(c *config.Config) { c.Oxigraph.Path = filepath.Join(t.TempDir(), "graph") },
		"OXIGRAPH_URL":        func(c *config.Config) { c.Oxigraph.URL, c.Oxigraph.Enabled = "http://127.0.0.1:9", true },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := config.Default()
			cfg.CellID = thisCell
			configure(&cfg)
			dir := t.TempDir()
			cfg.DatabaseDSN = filepath.Join(dir, "weos.db")
			cfg.Storage.LocalPath = filepath.Join(dir, "uploads")
			cfg.LogLevel = "error"

			_, app, err := buildServer(cfg)
			if err == nil {
				if app != nil {
					_ = app.Stop(t.Context())
				}
				t.Fatal("a cell with a single-store graph started; want serve to refuse")
			}
			if !errors.Is(err, config.ErrCellNeedsPerAccountGraph) {
				t.Fatalf("the refusal %v is not config.ErrCellNeedsPerAccountGraph", err)
			}
		})
	}
}

// A cell needs ACCOUNT_MODE=shared and an armed account fence. Serve refuses
// a cell with ACCOUNT_MODE off, unset or single before anything starts, and
// refuses to start one whose store holds a record with no account, so its
// reads would not be fenced by account. Both refusals name the settings.
func TestCell_ServeRefusesACellWithoutAnArmedAccountFence(t *testing.T) {
	for _, mode := range []string{"", config.AccountModeOff, config.AccountModeSingle} {
		name := "ACCOUNT_MODE " + mode
		if mode == "" {
			name = "ACCOUNT_MODE unset"
		}
		t.Run(name, func(t *testing.T) {
			cfg := config.Default()
			cfg.CellID = thisCell
			cfg.AccountMode = mode
			dir := t.TempDir()
			cfg.DatabaseDSN = filepath.Join(dir, "weos.db")
			cfg.Storage.LocalPath = filepath.Join(dir, "uploads")
			cfg.LogLevel = "error"
			_, app, err := buildServer(cfg)
			if err == nil {
				if app != nil {
					_ = app.Stop(t.Context())
				}
				t.Fatalf("a cell with ACCOUNT_MODE %q started; want serve to refuse", mode)
			}
			if !errors.Is(err, config.ErrCellNeedsSharedAccountMode) {
				t.Fatalf("the refusal %v is not config.ErrCellNeedsSharedAccountMode", err)
			}
			for _, words := range []string{"CELL_ID", "ACCOUNT_MODE", "a cell must run ACCOUNT_MODE=shared"} {
				if !strings.Contains(err.Error(), words) {
					t.Errorf("the refusal %q does not say %q", err, words)
				}
			}
		})
	}
	t.Run("fence not armed", func(t *testing.T) {
		dir := t.TempDir()
		dsn := filepath.Join(dir, "weos.db")
		db, err := gormlib.Open(sqlite.Open(dsn), &gormlib.Config{})
		if err != nil {
			t.Fatalf("open the store: %v", err)
		}
		if err := db.AutoMigrate(&models.Resource{}); err != nil {
			t.Fatalf("migrate the store: %v", err)
		}
		if err := db.Create(&models.Resource{ID: "urn:note:left-over", TypeSlug: "note", Data: `{}`,
			Status: "active"}).Error; err != nil {
			t.Fatalf("seed a record with no account: %v", err)
		}
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
		cfg := config.Default()
		cfg.CellID = thisCell
		cfg.AccountMode = config.AccountModeShared
		cfg.DatabaseDSN = dsn
		cfg.Storage.LocalPath = filepath.Join(dir, "uploads")
		cfg.LogLevel = "error"
		_, app, err := buildServer(cfg)
		if err == nil {
			if app != nil {
				_ = app.Stop(t.Context())
			}
			t.Fatal("a cell whose account fence is not armed started; want serve to refuse")
		}
		if !errors.Is(err, config.ErrCellFenceNotArmed) {
			t.Fatalf("the refusal %v is not config.ErrCellFenceNotArmed", err)
		}
		for _, name := range []string{"CELL_ID", "ACCOUNT_MODE"} {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("the refusal %q does not name %s", err, name)
			}
		}
	})
}

// A cell with sign-in signs its tokens with the key every cell shares, so
// serve refuses to start one whose JWT_SIGNING_KEY is unset or "auto", and the
// refusal says every cell needs the same key. The same instance with no
// CELL_ID starts with either value.
func TestCell_ServeRefusesACellWithoutASharedSigningKey(t *testing.T) {
	for _, key := range []string{"", "auto"} {
		t.Run("JWT_SIGNING_KEY="+key, func(t *testing.T) {
			cfg := config.Default()
			cfg.CellID = thisCell
			cfg.AccountMode = config.AccountModeShared
			cfg.InstanceAdminAccountID = cellInstanceAdmin
			cfg.PasswordAuthEnabled = true
			cfg.OAuth.JWTSigningKey = key
			dir := t.TempDir()
			cfg.DatabaseDSN = filepath.Join(dir, "weos.db")
			cfg.Storage.LocalPath = filepath.Join(dir, "uploads")
			cfg.LogLevel = "error"
			_, app, err := buildServer(cfg)
			if err == nil {
				if app != nil {
					_ = app.Stop(t.Context())
				}
				t.Fatal("a cell with sign-in and no shared signing key started; want serve to refuse")
			}
			if !errors.Is(err, config.ErrCellNeedsSigningKey) {
				t.Fatalf("the refusal %v is not config.ErrCellNeedsSigningKey", err)
			}
			for _, words := range []string{"CELL_ID", "JWT_SIGNING_KEY", "every cell"} {
				if !strings.Contains(err.Error(), words) {
					t.Errorf("the refusal %q does not say %q", err, words)
				}
			}

			cfg.CellID = ""
			srv := bootServe(t, cfg)
			if got := serveCall(t, srv, http.MethodGet, "/api/health", "", nil); got.status != http.StatusOK {
				t.Fatalf("with no CELL_ID, GET /api/health answered %d, want 200", got.status)
			}
		})
	}
}

// A password sign-in and an asserted sign-in check the account they resolved
// before any session or token is made: an account another cell holds gets 421
// naming it and no cookie, and the record keeps it on the other cell. An
// account with no record is recorded on this cell by its sign-in.
func TestCell_SignInsRefuseAnotherCellsAccountBeforeASession(t *testing.T) {
	door := newBootDoor(t)
	c, call := bootCell(t, connectorConfig(door))

	const password = "correct horse battery staple"
	rosa := signInWithPassword(t, c.srv, "rosa.calder@harborlegal.example", password)
	c.moveAway(t, rosa.accountID)
	got := call(http.MethodPost, "/api/auth/password-login",
		`{"email":"rosa.calder@harborlegal.example","password":"`+password+`"}`, nil)
	requireMisdirected(t, "POST /api/auth/password-login", got, rosa.accountID)
	if len(got.cookies) != 0 {
		t.Fatalf("a refused password sign-in set %d cookie(s), want none", len(got.cookies))
	}
	c.requireCellOf(t, rosa.accountID, otherCell)

	_, dana := signInAtTheDoor(t, call, door, bootOwnerEmail, "108234567890", "Dana Whitfield")
	c.moveAway(t, dana)
	got = call(http.MethodPost, "/api/auth/assert", door.assertionBodyFor(t, bootOwnerEmail, "108234567890", "Dana Whitfield"), nil)
	requireMisdirected(t, "POST /api/auth/assert", got, dana)
	if len(got.cookies) != 0 {
		t.Fatalf("a refused asserted sign-in set %d cookie(s), want none", len(got.cookies))
	}
	c.requireCellOf(t, dana, otherCell)

	// An account the seed missed is recorded by its first sign-in here.
	c.unrecord(t, rosa.accountID)
	if again := passwordLogin(t, c.srv, "rosa.calder@harborlegal.example", password); again.accountID != rosa.accountID {
		t.Fatalf("the sign-in resolved %s, want %s", again.accountID, rosa.accountID)
	}
	c.requireCellOf(t, rosa.accountID, thisCell)
}

// The token endpoint checks the account a code or a refresh token names before
// it claims the code or rotates the token: another cell's account gets 421
// naming it, and the code and the refresh token are left as they were, so the
// cell that holds the account can still use them.
func TestCell_TheTokenEndpointRefusesAnotherCellsAccountBeforeItWrites(t *testing.T) {
	door := newBootDoor(t)
	c, call := bootCell(t, connectorConfig(door))
	rosa := signInWithPassword(t, c.srv, "rosa.calder@harborlegal.example", "correct horse battery staple")

	registered := call(http.MethodPost, "/oauth/register",
		`{"client_name":"Harbor Notes","redirect_uris":["`+connectorRedirectURI+`"],"grant_types":["authorization_code","refresh_token"]}`, nil)
	var client struct {
		ClientID string `json:"client_id"`
	}
	if registered.status != http.StatusCreated || json.Unmarshal([]byte(registered.body), &client) != nil {
		t.Fatalf("POST /oauth/register answered %d %s", registered.status, registered.body)
	}
	sum := sha256.Sum256([]byte(connectorVerifier))
	q := url.Values{"client_id": {client.ClientID}, "redirect_uri": {connectorRedirectURI}, "response_type": {"code"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}, "state": {"s1"}}
	authorized := call(http.MethodGet, "/oauth/authorize?"+q.Encode(), "", rosa.cookies)
	location, err := url.Parse(authorized.header.Get("Location"))
	if authorized.status != http.StatusFound || err != nil || location.Query().Get("code") == "" {
		t.Fatalf("GET /oauth/authorize answered %d, want a code", authorized.status)
	}
	exchange := url.Values{"grant_type": {"authorization_code"}, "code": {location.Query().Get("code")},
		"redirect_uri": {connectorRedirectURI}, "client_id": {client.ClientID}, "code_verifier": {connectorVerifier}}

	c.moveAway(t, rosa.accountID)
	requireMisdirected(t, "POST /oauth/token (code)", postTokenForm(t, c.srv, exchange), rosa.accountID)
	c.moveHere(t, rosa.accountID)
	grant := decodeTokenAnswer(t, postTokenForm(t, c.srv, exchange), "the code exchange after the refusal")
	grant.clientID = client.ClientID

	c.moveAway(t, rosa.accountID)
	requireMisdirected(t, "POST /oauth/token (refresh)", refreshConnector(t, c.srv, grant), rosa.accountID)
	c.moveHere(t, rosa.accountID)
	decodeTokenAnswer(t, refreshConnector(t, c.srv, grant), "the refresh after the refusal")
}

// Invite accept checks the account the invite joins, not the caller's session
// account. An invite into an account another cell holds gets 421 naming that
// account and joins nobody; a person signed in to an account on another cell
// may accept an invite into an account this cell holds.
func TestCell_InviteAcceptChecksTheInvitesAccount(t *testing.T) {
	door, cfg := doorCell(t)
	c, call := bootCell(t, cfg)
	owner, dana := signInAtTheDoor(t, call, door, bootOwnerEmail, "108234567890", "Dana Whitfield")
	tomasCookies, tomas := signInAtTheDoor(t, call, door, "tomas.reyes@harborlegal.example", "108234567891", "Tomas Reyes")

	invite := func(email string) string {
		t.Helper()
		got := call(http.MethodPost, "/api/invites", `{"email":"`+email+`","role":"member"}`, owner)
		var body struct {
			Data struct {
				Token string `json:"token"`
			} `json:"data"`
		}
		if got.status != http.StatusCreated && got.status != http.StatusOK || json.Unmarshal([]byte(got.body), &body) != nil || body.Data.Token == "" {
			t.Fatalf("POST /api/invites for %s answered %d %s, want an invite with a token", email, got.status, got.body)
		}
		return body.Data.Token
	}
	forTomas := invite("tomas.reyes@harborlegal.example")
	forLeila := invite("leila.haddad@harborlegal.example")

	c.moveAway(t, tomas)
	accepted := call(http.MethodPost, "/api/invites/accept", `{"token":"`+forTomas+`"}`, tomasCookies)
	requireServed(t, "POST /api/invites/accept into this cell's account", accepted)
	if accepted.status != http.StatusOK {
		t.Fatalf("POST /api/invites/accept into this cell's account answered %d %s, want 200", accepted.status, accepted.body)
	}

	c.moveAway(t, dana)
	refused := call(http.MethodPost, "/api/invites/accept",
		`{"token":"`+forLeila+`","email":"leila.haddad@harborlegal.example"}`, nil)
	requireMisdirected(t, "POST /api/invites/accept into another cell's account", refused, dana)
	var pending int64
	if err := c.db.Table("invites").Where("email = ? AND status = ?", "leila.haddad@harborlegal.example", "pending").
		Count(&pending).Error; err != nil || pending != 1 {
		t.Fatalf("the refused accept changed the invite: %d pending (%v), want 1", pending, err)
	}
}

// A native renewal on a cell checks the account its refresh token names
// before anything is revoked, rotated or issued: another cell's account gets
// 421 naming it and no token, and the refresh token still renews once the
// account is back. An account with no record is recorded on this cell by the
// renewal, with one warning.
func TestCell_ANativeRenewalChecksTheTokensAccountBeforeItRotates(t *testing.T) {
	door := newBootDoor(t)
	logs := &bootLogCapture{}
	c, _ := bootCell(t, connectorConfig(door), fx.Decorate(func(entities.Logger) entities.Logger { return logs }))
	signIn := signInNativelyThroughTheDoor(t, c.srv, door, bootOwnerEmail, bootOwnerSubject, bootOwnerName)

	c.moveAway(t, signIn.accountID)
	got := renewNativeSession(t, c.srv, signIn.refreshToken)
	if got.status != http.StatusMisdirectedRequest {
		// The body is not printed: a renewal that was not refused holds tokens.
		t.Fatalf("POST /api/auth/refresh for an account on another cell answered %d code %q, want 421",
			got.status, refusalCode(got.body))
	}
	requireMisdirected(t, "POST /api/auth/refresh", got, signIn.accountID)
	if strings.Contains(got.body, `"refresh_token"`) || strings.Contains(got.body, `"token"`) {
		t.Fatal("a refused renewal handed back a token")
	}
	c.requireCellOf(t, signIn.accountID, otherCell)

	// Nothing was spent: the same refresh token renews on the cell that holds
	// the account.
	c.moveHere(t, signIn.accountID)
	renewed := decodeNativeSession(t, renewNativeSession(t, c.srv, signIn.refreshToken), "the renewal after the refusal")

	// An account the seed missed is recorded by its renewal here.
	c.unrecord(t, signIn.accountID)
	before := len(logs.mentioning("this cell recorded it at sign-in"))
	decodeNativeSession(t, renewNativeSession(t, c.srv, renewed.refreshToken), "the renewal of an unrecorded account")
	c.requireCellOf(t, signIn.accountID, thisCell)
	if after := len(logs.mentioning("this cell recorded it at sign-in")); after != before+1 {
		t.Fatalf("the repair logged %d warning(s), want 1:\n%s", after-before, logs.text())
	}
}

// A renewal that is refused never chooses an account's cell: the account a
// refresh token names is recorded on this cell only once the renewal has
// validated. An expired refresh token for an account with no record is
// refused, and the account is left with no record and no warning.
func TestCell_ARefusedRenewalLeavesAnUnrecordedAccountUnrecorded(t *testing.T) {
	door := newBootDoor(t)
	logs := &bootLogCapture{}
	c, _ := bootCell(t, connectorConfig(door), fx.Decorate(func(entities.Logger) entities.Logger { return logs }))
	signIn := signInNativelyThroughTheDoor(t, c.srv, door, bootOwnerEmail, bootOwnerSubject, bootOwnerName)

	c.unrecord(t, signIn.accountID)
	if err := c.db.Exec("UPDATE oauth_refresh_tokens SET expires_at = ? WHERE token_hash = ?",
		time.Now().Add(-time.Minute), weosoauth.HashToken(signIn.refreshToken)).Error; err != nil {
		t.Fatalf("expire the refresh token: %v", err)
	}
	before := len(logs.mentioning("this cell recorded it at sign-in"))
	got := renewNativeSession(t, c.srv, signIn.refreshToken)
	if got.status != http.StatusUnauthorized {
		// The body is not printed: a renewal that was not refused holds tokens.
		t.Fatalf("POST /api/auth/refresh with an expired token answered %d code %q, want 401",
			got.status, refusalCode(got.body))
	}
	if cell, found, err := c.cells.CellOf(context.Background(), signIn.accountID); err != nil || found {
		t.Fatalf("a refused renewal recorded the account on %q (found %v, err %v), want no record", cell, found, err)
	}
	if after := len(logs.mentioning("this cell recorded it at sign-in")); after != before {
		t.Fatalf("a refused renewal logged the repair %d time(s), want none:\n%s", after-before, logs.text())
	}
}

// A sign-out on a cell checks the account its native credential names before
// anything is revoked: a refresh token or a bearer token for an account
// another cell holds gets 421 naming the account, no cookie is changed, and
// the session is left whole for the cell that holds the account. An account
// with no cell record is signed out here and stays unrecorded: a sign-out
// never chooses an account's cell.
func TestCell_ASignOutChecksTheCredentialsAccountBeforeItRevokes(t *testing.T) {
	door := newBootDoor(t)
	c, _ := bootCell(t, connectorConfig(door))
	signIn := signInNativelyThroughTheDoor(t, c.srv, door, bootOwnerEmail, bootOwnerSubject, bootOwnerName)
	c.moveAway(t, signIn.accountID)

	byRefresh := serveRequest(t, c.srv, http.MethodPost, "/api/auth/logout",
		`{"refresh_token":"`+signIn.refreshToken+`"}`, "", nil)
	requireMisdirected(t, "POST /api/auth/logout with a refresh token", byRefresh, signIn.accountID)
	byBearer := serveRequest(t, c.srv, http.MethodPost, "/api/auth/logout", `{"everywhere":true}`, signIn.token, nil)
	requireMisdirected(t, "POST /api/auth/logout with a bearer token", byBearer, signIn.accountID)
	for what, got := range map[string]serveAnswer{"refresh token": byRefresh, "bearer token": byBearer} {
		if len(got.cookies) != 0 || got.header.Get("Set-Cookie") != "" {
			t.Errorf("a refused sign-out with a %s changed cookies: %v", what, got.cookies)
		}
	}
	c.requireCellOf(t, signIn.accountID, otherCell)

	// Nothing was spent: back on this cell, the refresh token still renews.
	c.moveHere(t, signIn.accountID)
	renewed := decodeNativeSession(t, renewNativeSession(t, c.srv, signIn.refreshToken), "the renewal after the refused sign-out")

	// An account with no record is signed out, and stays unrecorded.
	c.unrecord(t, signIn.accountID)
	signOutNatively(t, c.srv, "", map[string]any{"refresh_token": renewed.refreshToken})
	if cell, found, err := c.cells.CellOf(context.Background(), signIn.accountID); err != nil || found {
		t.Fatalf("a sign-out recorded the account on %q (found %v, err %v), want no record", cell, found, err)
	}
	if got := renewNativeSession(t, c.srv, renewed.refreshToken); got.status != http.StatusUnauthorized {
		t.Fatalf("the refresh token renewed after its sign-out: %d code %q, want 401", got.status, refusalCode(got.body))
	}
}

// devCall sends a request as the dev stack's client, naming the dev person in
// X-Dev-Agent.
func devCall(t *testing.T, srv *httptest.Server, method, path, devAgent string) serveAnswer {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Dev-Agent", devAgent)
	return serveSend(t, req)
}

// With sign-in off, SoftAuth passes a request whose X-Dev-Agent names nobody
// with no identity, and a listing read with no identity has no account scope.
// On a cell every route that acts for an account refuses such a request with
// 401 before the cell check, so nothing is answered from the other accounts in
// the shared database. The feature listing serves anonymous callers on
// purpose and still does. A known dev person is served as before.
func TestCell_ADevRequestThatNamesNobodyIsRefusedOnAccountRoutes(t *testing.T) {
	c, _ := bootCell(t, config.Default())
	if _, _, _, err := c.auth.FindOrCreateAgent(context.Background(), authapp.UserInfo{
		ProviderUserID: "dev-admin-001", Email: "admin@weos.dev", DisplayName: "Admin User", Provider: "dev",
	}); err != nil {
		t.Fatalf("create the dev user: %v", err)
	}

	for _, route := range [][2]string{
		{http.MethodGet, "/api/persons"},
		{http.MethodGet, "/api/resource-types"},
		{http.MethodGet, "/api/auth/me"},
		{http.MethodGet, "/api/agent/conversations/conv-1"},
		{http.MethodDelete, "/api/account"},
		{http.MethodPost, "/api/admin/stop-impersonation"},
	} {
		got := devCall(t, c.srv, route[0], route[1], "nobody@harborlegal.example")
		if got.status != http.StatusUnauthorized || refusalCode(got.body) != "cell-identity-required" {
			t.Errorf("%s %s for a dev agent that names nobody answered %d %s, want 401 cell-identity-required",
				route[0], route[1], got.status, got.body)
		}
	}
	if got := devCall(t, c.srv, http.MethodGet, "/api/features", "nobody@harborlegal.example"); got.status != http.StatusOK {
		t.Errorf("GET /api/features for an anonymous caller answered %d %s, want 200", got.status, got.body)
	}
	if got := devCall(t, c.srv, http.MethodGet, "/api/persons", "admin@weos.dev"); got.status != http.StatusOK {
		t.Errorf("GET /api/persons for the known dev person answered %d %s, want 200", got.status, got.body)
	}
}
