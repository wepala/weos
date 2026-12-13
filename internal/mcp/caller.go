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
	crand "crypto/rand"
	"net/http"
	"sync"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// The caller of an MCP call, and the account it answers for.
//
// Over Streamable HTTP the SDK runs every call of a session on the context of
// the request that OPENED the session: the initialize request's values are
// kept, and the values the auth middleware puts on each later request are not.
// The tools would then answer every call as whoever initialized the session,
// in the account that person was working in then. requestCaller gives each
// call the identity of the HTTP request that carried it instead, so a person
// who changes the account she works in is answered for the new one, and a
// session id carried by somebody else's request is answered as that somebody.

// callerHeader carries, from the HTTP handler to the receiving middleware, the
// key of the identity of the request a call arrived on. The handler sets it on
// every request, so a value a client sends is overwritten.
const callerHeader = "X-Weos-Mcp-Caller"

// requestCallers holds the identity of each HTTP request in flight, by the key
// in its callerHeader. An entry lives as long as the request.
var requestCallers sync.Map

// msgCallEnded refuses a call whose HTTP request ended before the call ran:
// its caller can no longer be read, and the session's first caller must not
// stand in for it.
//
// Refusing is the decision, not carrying the identity for the call's lifetime
// (finding wm-dkrjlk), because:
//   - HandlerForServer sets no EventStore, so go-sdk delivers no reply to a
//     call whose POST has ended and stores none: the refusal is never seen
//     and never replayed. The client sees its own request fail.
//   - Running the call instead would run a tool — a write, perhaps — whose
//     result nobody receives, and the client's retry would run it twice.
//   - The SDK does not say when the last message of a POST is dispatched, so
//     an identity kept past the request would need a lifetime of its own, a
//     new store with its own leak and mismatch.
//
// Revisit this if an EventStore is ever set: a stored refusal would then be
// replayed to a resumed stream, and the identity should outlive the request.
const msgCallEnded = "The request that carried this call ended before the call ran, " +
	"so the twin cannot tell who is asking. Call again."

// msgSignInAgain refuses a tool call that arrived with nobody signed in on a
// session a signed-in person opened. Answering it as nobody would run it with
// no account — as the system, with ACCOUNT_MODE=off — and answering it as the
// opener would let any request that holds the session id act as her. The
// next call is bound to its own request, so the advice is to call again, not
// to connect again (finding wm-qhlyz3).
const msgSignInAgain = "This call carries no signed-in person, but its session was opened by one, " +
	"so the twin will not answer it as nobody. Sign in again, then call again."

// withRequestCaller records the identity on r for the duration of next.
func withRequestCaller(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := crand.Text()
		requestCallers.Store(key, auth.AgentFromCtx(r.Context()))
		defer requestCallers.Delete(key)
		r.Header.Set(callerHeader, key)
		next.ServeHTTP(w, r)
	})
}

// requestCaller runs a call that arrived over HTTP as the identity of the
// request that carried it. A call with no HTTP request behind it — stdio, the
// in-app assistant's in-memory session — is left as it is. A tool call with
// nobody signed in on a session a person opened is refused (msgSignInAgain).
func requestCaller(next gomcp.MethodHandler) gomcp.MethodHandler {
	return func(ctx context.Context, method string, req gomcp.Request) (gomcp.Result, error) {
		extra := req.GetExtra()
		if extra == nil || extra.Header == nil {
			return next(ctx, method, req)
		}
		key := extra.Header.Get(callerHeader)
		if key == "" {
			return next(ctx, method, req)
		}
		caller, ok := requestCallers.Load(key)
		if !ok {
			if method == methodCallTool {
				return refusal(msgCallEnded), nil
			}
			return next(ctx, method, req)
		}
		identity, _ := caller.(*auth.Identity)
		// ctx is the session's, so it holds the identity of whoever opened
		// it. A request with nobody signed in on a person's session is
		// reachable wherever /api/mcp runs SoftAuth — dev, and a
		// password-only instance — where a request without X-Dev-Agent is
		// anonymous; under OAuth or a trusted issuer every request is signed
		// in or refused before it gets here.
		if identity == nil && method == methodCallTool && auth.AgentFromCtx(ctx) != nil {
			return refusal(msgSignInAgain), nil
		}
		return next(auth.ContextWithAgent(ctx, identity), method, req)
	}
}

// MsgNoAccountForConnection refuses a tool call on a stdio connection that
// names no account — the server started with no --account on an instance that
// fences by account — rather than answering for every account it holds. A
// stdio server's account is fixed when it starts, so here, and only here, the
// advice is to connect again.
const MsgNoAccountForConnection = "This connection names no account, so the twin cannot tell " +
	"which account to answer for. Connect again naming one: start the server with " +
	"--account <account id> (or MCP_ACCOUNT), or connect as a person signed in to an account."

// MsgNoSignInForConnection refuses a tool call that arrived over HTTP, or in
// the in-app assistant's session, with nobody signed in, on an instance that
// fences by account. There the account is the signed-in person's, so the
// advice is to sign in, not the stdio server's flags. Each call is bound to the request that carries it, so
// the next call after signing in is answered; nothing has to reconnect.
const MsgNoSignInForConnection = "This connection carries no signed-in person, so the twin cannot " +
	"tell which account to answer for. Sign in to your account, then call again."

// MsgChooseAccountForPerson refuses a tool call of a signed-in person who
// belongs to one or more accounts and works in none of them, on an instance
// that fences by account. She is already a member. No control in the app
// changes the account a session works in (bead wm-5dkrq3), but a new sign-in
// starts her in one of her accounts, so that is the advice (finding
// wm-qhlyz3).
const MsgChooseAccountForPerson = "You are not working in any of your accounts, so the twin cannot " +
	"tell which account to answer for. Sign out and sign in again: a new sign-in starts you in one " +
	"of your accounts. Then call again."

// MsgNoAccountForPerson refuses a tool call of a signed-in person who belongs
// to no account on an instance that fences by account. A session names the
// account it works in when it is made, so once she is added a new sign-in is
// what starts her in it.
const MsgNoAccountForPerson = "You belong to no account on this instance, so the twin cannot " +
	"tell which account to answer for. Ask the owner of an account to add you to it, then " +
	"sign out and sign in again."

// AccountFenceState is what the account guard reads of the instance's
// account fence, on every call: the ACCOUNT_MODE, and whether the instance's
// history is fully owned so reads are fenced by account.
// *application.AccountFence is one.
type AccountFenceState interface {
	Mode() string
	Armed() bool
}

// AccountGuard refuses a tool call whose caller resolves no account on an
// instance whose read fence is armed, before any tool runs. The read fence
// answers such a caller with the instance's own records alone, or — for a
// caller with no identity — with every account's, so a tool that reads with
// no scope of its own would answer for the whole instance. The refusal names
// the missing account, so an assistant tells the person what to do rather
// than reporting an outage.
//
// The guard acts only while fence.Armed(), read on every call, as the read
// fence does: until an instance's old history is adopted, reads follow the
// per-member rule they always did, and an MCP call is answered the way the
// web app's reads are. A nil fence, or ACCOUNT_MODE=off, refuses nothing.
// Armed, with single, a stdio caller with no identity is the stdio server on
// an instance that holds no account yet — every account there is nobody's —
// and it runs as before; a person who belongs to no account is refused, and
// so is any other caller with nobody signed in. With shared, every caller that
// resolves no account is refused.
//
// Only the stdio server may run with no identity: its session is rooted in
// application.WithLocalTransport, and it is a local process that already holds
// the instance's database. An HTTP call and an in-app call (the assistant's
// in-memory session, rooted in the chat request's context) with nobody signed
// in are refused in either mode, told to sign in: passed, they would run as
// the system and read every account the armed fence holds. A stdio session
// with no account on a single-mode instance that holds two or more accounts
// still passes; whether it should is follow-up wm-2pr5xq.
func AccountGuard(fence AccountFenceState) gomcp.Middleware {
	return func(next gomcp.MethodHandler) gomcp.MethodHandler {
		return func(ctx context.Context, method string, req gomcp.Request) (gomcp.Result, error) {
			if method != methodCallTool || fence == nil || !fence.Armed() {
				return next(ctx, method, req)
			}
			if scope := application.ScopeFromContext(ctx); scope != nil && scope.AccountID != "" {
				return next(ctx, method, req)
			}
			if identity := auth.AgentFromCtx(ctx); identity != nil {
				return refusal(noAccountForPerson(identity)), nil
			}
			// Nobody signed in, on anything but the stdio server, is refused
			// in either mode: the single-mode pass below is the stdio
			// server's, and an HTTP or in-app call passed with no identity
			// would run as the system. An HTTP call never carries the local
			// marker, so it is refused here too.
			if !application.IsLocalTransport(ctx) {
				return refusal(MsgNoSignInForConnection), nil
			}
			if fence.Mode() == config.AccountModeSingle {
				return next(ctx, method, req)
			}
			return refusal(MsgNoAccountForConnection), nil
		}
	}
}

// noAccountForPerson is the refusal of a signed-in person whose call resolves
// no account: one who belongs to an account is told to choose one to work in,
// and one who belongs to none to ask to be added. An empty account id (the dev
// sign-in's, for a person in no account) is not an account.
func noAccountForPerson(identity *auth.Identity) string {
	for _, id := range identity.AccountIDs {
		if id != "" {
			return MsgChooseAccountForPerson
		}
	}
	return MsgNoAccountForPerson
}

// refusal is a tool result the model reads as a refusal, the shape the
// feature gate answers with.
func refusal(text string) *gomcp.CallToolResult {
	return &gomcp.CallToolResult{
		IsError: true,
		Content: []gomcp.Content{&gomcp.TextContent{Text: text}},
	}
}
