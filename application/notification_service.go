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

package application

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	authrepos "github.com/akeemphilbert/pericarp/pkg/auth/domain/repositories"
	"go.uber.org/fx"
)

// NotificationTypeSlug is the resource type slug for a notification. The
// notifications preset (AutoInstall) creates this type at startup for every
// service; the service and its consumers key off this one constant. Defined
// here (not in the preset package) so the application package can reference it
// without an import cycle.
const NotificationTypeSlug = "notification"

// notificationPageSize bounds each internal projection read when counting or
// bulk-marking. A dedicated projection COUNT would remove the need to page,
// but paging keeps unread-count and mark-all correct and driver-agnostic
// (SQLite and PostgreSQL) without a boolean-column filter.
const notificationPageSize = 100

// notificationMaxLimit caps a caller-supplied inbox page so a request cannot
// pull an unbounded number of rows in one call.
const notificationMaxLimit = 200

// occurredAtLayout stores occurredAt as a fixed-width UTC timestamp with a
// constant 9-digit fraction, so a lexical descending sort of the string column
// is a true chronological descending sort. time.RFC3339Nano trims trailing
// zeros (variable width), which would invert order for sub-second-apart
// notifications within the same second.
const occurredAtLayout = "2006-01-02T15:04:05.000000000Z07:00"

// NotificationInput is the payload a producing service supplies to emit a
// notification from a domain event. Recipient is the agent the notification is
// addressed to; DedupeKey is the stable key that makes production idempotent.
type NotificationInput struct {
	// Recipient MUST be the auth-resolved AgentID of the target user (the same
	// identity SoftAuth/JWT put on the request context). A notification is
	// owned by, and its inbox scoped to, this exact AgentID — any other value
	// (email, display name) makes the notification invisible to every inbox.
	// Notifications are personal/owner-scoped: no account admin or owner can
	// read another member's notification (see Notify). Outside ACCOUNT_MODE=off
	// one names an account its recipient is a member of.
	Recipient   string
	Kind        string // free-form category, e.g. "import.completed"
	Title       string
	Body        string
	ActionURL   string // optional CTA link
	ActionLabel string // optional CTA label
	TaskRef     string // optional reference (URN/id) to a related resource
	OccurredAt  time.Time
	DedupeKey   string // stable per-signal key; empty disables idempotency
}

// NotificationView is the inbox-facing shape of a notification.
type NotificationView struct {
	ID          string `json:"id"`
	Recipient   string `json:"recipient"`
	Kind        string `json:"kind,omitempty"`
	Title       string `json:"title"`
	Body        string `json:"body,omitempty"`
	ActionURL   string `json:"actionUrl,omitempty"`
	ActionLabel string `json:"actionLabel,omitempty"`
	TaskRef     string `json:"taskRef,omitempty"`
	OccurredAt  string `json:"occurredAt,omitempty"`
	Read        bool   `json:"read"`
}

// NotificationService is the generic notification store + inbox. Services call
// Notify to emit a notification; the recipient's inbox operations (List,
// UnreadCount, MarkRead, MarkAllRead) act on the authenticated caller carried
// in ctx and are scoped to that user by the standard ownership model.
type NotificationService interface {
	// Notify emits a notification addressed to in.Recipient. For normal
	// sequential delivery it is idempotent on (Recipient, DedupeKey):
	// re-emitting the same signal returns the existing notification instead of
	// creating a duplicate. The guarantee is a check-then-act lookup, not a DB
	// uniqueness constraint (weos has no projection unique-index support), so
	// two truly concurrent emits of the same (Recipient, DedupeKey) can still
	// race to two rows; a future projection unique index would harden this.
	Notify(ctx context.Context, in NotificationInput) (*entities.Resource, error)
	// List returns the caller's notifications, newest first, up to limit.
	List(ctx context.Context, limit int) ([]NotificationView, error)
	// UnreadCount returns how many of the caller's notifications are unread.
	UnreadCount(ctx context.Context) (int, error)
	// MarkRead marks one of the caller's notifications read. It returns
	// entities.ErrAccessDenied if the notification is not the caller's.
	MarkRead(ctx context.Context, id string) (*NotificationView, error)
	// MarkAllRead marks every unread notification of the caller read and
	// returns how many were changed.
	MarkAllRead(ctx context.Context) (int, error)
}

// notificationData is the persisted, schema-shaped body of a notification.
type notificationData struct {
	Recipient   string `json:"recipient"`
	Kind        string `json:"kind,omitempty"`
	Title       string `json:"title"`
	Body        string `json:"body,omitempty"`
	ActionURL   string `json:"actionUrl,omitempty"`
	ActionLabel string `json:"actionLabel,omitempty"`
	TaskRef     string `json:"taskRef,omitempty"`
	OccurredAt  string `json:"occurredAt,omitempty"`
	Read        bool   `json:"read"`
	DedupeKey   string `json:"dedupeKey,omitempty"`
}

type notificationService struct {
	resources ResourceService
	logger    entities.Logger
	fence     *AccountFence
	accounts  authrepos.AccountRepository
}

// ProvideNotificationService wires the notification store on top of the
// ResourceService, so production and mark-read run through the full behavior /
// event-sourcing pipeline and inbox reads inherit the ownership visibility
// scope.
func ProvideNotificationService(rs ResourceService, logger entities.Logger) NotificationService {
	return &notificationService{resources: rs, logger: logger}
}

// ProvideAccountNotificationService is ProvideNotificationService for the
// container: it also knows the instance's ACCOUNT_MODE and its accounts, so a
// notification names its recipient's account where accounts are fenced.
func ProvideAccountNotificationService(p struct {
	fx.In
	Resources ResourceService
	Logger    entities.Logger
	Fence     *AccountFence               `optional:"true"`
	Accounts  authrepos.AccountRepository `optional:"true"`
}) NotificationService {
	return &notificationService{resources: p.Resources, logger: p.Logger, fence: p.Fence, accounts: p.Accounts}
}

func (s *notificationService) Notify(
	ctx context.Context, in NotificationInput,
) (*entities.Resource, error) {
	if in.Recipient == "" {
		return nil, fmt.Errorf("notification recipient is required")
	}
	if in.Title == "" {
		return nil, fmt.Errorf("notification title is required")
	}

	ownerCtx := s.recipientContext(ctx, in.Recipient)

	storedKey := in.DedupeKey
	if storedKey != "" {
		// Namespace the stored key by recipient so idempotency is per-recipient
		// and the lookup needs no JSON-LD parse: any row with this composite key
		// is definitively this recipient's prior delivery. The lookup runs as
		// the recipient, in the account the notification is stored under: once
		// the account fence is armed a read is fenced to the account its
		// context names, and the sender's would miss a delivery stored under
		// the recipient's (finding wm-9mwp3z).
		storedKey = dedupeKey(in.Recipient, in.DedupeKey)
		lookupCtx := ownerCtx
		if id := auth.AgentFromCtx(ownerCtx); id == nil || id.ActiveAccountID == "" {
			// No account resolved for the recipient, so there is none to look
			// in, and an armed fence refuses a read by an agent with no
			// account (finding wm-2592fr). The lookup runs as the system: the
			// key is the recipient's own, so it finds only her delivery.
			lookupCtx = withoutInstanceWrite(withoutWriteAccount(auth.ContextWithAgent(ctx, nil)))
		}
		if existing, err := s.findByDedupeKey(lookupCtx, storedKey); err != nil {
			s.logger.Error(ctx, "notification dedup lookup failed",
				"recipient", in.Recipient, "error", err)
			return nil, err
		} else if existing != nil {
			return existing, nil
		}
	}

	occurred := in.OccurredAt
	if occurred.IsZero() {
		occurred = time.Now()
	}
	data, err := json.Marshal(notificationData{
		Recipient:   in.Recipient,
		Kind:        in.Kind,
		Title:       in.Title,
		Body:        in.Body,
		ActionURL:   in.ActionURL,
		ActionLabel: in.ActionLabel,
		TaskRef:     in.TaskRef,
		OccurredAt:  occurred.UTC().Format(occurredAtLayout),
		Read:        false,
		DedupeKey:   storedKey,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal notification: %w", err)
	}

	created, err := s.resources.Create(ownerCtx, CreateResourceCommand{
		TypeSlug: NotificationTypeSlug,
		Data:     data,
	})
	if err != nil {
		s.logger.Error(ctx, "failed to create notification",
			"recipient", in.Recipient, "kind", in.Kind, "error", err)
		return nil, fmt.Errorf("create notification: %w", err)
	}
	return created, nil
}

// recipientContext is the context a notification for recipient is written and
// looked up under: the recipient's identity, in an account the recipient is a
// member of.
//
// A notification is its recipient's alone. Only the recipient (created_by)
// or an explicit permission grant can read or mutate it, on EVERY route —
// the generic resource routes (GET/PATCH/DELETE /:typeSlug/:id) as well as
// this service — so an account admin cannot see a member's notification
// body. The standard ownership visibility scope shows it only in the
// recipient's inbox (created_by match), independent of account.
//
// With ACCOUNT_MODE=off it carries no account: creating it under a
// recipient identity with an empty ActiveAccountID leaves
// entity.AccountID() == "", which is what keeps the ResourceService account
// admin/owner bypass away from it there.
//
// Outside "off" a record with no account is one the account fence cannot
// place, so the notification names an account the RECIPIENT is a member of
// (AccountForAgent), never the sender's alone. The admin/owner bypass
// would then apply, so checkInstanceAccess leaves notifications out of it
// by type.
//
// The account a system rail named (SystemForAccount) is the SENDER's.
// AccountForAgent has already used it where the recipient is a member of
// it, so it is cleared before the write: a recipient whose account does
// not resolve gets the fence's judgement (refused in shared mode), never
// the sender's account by inheritance. For the same reason the mark of an
// instance write (a preset's fixtures being seeded) is cleared: under it
// the notification would be stored as the instance's, with no creator.
func (s *notificationService) recipientContext(ctx context.Context, recipient string) context.Context {
	owner := &auth.Identity{AgentID: recipient}
	if s.fence.Mode() != config.AccountModeOff {
		if account := AccountForAgent(ctx, s.accounts, recipient); account != "" {
			owner.ActiveAccountID = account
			owner.AccountIDs = []string{account}
		}
	}
	return WithWriteRail(auth.ContextWithAgent(withoutInstanceWrite(withoutWriteAccount(ctx)), owner),
		"the notification service")
}

// findByDedupeKey looks up a prior notification by its stored (composite) key.
// ListByField takes no visibility scope, so it finds the earlier delivery
// whichever identity emits the current signal — but once the account fence
// is armed it is fenced to the account ctx names, so ctx must be the
// recipient's (recipientContext), the account the delivery is stored under.
func (s *notificationService) findByDedupeKey(
	ctx context.Context, storedKey string,
) (*entities.Resource, error) {
	page, err := s.resources.ListByField(ctx, NotificationTypeSlug, "dedupeKey", storedKey)
	if err != nil {
		return nil, fmt.Errorf("notification dedup lookup: %w", err)
	}
	if len(page.Data) > 0 {
		return page.Data[0], nil
	}
	return nil, nil
}

// requireCaller returns the authenticated caller's AgentID, or
// entities.ErrAccessDenied when ctx carries no identity. The inbox read methods
// call it up front so a nil/system context (an MCP tool or internal caller that
// did not attach an identity) is refused rather than served the unscoped,
// cross-user result the ResourceService system path (nil VisibilityScope,
// checkInstanceAccess allow-on-nil) would otherwise return. Notify does NOT use
// this — it is legitimately called from system/producer (domain-event) contexts.
func requireCaller(ctx context.Context) (string, error) {
	if id := auth.AgentFromCtx(ctx); id != nil && id.AgentID != "" {
		return id.AgentID, nil
	}
	return "", entities.ErrAccessDenied
}

func (s *notificationService) List(
	ctx context.Context, limit int,
) ([]NotificationView, error) {
	if _, err := requireCaller(ctx); err != nil {
		return nil, err
	}
	switch {
	case limit <= 0:
		limit = notificationPageSize
	case limit > notificationMaxLimit:
		limit = notificationMaxLimit
	}
	page, err := s.resources.ListFlat(ctx, NotificationTypeSlug, "", limit, newestFirst())
	if err != nil {
		s.logger.Error(ctx, "failed to list notifications", "error", err)
		return nil, fmt.Errorf("list notifications: %w", err)
	}
	views := make([]NotificationView, 0, len(page.Data))
	for _, row := range page.Data {
		views = append(views, viewFromFlat(row))
	}
	return views, nil
}

func (s *notificationService) UnreadCount(ctx context.Context) (int, error) {
	if _, err := requireCaller(ctx); err != nil {
		return 0, err
	}
	count := 0
	err := s.forEachFlat(ctx, func(row map[string]any) error {
		if !flatBool(row, "read") {
			count++
		}
		return nil
	})
	return count, err
}

func (s *notificationService) MarkAllRead(ctx context.Context) (int, error) {
	if _, err := requireCaller(ctx); err != nil {
		return 0, err
	}
	var unreadIDs []string
	err := s.forEachFlat(ctx, func(row map[string]any) error {
		if !flatBool(row, "read") {
			unreadIDs = append(unreadIDs, flatString(row, "id"))
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	marked := 0
	for _, id := range unreadIDs {
		if _, err := s.MarkRead(ctx, id); err != nil {
			return marked, err
		}
		marked++
	}
	return marked, nil
}

func (s *notificationService) MarkRead(
	ctx context.Context, id string,
) (*NotificationView, error) {
	// Check the caller BEFORE GetFlat: a nil/system caller must be refused
	// without a read, so it cannot probe id existence (AccessDenied vs NotFound)
	// through the system-allowed GetFlat path.
	callerID, err := requireCaller(ctx)
	if err != nil {
		return nil, err
	}
	// Load the FULL stored data (ownership-checked) rather than rebuilding from
	// the flat projection: ResourceService.Update is a full replace, so marking
	// read must resubmit the whole body. Flattening the stored JSON-LD preserves
	// every property — including any not mirrored as a projection column — so no
	// field is silently dropped. Notifications carry no references, so the entity
	// node holds every property and a nil @context is sufficient to flatten.
	entity, err := s.resources.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	flat, err := entities.SimplifyJSONLD(entity.Data(), nil)
	if err != nil {
		s.logger.Error(ctx, "failed to flatten notification", "id", id, "error", err)
		return nil, fmt.Errorf("read notification: %w", err)
	}
	var stored map[string]any
	if err := json.Unmarshal(flat, &stored); err != nil {
		return nil, fmt.Errorf("decode notification: %w", err)
	}
	view := viewFromFlat(stored)
	// A notification is personal to its recipient. GetByID/Update alone would
	// let an account admin/owner read or mutate a member's notification via the
	// ResourceService admin bypass; refuse unless the caller IS the recipient.
	// This closes both the content read (the returned view) and the mutate,
	// and keeps the mark path consistent with the personal-only List path.
	if view.Recipient != callerID {
		return nil, entities.ErrAccessDenied
	}
	if view.Read {
		return &view, nil // already read — idempotent
	}
	// Preserve every stored property; flip only read. Drop the JSON-LD artifacts
	// SimplifyJSONLD surfaces (id/type) so the body matches the schema-shaped
	// create data the full-replace Update expects.
	stored["read"] = true
	delete(stored, "id")
	delete(stored, "type")
	body, err := json.Marshal(stored)
	if err != nil {
		return nil, fmt.Errorf("marshal notification update: %w", err)
	}
	if _, err := s.resources.Update(ctx, UpdateResourceCommand{ID: id, Data: body}); err != nil {
		s.logger.Error(ctx, "failed to mark notification read", "id", id, "error", err)
		return nil, err
	}
	view.Read = true
	return &view, nil
}

// forEachFlat pages through the caller's notifications (visibility-scoped) and
// invokes fn for each row. It re-checks requireCaller as defense in depth so
// the private helper cannot be misused by a future unguarded caller (its own
// callers also guard up front — the redundancy is intentional).
func (s *notificationService) forEachFlat(
	ctx context.Context, fn func(row map[string]any) error,
) error {
	if _, err := requireCaller(ctx); err != nil {
		return err
	}
	cursor := ""
	for {
		page, err := s.resources.ListFlat(ctx, NotificationTypeSlug, cursor, notificationPageSize, newestFirst())
		if err != nil {
			s.logger.Error(ctx, "failed to scan notifications", "error", err)
			return fmt.Errorf("scan notifications: %w", err)
		}
		for _, row := range page.Data {
			if err := fn(row); err != nil {
				return err
			}
		}
		if !page.HasMore || page.Cursor == "" {
			return nil
		}
		cursor = page.Cursor
	}
}

func newestFirst() repositories.SortOptions {
	return repositories.SortOptions{SortBy: "occurredAt", SortOrder: "desc"}
}

// dedupeKey namespaces a caller-supplied key by recipient.
func dedupeKey(recipient, key string) string {
	return recipient + "\x1f" + key // 0x1f = unit separator
}

func viewFromFlat(row map[string]any) NotificationView {
	return NotificationView{
		ID:          flatString(row, "id"),
		Recipient:   flatString(row, "recipient"),
		Kind:        flatString(row, "kind"),
		Title:       flatString(row, "title"),
		Body:        flatString(row, "body"),
		ActionURL:   flatString(row, "actionUrl"),
		ActionLabel: flatString(row, "actionLabel"),
		TaskRef:     flatString(row, "taskRef"),
		OccurredAt:  flatString(row, "occurredAt"),
		Read:        flatBool(row, "read"),
	}
}

// flatString reads a projection column as a string across driver
// representations (SQLite/PostgreSQL).
func flatString(row map[string]any, key string) string {
	v, ok := row[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// flatBool reads a projection boolean column, tolerating the int64 (SQLite) and
// bool (PostgreSQL) shapes GORM scans a boolean column into.
func flatBool(row map[string]any, key string) bool {
	switch v := row[key].(type) {
	case bool:
		return v
	case int64:
		return v != 0
	case int:
		return v != 0
	case float64:
		return v != 0
	case string:
		return v == "true" || v == "1"
	default:
		return false
	}
}
