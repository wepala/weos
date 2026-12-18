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

// CellHolds is the one question the guard asks: is this account on my cell?
// application.AccountPartition is one.
type CellHolds interface {
	Cell() string
	Holds(ctx context.Context, accountID string) (bool, error)
}

// CellGuard refuses, with 421 Misdirected Request and before any handler
// runs, an authenticated request — a session cookie or a bearer token — whose
// account is not on this cell (CELL_ID; docs: shared-instance cells, the
// story .6 paragraph, QA4). Nothing is answered from another account's
// records, and no graph store is opened in the foreign account's name. The
// refusal names the account (MisdirectedAccountHeader) and is logged at error
// level, so an account no cell holds is never refused silently: the log names
// the account and the cell that refused it.
//
// A request that carries neither, or one whose session or token does not
// validate, is left to the routes' own authentication, which refuses it as
// it always has. With no partition the guard is not mounted at all.
func CellGuard(cell CellHolds, sm session.SessionManager, jwt authapp.JWTService, logger entities.Logger) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			account := requestAccount(c.Request(), sm, jwt)
			if account == "" {
				return next(c)
			}
			ctx := c.Request().Context()
			holds, err := cell.Holds(ctx, account)
			if err != nil {
				if logger != nil {
					logger.Error(ctx, "cell guard: the account -> cell record could not be read, so the request is refused",
						"cell", cell.Cell(), "account", account, "error", err.Error())
				}
				c.Response().Header().Set("Retry-After", "5")
				return c.JSON(http.StatusServiceUnavailable, map[string]string{
					"error": "the cell could not read which accounts it holds", "code": "cell-record-unreadable"})
			}
			if holds {
				return next(c)
			}
			if logger != nil {
				logger.Error(ctx, "cell guard: refused a request for an account this cell does not hold",
					"cell", cell.Cell(), "account", account, "method", c.Request().Method, "path", c.Request().URL.Path)
			}
			c.Response().Header().Set(MisdirectedAccountHeader, account)
			return c.JSON(http.StatusMisdirectedRequest, map[string]string{
				"error": "this cell does not hold the account", "code": CodeMisdirected})
		}
	}
}

// requestAccount answers the account an authenticated request acts in: the
// bearer token's active account, else the session cookie's. "" when the
// request carries neither, or neither validates.
func requestAccount(r *http.Request, sm session.SessionManager, jwt authapp.JWTService) string {
	if token := extractBearer(r); token != "" && jwt != nil {
		claims, err := jwt.ValidateToken(r.Context(), token)
		if err == nil && claims != nil {
			return claims.ActiveAccountID
		}
		return ""
	}
	if sm == nil {
		return ""
	}
	data, err := sm.GetHTTPSession(r)
	if err != nil || data == nil {
		return ""
	}
	return data.AccountID
}
