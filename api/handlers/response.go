package handlers

import (
	"encoding/json"
	"errors"
	"net/http"

	apimw "github.com/wepala/weos/v3/api/middleware"
	"github.com/wepala/weos/v3/domain/entities"

	"github.com/labstack/echo/v4"
)

// Envelope wraps a single-entity API response with an optional messages array.
type Envelope struct {
	Data     any                `json:"data"`
	Messages []entities.Message `json:"messages,omitempty"`
}

// PaginatedEnvelope wraps a paginated API response.
type PaginatedEnvelope struct {
	Data     any                `json:"data"`
	Cursor   string             `json:"cursor"`
	HasMore  bool               `json:"has_more"`
	Messages []entities.Message `json:"messages,omitempty"`
}

// ErrorEnvelope wraps an error API response. The "error" key is kept for
// backward compatibility; the messages array provides the structured form.
// Code, when set, is a stable machine-readable name for the failure, for the
// cases a client must tell apart from the generic one — the same field the
// auth middleware writes on its refusals.
//
// It is the middleware package's type, so a middleware refusal and a handler
// error are one shape (wm-poxmk).
type ErrorEnvelope = apimw.ErrorEnvelope

// respond sends a JSON response wrapped in the standard envelope.
// Messages accumulated on the request context are included automatically.
func respond(c echo.Context, status int, data any) error {
	msgs := entities.GetMessages(c.Request().Context())
	return c.JSON(status, Envelope{Data: data, Messages: msgs})
}

// respondRaw sends a raw JSON blob wrapped in the standard envelope.
// Use this for pre-serialized data (e.g., JSON-LD) to avoid double-encoding.
func respondRaw(c echo.Context, status int, raw json.RawMessage) error {
	msgs := entities.GetMessages(c.Request().Context())
	return c.JSON(status, Envelope{Data: raw, Messages: msgs})
}

// respondPaginated sends a paginated JSON response in the standard envelope.
func respondPaginated(
	c echo.Context, status int, data any, cursor string, hasMore bool,
) error {
	msgs := entities.GetMessages(c.Request().Context())
	return c.JSON(status, PaginatedEnvelope{
		Data:     data,
		Cursor:   cursor,
		HasMore:  hasMore,
		Messages: msgs,
	})
}

// respondError sends an error JSON response in the standard envelope.
// The error text is in the top-level "error" field for backward compatibility.
// The "messages" array contains only context-accumulated messages (e.g., warnings
// from services), not the error itself, to avoid duplication on the frontend.
func respondError(c echo.Context, status int, msg string) error {
	msgs := entities.GetMessages(c.Request().Context())
	return c.JSON(status, ErrorEnvelope{Error: msg, Messages: msgs})
}

// respondErrorCode sends an error carrying a stable code a client can act on.
func respondErrorCode(c echo.Context, status int, msg, code string) error {
	msgs := entities.GetMessages(c.Request().Context())
	return c.JSON(status, ErrorEnvelope{Error: msg, Code: code, Messages: msgs})
}

// respondNoAccount answers a write the account fence refused because it
// names no account (entities.ErrNoAccount): the caller's session has no active
// account on an instance that may hold more than one. That is the caller's to
// fix, so it is a 409 with a stable code and a sentence a person can act on.
// The fence's own wording — which rail wrote, and of what type — stays in the
// log line the fence wrote.
func respondNoAccount(c echo.Context) error {
	return respondErrorCode(c, http.StatusConflict,
		"Choose or create an account before you save this.", "account_required")
}

// respondNoActiveAccount answers a read the account fence refused because the
// caller acts in no account (repositories.ErrNoActiveAccount). Like a write
// that names none, it is the caller's to fix: a 409 with the same stable code.
func respondNoActiveAccount(c echo.Context) error {
	return respondErrorCode(c, http.StatusConflict,
		"Choose or create an account to work in, then try again.", "account_required")
}

// isAccountFilterRefusal reports whether a listing was refused because its
// filter names an account other than the one the caller works in
// (entities.ErrNotAccountMember, entities.ErrAccountNotWorkedIn).
func isAccountFilterRefusal(err error) bool {
	return errors.Is(err, entities.ErrNotAccountMember) || errors.Is(err, entities.ErrAccountNotWorkedIn)
}

// accountFilterRefusalEnvelope is the error envelope of a listing refused
// for the account it names, with that account and the account the caller
// works in as fields a client can act on.
type accountFilterRefusalEnvelope struct {
	ErrorEnvelope
	AccountID        string `json:"account_id,omitempty"`
	WorkingAccountID string `json:"working_account_id,omitempty"`
}

// respondAccountFilterRefusal answers such a listing with a 403 whose code
// says which: the caller is no member of the account it named, or works in
// another. The sentence is the service's, which names both accounts; an
// *entities.AccountFilterRefusal also puts them on the envelope as
// account_id (the account named) and working_account_id.
func respondAccountFilterRefusal(c echo.Context, err error) error {
	code := "account_not_worked_in"
	if errors.Is(err, entities.ErrNotAccountMember) {
		code = "account_not_member"
	}
	body := accountFilterRefusalEnvelope{ErrorEnvelope: ErrorEnvelope{
		Error: err.Error(), Code: code, Messages: entities.GetMessages(c.Request().Context()),
	}}
	var refusal *entities.AccountFilterRefusal
	if errors.As(err, &refusal) {
		body.AccountID, body.WorkingAccountID = refusal.Named, refusal.WorkingIn
	}
	return c.JSON(http.StatusForbidden, body)
}

// respondInternalError answers a failure whose detail is for the log, not
// the caller, with the generic 500: entities.ErrAccountFilterUnchecked and
// entities.ErrAccessUnchecked. The service that returned it logged it.
func respondInternalError(c echo.Context) error {
	return respondError(c, http.StatusInternalServerError, "internal server error")
}

// respondForbidden is a shorthand for 403 Forbidden responses.
func respondForbidden(c echo.Context) error {
	return respondError(c, http.StatusForbidden, "access denied")
}
