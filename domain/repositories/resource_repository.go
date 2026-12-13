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

package repositories

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
)

// ErrNoProjectionTable is returned by flat-projection reads when the target
// type has no dedicated projection table. Callers use errors.Is to detect this
// sentinel and fall back to the canonical entity path.
var ErrNoProjectionTable = errors.New("no projection table for type")

// SortOptions configures sorting for list queries.
type SortOptions struct {
	SortBy    string // column name in camelCase (e.g. "submittedAt"), default "id"
	SortOrder string // "asc" or "desc", default "asc"
}

// VisibilityScope limits query results to resources the caller can access.
// When nil, no filtering is applied (system/CLI/MCP context), unless the
// repository's read fence is armed and the context names an account: the read
// is then fenced to that account (see ReadFence).
type VisibilityScope struct {
	AgentID   string
	AccountID string
	IsAdmin   bool
	// AccountWide marks system work done for one account (application.
	// SystemForAccount with no actor): it reads every row of AccountID,
	// whoever created it, and no per-member rule applies. While the read fence
	// is not armed it reads as a nil scope does.
	AccountWide bool
}

// ErrNoActiveAccount refuses a read by an agent that acts in no account once
// the read fence is armed: its reads would see the instance's records alone,
// and an empty answer would not say why. The caller settles on an account
// first (finding wm-2592fr).
var ErrNoActiveAccount = errors.New("the caller acts in no account")

// ReadFence is the account fence as a repository reads it (ACCOUNT_MODE). It
// is armed once every record of the instance names an account; until then a
// repository reads exactly as it did before the fence existed.
//
// Armed, a scoped read sees only the rows of the scope's account and the rows
// the instance owns (entities.InstanceAccountID), and a read by id of any
// other row answers ErrNotFound — the answer a row that does not exist gets,
// so an id outside the caller's account cannot be probed. A read that passes
// no scope is fenced to the account its context names (ScopeFromContext), and
// is the system's, unfenced, when the context names none.
type ReadFence interface {
	// Armed reports whether reads are fenced by account.
	Armed() bool
	// ScopeFromContext is the read scope of the caller on ctx, or nil for a
	// system caller that names no account.
	ScopeFromContext(ctx context.Context) *VisibilityScope
	// SharedInAccount reports whether every member and agent of an account
	// reads the type's records in that account. When false the per-member
	// rule (creator, or a read grant) applies inside the account as well.
	SharedInAccount(typeSlug string) bool
}

// AccountSharingRule is implemented by a ReadFence that can state its
// SharedInAccount answer for every type at once. A read of a table that holds
// several types — an ancestor's projection keeps each subtype's rows with the
// subtype's own type_slug — then applies the rule to each row's own type, not
// to the type the read asked for. It is an interface of its own, so adding it
// breaks no ReadFence implemented elsewhere; a fence without it is asked
// SharedInAccount for the type the read names, as before.
type AccountSharingRule interface {
	// AccountSharing reports whether a type is shared in an account by
	// default, and the types whose answer is the opposite of that default.
	AccountSharing() (sharedByDefault bool, exceptions []string)
}

// ResourceIDFinder is implemented by a ResourceRepository that reads many
// resources of one type by identifier in a single query. It is an interface of
// its own rather than a ResourceRepository method so that adding it breaks no
// repository implemented outside this module; a caller type-asserts for it.
type ResourceIDFinder interface {
	// FindAllByTypeAndIDs returns the resources of typeSlug among ids that
	// scope can read, with their stored documents, in no set order. An
	// identifier with no such resource is left out.
	FindAllByTypeAndIDs(ctx context.Context, typeSlug string, ids []string, scope *VisibilityScope) (
		[]*entities.Resource, error)
}

// OwnerlessResource names a resource with no owning account in its canonical
// record or in one of its projection rows, and when it was created.
type OwnerlessResource struct {
	ID        string
	TypeSlug  string
	CreatedAt time.Time
	// RecordAccountID is the owner the canonical record already carries. It
	// is empty when the record itself has no owner. When it is set, only a
	// projection row of the resource lacks the owner: the write that gave the
	// record its owner did not reach that row.
	RecordAccountID string
	// MissingTable names a projection table (its own type's or an
	// ancestor's) that holds no row for the resource at all, when there is
	// one. It is set only with RecordAccountID: the resource is then missing
	// from that type's listing, and only a reproject writes the row.
	MissingTable string
	// ForeignRowTable names a projection table whose row for the resource is
	// owned by an account other than the one in RecordAccountID, when there
	// is one, and ForeignRowAccountID is the account that row holds. The
	// resource is missing from the record owner's listing of that type, and
	// no write repairs it: the upsert an assignment, a fill and a reproject
	// all use keeps an owner a row already has.
	ForeignRowTable     string
	ForeignRowAccountID string
}

// OwnerlessResourceFinder is implemented by a ResourceRepository that can list
// the resources with no owning account that one agent created. It backs the
// operator's owner backfill. Like ResourceIDFinder it is an interface of its
// own so that adding it breaks no repository implemented outside this module;
// a caller type-asserts for it.
type OwnerlessResourceFinder interface {
	// FindOwnerlessByCreator returns every live resource, of every type, whose
	// creator is createdBy and whose owning account is empty in its canonical
	// record or in one of its projection rows (its own type's or an
	// ancestor's), ordered by type and then by identifier. A resource whose
	// record has an owner and a projection row has none, or has no row at all
	// in one of those tables, or has a row there owned by another account,
	// carries the record's owner in RecordAccountID, the table with no row in
	// MissingTable, and the table and account of the row owned elsewhere in
	// ForeignRowTable and ForeignRowAccountID.
	FindOwnerlessByCreator(ctx context.Context, createdBy string) ([]OwnerlessResource, error)
}

// ProjectionGapFinder is implemented by a ResourceRepository that can list,
// across every creator, the resources an account owns whose projection rows
// did not take the owner. It backs the sole-account adoption's retry: an
// assignment whose event and record landed while a projection row did not is
// no longer ownerless by its record, so a selection by record alone never
// finds it again. Like OwnerlessResourceFinder it is an interface of its own;
// a caller type-asserts for it.
type ProjectionGapFinder interface {
	// FindOwnedWithOwnerlessRows returns every live resource, of every type,
	// whose canonical record names accountID while one of its projection rows
	// (its own type's or an ancestor's) exists with no owner, with the
	// record's owner in RecordAccountID, ordered by type and then by
	// identifier. A row that does not exist, or that another account owns, is
	// not listed: a fill writes neither.
	FindOwnedWithOwnerlessRows(ctx context.Context, accountID string) ([]OwnerlessResource, error)
}

// ProjectionOwnerReader is implemented by a ResourceRepository that can read
// the owner of a resource's projection rows. The canonical record and the
// projection rows are written one after the other, not in one transaction, so
// a reader of the record alone cannot tell whether a write reached the rows.
// Like OwnerlessResourceFinder it is an interface of its own; a caller
// type-asserts for it.
type ProjectionOwnerReader interface {
	// OwnerlessProjectionTables returns the projection tables — the
	// resource's own type's and each ancestor's — that hold a row for id with
	// no owning account, in write order. It returns none when every row there
	// carries an owner, or when the type has no projection table.
	OwnerlessProjectionTables(ctx context.Context, id, typeSlug string) ([]string, error)
	// ProjectionRowOwners returns one entry per projection table a write of
	// the resource fills — its own type's and each ancestor's, where the
	// table exists — in write order, with the owner that table's row holds
	// for id, or Missing when the table holds no row for id. A caller
	// compares each owner with the one it expects: an ownerless row is not
	// the only way a write fails to reach a row.
	ProjectionRowOwners(ctx context.Context, id, typeSlug string) ([]ProjectionRowOwner, error)
}

// ProjectionRowOwner is the owner one projection table holds for a resource.
type ProjectionRowOwner struct {
	// Table is the projection table.
	Table string
	// AccountID is the row's owning account, empty when the row has none.
	AccountID string
	// Missing says the table holds no row for the resource at all.
	Missing bool
}

// ErrProjectionRowChanged means a projection row changed after the canonical
// record was read, so a write of that record would put older data over it.
var ErrProjectionRowChanged = errors.New("the projection row changed after the record was read")

// ProjectionOwnerFiller is implemented by a ResourceRepository that can fill
// the empty owner of a resource's projection rows from its canonical record.
// Like ProjectionOwnerReader it is an interface of its own; a caller
// type-asserts for it.
type ProjectionOwnerFiller interface {
	// FillOwnerlessProjectionRows writes entity, the canonical record as the
	// caller just read it, over each of the resource's projection rows (its
	// own type's and each ancestor's) that has no owner, and returns the
	// tables it wrote, in write order. The canonical record is not written.
	//
	// Each row is written whole, as Update writes it, and only while it still
	// has no owner and its sequence number is not past the entity's. That
	// check is part of the write statement itself, so a write that lands
	// between the caller's read and this write is never overwritten: the row
	// is left as it is, and the call returns ErrProjectionRowChanged naming
	// the table. Rows written before that table stay written.
	FillOwnerlessProjectionRows(ctx context.Context, entity *entities.Resource) ([]string, error)
}

// ProjectionOwnerMover is implemented by a ResourceRepository that can finish
// the projection rows of a Resource.AccountAdopted whose canonical record
// write landed and whose row writes did not (wm-c7xehr). Update keeps an
// owner a projection row already has, so the move needs this second, narrower
// write. Like ProjectionOwnerReader it is an interface of its own; a caller
// type-asserts for it.
type ProjectionOwnerMover interface {
	// FinishAdoptedRows writes each of entity's projection rows (its own
	// type's and each ancestor's) as WriteAccountAdoption does: a row that
	// does not exist is written whole, and a row whose owner is fromAccountID,
	// or that has no owner, takes entity.AccountID() — the check being part of
	// the statement, so a row of any other account and a row already moved
	// are left as they are. It returns the tables whose row it created or gave
	// an owner, in write order. The canonical record is not written, and no
	// event is recorded: the caller has checked that the resource's history
	// holds the move (Copilot 4580310679).
	FinishAdoptedRows(ctx context.Context, entity *entities.Resource, fromAccountID string) ([]string, error)
}

// AccountAdoptionWriter is implemented by a ResourceRepository that can
// write the outcome of one Resource.AccountAdopted and nothing else
// (wm-xuskm9). A full Update rebuilds each projection row, display columns
// included, in the resource's new account; a reference to a resource that has
// not moved yet then resolves to nothing and its label is written as NULL.
// This write leaves every other column of an existing row as it is.
type AccountAdoptionWriter interface {
	// WriteAccountAdoption writes entity's owner and sequence number to its
	// canonical record, and on each of its projection rows (its own type's
	// and each ancestor's) the sequence number and the time of the write.
	// When move is true, a row whose owner is fromAccountID, or that has no
	// owner, takes entity.AccountID() as its owner, the check being part of
	// the statement; when it is false only an ownerless row takes it. A
	// projection row that does not exist is written whole, its reference
	// labels read in entity's account and, for a move, in fromAccountID for
	// any that resolve only there.
	WriteAccountAdoption(ctx context.Context, entity *entities.Resource, fromAccountID string, move bool) error
}

// AccountResource is a resource the account adoption (wm-c7xehr) selected:
// one whose canonical record is in the source account, or one whose record
// is already in the target account while a projection row is still in the
// source account (a move whose projection write did not reach that row), or
// while, with the move in its history, a projection row has no owner or does
// not exist (a run stopped after the record write, Copilot 4580310679).
type AccountResource struct {
	ID        string
	TypeSlug  string
	CreatedAt time.Time
	// RecordAccountID is the owner the canonical record carries: the source
	// account, or the target account for a row left behind by a move.
	RecordAccountID string
	// MissingTable names the first projection table (its own type's or an
	// ancestor's) that holds no row for the resource at all, when there is
	// one. The move writes that row whole, and so does a re-run that
	// finishes a move.
	MissingTable string
	// ForeignRowTable names the first projection table whose row for the
	// resource is owned by an account that is neither the source nor the
	// target, when there is one, and ForeignRowAccountID is the account that
	// row holds. No move writes such a row. An ownerless row is not listed:
	// the move fills it.
	ForeignRowTable     string
	ForeignRowAccountID string
}

// AccountResourceFinder is implemented by a ResourceRepository that can list
// the resources of one account for the account adoption. Like
// OwnerlessResourceFinder it is an interface of its own; a caller
// type-asserts for it.
type AccountResourceFinder interface {
	// FindForAdoption returns every live resource, of every type, whose
	// canonical record is in fromAccountID; every live resource whose record
	// is in toAccountID while one of its projection rows is still in
	// fromAccountID; and every live resource whose record is in toAccountID,
	// whose history holds a Resource.AccountAdopted from fromAccountID to
	// toAccountID, and one of whose projection rows has no owner or does not
	// exist. It is ordered by type and then by identifier.
	FindForAdoption(ctx context.Context, fromAccountID, toAccountID string) ([]AccountResource, error)
	// CountResourcesReferencing returns how many live resources whose
	// canonical record is in accountID hold fragment, as written, in their
	// stored data. The adoption uses it to find a resource that names a file
	// in the account's upload folder (wm-c7xehr): a move would leave that
	// file where the resource's new account cannot read it. An empty fragment
	// is refused, since it would match every resource.
	CountResourcesReferencing(ctx context.Context, accountID, fragment string) (int, error)
}

// AccountUsageReader reads what says an account is still in use. The account
// adoption moves resources only out of an account nobody can use: one with
// no members and no pending invitation (wm-m0ci05).
type AccountUsageReader interface {
	// CountAccountMembers returns how many account_members rows name the
	// account.
	CountAccountMembers(ctx context.Context, accountID string) (int, error)
	// CountPendingInvites returns how many invitations into the account are
	// pending and not expired at now. Accepting one makes a member.
	CountPendingInvites(ctx context.Context, accountID string, now time.Time) (int, error)
	// AccountCreators returns each agent that created a live resource of the
	// account, in agent id order. An agent keeps access to what it created
	// with no membership at all, so an account with no members can still be
	// in use by one.
	AccountCreators(ctx context.Context, accountID string) ([]AccountCreator, error)
}

// AccountCreator is one agent that created live resources of an account.
type AccountCreator struct {
	AgentID string
	// Resources is how many live resources of the account it created.
	Resources int
	// HasCredential says the agent still has an active credential, so it can
	// sign in.
	HasCredential bool
	// NewestCreatedAt is when it created the newest of them.
	NewestCreatedAt time.Time
}

type ResourceRepository interface {
	Save(ctx context.Context, entity *entities.Resource) error
	FindByID(ctx context.Context, id string) (*entities.Resource, error)
	FindAllByType(ctx context.Context, typeSlug string, cursor string, limit int,
		sort SortOptions, scope *VisibilityScope) (PaginatedResponse[*entities.Resource], error)
	FindAllByTypeAndField(ctx context.Context, typeSlug, fieldName, fieldValue string) (
		[]*entities.Resource, error)
	FindAllByTypeWithFilters(ctx context.Context, typeSlug string, filters []FilterCondition,
		cursor string, limit int, sort SortOptions, scope *VisibilityScope) (
		PaginatedResponse[*entities.Resource], error)
	Update(ctx context.Context, entity *entities.Resource) error
	// UpdateData updates the JSON-LD data for a resource, and conditionally updates
	// its sequence number (skipped when sequenceNo is 0). This is a projection-level
	// operation used by triple handlers to update the materialized @graph and keep the
	// aggregate version in sync — it does NOT emit any events.
	UpdateData(ctx context.Context, id string, data json.RawMessage, sequenceNo int) error
	Delete(ctx context.Context, id string) error

	// FindAllByTypeFlat returns flat rows from the projection table directly (no JSON-LD).
	// Used for list views where denormalized columns (including _display) are needed.
	FindAllByTypeFlat(ctx context.Context, typeSlug, cursor string, limit int,
		sort SortOptions, scope *VisibilityScope) (PaginatedResponse[map[string]any], error)
	// FindAllByTypeFlatWithFilters returns filtered flat rows from the projection table.
	FindAllByTypeFlatWithFilters(ctx context.Context, typeSlug string, filters []FilterCondition,
		cursor string, limit int, sort SortOptions, scope *VisibilityScope) (
		PaginatedResponse[map[string]any], error)
	// FindFlatByID returns a single flat projection row by ID, used for detail views.
	// Returns an error wrapping ErrNoProjectionTable when no projection table exists
	// for the type (caller should fall back to FindByID + JSON-LD simplification).
	// Returns an error wrapping ErrNotFound when the projection table exists but the
	// row is missing — detectable via errors.Is.
	FindFlatByID(ctx context.Context, typeSlug, id string) (map[string]any, error)

	// FindAccessibleIDs returns the subset of `ids` that the caller is
	// allowed to read under `scope`: the creator (`created_by` = agent), rows
	// with an explicit read grant, AND pre-migration ownerless rows
	// (`created_by` = ''), which are treated as readable so the KG filter
	// doesn't hide legacy data that predates ownership tracking.
	// Implementations MUST include the ownerless case. When scope is nil
	// (system context) or admin, every input id is returned unchanged. Used by
	// the knowledge-graph permission filter to drop forbidden subjects from
	// query results in a single bulk DB call.
	FindAccessibleIDs(ctx context.Context, ids []string, scope *VisibilityScope) ([]string, error)
}
