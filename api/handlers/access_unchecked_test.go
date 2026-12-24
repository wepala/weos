package handlers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wepala/weos/v3/api/handlers"
	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/domain/entities"

	"github.com/labstack/echo/v4"
)

// uncheckedAccess is a resource service that cannot check the caller's access
// to any record: every call on one fails with err. With loads set, the read
// that comes before a change answers a record, so the change itself fails.
type uncheckedAccess struct {
	application.ResourceService
	err   error
	loads *entities.Resource
}

func (s uncheckedAccess) GetFlat(context.Context, string, string) (map[string]any, error) {
	return nil, s.err
}

func (s uncheckedAccess) GetByID(context.Context, string) (*entities.Resource, error) {
	if s.loads != nil {
		return s.loads, nil
	}
	return nil, s.err
}

func (s uncheckedAccess) Create(context.Context, application.CreateResourceCommand) (*entities.Resource, error) {
	return nil, s.err
}

func (s uncheckedAccess) Update(context.Context, application.UpdateResourceCommand) (*entities.Resource, error) {
	return nil, s.err
}

func (s uncheckedAccess) Delete(context.Context, application.DeleteResourceCommand) error {
	return s.err
}

// wm-s807eb. A lookup of the caller's role or grant that fails is a server
// failure on every route that asks for one: a generic 500, never the 404 or
// 403 of a caller who has no right to the record, and never the agent, the
// account or the database's own text. The service that failed the lookup has
// logged its cause. The error here is wrapped with that detail, so a route
// that wrote the error's text would show it.
func TestRecordRoutes_AnAccessThatCannotBeCheckedAnswersAGeneric500(t *testing.T) {
	t.Parallel()
	failure := fmt.Errorf("behavior rejected: read the role of urn:agent:mara in account acct-mara: pq: refused by db-host: %w",
		entities.ErrAccessUnchecked)
	fails := uncheckedAccess{err: failure}
	failsTheChange := uncheckedAccess{err: failure, loads: makeTestPersonEntity(t, "urn:person:1")}

	records := newHandler(t, fails)
	people := handlers.NewPersonHandler(fails)
	orgs := handlers.NewOrganizationHandler(fails)
	permissions := handlers.NewResourcePermissionHandler(uncheckedPermissions{err: failure}, noopHandlerLogger{})

	const grant = `{"agent_id":"urn:agent:jo","actions":["read"]}`
	for _, route := range []struct {
		name, method, accept, body string
		call                       echo.HandlerFunc
	}{
		{"read a record", http.MethodGet, "application/json", "", records.Get},
		{"read a record as JSON-LD", http.MethodGet, "application/ld+json", "", records.Get},
		{"create a record", http.MethodPost, "", `{}`, records.Create},
		{"change a record", http.MethodPut, "", `{}`, records.Update},
		{"delete a record", http.MethodDelete, "", "", records.Delete},
		{"read a person", http.MethodGet, "", "", people.Get},
		{"create a person", http.MethodPost, "", `{}`, people.Create},
		{"change a person, at the read of their status", http.MethodPut, "", `{}`, people.Update},
		{"change a person, at the change", http.MethodPut, "", `{}`, handlers.NewPersonHandler(failsTheChange).Update},
		{"change a person and their status", http.MethodPut, "", `{"status":"active"}`, people.Update},
		{"delete a person", http.MethodDelete, "", "", people.Delete},
		{"read an organization", http.MethodGet, "", "", orgs.Get},
		{"create an organization", http.MethodPost, "", `{}`, orgs.Create},
		{"change an organization", http.MethodPut, "", `{}`, orgs.Update},
		{"delete an organization", http.MethodDelete, "", "", orgs.Delete},
		{"list an organization's members", http.MethodGet, "", "", orgs.Members},
		{"grant a permission", http.MethodPost, "", grant, permissions.Grant},
		{"revoke a permission", http.MethodDelete, "", "", permissions.Revoke},
		{"list the permissions", http.MethodGet, "", "", permissions.List},
	} {
		t.Run(route.name, func(t *testing.T) {
			req := httptest.NewRequest(route.method, "/api/course/urn:course:1", strings.NewReader(route.body))
			req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
			if route.accept != "" {
				req.Header.Set("Accept", route.accept)
			}
			rec := httptest.NewRecorder()
			c := echo.New().NewContext(req, rec)
			c.SetParamNames("typeSlug", "id", "agentId")
			c.SetParamValues("course", "urn:course:1", "urn:agent:jo")
			if err := route.call(c); err != nil {
				t.Fatalf("the route returned an error: %v", err)
			}
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("code = %d, want 500: %s", rec.Code, rec.Body.String())
			}
			var body handlers.ErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode %q: %v", rec.Body.String(), err)
			}
			if body.Error != "internal server error" {
				t.Errorf("error = %q, want the generic sentence", body.Error)
			}
			for _, leak := range []string{"urn:agent:mara", "acct-mara", "pq:", "db-host"} {
				if strings.Contains(rec.Body.String(), leak) {
					t.Errorf("the body %s holds %q", rec.Body.String(), leak)
				}
			}
		})
	}
}

// uncheckedPermissions is a permission service that cannot check whether the
// caller may manage a record's permissions.
type uncheckedPermissions struct {
	application.ResourcePermissionService
	err error
}

func (p uncheckedPermissions) Grant(context.Context, application.GrantPermissionCommand) error {
	return p.err
}

func (p uncheckedPermissions) Revoke(context.Context, application.RevokePermissionCommand) error {
	return p.err
}

func (p uncheckedPermissions) ListForResource(context.Context, string) ([]*entities.ResourcePermission, error) {
	return nil, p.err
}
