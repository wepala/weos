package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/labstack/echo/v4"
)

type PersonHandler struct {
	resourceService application.ResourceService
}

func NewPersonHandler(resourceService application.ResourceService) *PersonHandler {
	return &PersonHandler{resourceService: resourceService}
}

type CreatePersonRequest struct {
	GivenName  string `json:"given_name"`
	FamilyName string `json:"family_name"`
	Email      string `json:"email"`
}

type UpdatePersonRequest struct {
	GivenName  string  `json:"given_name"`
	FamilyName string  `json:"family_name"`
	Email      string  `json:"email"`
	AvatarURL  string  `json:"avatar_url"`
	Status     *string `json:"status,omitempty"`
}

type PersonResponse struct {
	ID         string `json:"id"`
	GivenName  string `json:"given_name"`
	FamilyName string `json:"family_name"`
	Name       string `json:"name"`
	Email      string `json:"email"`
	AvatarURL  string `json:"avatar_url,omitempty"`
	Status     string `json:"status"`
	CreatedAt  string `json:"created_at"`
}

func (h *PersonHandler) Create(c echo.Context) error {
	var req CreatePersonRequest
	if err := c.Bind(&req); err != nil {
		return respondError(c, http.StatusBadRequest, "invalid request body")
	}
	data, _ := json.Marshal(map[string]any{
		"givenName":  req.GivenName,
		"familyName": req.FamilyName,
		"email":      req.Email,
		"status":     "active",
	})
	entity, err := h.resourceService.Create(
		c.Request().Context(),
		application.CreateResourceCommand{TypeSlug: "person", Data: data},
	)
	if err != nil {
		if errors.Is(err, entities.ErrAccessUnchecked) {
			return respondInternalError(c)
		}
		if errors.Is(err, entities.ErrNoAccount) {
			return respondNoAccount(c)
		}
		return respondError(c, http.StatusInternalServerError, err.Error())
	}
	return respond(c, http.StatusCreated, toPersonResponse(entity))
}

func (h *PersonHandler) Get(c echo.Context) error {
	entity, err := h.resourceService.GetByID(c.Request().Context(), c.Param("id"))
	if err != nil {
		return respondPersonReadError(c, err)
	}
	return respond(c, http.StatusOK, toPersonResponse(entity))
}

// respondPersonReadError answers a read of one person that failed.
func respondPersonReadError(c echo.Context, err error) error {
	if errors.Is(err, repositories.ErrNoActiveAccount) {
		return respondNoActiveAccount(c)
	}
	if errors.Is(err, entities.ErrAccessUnchecked) {
		return respondInternalError(c)
	}
	return respondError(c, http.StatusNotFound, "person not found")
}

var personFieldMap = map[string]string{
	"given_name":  "givenName",
	"family_name": "familyName",
	"email":       "email",
	"avatar_url":  "avatarURL",
	"name":        "name",
}

func (h *PersonHandler) List(c echo.Context) error {
	cursor := c.QueryParam("cursor")
	limit, _ := strconv.Atoi(c.QueryParam("limit"))
	if limit <= 0 {
		limit = 20
	}
	filters := parseFilters(c)
	for i, f := range filters {
		if mapped, ok := personFieldMap[f.Field]; ok {
			filters[i].Field = mapped
		}
	}
	var result repositories.PaginatedResponse[*entities.Resource]
	var err error
	if len(filters) > 0 {
		result, err = h.resourceService.ListWithFilters(
			c.Request().Context(), "person", filters, cursor, limit, repositories.SortOptions{},
		)
	} else {
		result, err = h.resourceService.List(
			c.Request().Context(), "person", cursor, limit, repositories.SortOptions{},
		)
	}
	if errors.Is(err, repositories.ErrNoActiveAccount) {
		return respondNoActiveAccount(c)
	}
	if isAccountFilterRefusal(err) {
		return respondAccountFilterRefusal(c, err)
	}
	if errors.Is(err, entities.ErrAccountFilterUnchecked) {
		return respondInternalError(c)
	}
	if err != nil {
		return respondError(c, http.StatusInternalServerError, err.Error())
	}
	items := make([]PersonResponse, 0, len(result.Data))
	for _, e := range result.Data {
		items = append(items, toPersonResponse(e))
	}
	return respondPaginated(c, http.StatusOK, items, result.Cursor, result.HasMore)
}

func (h *PersonHandler) Update(c echo.Context) error {
	var req UpdatePersonRequest
	if err := c.Bind(&req); err != nil {
		return respondError(c, http.StatusBadRequest, "invalid request body")
	}
	fields := map[string]any{
		"givenName":  req.GivenName,
		"familyName": req.FamilyName,
		"email":      req.Email,
		"avatarURL":  req.AvatarURL,
	}
	if req.Status != nil {
		fields["status"] = *req.Status
	}
	data, _ := json.Marshal(fields)
	entity, err := h.resourceService.Update(
		c.Request().Context(),
		application.UpdateResourceCommand{ID: c.Param("id"), Data: data, KeepStatus: req.Status == nil},
	)
	if err != nil {
		return h.respondUpdateError(c, err)
	}
	// The updated person holds what the request did not send, such as the
	// status the change kept, and who may change a person may not be who may
	// read them. A read that fails for any reason shows nothing and is not
	// reported: the change was made, and the caller's own read gives its error.
	if _, readErr := h.resourceService.GetByID(c.Request().Context(), entity.GetID()); readErr != nil {
		return c.NoContent(http.StatusNoContent)
	}
	return respond(c, http.StatusOK, toPersonResponse(entity))
}

// respondUpdateError answers an update that failed. A caller who may not change
// the person gets their own read's answer: "not found" when they may not read
// the person either, since a refusal would confirm the person exists.
func (h *PersonHandler) respondUpdateError(c echo.Context, err error) error {
	if errors.Is(err, entities.ErrAccessDenied) {
		if _, readErr := h.resourceService.GetByID(c.Request().Context(), c.Param("id")); readErr != nil {
			return respondPersonReadError(c, readErr)
		}
		return respondForbidden(c)
	}
	if errors.Is(err, entities.ErrAccessUnchecked) || errors.Is(err, repositories.ErrNoActiveAccount) ||
		errors.Is(err, repositories.ErrNotFound) {
		return respondPersonReadError(c, err)
	}
	return respondError(c, http.StatusInternalServerError, err.Error())
}

func (h *PersonHandler) Delete(c echo.Context) error {
	cmd := application.DeleteResourceCommand{ID: c.Param("id")}
	if err := h.resourceService.Delete(c.Request().Context(), cmd); err != nil {
		if errors.Is(err, entities.ErrAccessUnchecked) {
			return respondInternalError(c)
		}
		return respondError(c, http.StatusInternalServerError, err.Error())
	}
	return c.NoContent(http.StatusNoContent)
}

func toPersonResponse(r *entities.Resource) PersonResponse {
	fields, _ := application.ExtractResourceFields(r)
	status := application.StringField(fields, "status")
	if status == "" {
		status = r.Status()
	}
	return PersonResponse{
		ID:         r.GetID(),
		GivenName:  application.StringField(fields, "givenName"),
		FamilyName: application.StringField(fields, "familyName"),
		Name:       application.StringField(fields, "name"),
		Email:      application.StringField(fields, "email"),
		AvatarURL:  application.StringField(fields, "avatarURL"),
		Status:     status,
		CreatedAt:  r.CreatedAt().Format(time.RFC3339),
	}
}
