package handlers_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wepala/weos/v3/api/handlers"
	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/labstack/echo/v4"
)

// stubPersonSvc captures calls so tests can assert handler behavior.
type stubPersonSvc struct {
	application.ResourceService

	listFilters []repositories.FilterCondition
	listResult  repositories.PaginatedResponse[*entities.Resource]
	listErr     error

	getByIDEntity *entities.Resource
	getByIDErr    error

	updateCmd    application.UpdateResourceCommand
	updateEntity *entities.Resource
	updateErr    error
}

func (s *stubPersonSvc) List(
	_ context.Context, _ string, _ string, _ int, _ repositories.SortOptions,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	return s.listResult, s.listErr
}

func (s *stubPersonSvc) ListWithFilters(
	_ context.Context, _ string, filters []repositories.FilterCondition,
	_ string, _ int, _ repositories.SortOptions,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	s.listFilters = filters
	return s.listResult, s.listErr
}

func (s *stubPersonSvc) GetByID(_ context.Context, _ string) (*entities.Resource, error) {
	return s.getByIDEntity, s.getByIDErr
}

func (s *stubPersonSvc) Update(_ context.Context, cmd application.UpdateResourceCommand) (*entities.Resource, error) {
	s.updateCmd = cmd
	return s.updateEntity, s.updateErr
}

func makeTestPersonEntity(t *testing.T, id string) *entities.Resource {
	t.Helper()
	e := &entities.Resource{}
	err := e.Restore(
		id, "person", "active",
		json.RawMessage(`{"@graph":[{"@id":"`+id+`","@type":"Person","givenName":"Jane"}]}`),
		"", "", time.Unix(0, 0), 1,
	)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	return e
}

func TestPersonHandler_List_FilterFieldMapping(t *testing.T) {
	t.Parallel()
	svc := &stubPersonSvc{
		listResult: repositories.PaginatedResponse[*entities.Resource]{
			Data: []*entities.Resource{makeTestPersonEntity(t, "urn:person:1")},
		},
	}
	h := handlers.NewPersonHandler(svc)

	e := echo.New()
	req := httptest.NewRequest(http.MethodGet,
		"/api/persons?_filter[given_name][eq]=Jane&_filter[family_name][eq]=Doe", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	if err := h.List(c); err != nil {
		t.Fatalf("List: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", rec.Code)
	}
	if len(svc.listFilters) != 2 {
		t.Fatalf("listFilters len = %d, want 2", len(svc.listFilters))
	}

	want := map[string]string{
		"givenName":  "Jane",
		"familyName": "Doe",
	}
	for _, f := range svc.listFilters {
		expected, ok := want[f.Field]
		if !ok {
			t.Errorf("unexpected filter field %q (snake_case not translated?)", f.Field)
			continue
		}
		if f.Value != expected {
			t.Errorf("filter %q value = %q, want %q", f.Field, f.Value, expected)
		}
	}
}

func TestPersonHandler_List_UnmappedFilterPassedThrough(t *testing.T) {
	t.Parallel()
	svc := &stubPersonSvc{
		listResult: repositories.PaginatedResponse[*entities.Resource]{
			Data: []*entities.Resource{makeTestPersonEntity(t, "urn:person:1")},
		},
	}
	h := handlers.NewPersonHandler(svc)

	e := echo.New()
	req := httptest.NewRequest(http.MethodGet,
		"/api/persons?_filter[customField][eq]=val", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	if err := h.List(c); err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(svc.listFilters) != 1 {
		t.Fatalf("listFilters len = %d, want 1", len(svc.listFilters))
	}
	if svc.listFilters[0].Field != "customField" {
		t.Errorf("field = %q, want %q (unmapped fields should pass through)", svc.listFilters[0].Field, "customField")
	}
}

func makePersonWithStatus(t *testing.T, id, status string) *entities.Resource {
	t.Helper()
	e := &entities.Resource{}
	data := `{"@graph":[{"@id":"` + id + `","@type":"Person","givenName":"Jane","status":"` + status + `"}]}`
	if err := e.Restore(id, "person", "active", json.RawMessage(data), "", "", time.Unix(0, 0), 1); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	return e
}

// putPerson sends body to the update route.
func putPerson(t *testing.T, svc application.ResourceService, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/api/persons/urn:person:1", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(req, rec)
	c.SetParamNames("id")
	c.SetParamValues("urn:person:1")
	if err := handlers.NewPersonHandler(svc).Update(c); err != nil {
		t.Fatalf("Update: %v", err)
	}
	return rec
}

// Copilot review 6489401807. The route reads nothing before the change: a
// caller who may change a person and not read them would be refused by the read.
func TestPersonHandler_Update_OmittedStatusIsKeptByTheChangeItself(t *testing.T) {
	t.Parallel()
	svc := &stubPersonSvc{
		getByIDErr:   repositories.ErrNotFound,
		updateEntity: makePersonWithStatus(t, "urn:person:1", "active"),
	}
	rec := putPerson(t, svc, `{"given_name":"Jane","family_name":"Doe","email":"j@example.com","avatar_url":""}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("code = %d, want 204: %s", rec.Code, rec.Body.String())
	}
	if !svc.updateCmd.KeepStatus {
		t.Error("the update did not ask to keep the stored status")
	}
	var sent map[string]any
	if err := json.Unmarshal(svc.updateCmd.Data, &sent); err != nil {
		t.Fatalf("unmarshal the update's data: %v", err)
	}
	if status, named := sent["status"]; named {
		t.Errorf("the update names status %v, which the request left out", status)
	}
}

// Copilot review 6490118167. The updated person holds the status the change
// kept and the date they were created, so only a caller who may read them is
// shown them. The change was made either way, so neither answer is an error.
func TestPersonHandler_Update_OnlyAReaderIsShownThePerson(t *testing.T) {
	t.Parallel()
	person := makePersonWithStatus(t, "urn:person:1", "archived")
	for name, tc := range map[string]struct {
		readErr error
		want    int
	}{
		"may read":                  {nil, http.StatusOK},
		"told there is no such one": {repositories.ErrNotFound, http.StatusNoContent},
		"may not read":              {entities.ErrAccessDenied, http.StatusNoContent},
		"the read cannot be judged": {entities.ErrAccessUnchecked, http.StatusNoContent},
	} {
		for _, body := range []string{`{"given_name":"Jane"}`, `{"given_name":"Jane","status":"archived"}`} {
			svc := &stubPersonSvc{updateEntity: person, getByIDEntity: person, getByIDErr: tc.readErr}
			rec := putPerson(t, svc, body)
			if rec.Code != tc.want {
				t.Errorf("%s, %s: code = %d, want %d: %s", name, body, rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusNoContent && rec.Body.Len() != 0 {
				t.Errorf("%s, %s: the answer shows the person: %s", name, body, rec.Body.String())
			}
			if tc.want == http.StatusOK && !strings.Contains(rec.Body.String(), `"status":"archived"`) {
				t.Errorf("%s, %s: the answer leaves the person out: %s", name, body, rec.Body.String())
			}
		}
	}
}

// A caller who may not change a person gets their own read's answer, with or
// without a status in the request.
func TestPersonHandler_Update_ARefusalGivesTheReadsAnswer(t *testing.T) {
	t.Parallel()
	person := makePersonWithStatus(t, "urn:person:1", "active")
	for name, tc := range map[string]struct {
		svc  stubPersonSvc
		want int
	}{
		"no such person":            {stubPersonSvc{updateErr: repositories.ErrNotFound}, http.StatusNotFound},
		"no active account":         {stubPersonSvc{updateErr: repositories.ErrNoActiveAccount}, http.StatusConflict},
		"may read, may not change":  {stubPersonSvc{updateErr: entities.ErrAccessDenied, getByIDEntity: person}, http.StatusForbidden},
		"may not read or change":    {stubPersonSvc{updateErr: entities.ErrAccessDenied, getByIDErr: repositories.ErrNotFound}, http.StatusNotFound},
		"the read is refused too":   {stubPersonSvc{updateErr: entities.ErrAccessDenied, getByIDErr: entities.ErrAccessDenied}, http.StatusNotFound},
		"the read cannot be judged": {stubPersonSvc{updateErr: entities.ErrAccessDenied, getByIDErr: entities.ErrAccessUnchecked}, http.StatusInternalServerError},
	} {
		for _, body := range []string{`{"given_name":"Jane"}`, `{"given_name":"Jane","status":"archived"}`} {
			svc := tc.svc
			if rec := putPerson(t, &svc, body); rec.Code != tc.want {
				t.Errorf("%s, %s: code = %d, want %d: %s", name, body, rec.Code, tc.want, rec.Body.String())
			}
		}
	}
}

func TestPersonHandler_Update_ProvidedStatusUpdates(t *testing.T) {
	t.Parallel()
	updated := makePersonWithStatus(t, "urn:person:1", "inactive")
	svc := &stubPersonSvc{
		updateEntity: updated,
	}
	rec := putPerson(t, svc,
		`{"given_name":"Jane","family_name":"Doe","email":"j@example.com","avatar_url":"","status":"inactive"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200", rec.Code)
	}

	var sent map[string]any
	if err := json.Unmarshal(svc.updateCmd.Data, &sent); err != nil {
		t.Fatalf("unmarshal updateData: %v", err)
	}
	if sent["status"] != "inactive" {
		t.Errorf("status = %v, want 'inactive'", sent["status"])
	}
}
