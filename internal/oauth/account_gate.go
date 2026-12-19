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

import "github.com/labstack/echo/v4"

// AccountGate is a cell's check (CELL_ID) of the account an OAuth flow
// resolved. It writes the refusal itself (421 naming the account, when the
// cell does not hold it) and reports whether it refused. Callback and Token
// call it after they have validated the flow's credentials and resolved the
// account, and before they write anything: the pending code's identity, a
// code marked exchanged, a refresh token rotated or revoked.
type AccountGate func(c echo.Context, accountID string) (refused bool, err error)

// HandlerOption configures Callback and Token.
type HandlerOption func(*handlerOptions)

type handlerOptions struct {
	gate AccountGate
}

// WithAccountGate has the handler ask gate about the account it resolved.
// Without it (every instance that is not a cell) nothing is asked.
func WithAccountGate(gate AccountGate) HandlerOption {
	return func(o *handlerOptions) { o.gate = gate }
}

func newHandlerOptions(opts []HandlerOption) handlerOptions {
	var o handlerOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	return o
}

// refused asks the gate, when there is one, about accountID.
func (o handlerOptions) refused(c echo.Context, accountID string) (bool, error) {
	if o.gate == nil {
		return false, nil
	}
	return o.gate(c, accountID)
}
