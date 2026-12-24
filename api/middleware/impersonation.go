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
	"fmt"
	"net"
	"net/http"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	authrepos "github.com/akeemphilbert/pericarp/pkg/auth/domain/repositories"
	"github.com/gorilla/sessions"
	"github.com/labstack/echo/v4"
)

const (
	ImpersonationSessionName = "weos-impersonation"
	KeyImpersonatedAgentID   = "impersonated_agent_id"
	KeyRealAgentID           = "real_agent_id"
	KeyRealAccountID         = "real_account_id"
)

// CodeImpersonationTargetNotMember names the refusal of an impersonation whose
// person is not a member of the account the caller acts in. A person who does
// not exist gets the same code, so the refusal says nothing about who has an
// identity on the instance outside that account (wm-ptcuk).
const CodeImpersonationTargetNotMember = "impersonation_target_not_member"

// CodeImpersonationDisabled names the refusal to start an impersonation on an
// instance that switches impersonation off (ACCOUNT_IMPERSONATION=off). Every
// signed-in caller gets it, whoever they are and whoever they name.
const CodeImpersonationDisabled = "impersonation_disabled"

type impersonatorKey struct{}

// ImpersonatorFromCtx returns the identity Impersonation replaced — the person
// who is really signed in — or nil when no impersonation applies to the
// request.
func ImpersonatorFromCtx(ctx context.Context) *auth.Identity {
	identity, _ := ctx.Value(impersonatorKey{}).(*auth.Identity)
	return identity
}

// ImpersonationAccount is the account an impersonation by caller is judged in
// and acts in: the caller's active account, or, for an identity that names
// none, the first account the caller belongs to, which is how GetUserRole
// resolves the caller's role. It is "" when the caller belongs to no account.
func ImpersonationAccount(ctx context.Context, accounts authrepos.AccountRepository, caller *auth.Identity) (string, error) {
	if caller == nil {
		return "", nil
	}
	if caller.ActiveAccountID != "" {
		return caller.ActiveAccountID, nil
	}
	memberships, err := accounts.FindByMember(ctx, caller.AgentID)
	if err != nil {
		return "", fmt.Errorf("failed to find member accounts: %w", err)
	}
	for _, account := range memberships {
		if account != nil {
			return account.GetID(), nil
		}
	}
	return "", nil
}

// IsMember reports whether agentID holds any role in accountID.
func IsMember(ctx context.Context, accounts authrepos.AccountRepository, accountID, agentID string) (bool, error) {
	if accountID == "" || agentID == "" {
		return false, nil
	}
	role, err := accounts.FindMemberRole(ctx, accountID, agentID)
	if err != nil {
		return false, err
	}
	return role != "", nil
}

// MayImpersonate reports whether callerID may act as targetID in accountID:
// the caller holds the owner or admin role there, and the target is a member
// there. Holding that role in some other account grants nothing here.
//
// switchedOff is the instance's ACCOUNT_IMPERSONATION=off, under which nobody
// may. It is asked here, in the one rule every reader of a held impersonation
// goes through, so they all agree that one under way has ended.
func MayImpersonate(ctx context.Context, accounts authrepos.AccountRepository, switchedOff bool, accountID, callerID, targetID string) (bool, error) {
	if switchedOff {
		return false, nil
	}
	if accountID == "" || callerID == "" || targetID == "" || callerID == targetID {
		return false, nil
	}
	admin, err := IsOwnerOrAdmin(ctx, accounts, accountID, callerID)
	if err != nil || !admin {
		return false, err
	}
	return IsMember(ctx, accounts, accountID, targetID)
}

// ImpersonationVerdict is what JudgeImpersonation found in the impersonation
// cookie a request carries.
type ImpersonationVerdict int

const (
	// ImpersonationNotHeld means the request carries no cookie that names a
	// person, has no identity to judge one against, or carries a cookie
	// another person started, which JudgeImpersonation has expired. The
	// request is served as the person signed in.
	ImpersonationNotHeld ImpersonationVerdict = iota
	// ImpersonationHolds means the cookie passes every check: the caller acts
	// as its person, in the account it started in.
	ImpersonationHolds
	// ImpersonationStale means the cookie no longer passes: it records no
	// account, its caller now acts in another account, the caller's role or
	// the person's membership there no longer allows it, or the instance
	// switches impersonation off. The request is refused with
	// RefuseImpersonation, which ends the impersonation.
	ImpersonationStale
)

// HeldImpersonation is JudgeImpersonation's answer.
type HeldImpersonation struct {
	Verdict ImpersonationVerdict
	// TargetAgentID is the person the cookie names.
	TargetAgentID string
	// AccountID is the account the impersonation started in and acts in. It is
	// set only when Verdict is ImpersonationHolds.
	AccountID string
}

// JudgeImpersonation judges the impersonation cookie a request from caller
// carries, the way Impersonation does before it applies one. It is exported so
// a route mounted without that middleware judges a cookie the same way: the
// account deletion refuses while an impersonation is active rather than act as
// its person, and must neither take a stale cookie for an active impersonation
// nor leave it in place (wm-ptcuk).
//
// A cookie another person started is expired here, and not held. A cookie the
// store cannot read is not held either. An error means the caller's account or
// the roles in it could not be read, and the caller fails closed. switchedOff
// is as MayImpersonate takes it.
func JudgeImpersonation(
	c echo.Context,
	store sessions.Store,
	accountRepo authrepos.AccountRepository,
	caller *auth.Identity,
	logger entities.Logger,
	switchedOff bool,
) (HeldImpersonation, error) {
	ctx := c.Request().Context()
	sess, err := store.Get(c.Request(), ImpersonationSessionName)
	if err != nil {
		logger.Warn(ctx, "impersonation session read error, passing through", "error", err)
		return HeldImpersonation{}, nil
	}

	impersonatedAgentID, ok := sess.Values[KeyImpersonatedAgentID].(string)
	if !ok || impersonatedAgentID == "" || caller == nil {
		return HeldImpersonation{}, nil
	}
	realAgentID, _ := sess.Values[KeyRealAgentID].(string)
	startedIn, _ := sess.Values[KeyRealAccountID].(string)
	stale := HeldImpersonation{Verdict: ImpersonationStale, TargetAgentID: impersonatedAgentID}

	// Only apply impersonation if the real session matches the admin who
	// started it. A cookie another person started is expired rather than
	// kept, so it does not wait in the browser for that person to sign in
	// there again (wm-ptcuk). The request is still served as the person
	// signed in.
	if caller.AgentID != realAgentID {
		logger.Warn(ctx, "impersonation cookie expired: another person is signed in",
			"agent_id", caller.AgentID, "cookie_admin_agent_id", realAgentID,
			"target_agent_id", impersonatedAgentID, "ip", ConnectionPeer(c.Request()))
		ExpireImpersonationCookie(c.Response())
		return HeldImpersonation{}, nil
	}

	accountID, err := ImpersonationAccount(ctx, accountRepo, caller)
	if err != nil {
		logger.Error(ctx, "impersonation: could not resolve the caller's account", "agent_id", realAgentID, "error", err)
		return HeldImpersonation{}, err
	}
	// The account the caller acts in now must be the one the impersonation
	// started in. A second tab or a new sign-in in another account does not
	// take the impersonation along, even where the same rule would hold there
	// too (wm-dpzo5).
	if startedIn == "" || accountID != startedIn {
		logger.Warn(ctx, "impersonation refused: the caller acts in another account than the one the impersonation started in",
			"account_id", accountID, "started_in_account_id", startedIn,
			"admin_agent_id", realAgentID, "target_agent_id", impersonatedAgentID, "ip", ConnectionPeer(c.Request()))
		return stale, nil
	}
	allowed, err := MayImpersonate(ctx, accountRepo, switchedOff, startedIn, realAgentID, impersonatedAgentID)
	if err != nil {
		logger.Error(ctx, "impersonation: could not read the roles in the caller's account",
			"account_id", startedIn, "admin_agent_id", realAgentID, "target_agent_id", impersonatedAgentID, "error", err)
		return HeldImpersonation{}, err
	}
	if !allowed && switchedOff {
		logger.Warn(ctx, "impersonation refused: ACCOUNT_IMPERSONATION=off switches it off on this instance",
			"account_id", startedIn, "admin_agent_id", realAgentID, "target_agent_id", impersonatedAgentID, "ip", ConnectionPeer(c.Request()))
		return stale, nil
	}
	if !allowed {
		logger.Warn(ctx, "impersonation refused: the person is not a member of the caller's account, or the caller's role there does not allow it",
			"account_id", startedIn, "admin_agent_id", realAgentID, "target_agent_id", impersonatedAgentID, "ip", ConnectionPeer(c.Request()))
		return stale, nil
	}
	return HeldImpersonation{Verdict: ImpersonationHolds, TargetAgentID: impersonatedAgentID, AccountID: startedIn}, nil
}

// Impersonation returns Echo middleware that checks for an active impersonation
// session and, if present, replaces the auth.Identity in the request context
// with the impersonated person's identity, acting in the caller's account.
//
// The cookie is not trusted on its own. An impersonation is judged, and acts,
// only in the account it started in, which the start route records in the
// cookie (wm-dpzo5). On every request the caller must still act in that
// account, still hold the owner or admin role there, and the person
// impersonated must still be a member of it (wm-ptcuk). It never acts in some
// other account the person belongs to, and it does not follow the caller into
// another account of their own: the authority that allowed it reaches no
// further. A cookie that no longer passes — one that records no account, whose
// caller now acts elsewhere, or whose person has since left the account — is
// cleared and the request refused with CodeImpersonationTargetNotMember,
// rather than served as either person. JudgeImpersonation makes those checks.
//
// switchedOff is the instance's ACCOUNT_IMPERSONATION=off. The middleware is
// mounted all the same, because it is what ends an impersonation that was under
// way when the instance switched off: its next request is refused as one that
// no longer passes, and the ones after it are the caller's own.
//
// The account is refused with the code that says why when it is not active,
// so an impersonation never opens an account locked for deletion or a
// suspended one (wm-iiasy).
func Impersonation(
	store sessions.Store,
	accountRepo authrepos.AccountRepository,
	locks repositories.AccountErasureLocks,
	logger entities.Logger,
	switchedOff bool,
) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			ctx := c.Request().Context()
			currentIdentity := auth.AgentFromCtx(ctx)
			held, err := JudgeImpersonation(c, store, accountRepo, currentIdentity, logger, switchedOff)
			if err != nil {
				return unreadableAccountState(c)
			}
			switch held.Verdict {
			case ImpersonationNotHeld:
				return next(c)
			case ImpersonationStale:
				return RefuseImpersonation(c)
			case ImpersonationHolds:
			}
			accountID := held.AccountID
			impersonatedAgentID := held.TargetAgentID

			state, err := stateOfAccount(ctx, accountID, accountRepo, locks)
			if err != nil {
				logger.Error(ctx, "impersonation: could not read the account's state", "account_id", accountID, "error", err)
				return unreadableAccountState(c)
			}
			switch state {
			case accountErasurePending:
				return refuse(c, CodeAccountErasurePending)
			case accountSuspended:
				return refuse(c, CodeAccountDeactivated)
			case accountGone:
				return refuse(c, "")
			case accountActive:
			}

			impersonatedIdentity := &auth.Identity{
				AgentID:         impersonatedAgentID,
				AccountIDs:      []string{accountID},
				ActiveAccountID: accountID,
			}
			ctx = context.WithValue(ctx, impersonatorKey{}, currentIdentity)
			ctx = auth.ContextWithAgent(ctx, impersonatedIdentity)
			c.SetRequest(c.Request().WithContext(ctx))

			c.Response().Header().Set("X-Impersonating", impersonatedAgentID)

			return next(c)
		}
	}
}

// RefuseImpersonation ends the impersonation and refuses the request with
// CodeImpersonationTargetNotMember, the code an app reads as "the
// impersonation ended", so a refused cookie does not refuse every request
// that follows it. It is the answer to an ImpersonationStale verdict.
func RefuseImpersonation(c echo.Context) error {
	ExpireImpersonationCookie(c.Response())
	return c.JSON(http.StatusForbidden, map[string]string{
		"error": "impersonation not allowed",
		"code":  CodeImpersonationTargetNotMember,
	})
}

// ExpireImpersonationCookie expires the impersonation cookie on w. It writes
// the same cookie the session store writes for an ended session, so it needs
// no store and cannot fail. Every path that ends an impersonation uses it: a
// refusal here, the stop route, the identity read, and sign-out (wm-1yjuv).
// Called twice on one answer — here, then a handler that ends it too — it
// writes the cookie once.
func ExpireImpersonationCookie(w http.ResponseWriter) {
	cookie := sessions.NewCookie(ImpersonationSessionName, "", &sessions.Options{
		MaxAge:   -1,
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
	line := cookie.String()
	for _, written := range w.Header().Values("Set-Cookie") {
		if written == line {
			return
		}
	}
	http.SetCookie(w, cookie)
}

// ExpireHeldImpersonationCookie expires the impersonation cookie when the
// request carries one. It looks only for the cookie by name and reads none of
// its values, so a request that holds no impersonation gets no cookie written.
func ExpireHeldImpersonationCookie(c echo.Context) {
	if _, err := c.Request().Cookie(ImpersonationSessionName); err != nil {
		// http.ErrNoCookie: there is nothing to expire.
		return
	}
	ExpireImpersonationCookie(c.Response())
}

// EndHeldImpersonation expires the impersonation cookie a request carries
// before anything below it runs. The stop route mounts it in front of its
// session checks, which refuse a session whose account is suspended, locked for
// deletion, or no longer the caller's before the stop handler is reached; the
// refusal then still ends the impersonation, so the cookie does not outlive the
// session that started it (wm-ptcuk). Ending an impersonation grants nothing,
// so it needs no identity first.
func EndHeldImpersonation() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			ExpireHeldImpersonationCookie(c)
			return next(c)
		}
	}
}

// unreadableAccountState fails closed when the roles or state of the account
// could not be read, with the answer the bearer path gives: 503 with
// Retry-After.
func unreadableAccountState(c echo.Context) error {
	return accountStateUnreadable(c)
}

// ConnectionPeer is the address of the peer the request's connection came from,
// without its port. The impersonation audit lines record it rather than Echo's
// RealIP: with no IPExtractor configured, RealIP takes X-Forwarded-For or
// X-Real-IP first, and serve configures no trusted proxy, so any caller could
// choose the address recorded against them (wm-ptcuk). Behind a proxy this is
// the proxy's address, which is true, where a forwarded one might not be.
func ConnectionPeer(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		// RemoteAddr carries no port; it is already the peer's address.
		return r.RemoteAddr
	}
	return host
}
