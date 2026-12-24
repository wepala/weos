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
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wepala/weos/v3/api/handlers"
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/labstack/echo/v4"
)

// Copilot review 6490808923. Who may change a record may not be who may read
// it, so the generic and organization routes show the changed record only to a
// caller who may, as the person route does. The change was made either way, so
// neither answer is an error.
func TestUpdateRoutes_OnlyAReaderIsShownTheRecord(t *testing.T) {
	t.Parallel()
	record := makeTestCourseEntity(t, "urn:course:1")
	for name, tc := range map[string]struct {
		readErr error
		want    int
	}{
		"may read":                  {nil, http.StatusOK},
		"told there is no such one": {repositories.ErrNotFound, http.StatusNoContent},
		"may not read":              {entities.ErrAccessDenied, http.StatusNoContent},
		"the read cannot be judged": {entities.ErrAccessUnchecked, http.StatusNoContent},
	} {
		svc := &stubResourceSvc{updateEntity: record, byIDEntity: record, byIDErr: tc.readErr}
		for route, update := range map[string]echo.HandlerFunc{
			"a record":        newHandler(t, svc).Update,
			"an organization": handlers.NewOrganizationHandler(svc).Update,
		} {
			req := httptest.NewRequest(http.MethodPut, "/api/course/urn:course:1", strings.NewReader(`{"name":"Intro"}`))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(req, rec)
			c.SetParamNames("typeSlug", "id")
			c.SetParamValues("course", "urn:course:1")
			if err := update(c); err != nil {
				t.Fatalf("%s, %s: the route returned an error: %v", route, name, err)
			}
			if rec.Code != tc.want {
				t.Errorf("%s, %s: code = %d, want %d: %s", route, name, rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusNoContent && rec.Body.Len() != 0 {
				t.Errorf("%s, %s: the answer shows the record: %s", route, name, rec.Body.String())
			}
			if tc.want == http.StatusOK && !strings.Contains(rec.Body.String(), `"created_at"`) {
				t.Errorf("%s, %s: the answer leaves the record out: %s", route, name, rec.Body.String())
			}
		}
	}
}
