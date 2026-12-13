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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wepala/weos/v3/api/handlers"
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/labstack/echo/v4"
)

// refusingLister refuses every filtered listing with err, and counts them.
type refusingLister struct {
	stubResourceSvc
	err    error
	listed int
}

func (s *refusingLister) ListFlatWithFilters(
	context.Context, string, []repositories.FilterCondition, string, int, repositories.SortOptions,
) (repositories.PaginatedResponse[map[string]any], error) {
	s.listed++
	return repositories.PaginatedResponse[map[string]any]{}, s.err
}

func (s *refusingLister) ListWithFilters(
	context.Context, string, []repositories.FilterCondition, string, int, repositories.SortOptions,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	s.listed++
	return repositories.PaginatedResponse[*entities.Resource]{}, s.err
}

// refusalBody is the 403 envelope of a listing refused for the account it
// names.
type refusalBody struct {
	Error            string `json:"error"`
	Code             string `json:"code"`
	AccountID        string `json:"account_id"`
	WorkingAccountID string `json:"working_account_id"`
}

func notAMember() error {
	return &entities.AccountFilterRefusal{Kind: entities.ErrNotAccountMember, Named: "acct-dana",
		WorkingIn: "acct-mara", Reason: "you are not a member of account acct-dana"}
}

func notWorkedIn() error {
	return &entities.AccountFilterRefusal{Kind: entities.ErrAccountNotWorkedIn, Named: "acct-dana",
		WorkingIn: "acct-mara", Reason: "you are working in account acct-mara, not acct-dana"}
}

// A listing that names another account by its filter is refused with a 403
// whose code says which refusal it is, never a 500 or an empty page.
func TestResourceHandler_List_ANamedAccountNotTheCallersAnswers403(t *testing.T) {
	cases := []struct {
		err  error
		code string
	}{
		{notAMember(), "account_not_member"},
		{notWorkedIn(), "account_not_worked_in"},
		// A refusal that is not the structured one still answers 403.
		{fmt.Errorf("%w: acct-dana", entities.ErrNotAccountMember), "account_not_member"},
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
			var body refusalBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode %q: %v", rec.Body.String(), err)
			}
			if body.Code != c.code {
				t.Errorf("%s (%s): code = %q", c.code, accept, body.Code)
			}
			var structured *entities.AccountFilterRefusal
			if errors.As(c.err, &structured) &&
				(body.AccountID != "acct-dana" || body.WorkingAccountID != "acct-mara") {
				t.Errorf("%s (%s): the envelope does not carry both accounts: %s", c.code, accept, rec.Body.String())
			}
		}
	}
}

// GET /api/persons answers the same refusal with the same 403, not a 500
// (finding wm-8j3m93).
func TestPersonHandler_List_ANamedAccountNotTheCallersAnswers403(t *testing.T) {
	h := handlers.NewPersonHandler(&refusingLister{err: notAMember()})
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/api/persons?_filter[accountId][eq]=acct-dana", nil)
	rec := httptest.NewRecorder()
	if err := h.List(e.NewContext(req, rec)); err != nil {
		t.Fatalf("List returned error: %v", err)
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("code = %d, want 403: %s", rec.Code, rec.Body.String())
	}
	var body refusalBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if body.Code != "account_not_member" || body.AccountID != "acct-dana" || body.WorkingAccountID != "acct-mara" {
		t.Errorf("envelope = %s", rec.Body.String())
	}
}

// A listing whose named account could not be checked answers the generic 500,
// once: the entity-list fallback would only check it again (finding
// wm-8j3m93).
func TestResourceHandler_List_AnUncheckedAccountAnswersTheGeneric500Once(t *testing.T) {
	svc := &refusingLister{err: entities.ErrAccountFilterUnchecked}
	h := newHandler(t, svc)
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/api/course?_filter[accountId][eq]=acct-dana", nil)
	rec := httptest.NewRecorder()
	ctx := e.NewContext(req, rec)
	ctx.SetParamNames("typeSlug")
	ctx.SetParamValues("course")
	if err := h.List(ctx); err != nil {
		t.Fatalf("List returned error: %v", err)
	}
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500: %s", rec.Code, rec.Body.String())
	}
	var body refusalBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if body.Error != "internal server error" {
		t.Errorf("error = %q, want the generic one", body.Error)
	}
	if svc.listed != 1 {
		t.Errorf("listed %d times, want 1: the fallback checked the account again", svc.listed)
	}

	ph := handlers.NewPersonHandler(&refusingLister{err: entities.ErrAccountFilterUnchecked})
	rec = httptest.NewRecorder()
	if err := ph.List(e.NewContext(httptest.NewRequest(http.MethodGet,
		"/api/persons?_filter[accountId][eq]=acct-dana", nil), rec)); err != nil {
		t.Fatalf("persons List returned error: %v", err)
	}
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), `"internal server error"`) {
		t.Errorf("persons: %d %s, want the generic 500", rec.Code, rec.Body.String())
	}
}
