package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/labstack/echo/v4"
)

type ResourcePermissionHandler struct {
	permService application.ResourcePermissionService
	logger      entities.Logger
}

func NewResourcePermissionHandler(
	svc application.ResourcePermissionService, logger entities.Logger,
) *ResourcePermissionHandler {
	return &ResourcePermissionHandler{permService: svc, logger: logger}
}

// respondServerFailure answers an error no other case claimed: a 500 with a
// generic sentence, the cause logged. The cause can name a person, an account
// and the database's own text (a membership read that failed), none of which
// belongs in a response.
func (h *ResourcePermissionHandler) respondServerFailure(c echo.Context, msg string, err error) error {
	if h.logger != nil {
		h.logger.Error(c.Request().Context(), "permission route: "+msg,
			"resource", c.Param("id"), "error", err)
	}
	return respondError(c, http.StatusInternalServerError, msg)
}

type grantRequest struct {
	AgentID string   `json:"agent_id"`
	Actions []string `json:"actions"`
}

type permissionResponse struct {
	ResourceID string   `json:"resource_id"`
	AgentID    string   `json:"agent_id"`
	Actions    []string `json:"actions"`
	GrantedBy  string   `json:"granted_by"`
	GrantedAt  string   `json:"granted_at"`
}

func (h *ResourcePermissionHandler) Grant(c echo.Context) error {
	resourceID := c.Param("id")

	body, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return respondError(c, http.StatusBadRequest, "failed to read request body")
	}

	var req grantRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return respondError(c, http.StatusBadRequest, "invalid JSON")
	}
	if req.AgentID == "" || len(req.Actions) == 0 {
		return respondError(c, http.StatusBadRequest, "agent_id and actions are required")
	}

	actionsJSON, err := json.Marshal(req.Actions)
	if err != nil {
		return respondError(c, http.StatusInternalServerError, "failed to encode actions")
	}
	cmd := application.GrantPermissionCommand{
		ResourceID: resourceID,
		AgentID:    req.AgentID,
		Actions:    actionsJSON,
	}

	if err := h.permService.Grant(c.Request().Context(), cmd); err != nil {
		if handled, rerr := respondPermissionLookup(c, err); handled {
			return rerr
		}
		if errors.Is(err, entities.ErrGranteeOutsideAccount) {
			// The caller's to fix, so not a 500 (wm-mki1xt).
			return respondErrorCode(c, http.StatusUnprocessableEntity,
				"This person is not a member of the record's account, so a grant would give them nothing. "+
					"Add them to the account first.", "grantee_not_in_account")
		}
		return h.respondServerFailure(c, "could not grant the permission", err)
	}

	return respond(c, http.StatusCreated, map[string]string{"status": "granted"})
}

func (h *ResourcePermissionHandler) Revoke(c echo.Context) error {
	resourceID := c.Param("id")
	agentID := c.Param("agentId")

	cmd := application.RevokePermissionCommand{
		ResourceID: resourceID,
		AgentID:    agentID,
	}

	if err := h.permService.Revoke(c.Request().Context(), cmd); err != nil {
		if handled, rerr := respondPermissionLookup(c, err); handled {
			return rerr
		}
		return h.respondServerFailure(c, "could not revoke the permission", err)
	}

	return c.NoContent(http.StatusNoContent)
}

func (h *ResourcePermissionHandler) List(c echo.Context) error {
	resourceID := c.Param("id")

	perms, err := h.permService.ListForResource(c.Request().Context(), resourceID)
	if err != nil {
		if handled, rerr := respondPermissionLookup(c, err); handled {
			return rerr
		}
		return h.respondServerFailure(c, "could not list the permissions", err)
	}

	items := make([]permissionResponse, 0, len(perms))
	for _, p := range perms {
		items = append(items, permissionResponse{
			ResourceID: p.ResourceID,
			AgentID:    p.AgentID,
			Actions:    p.Actions,
			GrantedBy:  p.GrantedBy,
			GrantedAt:  p.GrantedAt.Format(time.RFC3339),
		})
	}

	return respond(c, http.StatusOK, items)
}

// respondPermissionLookup answers the refusals every permission route shares:
// a caller who may not manage the record's permissions (403), a record the
// read fence hides or that does not exist (404), and a caller that acts in no
// account once the fence is armed (409 account_required) — and the failure
// they share, a caller whose role or grant could not be read (500, already
// logged). It reports false for any other error, which the route answers
// itself.
func respondPermissionLookup(c echo.Context, err error) (bool, error) {
	switch {
	case errors.Is(err, entities.ErrAccessUnchecked):
		return true, respondInternalError(c)
	case errors.Is(err, entities.ErrAccessDenied):
		return true, respondForbidden(c)
	case errors.Is(err, repositories.ErrNotFound):
		return true, respondError(c, http.StatusNotFound, "resource not found")
	case errors.Is(err, repositories.ErrNoActiveAccount):
		return true, respondNoActiveAccount(c)
	}
	return false, nil
}
