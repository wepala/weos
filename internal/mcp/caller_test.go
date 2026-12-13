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
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type whoamiOut struct {
	Agent   string `json:"agent"`
	Account string `json:"account"`
}

// whoamiServer serves one tool that answers the caller on its context.
func whoamiServer() *gomcp.Server {
	server := gomcp.NewServer(&gomcp.Implementation{Name: "weos", Version: "test"}, nil)
	gomcp.AddTool(server, &gomcp.Tool{Name: "whoami"}, func(
		ctx context.Context, _ *gomcp.CallToolRequest, _ struct{},
	) (*gomcp.CallToolResult, whoamiOut, error) {
		out := whoamiOut{}
		if id := auth.AgentFromCtx(ctx); id != nil {
			out.Agent, out.Account = id.AgentID, id.ActiveAccountID
		}
		return nil, out, nil
	})
	return server
}

// signIn stands in for the auth middleware in front of the MCP route: it puts
// on each request the identity its X-Test-Agent / X-Test-Account headers name.
func signIn(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if agent := r.Header.Get("X-Test-Agent"); agent != "" {
			account := r.Header.Get("X-Test-Account")
			r = r.WithContext(auth.ContextWithAgent(r.Context(),
				&auth.Identity{AgentID: agent, AccountIDs: []string{account}, ActiveAccountID: account}))
		}
		next.ServeHTTP(w, r)
	})
}

// asWho is a client transport that sends, on every request, the person and
// account it currently holds.
type asWho struct {
	mu             sync.Mutex
	agent, account string
	// forge, when set, is sent as the callerHeader, as a client trying to
	// pass for another request would.
	forge string
}

func (a *asWho) set(agent, account string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.agent, a.account = agent, account
}

func (a *asWho) RoundTrip(r *http.Request) (*http.Response, error) {
	a.mu.Lock()
	agent, account, forge := a.agent, a.account, a.forge
	a.mu.Unlock()
	r = r.Clone(r.Context())
	if forge != "" {
		r.Header.Set(callerHeader, forge)
	}
	if agent != "" {
		r.Header.Set("X-Test-Agent", agent)
		r.Header.Set("X-Test-Account", account)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, url string, who *asWho) *gomcp.ClientSession {
	t.Helper()
	client := gomcp.NewClient(&gomcp.Implementation{Name: "test", Version: "0"}, nil)
	session, err := client.Connect(context.Background(), &gomcp.StreamableClientTransport{
		Endpoint: url, HTTPClient: &http.Client{Transport: who},
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func whoami(t *testing.T, session *gomcp.ClientSession) (whoamiOut, *gomcp.CallToolResult) {
	t.Helper()
	res, err := session.CallTool(context.Background(), &gomcp.CallToolParams{Name: "whoami"})
	if err != nil {
		t.Fatalf("whoami: %v", err)
	}
	out := whoamiOut{}
	if m, ok := res.StructuredContent.(map[string]any); ok {
		out.Agent, _ = m["agent"].(string)
		out.Account, _ = m["account"].(string)
	}
	return out, res
}

func TestHandlerForServer_EachCallIsAnsweredAsTheRequestThatCarriedIt(t *testing.T) {
	srv := httptest.NewServer(signIn(HandlerForServer(whoamiServer(), nil)))
	// Registered before the sessions, so it runs after they close.
	t.Cleanup(srv.Close)
	who := &asWho{}
	who.set("mara", "acct-mara")
	session := connect(t, srv.URL, who)

	if got, _ := whoami(t, session); got != (whoamiOut{"mara", "acct-mara"}) {
		t.Fatalf("first call answered as %+v", got)
	}
	// She changes the account she works in: the session opened under the
	// old one is answered for the new one.
	who.set("mara", "acct-dana")
	if got, _ := whoami(t, session); got != (whoamiOut{"mara", "acct-dana"}) {
		t.Errorf("after the switch the call was answered as %+v", got)
	}
	// A request carrying the session id with nobody signed in is answered
	// neither as the person who opened the session nor as nobody: it is
	// refused, naming signing in again (finding wm-hjw8yn).
	who.set("", "")
	if got, res := whoami(t, session); !res.IsError || resultText(res) != msgSignInAgain {
		t.Errorf("a call with nobody signed in on a signed-in session was answered as %+v, %q",
			got, resultText(res))
	}
}

// The refusal is for a session a person opened. Reachable wherever /api/mcp
// runs SoftAuth — dev, and a password-only instance (serve's sessionStack is
// OAuth or a trusted issuer) — where a request without X-Dev-Agent is
// anonymous. A session opened with nobody signed in is answered as nobody, as
// before: no identity is lost there.
func TestHandlerForServer_ASessionOpenedByNobodyIsAnsweredAsNobody(t *testing.T) {
	srv := httptest.NewServer(signIn(HandlerForServer(whoamiServer(), nil)))
	t.Cleanup(srv.Close)
	session := connect(t, srv.URL, &asWho{})
	if got, res := whoami(t, session); res.IsError || got != (whoamiOut{}) {
		t.Errorf("an anonymous session's call: %+v, %q", got, resultText(res))
	}
}

func TestHandlerForServer_TwoPeopleAtOnceAreEachAnsweredAsThemselves(t *testing.T) {
	srv := httptest.NewServer(signIn(HandlerForServer(whoamiServer(), nil)))
	// Registered before the sessions, so it runs after they close.
	t.Cleanup(srv.Close)
	mara, dana := &asWho{}, &asWho{}
	mara.set("mara", "acct-mara")
	dana.set("dana", "acct-dana")
	ms, ds := connect(t, srv.URL, mara), connect(t, srv.URL, dana)
	var wrong atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if got, _ := whoami(t, ms); got.Account != "acct-mara" {
				wrong.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			if got, _ := whoami(t, ds); got.Account != "acct-dana" {
				wrong.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := wrong.Load(); n != 0 {
		t.Errorf("%d calls were answered for the other person's account", n)
	}
}

// The guard judges each call as the request that carried it only because
// HandlerForServer adds requestCaller after it, and go-sdk runs the
// middleware added last first. Built the way serve builds it — the guard
// added, then HandlerForServer — a session opened by one person and carried
// by another is judged as the other, in both directions (finding wm-tlx2fk).
func TestHandlerForServer_TheGuardJudgesTheRequestsOwnCaller(t *testing.T) {
	server := whoamiServer()
	server.AddReceivingMiddleware(AccountGuard(armed(config.AccountModeShared)))
	srv := httptest.NewServer(signIn(HandlerForServer(server, nil)))
	t.Cleanup(srv.Close)

	who := &asWho{}
	who.set("mara", "acct-mara")
	session := connect(t, srv.URL, who)
	if got, res := whoami(t, session); res.IsError || got != (whoamiOut{"mara", "acct-mara"}) {
		t.Fatalf("the opener's own call: %+v, refused %v", got, res.IsError)
	}
	// Dana, who belongs to no account, carries Mara's session: she is refused
	// as herself, not let through as Mara.
	who.set("dana", "")
	if got, res := whoami(t, session); !res.IsError || resultText(res) != MsgNoAccountForPerson {
		t.Errorf("a call carried by a person in no account was not refused as hers: answered as %+v, %q",
			got, resultText(res))
	}

	// The other way: a session opened by Dana is not refused for Mara.
	other := &asWho{}
	other.set("dana", "")
	opened := connect(t, srv.URL, other)
	other.set("mara", "acct-mara")
	if got, res := whoami(t, opened); res.IsError || got != (whoamiOut{"mara", "acct-mara"}) {
		t.Errorf("Mara's call on a session Dana opened: %+v, refused %v", got, res.IsError)
	}
}

// A client cannot pass for another request by sending the caller header: the
// handler overwrites it with its own request's key, even when the value sent
// is the live key of somebody else's request (finding wm-tlx2fk).
func TestHandlerForServer_AForgedCallerHeaderIsOverwritten(t *testing.T) {
	srv := httptest.NewServer(signIn(HandlerForServer(whoamiServer(), nil)))
	t.Cleanup(srv.Close)
	// Dana's request is in flight under a key Mara somehow learned.
	const danasKey = "danas-request-in-flight"
	requestCallers.Store(danasKey, &auth.Identity{AgentID: "dana", AccountIDs: []string{"acct-dana"},
		ActiveAccountID: "acct-dana"})
	t.Cleanup(func() { requestCallers.Delete(danasKey) })

	who := &asWho{}
	who.set("mara", "acct-mara")
	session := connect(t, srv.URL, who)
	for _, forged := range []string{danasKey, "any-value-at-all"} {
		who.mu.Lock()
		who.forge = forged
		who.mu.Unlock()
		got, res := whoami(t, session)
		if res.IsError || got != (whoamiOut{"mara", "acct-mara"}) {
			t.Errorf("a call forging %q was answered as %+v, refused %v", forged, got, res.IsError)
		}
	}
}

func TestRequestCaller_ACallWhoseRequestHasEndedIsRefused(t *testing.T) {
	called := false
	next := func(context.Context, string, gomcp.Request) (gomcp.Result, error) {
		called = true
		return &gomcp.CallToolResult{}, nil
	}
	header := http.Header{}
	header.Set(callerHeader, "a-request-that-has-ended")
	req := &gomcp.ServerRequest[*gomcp.CallToolParamsRaw]{
		Params: &gomcp.CallToolParamsRaw{Name: "whoami"},
		Extra:  &gomcp.RequestExtra{Header: header},
	}
	res, err := requestCaller(next)(context.Background(), methodCallTool, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if called {
		t.Fatal("the tool ran with no caller")
	}
	if r, ok := res.(*gomcp.CallToolResult); !ok || !r.IsError {
		t.Fatalf("want a refusal, got %#v", res)
	}
}

// fence is the account fence the guard reads: a mode, and whether the
// instance's history is fully owned. armed can change between calls.
type fence struct {
	mode  string
	armed atomic.Bool
}

func (f *fence) Mode() string { return f.mode }
func (f *fence) Armed() bool  { return f.mode != config.AccountModeOff && f.armed.Load() }

func armed(mode string) *fence {
	f := &fence{mode: mode}
	f.armed.Store(true)
	return f
}

// guarded runs AccountGuard over a tool call on ctx, on an armed instance in
// mode, and reports the refusal's text, or "" when the tool ran.
func guarded(t *testing.T, mode string, ctx context.Context) string {
	t.Helper()
	return guardedBy(t, AccountGuard(armed(mode)), ctx)
}

func guardedBy(t *testing.T, guard gomcp.Middleware, ctx context.Context) string {
	t.Helper()
	return guardedCall(t, guard, ctx, nil)
}

// guardedOverHTTP runs the guard over a tool call that arrived on an HTTP
// request, as HandlerForServer marks one.
func guardedOverHTTP(t *testing.T, mode string, ctx context.Context) string {
	t.Helper()
	header := http.Header{}
	header.Set(callerHeader, "a-request-in-flight")
	return guardedCall(t, AccountGuard(armed(mode)), ctx, &gomcp.RequestExtra{Header: header})
}

func guardedCall(t *testing.T, guard gomcp.Middleware, ctx context.Context, extra *gomcp.RequestExtra) string {
	t.Helper()
	next := func(context.Context, string, gomcp.Request) (gomcp.Result, error) {
		return &gomcp.CallToolResult{}, nil
	}
	req := &gomcp.ServerRequest[*gomcp.CallToolParamsRaw]{
		Params: &gomcp.CallToolParamsRaw{Name: "resource_list"}, Extra: extra,
	}
	res, err := guard(next)(ctx, methodCallTool, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	r, _ := res.(*gomcp.CallToolResult)
	if r == nil || !r.IsError {
		return ""
	}
	return r.Content[0].(*gomcp.TextContent).Text
}

func person(agent, account string) context.Context {
	return auth.ContextWithAgent(context.Background(),
		&auth.Identity{AgentID: agent, AccountIDs: []string{account}, ActiveAccountID: account})
}

// stdioSession is the context the stdio server roots its session in: marked
// as the local transport, with no identity and no account.
func stdioSession() context.Context {
	return application.WithLocalTransport(context.Background())
}

func TestAccountGuard(t *testing.T) {
	stdio := stdioSession()
	stdioForAccount := application.SystemForAccount(stdioSession(), "acct-mara", "")
	// An in-app call (the assistant's in-memory session) with nobody signed
	// in: no identity, no HTTP header, and not the local transport.
	inAppNobody := context.Background()
	cases := []struct {
		name, mode string
		ctx        context.Context
		refusal    string
	}{
		{"off, a connection naming no account", config.AccountModeOff, stdio, ""},
		{"off, a person in no account", config.AccountModeOff, person("dana", ""), ""},
		{"shared, a connection naming no account", config.AccountModeShared, stdio, MsgNoAccountForConnection},
		{"shared, a connection opened for an account", config.AccountModeShared, stdioForAccount, ""},
		{"shared, a person in no account", config.AccountModeShared, person("dana", ""), MsgNoAccountForPerson},
		{"shared, a person in an account", config.AccountModeShared, person("mara", "acct-mara"), ""},
		{"single, a connection on an instance with no account yet", config.AccountModeSingle, stdio, ""},
		{"single, a person in no account", config.AccountModeSingle, person("dana", ""), MsgNoAccountForPerson},
		{"single, the sole account", config.AccountModeSingle, stdioForAccount, ""},
		// The single-mode pass is the stdio server's alone. An in-app call
		// with nobody signed in — reachable through SoftAuth with an unknown
		// X-Dev-Agent — would otherwise run as the system and read every
		// account the armed fence holds.
		{"single, an in-app call with nobody signed in", config.AccountModeSingle, inAppNobody,
			MsgNoSignInForConnection},
		{"shared, an in-app call with nobody signed in", config.AccountModeShared, inAppNobody,
			MsgNoSignInForConnection},
	}
	for _, c := range cases {
		if got := guarded(t, c.mode, c.ctx); got != c.refusal {
			t.Errorf("%s: refusal %q, want %q", c.name, got, c.refusal)
		}
	}
	if !strings.Contains(MsgNoAccountForConnection, "cannot tell which account") ||
		!strings.Contains(MsgNoAccountForPerson, "cannot tell which account") {
		t.Error("a refusal does not say the account is what is missing")
	}
}

// Until the fence is armed the read fence does not apply, so the guard does
// not either: ACCOUNT_MODE=shared before the old history is adopted answers
// MCP calls as the web app answers its reads (finding wm-dnui5h). The guard
// reads Armed on every call, so the instance arming while it runs takes
// effect without a restart.
// personIn is a signed-in person who belongs to accounts and works in none.
func personIn(agent string, accounts ...string) context.Context {
	return auth.ContextWithAgent(context.Background(), &auth.Identity{AgentID: agent, AccountIDs: accounts})
}

// The refusal's advice fits the caller it refuses (finding wm-ou48df): a
// connection over HTTP is told to sign in, not to restart a stdio server; a
// person who belongs to accounts and works in none is told to choose one, not
// to ask an owner to add her.
func TestAccountGuard_TheAdviceFitsTheCaller(t *testing.T) {
	shared := config.AccountModeShared
	cases := []struct {
		name, got, want string
	}{
		{"stdio, no account", guarded(t, shared, stdioSession()), MsgNoAccountForConnection},
		{"in-app, nobody signed in", guarded(t, shared, context.Background()), MsgNoSignInForConnection},
		{"HTTP, nobody signed in", guardedOverHTTP(t, shared, context.Background()), MsgNoSignInForConnection},
		{"HTTP, a person in no account", guardedOverHTTP(t, shared, person("dana", "")), MsgNoAccountForPerson},
		{"HTTP, a person in two accounts working in neither",
			guardedOverHTTP(t, shared, personIn("mara", "acct-mara", "acct-studio")), MsgChooseAccountForPerson},
		{"in-app, a person in one account working in none",
			guarded(t, shared, personIn("mara", "acct-mara")), MsgChooseAccountForPerson},
		// The single-mode pass for a caller with no identity is the stdio
		// server's on an instance with no account yet. An HTTP call with
		// nobody signed in is not that server: passed, it would run as the
		// system and read every account the armed fence holds.
		{"single, HTTP, nobody signed in",
			guardedOverHTTP(t, config.AccountModeSingle, context.Background()), MsgNoSignInForConnection},
		{"single, HTTP, a person in two accounts",
			guardedOverHTTP(t, config.AccountModeSingle, personIn("mara", "acct-mara", "acct-studio")),
			MsgChooseAccountForPerson},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s: refusal %q, want %q", c.name, c.got, c.want)
		}
	}
	for name, msg := range map[string]string{
		"MsgNoAccountForConnection": MsgNoAccountForConnection, "MsgNoSignInForConnection": MsgNoSignInForConnection,
		"MsgNoAccountForPerson": MsgNoAccountForPerson, "MsgChooseAccountForPerson": MsgChooseAccountForPerson,
	} {
		if !strings.Contains(msg, "cannot tell which account") {
			t.Errorf("%s does not say the account is what is missing", name)
		}
	}
	if strings.Contains(MsgNoSignInForConnection, "--account") || strings.Contains(MsgChooseAccountForPerson, "owner") {
		t.Error("a refusal gives the advice meant for another caller")
	}
}

// A refusal gives advice a person can follow today (finding wm-qhlyz3). No
// control in the app changes the account a person works in (bead wm-5dkrq3),
// so no refusal says to choose one there. A call over HTTP is bound to its
// own request, so a change is picked up on the next call and no refusal of
// one says to connect again. A stdio server's account is fixed when it starts,
// so its refusal still does.
func TestRefusals_GiveAdviceAPersonCanFollowToday(t *testing.T) {
	for name, msg := range map[string]string{
		"msgSignInAgain": msgSignInAgain, "MsgNoSignInForConnection": MsgNoSignInForConnection,
		"MsgNoAccountForPerson": MsgNoAccountForPerson, "MsgChooseAccountForPerson": MsgChooseAccountForPerson,
	} {
		if strings.Contains(strings.ToLower(msg), "connect again") {
			t.Errorf("%s tells a caller bound per request to connect again: %q", name, msg)
		}
		if strings.Contains(strings.ToLower(msg), "in the app") {
			t.Errorf("%s sends the person to a control the app does not have: %q", name, msg)
		}
	}
	if !strings.Contains(MsgNoAccountForConnection, "Connect again") {
		t.Errorf("the stdio refusal no longer says to connect again: %q", MsgNoAccountForConnection)
	}
	if !strings.Contains(strings.ToLower(MsgChooseAccountForPerson), "sign in again") {
		t.Errorf("the refusal of a member working in no account does not say to sign in again: %q",
			MsgChooseAccountForPerson)
	}
}

// The in-app assistant's session runs on the server HTTP callers use, over an
// in-memory transport rooted in the chat request's context (NewAgentToolset).
// Built that way with the guard armed in single mode, a turn with nobody
// signed in is refused before the tool runs, a signed-in member is answered as
// herself, and only a session rooted in the local transport — the stdio
// server's — runs with no identity.
func TestAccountGuard_AnInAppCallIsJudgedAsItsCaller(t *testing.T) {
	server := whoamiServer()
	server.AddReceivingMiddleware(AccountGuard(armed(config.AccountModeSingle)))
	inMemory := func(ctx context.Context) *gomcp.ClientSession {
		t.Helper()
		ctx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		clientTransport, serverTransport := gomcp.NewInMemoryTransports()
		if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
			t.Fatalf("connect the server: %v", err)
		}
		session, err := gomcp.NewClient(&gomcp.Implementation{Name: "test", Version: "0"}, nil).
			Connect(ctx, clientTransport, nil)
		if err != nil {
			t.Fatalf("connect the client: %v", err)
		}
		t.Cleanup(func() { _ = session.Close() })
		return session
	}

	if got, res := whoami(t, inMemory(context.Background())); !res.IsError ||
		resultText(res) != MsgNoSignInForConnection {
		t.Errorf("an in-app call with nobody signed in was answered as %+v, %q", got, resultText(res))
	}
	if got, res := whoami(t, inMemory(person("mara", "acct-mara"))); res.IsError ||
		got != (whoamiOut{"mara", "acct-mara"}) {
		t.Errorf("a signed-in member's in-app call: %+v, %q", got, resultText(res))
	}
	if got, res := whoami(t, inMemory(stdioSession())); res.IsError || got != (whoamiOut{}) {
		t.Errorf("a stdio session with no account: %+v, %q", got, resultText(res))
	}
}

// Armed, in single mode, the guard passes a stdio session that names no
// account, whatever the number of accounts the instance holds. On an
// instance with no account yet that is the stdio exception. On one that holds
// two or more, the session's tools read with no account scope; whether that
// call should be refused instead is not settled by the design record, and an
// owner ruling forbids stopping an instance that holds several old accounts,
// so it is follow-up wm-2pr5xq. This test pins today's answer so the change,
// when it comes, is a decision and not an accident.
func TestAccountGuard_AStdioSessionWithNoAccountIsPassedInSingleMode(t *testing.T) {
	if got := guarded(t, config.AccountModeSingle, stdioSession()); got != "" {
		t.Errorf("a stdio session with no account was refused in single mode: %q", got)
	}
}

func TestAccountGuard_AnUnarmedInstanceRefusesNothing(t *testing.T) {
	for _, mode := range []string{config.AccountModeShared, config.AccountModeSingle} {
		f := &fence{mode: mode}
		guard := AccountGuard(f)
		for name, ctx := range map[string]context.Context{
			"a connection naming no account": context.Background(),
			"a person in no account":         person("dana", ""),
		} {
			if got := guardedBy(t, guard, ctx); got != "" {
				t.Errorf("%s, unarmed, %s: refused with %q", mode, name, got)
			}
		}
		f.armed.Store(true)
		if got := guardedBy(t, guard, person("dana", "")); got == "" {
			t.Errorf("%s: the guard built before the instance armed still lets a person in no account through", mode)
		}
	}
	if got := guardedBy(t, AccountGuard(nil), context.Background()); got != "" {
		t.Errorf("a guard with no fence refused with %q", got)
	}
}

func TestAccountGuard_TheCatalogIsNeverRefused(t *testing.T) {
	next := func(context.Context, string, gomcp.Request) (gomcp.Result, error) {
		return &gomcp.ListToolsResult{}, nil
	}
	req := &gomcp.ServerRequest[*gomcp.ListToolsParams]{Params: &gomcp.ListToolsParams{}}
	res, err := AccountGuard(armed(config.AccountModeShared))(next)(context.Background(), methodListTools, req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, ok := res.(*gomcp.ListToolsResult); !ok {
		t.Fatalf("tools/list was refused: %#v", res)
	}
}
