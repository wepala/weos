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

package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/labstack/echo/v4"
)

// grantRefuser is a permission service whose Grant fails with err.
type grantRefuser struct {
	application.ResourcePermissionService
	err error
}

func (g grantRefuser) Grant(context.Context, application.GrantPermissionCommand) error { return g.err }

// wm-mki1xt. A grant to a person outside the record's account is the caller's
// to fix, not a server failure: 422 with a stable code and a sentence that
// says why.
func TestResourcePermissionHandler_AGranteeOutsideTheAccountAnswers422(t *testing.T) {
	refusal := fmt.Errorf("%w: dana is not a member of account acct-mara, which holds resource urn:note:1",
		entities.ErrGranteeOutsideAccount)
	h := NewResourcePermissionHandler(grantRefuser{err: refusal}, &permissionLog{})

	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/api/resources/urn:note:1/permissions",
		strings.NewReader(`{"agent_id":"dana","actions":["read"]}`))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("id")
	c.SetParamValues("urn:note:1")

	if err := h.Grant(c); err != nil {
		t.Fatalf("Grant returned error: %v", err)
	}
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("code = %d, want 422: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	if body.Code != "grantee_not_in_account" || !strings.Contains(body.Error, "member") {
		t.Errorf("body = %+v, want code grantee_not_in_account and a sentence about membership", body)
	}
}

// permissionLookupRefuser is a permission service whose every call fails
// with err, as the read fence refuses the record's lookup.
type permissionLookupRefuser struct {
	application.ResourcePermissionService
	err error
}

func (p permissionLookupRefuser) Grant(context.Context, application.GrantPermissionCommand) error {
	return p.err
}

func (p permissionLookupRefuser) Revoke(context.Context, application.RevokePermissionCommand) error {
	return p.err
}

func (p permissionLookupRefuser) ListForResource(context.Context, string) ([]*entities.ResourcePermission, error) {
	return nil, p.err
}

// A record the read fence hides answers 404 on every permission route, and a
// caller that acts in no account answers 409 account_required: neither is a
// server failure (Copilot review 6317066829).
func TestResourcePermissionHandler_AFencedLookupIsNotAServerFailure(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		wantCode int
		wantBody string
	}{
		{"a record outside the account", fmt.Errorf("resource not found: %w", repositories.ErrNotFound),
			http.StatusNotFound, "resource not found"},
		{"a caller in no account", fmt.Errorf("resource not found: %w", repositories.ErrNoActiveAccount),
			http.StatusConflict, "account_required"},
	}
	routes := []struct {
		name string
		call func(h *ResourcePermissionHandler, c echo.Context) error
		req  func() *http.Request
	}{
		{"grant", (*ResourcePermissionHandler).Grant, func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "/api/resources/urn:note:1/permissions",
				strings.NewReader(`{"agent_id":"dana","actions":["read"]}`))
			r.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			return r
		}},
		{"revoke", (*ResourcePermissionHandler).Revoke, func() *http.Request {
			return httptest.NewRequest(http.MethodDelete, "/api/resources/urn:note:1/permissions/dana", nil)
		}},
		{"list", (*ResourcePermissionHandler).List, func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/resources/urn:note:1/permissions", nil)
		}},
	}
	for _, tc := range cases {
		for _, route := range routes {
			t.Run(tc.name+"/"+route.name, func(t *testing.T) {
				h := NewResourcePermissionHandler(permissionLookupRefuser{err: tc.err}, &permissionLog{})
				rec := httptest.NewRecorder()
				c := echo.New().NewContext(route.req(), rec)
				c.SetParamNames("id", "agentId")
				c.SetParamValues("urn:note:1", "dana")
				if err := route.call(h, c); err != nil {
					t.Fatalf("handler returned error: %v", err)
				}
				if rec.Code != tc.wantCode || !strings.Contains(rec.Body.String(), tc.wantBody) {
					t.Errorf("answer = %d %s, want %d with %q", rec.Code, rec.Body.String(), tc.wantCode, tc.wantBody)
				}
			})
		}
	}
}

// permissionLog records the Error calls a permission route makes, with their
// fields, so a test can see that a 500 logged its cause.
type permissionLog struct {
	errors []string
}

func (*permissionLog) Debug(context.Context, string, ...any) {}
func (*permissionLog) Info(context.Context, string, ...any)  {}
func (*permissionLog) Warn(context.Context, string, ...any)  {}
func (l *permissionLog) Error(_ context.Context, msg string, fields ...any) {
	l.errors = append(l.errors, fmt.Sprint(append([]any{msg}, fields...)...))
}

// wm-9hth6j review. A membership that cannot be read is a server failure: the
// route answers 500 with a generic sentence and logs the cause. The body never
// carries the person's urn, the account id or the database's own text.
func TestResourcePermissionHandler_AServerFailureKeepsItsDetailOutOfTheBody(t *testing.T) {
	failure := fmt.Errorf("read the role of urn:person:dana in account acct-mara: %w",
		fmt.Errorf("pq: connection refused to db-host"))
	routes := []struct {
		name string
		call func(h *ResourcePermissionHandler, c echo.Context) error
		req  func() *http.Request
	}{
		{"grant", (*ResourcePermissionHandler).Grant, func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "/api/resources/urn:note:1/permissions",
				strings.NewReader(`{"agent_id":"dana","actions":["read"]}`))
			r.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			return r
		}},
		{"revoke", (*ResourcePermissionHandler).Revoke, func() *http.Request {
			return httptest.NewRequest(http.MethodDelete, "/api/resources/urn:note:1/permissions/dana", nil)
		}},
		{"list", (*ResourcePermissionHandler).List, func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/api/resources/urn:note:1/permissions", nil)
		}},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			log := &permissionLog{}
			h := NewResourcePermissionHandler(permissionLookupRefuser{err: failure}, log)
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(route.req(), rec)
			c.SetParamNames("id", "agentId")
			c.SetParamValues("urn:note:1", "dana")
			if err := route.call(h, c); err != nil {
				t.Fatalf("handler returned error: %v", err)
			}
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("code = %d, want 500: %s", rec.Code, rec.Body.String())
			}
			for _, leak := range []string{"urn:person:dana", "acct-mara", "pq:", "db-host"} {
				if strings.Contains(rec.Body.String(), leak) {
					t.Errorf("the body %s holds %q", rec.Body.String(), leak)
				}
			}
			if len(log.errors) != 1 || !strings.Contains(log.errors[0], "db-host") {
				t.Errorf("logged errors = %q; want one that carries the cause", log.errors)
			}
		})
	}
}
