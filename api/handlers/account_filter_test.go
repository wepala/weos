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

package handlers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/labstack/echo/v4"
)

// refusingLister refuses every filtered listing with err.
type refusingLister struct {
	stubResourceSvc
	err error
}

func (s *refusingLister) ListFlatWithFilters(
	context.Context, string, []repositories.FilterCondition, string, int, repositories.SortOptions,
) (repositories.PaginatedResponse[map[string]any], error) {
	return repositories.PaginatedResponse[map[string]any]{}, s.err
}

func (s *refusingLister) ListWithFilters(
	context.Context, string, []repositories.FilterCondition, string, int, repositories.SortOptions,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	return repositories.PaginatedResponse[*entities.Resource]{}, s.err
}

// A listing that names another account by its filter is refused with a 403
// whose code says which refusal it is, never a 500 or an empty page.
func TestResourceHandler_List_ANamedAccountNotTheCallersAnswers403(t *testing.T) {
	cases := []struct {
		err  error
		code string
	}{
		{fmt.Errorf("%w: acct-dana", entities.ErrNotAccountMember), "account_not_member"},
		{fmt.Errorf("%w: acct-dana", entities.ErrAccountNotWorkedIn), "account_not_worked_in"},
	}
	for _, c := range cases {
		for _, accept := range []string{"application/json", "application/ld+json"} {
			h := newHandler(t, &refusingLister{err: c.err})
			e := echo.New()
			req := httptest.NewRequest(http.MethodGet, "/api/course?_filter[accountId][eq]=acct-dana", nil)
			req.Header.Set("Accept", accept)
			rec := httptest.NewRecorder()
			ctx := e.NewContext(req, rec)
			ctx.SetParamNames("typeSlug")
			ctx.SetParamValues("course")
			if err := h.List(ctx); err != nil {
				t.Fatalf("List returned error: %v", err)
			}
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s (%s): code = %d, want 403: %s", c.code, accept, rec.Code, rec.Body.String())
			}
			var body struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode %q: %v", rec.Body.String(), err)
			}
			if body.Code != c.code {
				t.Errorf("%s (%s): code = %q", c.code, accept, body.Code)
			}
		}
	}
}
