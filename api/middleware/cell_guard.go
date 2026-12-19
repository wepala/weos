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

	"github.com/wepala/weos/v3/domain/entities"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	authapp "github.com/akeemphilbert/pericarp/pkg/auth/application"
	"github.com/akeemphilbert/pericarp/pkg/auth/infrastructure/session"
	"github.com/labstack/echo/v4"
)

// MisdirectedAccountHeader names, on a 421, the account the cell refused. A
// router in front of the cells reads it to find the account's current cell and
// sends the request there once.
const MisdirectedAccountHeader = "X-Weos-Misdirected-Account"

// CodeMisdirected is the code of a cell's refusal.
const CodeMisdirected = "misdirected"

// CellHolds is the one question the cell check asks: is this account on my
// cell? application.AccountPartition is one.
type CellHolds interface {
	Cell() string
	Holds(ctx context.Context, accountID string) (bool, error)
}

// CellPartition refuses, with 421 Misdirected Request, a request whose
// effective account is not on this cell (CELL_ID; docs: shared-instance
// cells). The effective account is the one the route's own authentication put
// on the request's context: a session's, a bearer token's, OptionalAuth's,
// SoftAuth's dev identity, or an impersonation's. So the check is mounted
// after that authentication and before anything that acts in the account,
// and it checks the account the handler will use, never a guess made from the
// raw request. Nothing is answered from another account's records, and no
// graph store is opened in a foreign account's name.
//
// A request with no identity on its context passes: its route either serves
// it anonymously or has already refused it. With no partition the check is
// not mounted at all.
func CellPartition(cell CellHolds, logger entities.Logger) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if identity := auth.AgentFromCtx(c.Request().Context()); identity != nil {
				if refused, err := refuseForeignAccount(c, cell, identity.ActiveAccountID, logger); refused {
					return err
				}
			}
			return next(c)
		}
	}
}

// CodeCellNeedsIdentity is the code of a cell's refusal of a request that
// resolved no identity on a route that acts for an account.
const CodeCellNeedsIdentity = "cell-identity-required"

// CellPartitionRequiringIdentity is CellPartition for a group whose own
// authentication can let a request through with no identity: SoftAuth, the
// dev stack of an instance with no sign-in, passes a request whose
// X-Dev-Agent names nobody. CellPartition passes such a request, and a handler
// that then reads or lists with no identity has no account scope, so on a cell
// it would answer from every account in the shared database, other cells'
// included. This check refuses it with 401 first, then runs CellPartition.
//
// Mount it only on a group whose every route acts for an account. A route
// that serves anonymous callers on purpose (the feature listing) keeps
// CellPartition.
func CellPartitionRequiringIdentity(cell CellHolds, logger entities.Logger) echo.MiddlewareFunc {
	check := CellPartition(cell, logger)
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		checked := check(next)
		return func(c echo.Context) error {
			if auth.AgentFromCtx(c.Request().Context()) == nil {
				if logger != nil {
					logger.Warn(c.Request().Context(), "cell check: refused a request that resolved no identity",
						"cell", cell.Cell(), "method", c.Request().Method, "path", c.Request().URL.Path)
				}
				return c.JSON(http.StatusUnauthorized, map[string]string{
					"error": "authentication required: this cell serves a request only for a known person",
					"code":  CodeCellNeedsIdentity})
			}
			return checked(c)
		}
	}
}

// CellPartitionBySession is CellPartition for a handler that reads the
// session itself rather than an identity on the context: GET /api/auth/me on
// its cookie path, and GET /oauth/authorize, which issues a code for the
// session's account. An identity already on the context (a bearer token's)
// wins, as it does for those handlers. Otherwise the account is the one of
// the request's validated session, the same session those handlers act for.
// A request with neither passes, and the handler answers it as it always has.
func CellPartitionBySession(
	cell CellHolds,
	sm session.SessionManager,
	as authapp.AuthenticationService,
	logger entities.Logger,
) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			account := ""
			if identity := auth.AgentFromCtx(c.Request().Context()); identity != nil {
				account = identity.ActiveAccountID
			} else {
				account = validatedSessionAccount(c.Request(), sm, as)
			}
			if refused, err := refuseForeignAccount(c, cell, account, logger); refused {
				return err
			}
			return next(c)
		}
	}
}

// validatedSessionAccount answers the account of the request's session when
// the session validates, and "" otherwise.
func validatedSessionAccount(r *http.Request, sm session.SessionManager, as authapp.AuthenticationService) string {
	if sm == nil || as == nil {
		return ""
	}
	data, err := sm.GetHTTPSession(r)
	if err != nil || data == nil || data.SessionID == "" {
		return ""
	}
	info, err := as.ValidateSession(r.Context(), data.SessionID)
	if err != nil || info == nil {
		return ""
	}
	return info.AccountID
}

// RefuseMisdirected is the cell check for a handler that resolves the account
// itself, from a credential it validates: a sign-in, a token exchange, an
// invite. It writes the same refusal as CellPartition (421 with
// MisdirectedAccountHeader naming the account, or 503 when the record cannot
// be read) when account is not on the cell, and reports whether it refused.
// The handler calls it after it has resolved the account and before it writes
// anything. A nil cell, or an empty account, never refuses.
func RefuseMisdirected(c echo.Context, cell CellHolds, account string, logger entities.Logger) (bool, error) {
	if cell == nil {
		return false, nil
	}
	return refuseForeignAccount(c, cell, account, logger)
}

// RefuseRecordedElsewhere is RefuseMisdirected for a handler that has not yet
// validated the credential that named the account: it refuses only an account
// another cell holds, and it never records an account. When cell can answer
// without recording (application.SignInCell.HoldsWithoutRecording), an
// account with no record passes, so the handler can record it once the
// credential is valid, with RefuseMisdirected. Any other cell is asked as it
// is; a partition never records. A nil cell, or an empty account, never
// refuses.
func RefuseRecordedElsewhere(c echo.Context, cell CellHolds, account string, logger entities.Logger) (bool, error) {
	if cell == nil {
		return false, nil
	}
	if p, ok := cell.(holdsWithoutRecording); ok {
		cell = withoutRecording{CellHolds: cell, p: p}
	}
	return refuseForeignAccount(c, cell, account, logger)
}

// holdsWithoutRecording is a cell check that can answer without recording an
// account that has no cell.
type holdsWithoutRecording interface {
	HoldsWithoutRecording(ctx context.Context, accountID string) (bool, error)
}

// withoutRecording asks a cell's HoldsWithoutRecording in place of its Holds.
type withoutRecording struct {
	CellHolds
	p holdsWithoutRecording
}

func (w withoutRecording) Holds(ctx context.Context, accountID string) (bool, error) {
	return w.p.HoldsWithoutRecording(ctx, accountID)
}

// refuseForeignAccount writes the cell's refusal when account is not on this
// cell, and reports whether it refused. The refusal names the account
// (MisdirectedAccountHeader) and is logged at error level, so an account no
// cell holds is never refused silently: the log names the account and the
// cell that refused it. A record that cannot be read refuses with 503 and
// Retry-After rather than serve on a guess.
func refuseForeignAccount(c echo.Context, cell CellHolds, account string, logger entities.Logger) (bool, error) {
	if account == "" {
		return false, nil
	}
	ctx := c.Request().Context()
	holds, err := cell.Holds(ctx, account)
	if err != nil {
		if logger != nil {
			logger.Error(ctx, "cell check: the account -> cell record could not be read, so the request is refused",
				"cell", cell.Cell(), "account", account, "error", err.Error())
		}
		c.Response().Header().Set("Retry-After", "5")
		return true, c.JSON(http.StatusServiceUnavailable, map[string]string{
			"error": "the cell could not read which accounts it holds", "code": "cell-record-unreadable"})
	}
	if holds {
		return false, nil
	}
	if logger != nil {
		logger.Error(ctx, "cell check: refused a request for an account this cell does not hold",
			"cell", cell.Cell(), "account", account, "method", c.Request().Method, "path", c.Request().URL.Path)
	}
	c.Response().Header().Set(MisdirectedAccountHeader, account)
	return true, c.JSON(http.StatusMisdirectedRequest, map[string]string{
		"error": "this cell does not hold the account", "code": CodeMisdirected})
}
