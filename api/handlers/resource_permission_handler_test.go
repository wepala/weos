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
	h := NewResourcePermissionHandler(grantRefuser{err: refusal})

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
