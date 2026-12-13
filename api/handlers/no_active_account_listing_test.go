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

	"github.com/wepala/weos/v3/api/handlers"
	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	"github.com/labstack/echo/v4"
)

// refusingNotifications answers every inbox operation with the armed fence's
// refusal of a caller who acts in no account.
type refusingNotifications struct {
	application.NotificationService
	err error
}

func (s refusingNotifications) List(context.Context, int) ([]application.NotificationView, error) {
	return nil, s.err
}

func (s refusingNotifications) UnreadCount(context.Context) (int, error) { return 0, s.err }

func (s refusingNotifications) MarkRead(context.Context, string) (*application.NotificationView, error) {
	return nil, s.err
}

func (s refusingNotifications) MarkAllRead(context.Context) (int, error) { return 0, s.err }

// signedInNoAccount is a request context for a signed-in person who acts in
// no account.
func signedInNoAccount(t *testing.T, method, target string) (echo.Context, *httptest.ResponseRecorder) {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	req = req.WithContext(auth.ContextWithAgent(req.Context(), &auth.Identity{AgentID: "agent-drifter"}))
	rec := httptest.NewRecorder()
	return echo.New().NewContext(req, rec), rec
}

func assertAccountRequired(t *testing.T, route string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusConflict {
		t.Errorf("%s: code = %d, want 409: %s", route, rec.Code, rec.Body.String())
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: decode %q: %v", route, rec.Body.String(), err)
	}
	if body.Code != "account_required" {
		t.Errorf("%s: code = %q, want account_required", route, body.Code)
	}
}

// Copilot review 6318165484: once the fence is armed, a read by a signed-in
// person who acts in no account is refused with ErrNoActiveAccount. The
// static notification, person and organization routes answered that with a
// 500; it is the caller's to fix, so they answer 409 account_required, as the
// generic resource routes do.
func TestStaticRoutes_AReadWithNoActiveAccountAnswers409(t *testing.T) {
	t.Parallel()
	refusal := fmt.Errorf("read: %w", repositories.ErrNoActiveAccount)

	inbox := handlers.NewNotificationHandler(refusingNotifications{err: refusal}, noopHandlerLogger{})
	for name, call := range map[string]func(echo.Context) error{
		"GET /notifications":                inbox.List,
		"GET /notifications/unread-count":   inbox.UnreadCount,
		"POST /notifications/:id/read":      inbox.MarkRead,
		"POST /notifications/mark-all-read": inbox.MarkAllRead,
	} {
		c, rec := signedInNoAccount(t, http.MethodGet, "/api/notifications")
		if err := call(c); err != nil {
			t.Fatalf("%s returned error: %v", name, err)
		}
		assertAccountRequired(t, name, rec)
	}

	svc := &stubPersonSvc{listErr: refusal, getByIDErr: refusal}
	people := handlers.NewPersonHandler(svc)
	c, rec := signedInNoAccount(t, http.MethodGet, "/api/persons")
	if err := people.List(c); err != nil {
		t.Fatalf("person List returned error: %v", err)
	}
	assertAccountRequired(t, "GET /persons", rec)
	c, rec = signedInNoAccount(t, http.MethodGet, "/api/persons?_filter[given_name][eq]=Jane")
	if err := people.List(c); err != nil {
		t.Fatalf("filtered person List returned error: %v", err)
	}
	assertAccountRequired(t, "GET /persons?_filter", rec)

	c, rec = signedInNoAccount(t, http.MethodGet, "/api/persons/urn:person:1")
	if err := people.Get(c); err != nil {
		t.Fatalf("person Get returned error: %v", err)
	}
	assertAccountRequired(t, "GET /persons/:id", rec)

	orgs := handlers.NewOrganizationHandler(svc)
	c, rec = signedInNoAccount(t, http.MethodGet, "/api/organizations/urn:org:1")
	if err := orgs.Get(c); err != nil {
		t.Fatalf("organization Get returned error: %v", err)
	}
	assertAccountRequired(t, "GET /organizations/:id", rec)
	c, rec = signedInNoAccount(t, http.MethodGet, "/api/organizations")
	if err := orgs.List(c); err != nil {
		t.Fatalf("organization List returned error: %v", err)
	}
	assertAccountRequired(t, "GET /organizations", rec)

	members := &stubPersonSvc{listErr: refusal, getByIDEntity: &entities.Resource{}}
	c, rec = signedInNoAccount(t, http.MethodGet, "/api/organizations/urn:org:1/members")
	c.SetParamNames("id")
	c.SetParamValues("urn:org:1")
	if err := handlers.NewOrganizationHandler(members).Members(c); err != nil {
		t.Fatalf("organization Members returned error: %v", err)
	}
	assertAccountRequired(t, "GET /organizations/:id/members", rec)
}
