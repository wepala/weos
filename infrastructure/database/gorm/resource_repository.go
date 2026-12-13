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

package gorm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/models"
	"github.com/wepala/weos/v3/pkg/identity"
	"github.com/wepala/weos/v3/pkg/utils"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
	"go.uber.org/fx"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// genericSortableColumns are allowed for sorting in the generic resources table.
var genericSortableColumns = map[string]bool{
	"id":         true,
	"created_at": true,
	"status":     true,
}

type cursorData struct {
	Value string `json:"v"`
	ID    string `json:"id"`
	// Seek says the cursor carries no sort value because the reader may not
	// see it (a reference label hideUnreadableLabels cleared): the next page
	// reads the sort value of row ID from the table, server-side.
	Seek bool `json:"s,omitempty"`
}

func encodeCursor(sortValue, id string) string {
	data, err := json.Marshal(cursorData{Value: sortValue, ID: id})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeCursor(cursor string) (cursorData, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return cursorData{}, err
	}
	var cd cursorData
	if err := json.Unmarshal(raw, &cd); err != nil {
		return cursorData{}, err
	}
	return cd, nil
}

func normalizeSortOptions(sort repositories.SortOptions) (string, string) {
	sortBy := sort.SortBy
	if sortBy == "" {
		sortBy = "id"
	}
	sortOrder := sort.SortOrder
	if sortOrder != "desc" {
		sortOrder = "asc"
	}
	return sortBy, sortOrder
}

type ResourceRepository struct {
	db      *gorm.DB
	projMgr repositories.ProjectionManager
	logger  entities.Logger
	// readFence is the account fence (ACCOUNT_MODE). Nil, or not armed, the
	// repository reads exactly as it did before the fence existed.
	readFence repositories.ReadFence
}

// SetReadFence gives the repository the account fence its reads apply. The
// application wires it once at start (application.wireReadFence); a
// repository without one is never fenced.
func (r *ResourceRepository) SetReadFence(f repositories.ReadFence) {
	r.readFence = f
}

// fenceArmed reports whether reads are fenced by account.
func (r *ResourceRepository) fenceArmed() bool {
	return r.readFence != nil && r.readFence.Armed()
}

// fencedScope is the scope an armed fence applies to a read given scope. A
// read given no scope is fenced to the account its context names, every row
// of it (the caller asked for no per-member rule); it stays the system's,
// unfenced, when the context names no account. It returns nil when the read
// is not fenced.
func (r *ResourceRepository) fencedScope(
	ctx context.Context, scope *repositories.VisibilityScope,
) *repositories.VisibilityScope {
	if !r.fenceArmed() {
		return nil
	}
	if scope != nil {
		return scope
	}
	caller := r.readFence.ScopeFromContext(ctx)
	if caller == nil {
		return nil
	}
	return &repositories.VisibilityScope{AgentID: caller.AgentID, AccountID: caller.AccountID, AccountWide: true}
}

// noActiveAccount refuses a fenced scope of an agent that acts in no account
// (finding wm-2592fr). Its reads would see the instance's records alone, and
// an empty answer would not say why, so the read answers
// repositories.ErrNoActiveAccount. It is nil for every other scope, including
// system work, which always names its account.
func noActiveAccount(fenced *repositories.VisibilityScope) error {
	if fenced.AgentID != "" && fenced.AccountID == "" {
		return fmt.Errorf("read as %s: %w", fenced.AgentID, repositories.ErrNoActiveAccount)
	}
	return nil
}

// fenceAccounts are the owners a fenced scope reads: its account, and the
// instance. A scope that names no account (work that names none) reads the
// instance's records alone; an agent with none is refused (noActiveAccount).
func fenceAccounts(scope *repositories.VisibilityScope) []string {
	if scope.AccountID == "" {
		return []string{entities.InstanceAccountID}
	}
	return []string{scope.AccountID, entities.InstanceAccountID}
}

// inFence reports whether a row owned by account passes a fenced scope's
// account half.
func inFence(scope *repositories.VisibilityScope, account string) bool {
	for _, a := range fenceAccounts(scope) {
		if account == a {
			return true
		}
	}
	return false
}

// scopeRead adds the read's visibility to query, for rows of typeSlug in a
// table qualified by tablePrefix ("" for an unqualified query).
//
// Unarmed it is applyVisibilityScope, as before the fence, except that an
// AccountWide scope reads as a nil one. Armed, the read sees the rows of its
// account and of the instance; inside the account the per-member rule
// (creator, or a read grant) still applies unless the scope is AccountWide or
// an admin's, or the type is shared in the account. A row the instance owns
// passes the per-member rule: it is every account's.
func (r *ResourceRepository) scopeRead(
	ctx context.Context, query *gorm.DB, scope *repositories.VisibilityScope, typeSlug, tablePrefix string,
) *gorm.DB {
	fenced := r.fencedScope(ctx, scope)
	if fenced == nil {
		if scope != nil && scope.AccountWide {
			return query
		}
		return applyVisibilityScope(query, scope, tablePrefix)
	}
	if err := noActiveAccount(fenced); err != nil {
		_ = query.AddError(err) // the query now fails with err; AddError returns it
		return query
	}
	accountCol, creatorCol, idCol := "account_id", "created_by", "id"
	if tablePrefix != "" {
		accountCol, creatorCol, idCol = tablePrefix+"."+accountCol, tablePrefix+"."+creatorCol, tablePrefix+"."+idCol
	}
	// A row that names no account and is a person who shares the account
	// (personInFence) passes as well.
	noAccount := "(" + accountCol + " IS NULL OR " + accountCol + " = '')"
	query = query.Where(
		"("+accountCol+" IN ? OR ("+noAccount+" AND "+idCol+" IN (SELECT agent_id FROM account_members WHERE account_id = ?)))",
		fenceAccounts(fenced), fenced.AccountID,
	)
	if !memberRuleApplies(fenced) {
		return query
	}
	memberRule := "(" + accountCol + " = ? OR " + noAccount + " OR " + creatorCol + " = ? OR " + idCol +
		" IN (SELECT resource_id FROM resource_permissions WHERE agent_id = ? AND actions LIKE ?))"
	memberArgs := []any{entities.InstanceAccountID, fenced.AgentID, fenced.AgentID, `%"read"%`}
	// The sharing rule follows each row's own type: an ancestor's projection
	// keeps a subtype's rows with the subtype's type_slug, so the type the
	// read asked for does not say whether a row is shared (Copilot review
	// 6317066829). A fence that cannot state its rule whole is asked for the
	// type the read names, as before.
	rule, ok := r.readFence.(repositories.AccountSharingRule)
	if !ok {
		if r.readFence.SharedInAccount(typeSlug) {
			return query
		}
		return query.Where(memberRule, memberArgs...)
	}
	byDefault, exceptions := rule.AccountSharing()
	typeCol := "type_slug"
	if tablePrefix != "" {
		typeCol = tablePrefix + "." + typeCol
	}
	switch {
	case len(exceptions) == 0 && byDefault:
		return query
	case len(exceptions) == 0:
		return query.Where(memberRule, memberArgs...)
	case byDefault:
		return query.Where("("+typeCol+" NOT IN ? OR "+memberRule+")", append([]any{exceptions}, memberArgs...)...)
	default:
		return query.Where("("+typeCol+" IN ? OR "+memberRule+")", append([]any{exceptions}, memberArgs...)...)
	}
}

// memberRuleApplies reports whether a fenced scope reads inside its account
// by the per-member rule (creator, or a read grant) for a type not shared in
// it. Work done for the whole account and an admin read every row of it, and
// so does a scope that names no agent: the owner scope of a record written
// with no creator (the stdio server, a consolidation pass), under which its
// references' display labels resolve. The per-member rule would read it as
// an empty created_by and resolve only targets with no creator (finding
// wm-g4d5qn); unarmed, such a scope never had the per-member rule either.
func memberRuleApplies(fenced *repositories.VisibilityScope) bool {
	return !fenced.AccountWide && !fenced.IsAdmin && fenced.AgentID != ""
}

// accountRecordIDs is the subquery of the ids of the records the caller on
// ctx reads in her own account: the account fence without the instance's own
// records, with the per-member rule of each record's type. It is what an
// event-log read is fenced by (story wm-lj4hjr.4, decision 3): an event is the
// caller's when its aggregate's record is in her account, so adopted history
// counts. A record that no longer has a row (it was deleted) is the event
// log's own rule (EventLogRepository.fence, finding wm-u3jhal). scope is the
// caller's fenced scope. ok is false when the read is not fenced — the fence
// is unarmed, or the caller is the system — and the event log then reads as
// it always did. An agent acting in no account is refused.
func (r *ResourceRepository) accountRecordIDs(
	ctx context.Context,
) (sub *gorm.DB, scope *repositories.VisibilityScope, ok bool, err error) {
	if !r.fenceArmed() {
		return nil, nil, false, nil
	}
	scope = r.readFence.ScopeFromContext(ctx)
	if scope == nil {
		return nil, nil, false, nil
	}
	if err := noActiveAccount(scope); err != nil {
		return nil, nil, false, err
	}
	q := r.db.WithContext(ctx).Table("resources").Select("id")
	q = r.scopeRead(ctx, q, scope, "", "")
	return q.Where("account_id = ?", scope.AccountID), scope, true, nil
}

// recordAgrees leaves out of a fenced read of the projection table table a
// row whose nonempty account disagrees with its canonical record's (Copilot
// review 6317066829). The fence reads the row's account, and a joined listing
// returns the record's document, so a row left in one account under a record
// of another — a move that stopped half way, a row of a third account — would
// otherwise show that record to the row's account. A row that names no
// account is left to scopeRead, which admits it only as a person who shares
// the account. joined says the query already joins resources on the row's id.
// Unarmed, it changes nothing.
func (r *ResourceRepository) recordAgrees(
	ctx context.Context, query *gorm.DB, scope *repositories.VisibilityScope, table string, joined bool,
) *gorm.DB {
	if r.fencedScope(ctx, scope) == nil {
		return query
	}
	accountCol := table + ".account_id"
	noAccount := "(" + accountCol + " IS NULL OR " + accountCol + " = '')"
	if joined {
		return query.Where("(" + noAccount + " OR resources.account_id = " + accountCol + ")")
	}
	return query.Where("(" + noAccount + " OR EXISTS (SELECT 1 FROM resources WHERE resources.id = " +
		table + ".id AND resources.account_id = " + accountCol + "))")
}

// personInFence reports whether a row that names no account is a person who
// shares the fenced scope's account: a member of it, or the caller herself.
//
// People are not records of one account. A person's own row (pericarp's
// agents, which the abstract "agent" type's projection shares) names no
// account, because a person can belong to several, so the account predicate
// alone would hide every name on the instance — the uploader of a statement,
// the person who added a line. A member of the caller's account is visible to
// her; a person who shares no account with her is not, as a record of another
// account is not. A record of an account-owned type never names no account
// once the fence is armed (arming waits for that), and its id is never a
// person's, so this admits people and nothing else.
func (r *ResourceRepository) personInFence(ctx context.Context, fenced *repositories.VisibilityScope, id string) bool {
	if id == fenced.AgentID && id != "" {
		return true
	}
	if fenced.AccountID == "" {
		return false
	}
	var n int64
	if err := r.db.WithContext(ctx).Table("account_members").
		Where("account_id = ? AND agent_id = ?", fenced.AccountID, id).Count(&n).Error; err != nil {
		// Fail closed: a membership that cannot be read is not confirmed, so
		// the row answers not found. Logged so the quiet 404 has a cause.
		if r.logger != nil {
			r.logger.Error(ctx, "read fence: could not read the account's members; answering not found",
				"accountId", fenced.AccountID, "id", id, "error", err)
		}
		return false
	}
	return n > 0
}

type ResourceRepositoryResult struct {
	fx.Out
	Repository repositories.ResourceRepository
}

func ProvideResourceRepository(params struct {
	fx.In
	DB            *gorm.DB
	ProjectionMgr repositories.ProjectionManager
	Logger        entities.Logger
}) (ResourceRepositoryResult, error) {
	return ResourceRepositoryResult{
		Repository: &ResourceRepository{
			db:      params.DB,
			projMgr: params.ProjectionMgr,
			logger:  params.Logger,
		},
	}, nil
}

// writeDB returns the gorm handle a resource write must use. When a
// subscriber's batch transaction is in the context (pericarp injects it via
// HandlerContext), the write joins that transaction so it runs on the same
// connection — otherwise, under SQLite, a handler write on a pooled
// connection deadlocks against the batch's own write lock. Outside a batch
// (request-path writes) TxFromContext is nil and we fall back to the pooled
// handle. Same contract as projectionManager.writeDB.
func (r *ResourceRepository) writeDB(ctx context.Context) *gorm.DB {
	if tx := subscriptions.TxFromContext(ctx); tx != nil {
		return tx.WithContext(ctx)
	}
	return r.db.WithContext(ctx)
}

// Save persists a resource to the canonical table and all projection tables.
// Projection writes are not transactional by design: projections are eventually-consistent
// read models that can be rebuilt from the event store. A partial failure leaves the
// canonical resources table correct; projections self-heal on the next event replay.
func (r *ResourceRepository) Save(
	ctx context.Context, entity *entities.Resource,
) error {
	// Always save to the generic resources table (canonical store).
	model := models.FromResource(entity)
	if err := r.writeDB(ctx).Create(model).Error; err != nil {
		return fmt.Errorf("failed to save resource: %w", err)
	}
	// Also save to the projection table (denormalized read model) if one exists.
	if r.projMgr.HasProjectionTable(entity.TypeSlug()) {
		if err := r.saveToProjection(ctx, entity, entity.TypeSlug()); err != nil {
			return err
		}
	}
	// Dual-projection: also save to ancestor tables.
	for _, ancestorSlug := range r.projMgr.AncestorSlugs(entity.TypeSlug()) {
		if !r.projMgr.HasProjectionTable(ancestorSlug) {
			continue
		}
		if err := r.saveToProjection(ctx, entity, ancestorSlug); err != nil {
			return err
		}
	}
	return nil
}

// saveToProjection inserts a resource into the projection table identified by targetSlug.
// The targetSlug may be the entity's own type or an ancestor type for dual-projection.
// Columns extracted from data that don't exist in the target table are silently dropped.
func (r *ResourceRepository) saveToProjection(
	ctx context.Context, entity *entities.Resource, targetSlug string,
) error {
	tableName := r.projMgr.TableName(targetSlug)
	row := map[string]any{
		"id":          entity.GetID(),
		"type_slug":   entity.TypeSlug(),
		"status":      entity.Status(),
		"created_by":  entity.CreatedBy(),
		"account_id":  entity.AccountID(),
		"sequence_no": entity.GetSequenceNo(),
		"created_at":  entity.CreatedAt(),
	}
	ldCtx := r.projMgr.Context(targetSlug)
	report := ExtractFlatColumns(entity.Data(), ldCtx, row)
	// The INSERT path clears nothing, so a partly-read document costs a NULL
	// column rather than a lost value. It is still drift, so it is still said.
	r.logIncompleteExtract(ctx, targetSlug, entity.GetID(), report,
		"row inserted with those values missing")
	r.dropMissingColumns(targetSlug, row)
	r.populateDisplayColumns(ctx, targetSlug, row,
		buildLookupScope(entity.AccountID(), entity.CreatedBy()))
	if err := r.writeDB(ctx).Table(tableName).Create(row).Error; err != nil {
		return fmt.Errorf("failed to save resource to projection %s: %w", tableName, err)
	}
	return nil
}

// updateProjectionBySlug upserts a resource's projection row in the table identified by targetSlug.
// Uses INSERT with ON CONFLICT to atomically handle both existing and missing rows.
func (r *ResourceRepository) updateProjectionBySlug(
	ctx context.Context, entity *entities.Resource, targetSlug string,
) error {
	tableName := r.projMgr.TableName(targetSlug)
	row := r.projectionRow(ctx, entity, targetSlug)

	// Build column list for ON CONFLICT UPDATE, excluding immutable fields.
	immutable := map[string]bool{"id": true, "created_at": true, "created_by": true, "account_id": true}
	updateCols := make([]string, 0, len(row))
	for col := range row {
		if !immutable[col] {
			updateCols = append(updateCols, col)
		}
	}
	updates := clause.AssignmentColumns(updateCols)
	// The owner is fill-only (wm-4kdhro): an existing row with no owner takes
	// the entity's, which is how Resource.AccountAssigned reaches the
	// projection tables, and a row that has an owner keeps it. That matches
	// the event itself, which never moves a resource between accounts.
	if _, ok := row["account_id"]; ok {
		updates = append(updates, fillEmptyOwner(tableName))
	}

	err := r.writeDB(ctx).Table(tableName).
		Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoUpdates: updates,
		}).Create(row).Error
	if err != nil {
		return fmt.Errorf("failed to upsert resource in %s: %w", tableName, err)
	}
	return nil
}

// projectionRow builds the whole projection row a write of entity puts in
// targetSlug's table: the standard columns, the columns extracted from the
// data (with a cleared property nulled after a complete read), and the
// display columns of its references. Update upserts it; the owner backfill's
// fill writes it over an ownerless row.
func (r *ResourceRepository) projectionRow(
	ctx context.Context, entity *entities.Resource, targetSlug string,
) map[string]any {
	row := map[string]any{
		"id":          entity.GetID(),
		"type_slug":   entity.TypeSlug(),
		"status":      entity.Status(),
		"created_by":  entity.CreatedBy(),
		"account_id":  entity.AccountID(),
		"sequence_no": entity.GetSequenceNo(),
		"created_at":  entity.CreatedAt(),
		"updated_at":  time.Now(),
	}
	ldCtx := r.projMgr.Context(targetSlug)
	report := ExtractFlatColumns(entity.Data(), ldCtx, row)
	r.dropMissingColumns(targetSlug, row)
	// Issue #550. This path writes the entity's data WHOLESALE, so a declared
	// property missing from it was cleared by the client and must be nulled.
	// It runs BEFORE populateDisplayColumns on purpose: that helper already
	// nulls a display column whose FK key is present and nil, which is exactly
	// the input this produces for a cleared reference.
	//
	// The clear is conditional on a COMPLETE read, and that condition is the
	// whole safety of it. A column is missing from the row for one of two
	// reasons — the client dropped the property, or this extraction could not
	// read it — and only the first is a clear. Acting on the second nulls a
	// reference the document still carries, which is mass data loss the moment
	// an operator runs `worker reproject` over a type whose @context drifted.
	// An incomplete read therefore leaves the row exactly as stale as it was
	// before this issue: the old defect, not a new one.
	if report.Complete() {
		r.nullClearedColumns(targetSlug, row)
	} else {
		r.logIncompleteExtract(ctx, targetSlug, entity.GetID(), report,
			"stale columns kept rather than cleared")
	}
	r.populateDisplayColumns(ctx, targetSlug, row,
		buildLookupScope(entity.AccountID(), entity.CreatedBy()))
	return row
}

// fillEmptyOwner is the ON CONFLICT assignment that writes the incoming
// account_id only over an empty or NULL one. The existing row is named by its
// table and the incoming one by EXCLUDED, which SQLite and PostgreSQL both
// accept in an upsert.
func fillEmptyOwner(tableName string) clause.Assignment {
	current := clause.Column{Table: tableName, Name: "account_id"}
	incoming := clause.Column{Table: "excluded", Name: "account_id"}
	return clause.Assignment{
		Column: clause.Column{Name: "account_id"},
		Value: gorm.Expr("CASE WHEN ? IS NULL OR ? = '' THEN ? ELSE ? END",
			current, current, incoming, current),
	}
}

// nullClearedColumns adds an explicit nil for every declared property the
// document no longer carries, so the upsert clears the stored value instead of
// leaving the column out of its UPDATE list.
//
// It belongs ONLY to the wholesale write path. updateDataInProjection is a
// partial patch whose caller supplies just the fields it means to change, so
// absence there means "unchanged"; calling this from the shared
// ExtractFlatColumns + dropMissingColumns sequence would turn every patch into
// a wipe of everything it omitted.
//
// Only DECLARED columns are nulled. The derived `<fk>_display` siblings are
// absent from every write by construction, so nulling whatever is missing
// would erase the label of a reference the update never touched.
//
// Dual-projection is safe without an extra guard: the declared set is the
// TARGET table's own, so an ancestor that declares fewer properties than its
// concrete child nulls only the columns it actually has.
//
// PRECONDITION: the extraction that built row read the WHOLE document —
// ExtractReport.Complete. Absence is evidence of a clear only then. Call this
// after a partial read and it erases values the document still states; the
// caller enforces the precondition, not this function.
func (r *ResourceRepository) nullClearedColumns(targetSlug string, row map[string]any) {
	for _, col := range r.projMgr.DeclaredColumns(targetSlug) {
		if _, present := row[col]; !present {
			row[col] = nil
		}
	}
}

// logIncompleteExtract surfaces a document the projection could read only in
// part, naming the keys it could not read so a drifted @context is findable
// instead of silent (Article XI). It is a no-op for a complete read.
//
// consequence says what this particular write path did about it, because the
// answer differs per path and the operator needs the one that applies.
func (r *ResourceRepository) logIncompleteExtract(
	ctx context.Context, targetSlug, id string, report ExtractReport, consequence string,
) {
	if report.Complete() {
		return
	}
	r.logger.Warn(ctx, "projection read the resource data only in part; "+consequence,
		"targetSlug", targetSlug, "id", id,
		"readError", report.ReadError, "unreadableEdgeKeys", report.UnreadableEdges)
}

// dropMissingColumns removes keys from row that don't exist as columns in the target table.
// Uses the column set cached in ProjectionManager for fast lookup without DB queries.
func (r *ResourceRepository) dropMissingColumns(targetSlug string, row map[string]any) {
	for col := range row {
		if standardColumnNames[col] {
			continue
		}
		if !r.projMgr.HasColumn(targetSlug, col) {
			delete(row, col)
		}
	}
}

// firstReferenceID returns the single ID a FK column holds, or the first of the
// list when the column holds a JSON array (issue #513). A value that is not an
// array is returned unchanged, so a scalar reference takes the same path it
// always did.
//
// The first entry is used rather than a joined string because the display
// column is a VARCHAR(512) read by clients as one label; concatenating an
// unbounded list would truncate unpredictably.
func firstReferenceID(fkVal string) string {
	if !strings.HasPrefix(strings.TrimSpace(fkVal), "[") {
		return fkVal
	}
	var ids []string
	if err := json.Unmarshal([]byte(fkVal), &ids); err != nil {
		return fkVal
	}
	for _, id := range ids {
		if id != "" {
			return id
		}
	}
	return ""
}

// populateDisplayColumns looks up display values for every outgoing reference
// on the target type and injects them into the row before INSERT/UPDATE. Called
// from all three projection write paths (saveToProjection, updateProjectionBySlug,
// updateDataInProjection) so that reference columns like `course_id_display` are
// populated at write time instead of relying on async propagation alone.
//
// For each ForwardReference registered for targetSlug the helper skips when:
//   - the destination display column doesn't exist on this projection table
//     (dual-projection ancestors may lack the column);
//   - the row doesn't carry the FK key at all (partial UpdateData patch);
//   - the caller has already supplied a non-empty display value.
//
// When the FK is explicitly nil or empty string, OR present but unresolvable
// (target row missing, out-of-scope, lookup error), the display column is
// explicitly set to nil so UPDATE statements clear any prior database value.
// Without this, an FK rebound to a non-existent or out-of-scope target would
// keep the old `<fk>_display` row in the database — a ghost name in the UI.
//
// **Visibility scope.** The caller passes an explicit *VisibilityScope so this
// helper can enforce the same access boundary the rest of the stack uses (see
// applyVisibilityScope and checkInstanceAccess):
//   - the row's account_id must match the target's account_id when both sides
//     are account-scoped (multi-tenant isolation);
//   - the writer (scope.AgentID) must be the target's creator OR have an
//     explicit "read" grant in resource_permissions.
//
// Passing scope explicitly (rather than reading it from the row map) is
// important because partial-update paths like updateDataInProjection don't
// carry account_id/created_by in the row map — those callers load the scope
// from the canonical row. A nil scope means "system context" — the lookup
// runs unscoped, matching checkInstanceAccess's nil-auth fail-open path.
// Note: the admin/owner role bypass is NOT enforced here (it requires the
// account membership repository, which the gorm layer can't import). Admins
// who write rows referencing other users' private resources within the same
// account will see a NULL display until the triple-propagation path fills it.
//
// **Error policy.** Display columns are denormalized read optimizations, not
// correctness invariants — a NULL display is a valid state (the frontend
// falls back to rendering the raw FK). To honor Save's eventually-consistent
// projection contract (see Save's doc), this helper *logs and tolerates*
// errors from the underlying lookup rather than aborting the write: a
// transient DB hiccup on a reference lookup must not strand the canonical
// resources row by failing the projection insert. The display will be
// re-populated on the next write or via the triple-handler propagation path
// when the parent resource changes. The helper itself never returns an error.
func (r *ResourceRepository) populateDisplayColumns(
	ctx context.Context, targetSlug string, row map[string]any,
	scope *repositories.VisibilityScope,
) {
	forwardRefs := r.projMgr.ForwardReferences(targetSlug)
	if len(forwardRefs) == 0 {
		return
	}
	for _, ref := range forwardRefs {
		// Dual-projection ancestor may not have a display column for every
		// forward ref declared on the concrete type; skip silently.
		if !r.projMgr.HasColumn(targetSlug, ref.DisplayColumn) {
			continue
		}
		rawFK, hasFK := row[ref.FKColumn]
		if !hasFK {
			continue
		}
		// Explicit FK clear — null the sibling display column atomically so a
		// stale value from an earlier write doesn't survive.
		if rawFK == nil {
			row[ref.DisplayColumn] = nil
			continue
		}
		fkVal, ok := rawFK.(string)
		if !ok {
			// Schema drift or upstream bug: FK column should always be string.
			// Log so the situation is visible without failing the write.
			r.logger.Warn(ctx, "display lookup: non-string FK value, skipping",
				"targetSlug", targetSlug, "fkColumn", ref.FKColumn,
				"valueType", fmt.Sprintf("%T", rawFK))
			continue
		}
		if fkVal == "" {
			row[ref.DisplayColumn] = nil
			continue
		}
		// A list reference stores its targets as a JSON array in the same
		// column (issue #513). The display column is a single VARCHAR, so it
		// carries the FIRST target — looking the raw array up as an ID would
		// find nothing and persist a NULL display over a populated reference.
		fkVal = firstReferenceID(fkVal)
		if fkVal == "" {
			row[ref.DisplayColumn] = nil
			continue
		}
		// Respect a display value already present on the row (e.g. a behavior
		// that provided it explicitly).
		if existing, ok := row[ref.DisplayColumn].(string); ok && existing != "" {
			continue
		}

		display, found, err := r.lookupDisplayValue(ctx, ref, fkVal, scope)
		if err != nil {
			// Log loudly but do not abort the write — persist the display as
			// NULL and let the UI fall back to the raw FK. A subsequent write
			// or triple-propagation event will re-populate it.
			r.logger.Error(ctx, "display lookup failed; persisting row with NULL display",
				"targetSlug", targetSlug, "fkColumn", ref.FKColumn,
				"targetType", ref.TargetTypeSlug, "fkValue", fkVal, "error", err)
			row[ref.DisplayColumn] = nil
			continue
		}
		if found {
			row[ref.DisplayColumn] = display
		} else {
			// FK is present but unresolved (missing target row, cross-account,
			// or missing display property). Clear any previously persisted
			// display value so an UPDATE doesn't leave a stale ghost name.
			row[ref.DisplayColumn] = nil
		}
	}
}

// buildLookupScope packages the row's account/agent identity into a
// VisibilityScope for display lookups. Returns nil when both fields are
// empty, signaling "system context" — the same fail-open convention
// checkInstanceAccess uses for nil auth.
func buildLookupScope(accountID, createdBy string) *repositories.VisibilityScope {
	if accountID == "" && createdBy == "" {
		return nil
	}
	return &repositories.VisibilityScope{
		AgentID:   createdBy,
		AccountID: accountID,
		IsAdmin:   false,
	}
}

// loadRowOwnerScope returns the visibility scope for an existing canonical
// resources row. Used by partial-update paths (updateDataInProjection) where
// the row map doesn't carry account_id/created_by — we have to fetch the
// owner from the canonical store before invoking populateDisplayColumns,
// otherwise the lookup would run unscoped and reintroduce the data leak.
//
// Lightweight by design: SELECTs only the two ownership columns from the
// resources table.
//
// Error semantics (fail closed):
//   - Row missing (gorm.ErrRecordNotFound) → returns (nil, nil). The partial
//     update is going to UPDATE 0 rows anyway, so display population is moot
//     and the caller can proceed harmlessly with a nil scope.
//   - Any other error (driver, schema, context cancellation) → returns
//     (nil, err). The caller MUST propagate the error and abort the write.
//     Falling open here would let a transient DB error silently turn the
//     scoped lookup into an unscoped one and reintroduce the cross-agent
//     display leak we just fixed.
func (r *ResourceRepository) loadRowOwnerScope(
	ctx context.Context, id string,
) (*repositories.VisibilityScope, error) {
	var owner struct {
		AccountID string
		CreatedBy string
	}
	err := r.db.WithContext(ctx).
		Table("resources").
		Select("account_id", "created_by").
		Where("id = ?", id).
		Take(&owner).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("load row owner scope for %s: %w", id, err)
	}
	return buildLookupScope(owner.AccountID, owner.CreatedBy), nil
}

// lookupDisplayValue resolves a single forward-reference display value.
//
// Returns (value, true, nil) on success. Returns ("", false, nil) for a
// legitimate not-found (target row missing, or out of the writer's visibility
// scope). Returns ("", false, err) for real infrastructure or decode failures
// — those must never be silently dropped.
//
// scope, when non-nil, restricts lookups to the writer's account AND the
// per-agent visibility set (creator + explicit "read" grants in
// resource_permissions). A nil scope means "system context" — the lookup
// runs unscoped, matching checkInstanceAccess's nil-auth fail-open path.
//
// Resolution order:
//  1. Projection table of the target type (single indexed lookup).
//  2. Canonical resources table via FindByID + JSON-LD @graph extraction.
//     Covers event-replay ordering and any case where the referenced projection
//     row hasn't been written yet.
//
// The JSON-LD extraction is duplicated from application.ExtractEntityNode
// because importing application from this package would create a cycle.
// TODO: hoist ExtractEntityNode into a shared pkg to remove the duplication.
func (r *ResourceRepository) lookupDisplayValue(
	ctx context.Context, ref repositories.ForwardReference, fkVal string,
	scope *repositories.VisibilityScope,
) (string, bool, error) {
	if v, found, err := r.lookupDisplayFromProjection(ctx, ref, fkVal, scope); err != nil || found {
		return v, found, err
	}
	return r.lookupDisplayFromCanonical(ctx, ref, fkVal, scope)
}

// lookupDisplayFromProjection reads the display property from the referenced
// type's projection table. Returns (_, false, nil) when the row is simply
// missing so the caller can fall back to the canonical path; all other errors
// are propagated.
//
// When scope is non-nil, the query enforces:
//   - account_id match (when the target table has an account_id column); a
//     row owned by entities.InstanceAccountID matches every account;
//   - applyVisibilityScope: created_by match OR an explicit "read" grant in
//     resource_permissions for the writing agent.
//
// Both filters are AND-composed so cross-account references and within-account
// private references both resolve to a miss (the display column stays NULL,
// the UI falls back to the raw FK).
//
// Note on Scan semantics: GORM v2's .Scan() does NOT return ErrRecordNotFound
// for zero-row results (only First/Take/Last do). A missing row appears here
// as (err==nil, value==nil), handled by the default case. Genuine driver
// errors arrive via the err != nil branch and are propagated.
func (r *ResourceRepository) lookupDisplayFromProjection(
	ctx context.Context, ref repositories.ForwardReference, fkVal string,
	scope *repositories.VisibilityScope,
) (string, bool, error) {
	if !r.projMgr.HasProjectionTable(ref.TargetTypeSlug) {
		return "", false, nil
	}
	displayCol := utils.CamelToSnake(ref.DisplayProperty)
	if !r.projMgr.HasColumn(ref.TargetTypeSlug, displayCol) {
		return "", false, nil
	}
	tableName := r.projMgr.TableName(ref.TargetTypeSlug)
	// A genuine resource projection always carries the standard account_id
	// column. If the physical table doesn't, this type's projection-table name
	// collides with a non-resource system table (e.g. the abstract `agent` type
	// projects to `agents`, which is weos's auth identity table) or the
	// projection never materialized — there are no resource rows to resolve, and
	// the scoped query below would reference columns the physical table lacks
	// (the "no such column: account_id" failure). Treat it as a clean miss so
	// the caller falls back to the canonical path and persists a NULL display,
	// rather than logging a write-path error on every such reference.
	if !columnExists(ctx, r.db, r.logger, tableName, "account_id") {
		return "", false, nil
	}
	query := r.db.WithContext(ctx).Table(tableName).
		Select(displayCol).
		Where("id = ?", fkVal)
	if scope != nil {
		// Account isolation when both sides are account-scoped. A record the
		// instance owns (a preset's fixture, an instance-scoped type) is the
		// reference data of every account, so it passes the account half.
		switch {
		case r.fenceArmed():
			// The read fence draws the boundary a listing of the target draws.
			query = r.scopeRead(ctx, query, scope, ref.TargetTypeSlug, "")
			query = r.recordAgrees(ctx, query, scope, tableName, false)
		default:
			if scope.AccountID != "" && r.projMgr.HasColumn(ref.TargetTypeSlug, "account_id") {
				query = query.Where("account_id IN ?", []string{scope.AccountID, entities.InstanceAccountID})
			}
			// Per-agent visibility: created_by match OR explicit read grant. This
			// is the same helper applyVisibilityScope uses for list/get queries,
			// so display lookups follow the same access boundary.
			if scope.AgentID != "" {
				query = applyVisibilityScope(query, scope, "")
			}
		}
	}
	var value *string
	if err := query.Scan(&value).Error; err != nil {
		return "", false, fmt.Errorf("projection lookup %s.%s: %w", tableName, displayCol, err)
	}
	if value != nil && *value != "" {
		return *value, true, nil
	}
	return "", false, nil
}

// lookupDisplayFromCanonical loads the referenced entity's canonical JSON-LD
// and extracts the display property. A missing row is a legitimate miss
// (returns false, nil); unmarshal failures indicate corrupt data and are
// propagated so the caller can surface them.
//
// When scope is non-nil, the canonical entity is post-checked against the
// same boundary the projection path enforces:
//   - account_id must match (when both sides have one);
//   - the writing agent must be the entity's creator or hold an explicit
//     "read" grant on it in resource_permissions — the same two halves
//     applyVisibilityScope gives the projection lookup. The grant query runs
//     only when the creator does not match. It used to be skipped as too rare
//     to pay for, but a reproject after an account adoption reaches this path
//     for every reference whose projection row has already moved, and a
//     label shared by a grant was then written NULL (Copilot 4580547776).
//
// Resources with no account_id and no created_by (legacy/system data) are
// allowed through, matching the pre-migration backward-compat path in
// checkInstanceAccess.
//
// loadCanonical's contract: returns (entity, nil) on success or (nil, err) on
// any failure. It never returns (nil, nil), so a non-error return guarantees
// entity is non-nil.
func (r *ResourceRepository) lookupDisplayFromCanonical(
	ctx context.Context, ref repositories.ForwardReference, fkVal string,
	scope *repositories.VisibilityScope,
) (string, bool, error) {
	// The record is loaded as the system loads it, and judged below against
	// the writer's scope alone: the caller's context is the writer's, and a
	// writer the fence would refuse (one that acts in no account, whose write
	// ACCOUNT_MODE=single stored under the instance's one account) would
	// otherwise fail the lookup though the row's owner can read the target
	// (Copilot review 6318509329).
	entity, err := r.loadCanonical(ctx, fkVal)
	if err != nil {
		if errors.Is(err, repositories.ErrNotFound) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("canonical lookup for %s: %w", fkVal, err)
	}
	// Type-slug guard: a malformed or stale FK could point at a row of a
	// different type (e.g. courseId="urn:product:xyz"). The projection-path
	// lookup is implicitly type-safe — it queries the target type's table —
	// but the canonical resources table holds every type, so we have to
	// reject the mismatch explicitly. Otherwise we'd extract the wrong
	// entity's display property and persist it under the wrong column.
	if entity.TypeSlug() != ref.TargetTypeSlug {
		return "", false, nil
	}
	visible, err := r.canonicalLookupVisible(ctx, entity, scope)
	if err != nil {
		return "", false, err
	}
	if !visible {
		return "", false, nil
	}
	var doc map[string]any
	if err := json.Unmarshal(entity.Data(), &doc); err != nil {
		return "", false, fmt.Errorf("parse JSON-LD for %s: %w", fkVal, err)
	}
	node := doc
	if graphArr, ok := doc["@graph"].([]any); ok && len(graphArr) > 0 {
		if first, ok := graphArr[0].(map[string]any); ok {
			node = first
		}
	}
	if v, ok := node[ref.DisplayProperty]; ok {
		if s, ok := v.(string); ok && s != "" {
			return s, true, nil
		}
	}
	return "", false, nil
}

// canonicalLookupVisible reports whether the writer (described by scope) can
// read the referenced entity: account match AND (created_by match OR an
// explicit "read" grant), the boundary applyVisibilityScope draws for the
// projection lookup. A record owned by entities.InstanceAccountID matches
// every account. Legacy resources with no creator are allowed through. A
// nil scope (system context) always passes. A failed grant query is an
// error, never a pass.
func (r *ResourceRepository) canonicalLookupVisible(
	ctx context.Context, entity *entities.Resource, scope *repositories.VisibilityScope,
) (bool, error) {
	if scope == nil {
		return true, nil
	}
	// Armed, the boundary is the one scopeRead draws for the projection
	// lookup (Copilot review 6317066829): the account and the instance; inside
	// the account the per-member rule only where it applies and the type is
	// not shared there; a record that names no account only as a person who
	// shares the account.
	if fenced := r.fencedScope(ctx, scope); fenced != nil {
		owner := entity.AccountID()
		if !inFence(fenced, owner) && (owner != "" || !r.personInFence(ctx, fenced, entity.GetID())) {
			return false, nil
		}
		if owner == "" || owner == entities.InstanceAccountID || !memberRuleApplies(fenced) ||
			r.readFence.SharedInAccount(entity.TypeSlug()) || entity.CreatedBy() == fenced.AgentID {
			return true, nil
		}
		return r.holdsReadGrant(ctx, entity.GetID(), fenced.AgentID)
	}
	// A record the instance owns is the reference data of every account.
	if scope.AccountID != "" && entity.AccountID() != "" &&
		entity.AccountID() != entities.InstanceAccountID && entity.AccountID() != scope.AccountID {
		return false, nil
	}
	// Pre-migration / system rows with no creator are visible (matching
	// checkInstanceAccess's backward-compat clause).
	if entity.CreatedBy() == "" {
		return true, nil
	}
	if scope.AgentID == "" {
		return false, nil
	}
	if entity.CreatedBy() == scope.AgentID {
		return true, nil
	}
	return r.holdsReadGrant(ctx, entity.GetID(), scope.AgentID)
}

// holdsReadGrant reports whether agent holds a read grant on the resource id.
// A failed query is an error, never a pass.
func (r *ResourceRepository) holdsReadGrant(ctx context.Context, id, agent string) (bool, error) {
	var grants int64
	if err := r.db.WithContext(ctx).Table("resource_permissions").
		Where("resource_id = ? AND agent_id = ? AND actions LIKE ?", id, agent, `%"read"%`).
		Count(&grants).Error; err != nil {
		return false, fmt.Errorf("read the grants on %s for %s: %w", id, agent, err)
	}
	return grants > 0, nil
}

func (r *ResourceRepository) FindByID(
	ctx context.Context, id string,
) (*entities.Resource, error) {
	// The read fence refuses a caller that acts in no account before the row
	// is loaded, so the refusal is the same whether the id exists or not and
	// cannot be used to probe ids (Copilot review 6317066829).
	fenced := r.fencedScope(ctx, nil)
	if fenced != nil {
		if err := noActiveAccount(fenced); err != nil {
			return nil, err
		}
	}
	entity, err := r.loadCanonical(ctx, id)
	if err != nil {
		return nil, err
	}
	// A record outside the caller's account answers as one that does not
	// exist, so its id cannot be probed.
	if fenced != nil && !inFence(fenced, entity.AccountID()) {
		return nil, fmt.Errorf("resource %q: %w", id, repositories.ErrNotFound)
	}
	return entity, nil
}

// loadCanonical reads a resource from the canonical resources table, which
// holds its JSON-LD document, with no read fence: the repository's own lookup,
// whose caller judges what it may show.
func (r *ResourceRepository) loadCanonical(ctx context.Context, id string) (*entities.Resource, error) {
	var model models.Resource
	err := r.db.WithContext(ctx).
		Where("id = ? ", id).First(&model).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("resource %q: %w", id, repositories.ErrNotFound)
		}
		return nil, fmt.Errorf("failed to find resource: %w", err)
	}
	return model.ToResource()
}

// FindAccessibleIDs returns the subset of `ids` that pass the visibility
// scope: `created_by = ?` OR explicit `read` grant in `resource_permissions`
// OR pre-migration ownerless rows (`created_by = ”`). Unlike
// `checkInstanceAccess`, the caller (ResourceService.FilterAccessibleResourceIDs)
// deliberately does NOT apply the account-admin/owner bypass here — the KG
// filter is strict-but-safe, so an admin querying the graph sees only their
// own and explicitly-shared resources. Unarmed, a nil or admin scope returns
// the input unchanged (a nil scope means a system caller). Armed, every scope
// reads inside the account fence, and so does a nil scope whose context names
// an account; only a context that names none is the system, read unfenced.
//
// Implemented as a single `WHERE id IN (...) AND <scope>` SQL round-trip so
// the knowledge-graph filter doesn't issue per-id permission checks.
func (r *ResourceRepository) FindAccessibleIDs(
	ctx context.Context, ids []string, scope *repositories.VisibilityScope,
) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if fenced := r.fencedScope(ctx, scope); fenced != nil {
		// Armed (story wm-lj4hjr.4): the graph filter reads inside the same
		// account fence as every other read, with the per-member rule of each
		// record's own type, so working memory and graph answers agree. A nil
		// scope is fenced too when the context names an account — work with no
		// person behind it, such as the stdio server started with --account
		// (finding wm-x15ai8); fencedScope leaves the true system unfenced.
		var rows []string
		q := r.scopeRead(ctx, r.db.WithContext(ctx).Table("resources").Where("id IN ?", ids), fenced, "", "")
		if err := q.Pluck("id", &rows).Error; err != nil {
			return nil, fmt.Errorf("filter accessible ids: %w", err)
		}
		return rows, nil
	}
	if scope == nil || scope.IsAdmin {
		out := make([]string, len(ids))
		copy(out, ids)
		return out, nil
	}
	var rows []string
	predicate, args := accessiblePredicate(scope)
	q := r.db.WithContext(ctx).
		Table("resources").
		Where("id IN ?", ids).
		Where(predicate, args...)
	if err := q.Pluck("id", &rows).Error; err != nil {
		return nil, fmt.Errorf("filter accessible ids: %w", err)
	}
	return rows, nil
}

// FindAllByTypeAndIDs reads the named resources of a type from the canonical
// resources table, which holds their stored documents, in one
// `WHERE id IN (...)` query under the same visibility scope a listing applies.
func (r *ResourceRepository) FindAllByTypeAndIDs(
	ctx context.Context, typeSlug string, ids []string, scope *repositories.VisibilityScope,
) ([]*entities.Resource, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	query := r.db.WithContext(ctx).Where("type_slug = ? AND id IN ?", typeSlug, ids)
	query = r.scopeRead(ctx, query, scope, typeSlug, "")
	var dbModels []models.Resource
	if err := query.Find(&dbModels).Error; err != nil {
		return nil, fmt.Errorf("failed to read resources of type %q by id: %w", typeSlug, err)
	}
	result := make([]*entities.Resource, 0, len(dbModels))
	for _, m := range dbModels {
		e, err := m.ToResource()
		if err != nil {
			return nil, err
		}
		result = append(result, e)
	}
	return result, nil
}

var _ repositories.ResourceIDFinder = (*ResourceRepository)(nil)

// FindOwnerlessByCreator lists the resources createdBy created that have no
// owning account, across every resource type: each canonical record with an
// empty owner, and each record with an owner whose projection row (its own
// type's or an ancestor's) has none, does not exist, or is owned by another
// account — see findOwnerlessProjectionRows. The
// canonical table is the one place every type's records share, so one query
// covers the first kind.
func (r *ResourceRepository) FindOwnerlessByCreator(
	ctx context.Context, createdBy string,
) ([]repositories.OwnerlessResource, error) {
	var rows []repositories.OwnerlessResource
	err := r.db.WithContext(ctx).Model(&models.Resource{}).
		Select("id", "type_slug", "created_at").
		Where("(account_id = '' OR account_id IS NULL) AND created_by = ? AND deleted_at IS NULL", createdBy).
		Order("type_slug").Order("id").
		Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("find ownerless resources created by %s: %w", createdBy, err)
	}
	gaps, err := r.findOwnerlessProjectionRows(ctx, createdBy)
	if err != nil {
		return nil, fmt.Errorf("find ownerless projection rows of resources created by %s: %w", createdBy, err)
	}
	if len(gaps) == 0 {
		return rows, nil
	}
	rows = append(rows, gaps...)
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].TypeSlug != rows[j].TypeSlug {
			return rows[i].TypeSlug < rows[j].TypeSlug
		}
		return rows[i].ID < rows[j].ID
	})
	return rows, nil
}

var _ repositories.OwnerlessResourceFinder = (*ResourceRepository)(nil)

// ProvideOwnerlessResourceFinder returns the ownerless-resource lookup over db
// alone, with no projection manager. It is for a command that only reads, such
// as the preview of `weos maintenance assign-owner` (a run without --write),
// which opens the database read-only rather than starting the application.
func ProvideOwnerlessResourceFinder(db *gorm.DB) repositories.OwnerlessResourceFinder {
	return &ResourceRepository{db: db}
}

// accessiblePredicate is the FindAccessibleIDs visibility rule as one SQL
// predicate over a table with id and created_by columns: the caller created
// the row, the row has no owner (an empty created_by), or the caller holds an
// explicit read grant on it in resource_permissions. The lexical index applies
// the same predicate to its own table, so a keyword search can never read a
// resource the graph filter would hide. Callers handle the nil/admin scope
// (no filter) before asking for the predicate.
func accessiblePredicate(scope *repositories.VisibilityScope) (string, []any) {
	return "created_by = ? OR created_by = '' OR id IN " +
			"(SELECT resource_id FROM resource_permissions WHERE agent_id = ? AND actions LIKE ?)",
		[]any{scope.AgentID, scope.AgentID, `%"read"%`}
}

// applyVisibilityScope adds ownership filtering to a query when a non-nil scope
// is provided and the caller is not an admin: the caller's own rows, the rows
// she holds a read grant on, and the rows the instance owns.
//
// A row the instance owns (account_id = InstanceAccountID: a preset's fixture,
// a record of an instance-scoped type) names no creator, so the creator rule
// alone hid it from every list though every account reads it by id (finding
// wm-f00lq0). Under ACCOUNT_MODE=off nothing is stored under the instance, so
// the arm admits nothing there and the rule reads as it always did.
func applyVisibilityScope(query *gorm.DB, scope *repositories.VisibilityScope, tablePrefix string) *gorm.DB {
	if scope == nil || scope.IsAdmin {
		return query
	}
	col, idCol, accountCol := "created_by", "id", "account_id"
	if tablePrefix != "" {
		col, idCol, accountCol = tablePrefix+"."+col, tablePrefix+"."+idCol, tablePrefix+"."+accountCol
	}
	return query.Where(
		"("+col+" = ? OR "+accountCol+" = ? OR "+idCol+
			" IN (SELECT resource_id FROM resource_permissions WHERE agent_id = ? AND actions LIKE ?))",
		scope.AgentID, entities.InstanceAccountID, scope.AgentID, `%"read"%`,
	)
}

func (r *ResourceRepository) FindAllByType(
	ctx context.Context, typeSlug string, cursor string, limit int,
	sort repositories.SortOptions, scope *repositories.VisibilityScope,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	if limit <= 0 {
		limit = 20
	}

	if r.projMgr.HasProjectionTable(typeSlug) {
		return r.findAllFromProjection(ctx, typeSlug, cursor, limit, sort, scope)
	}

	sortBy, sortOrder := normalizeSortOptions(sort)
	colName := utils.CamelToSnake(sortBy)
	if !genericSortableColumns[colName] {
		colName = "id"
	}

	query := r.db.WithContext(ctx).
		Where("type_slug = ? ", typeSlug)
	query = r.scopeRead(ctx, query, scope, typeSlug, "")
	if cursor != "" {
		cd, err := decodeCursor(cursor)
		if err == nil {
			query = applyCursorCondition(query, colName, sortOrder, cd)
		}
	}

	orderClause := fmt.Sprintf("%s %s, id %s", colName, sortOrder, sortOrder)
	if colName == "id" {
		orderClause = fmt.Sprintf("id %s", sortOrder)
	}

	var dbModels []models.Resource
	if err := query.Order(orderClause).Limit(limit + 1).Find(&dbModels).Error; err != nil {
		return repositories.PaginatedResponse[*entities.Resource]{},
			fmt.Errorf("failed to list resources: %w", err)
	}

	return buildResourcePageWithCursor(dbModels, limit, colName, sortOrder, func(m models.Resource) string {
		if colName == "id" {
			return m.ID
		}
		if colName == "created_at" {
			return m.CreatedAt.Format(time.RFC3339Nano)
		}
		return m.Status
	})
}

//nolint:dupl // raw SQL row processing differs in sort/filter logic
func (r *ResourceRepository) findAllFromProjection(
	ctx context.Context, typeSlug, cursor string, limit int,
	sort repositories.SortOptions, scope *repositories.VisibilityScope,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	tableName := r.projMgr.TableName(typeSlug)
	sortBy, sortOrder := normalizeSortOptions(sort)
	colName := r.projectionSortColumn(ctx, tableName, sortBy)

	// Join with the resources table to get the JSON-LD data (not stored in projection).
	tbl := tableName
	selectCols := fmt.Sprintf(
		"%s.id, %s.type_slug, resources.data, %s.status, %s.sequence_no, %s.created_at, "+
			"%s.created_by, %s.account_id",
		tbl, tbl, tbl, tbl, tbl, tbl, tbl)
	if !standardColumnNames[colName] && colName != "id" {
		selectCols += fmt.Sprintf(", %s.%s", tbl, colName)
	}

	qualifiedCol := tbl + "." + colName
	query := r.db.WithContext(ctx).Table(tableName).
		Select(selectCols).
		Joins(fmt.Sprintf("JOIN resources ON %s.id = resources.id", tbl))
	query = r.scopeRead(ctx, query, scope, typeSlug, tbl)
	query = r.recordAgrees(ctx, query, scope, tbl, true)
	if cursor != "" {
		cd, err := decodeCursor(cursor)
		if err == nil {
			query = applyCursorCondition(query, qualifiedCol, sortOrder, cd)
		}
	}

	orderClause := fmt.Sprintf("%s %s, %s.id %s", qualifiedCol, sortOrder, tbl, sortOrder)
	if colName == "id" {
		orderClause = fmt.Sprintf("%s.id %s", tbl, sortOrder)
	}

	var rows []map[string]any
	if err := query.Order(orderClause).Limit(limit + 1).Find(&rows).Error; err != nil {
		return repositories.PaginatedResponse[*entities.Resource]{},
			fmt.Errorf("failed to list resources from %s: %w", tableName, err)
	}

	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}

	result := make([]*entities.Resource, 0, len(rows))
	var nextCursor string
	for _, row := range rows {
		id := fmt.Sprint(row["id"])
		e := &entities.Resource{}
		if err := e.Restore(
			id,
			fmt.Sprint(row["type_slug"]),
			fmt.Sprint(row["status"]),
			json.RawMessage(fmt.Sprint(row["data"])),
			toString(row["created_by"]), toString(row["account_id"]),
			parseTime(row["created_at"]),
			toInt(row["sequence_no"]),
		); err != nil {
			return repositories.PaginatedResponse[*entities.Resource]{}, err
		}
		result = append(result, e)

		// Build cursor from the sort column value.
		sortVal := row[colName]
		if sortVal == nil {
			sortVal = row["id"]
		}
		nextCursor = encodeCursor(fmt.Sprint(sortVal), id)
	}
	if !hasMore {
		nextCursor = ""
	}

	return repositories.PaginatedResponse[*entities.Resource]{
		Data:    result,
		Cursor:  nextCursor,
		Limit:   limit,
		HasMore: hasMore,
	}, nil
}

func applyCursorCondition(query *gorm.DB, colName, sortOrder string, cd cursorData) *gorm.DB {
	// colName may be table-qualified (e.g. "products.id") when used in JOIN queries.
	// Derive idCol from colName to maintain consistent qualification.
	idCol := "id"
	if i := strings.LastIndex(colName, "."); i >= 0 {
		idCol = colName[:i+1] + "id"
	}
	if colName == "id" || strings.HasSuffix(colName, ".id") {
		if sortOrder == "desc" {
			return query.Where(idCol+" < ?", cd.ID)
		}
		return query.Where(idCol+" > ?", cd.ID)
	}
	if sortOrder == "desc" {
		return query.Where(
			fmt.Sprintf("(%s < ?) OR (%s = ? AND %s < ?)", colName, colName, idCol),
			cd.Value, cd.Value, cd.ID,
		)
	}
	return query.Where(
		fmt.Sprintf("(%s > ?) OR (%s = ? AND %s > ?)", colName, colName, idCol),
		cd.Value, cd.Value, cd.ID,
	)
}

func buildResourcePageWithCursor(
	dbModels []models.Resource, limit int, colName, sortOrder string,
	sortValFn func(models.Resource) string,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	hasMore := len(dbModels) > limit
	if hasMore {
		dbModels = dbModels[:limit]
	}

	result := make([]*entities.Resource, 0, len(dbModels))
	var nextCursor string
	for _, m := range dbModels {
		e, err := m.ToResource()
		if err != nil {
			return repositories.PaginatedResponse[*entities.Resource]{}, err
		}
		result = append(result, e)
		nextCursor = encodeCursor(sortValFn(m), m.ID)
	}

	if !hasMore {
		nextCursor = ""
	}

	return repositories.PaginatedResponse[*entities.Resource]{
		Data:    result,
		Cursor:  nextCursor,
		Limit:   limit,
		HasMore: hasMore,
	}, nil
}

func toString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func parseTime(v any) time.Time {
	switch t := v.(type) {
	case time.Time:
		return t
	case string:
		parsed, err := time.Parse(time.RFC3339Nano, t)
		if err != nil {
			return time.Time{}
		}
		return parsed
	default:
		return time.Time{}
	}
}

func toInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

func (r *ResourceRepository) FindAllByTypeAndField(
	ctx context.Context, typeSlug, fieldName, fieldValue string,
) ([]*entities.Resource, error) {
	if r.projMgr.HasProjectionTable(typeSlug) {
		return r.findAllByFieldFromProjection(ctx, typeSlug, fieldName, fieldValue)
	}
	return r.findAllByFieldFromGeneric(ctx, typeSlug, fieldName, fieldValue)
}

func (r *ResourceRepository) findAllByFieldFromProjection(
	ctx context.Context, typeSlug, fieldName, fieldValue string,
) ([]*entities.Resource, error) {
	tableName := r.projMgr.TableName(typeSlug)
	colName := utils.CamelToSnake(fieldName)
	if colName != "id" && !standardColumnNames[colName] {
		if !columnExists(ctx, r.db, r.logger, tableName, colName) {
			return nil, fmt.Errorf("invalid field: %s", fieldName)
		}
	}
	tbl := tableName

	var rows []struct {
		ID         string
		TypeSlug   string
		Data       string
		Status     string
		CreatedBy  string
		AccountID  string
		SequenceNo int
		CreatedAt  time.Time
	}
	query := r.db.WithContext(ctx).Table(tableName).
		Select(fmt.Sprintf("%s.id, %s.type_slug, resources.data, %s.status, resources.created_by, resources.account_id, %s.sequence_no, %s.created_at",
			tbl, tbl, tbl, tbl, tbl)).
		Joins(fmt.Sprintf("JOIN resources ON %s.id = resources.id", tbl)).
		Where(tbl+"."+colName+" = ? ", fieldValue)
	// Unscoped by its contract, so fenced only by the account the context
	// names, and only once the fence is armed.
	if r.fenceArmed() {
		query = r.scopeRead(ctx, query, nil, typeSlug, tbl)
		query = r.recordAgrees(ctx, query, nil, tbl, true)
	}
	err := query.Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("failed to query %s by %s: %w", tableName, colName, err)
	}

	result := make([]*entities.Resource, 0, len(rows))
	for _, row := range rows {
		e := &entities.Resource{}
		if err := e.Restore(
			row.ID, row.TypeSlug, row.Status,
			json.RawMessage(row.Data),
			row.CreatedBy, row.AccountID,
			row.CreatedAt, row.SequenceNo,
		); err != nil {
			return nil, err
		}
		result = append(result, e)
	}
	return result, nil
}

func (r *ResourceRepository) findAllByFieldFromGeneric(
	ctx context.Context, typeSlug, fieldName, fieldValue string,
) ([]*entities.Resource, error) {
	var dbModels []models.Resource
	query := r.db.WithContext(ctx).
		Where("type_slug = ? ", typeSlug).
		Where("json_extract(data, ?) = ?", "$."+fieldName, fieldValue)
	if r.fenceArmed() {
		query = r.scopeRead(ctx, query, nil, typeSlug, "")
	}
	err := query.Find(&dbModels).Error
	if err != nil {
		return nil, fmt.Errorf("failed to query resources by %s: %w", fieldName, err)
	}

	result := make([]*entities.Resource, 0, len(dbModels))
	for _, m := range dbModels {
		e, err := m.ToResource()
		if err != nil {
			return nil, err
		}
		result = append(result, e)
	}
	return result, nil
}

// referenceFilterClause builds the WHERE fragment for one filter.
//
// An `eq` on a REFERENCE column also matches a JSON array containing the
// value, because a list-valued reference is stored that way (issue #513).
// Without it the admin's own reference filter returns nothing for a row that
// visibly shows the value — the column holds `["urn:a"]` and the filter asks
// for `urn:a`.
//
// The containment arms are inert on a scalar reference column, which never
// contains a bracket, so no schema lookup is needed to tell the two apart.
// Only `eq` is expanded: negation over a list has no single obvious meaning
// (does `ne` exclude a row that references the value alongside others?), so it
// keeps its exact-match behavior rather than guessing.
//
// Caveat worth knowing: SQLite's LIKE is case-insensitive for ASCII while `=`
// is not, so two IDs differing only in case could cross-match here. Resource
// IDs are KSUIDs, where that is possible but vanishingly unlikely, and the
// failure mode is an extra row in a filtered list rather than lost data.
func (r *ResourceRepository) referenceFilterClause(
	typeSlug, qualifier, column, sqlOp string, value any,
) (string, []any) {
	col := qualifier + column
	if sqlOp != "=" {
		return col + " " + sqlOp + " ?", []any{value}
	}
	str, ok := value.(string)
	if !ok || !r.isReferenceColumn(typeSlug, column) {
		return col + " " + sqlOp + " ?", []any{value}
	}
	// `["v"…` catches the first element (and a single-element list); `…,"v"…`
	// catches every later one.
	quoted := escapeLikeLiteral(`"` + str + `"`)
	return "(" + col + " = ? OR " + col + " LIKE ? ESCAPE '\\' OR " + col + " LIKE ? ESCAPE '\\')",
		[]any{value, "[" + quoted + "%", "%," + quoted + "%"}
}

// isReferenceColumn reports whether a column holds resource references, which
// is what makes a JSON-array value possible in it.
func (r *ResourceRepository) isReferenceColumn(typeSlug, column string) bool {
	for _, ref := range r.projMgr.ForwardReferences(typeSlug) {
		if ref.FKColumn == column {
			return true
		}
	}
	return false
}

// escapeLikeLiteral neutralizes LIKE wildcards so a value containing `%` or `_`
// matches literally.
func escapeLikeLiteral(s string) string {
	replacer := strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`)
	return replacer.Replace(s)
}

// documentFilterClause compares a property read out of a stored JSON-LD
// document, for a FilterCondition marked DocumentProperty. The property sits on
// the entity node — the first node of an @graph — or, in a legacy flat record,
// at the top level; COALESCE takes whichever the document has. dataExpr is a
// SQL expression yielding the document text. Every path element is a bound
// parameter, so the property name never reaches the SQL text.
//
// The value is compared in the JSON type the condition names, and only with a
// stored value of that type. A document keeps a number or a boolean as one, so
// a text comparison never matches it ("3" is not 3), and an ordering across
// types would answer by type rank instead of by value. PostgreSQL compares
// jsonb with jsonb, so no stored value is ever cast and none can fail a cast.
//
// ne is the negation of eq. It matches a resource with no value for the
// property only when the condition sets NeIncludesMissing.
func documentFilterClause(dialect, dataExpr string, f repositories.FilterCondition) (string, []any) {
	sqlOp := operatorMap[f.Operator]
	var valueSQL, typeSQL, presentSQL, placeholder string
	var pathArgs []any
	var typeNames []string
	var arg any
	if dialect == "postgres" {
		doc := dataExpr + "::jsonb"
		valueSQL = "COALESCE(jsonb_extract_path(" + doc + ", ?, ?, ?), jsonb_extract_path(" + doc + ", ?))"
		pathArgs = []any{"@graph", "0", f.Field, f.Field}
		typeSQL = "jsonb_typeof(" + valueSQL + ")"
		// jsonb_extract_path yields a JSON null rather than SQL NULL for an
		// explicit null, so presence is read from the type.
		presentSQL = "COALESCE(" + typeSQL + ", 'null') <> 'null'"
		placeholder = "CAST(? AS jsonb)"
		typeNames, arg = postgresFilterValue(f)
	} else {
		quoted := strconv.Quote(f.Field)
		pathArgs = []any{`$."@graph"[0].` + quoted, "$." + quoted}
		valueSQL = "COALESCE(json_extract(" + dataExpr + ", ?), json_extract(" + dataExpr + ", ?))"
		typeSQL = "COALESCE(json_type(" + dataExpr + ", ?), json_type(" + dataExpr + ", ?))"
		presentSQL = valueSQL + " IS NOT NULL"
		placeholder = "?"
		typeNames, arg = sqliteFilterValue(f)
	}

	compare := func(op string) (string, []any) {
		args := append(append(append([]any{}, pathArgs...), pathArgs...), arg)
		return "(" + typeSQL + " IN ('" + strings.Join(typeNames, "', '") + "') AND " +
			valueSQL + " " + op + " " + placeholder + ")", args
	}
	if sqlOp != "!=" {
		return compare(sqlOp)
	}
	eq, eqArgs := compare("=")
	args := append(append([]any{}, pathArgs...), eqArgs...)
	if f.NeIncludesMissing {
		return "(NOT (" + presentSQL + ") OR NOT " + eq + ")", args
	}
	return "(" + presentSQL + " AND NOT " + eq + ")", args
}

// sqliteFilterValue returns the json_type names a condition's value type
// matches, and the value bound in SQLite's terms: json_extract yields a number
// as a number and a boolean as 1 or 0.
func sqliteFilterValue(f repositories.FilterCondition) ([]string, any) {
	switch f.ValueType {
	case repositories.FilterValueNumber:
		if n, err := strconv.ParseFloat(f.Value, 64); err == nil {
			return []string{"integer", "real"}, n
		}
	case repositories.FilterValueBoolean:
		if b, err := strconv.ParseBool(f.Value); err == nil {
			if b {
				return []string{"true", "false"}, 1
			}
			return []string{"true", "false"}, 0
		}
	}
	return []string{"text"}, f.Value
}

// postgresFilterValue returns the jsonb_typeof name a condition's value type
// matches, and the value as JSON text for a jsonb comparison.
func postgresFilterValue(f repositories.FilterCondition) ([]string, any) {
	switch f.ValueType {
	case repositories.FilterValueNumber:
		if n, err := strconv.ParseFloat(f.Value, 64); err == nil {
			return []string{"number"}, strconv.FormatFloat(n, 'f', -1, 64)
		}
	case repositories.FilterValueBoolean:
		if b, err := strconv.ParseBool(f.Value); err == nil {
			return []string{"boolean"}, strconv.FormatBool(b)
		}
	}
	// Marshaling a Go string cannot fail.
	text, _ := json.Marshal(f.Value)
	return []string{"string"}, string(text)
}

var operatorMap = map[string]string{
	"eq": "=", "ne": "!=", "gt": ">", "gte": ">=", "lt": "<", "lte": "<=",
}

// projectionSortColumn maps a listing's sortBy to the projection column to
// ORDER BY. "data" is in standardColumnNames but lives in the resources table,
// so it sorts by id; so does a field with no column in the projection table,
// and that fallback is logged at Warn, naming the table and column, because
// the listing then comes back in an order the caller did not ask for.
func (r *ResourceRepository) projectionSortColumn(ctx context.Context, tableName, sortBy string) string {
	colName := utils.CamelToSnake(sortBy)
	if colName == "data" {
		return "id"
	}
	if colName == "id" || standardColumnNames[colName] {
		return colName
	}
	if !columnExists(ctx, r.db, r.logger, tableName, colName) {
		r.logger.Warn(ctx, "projection sort falls back to id: the table has no column for the field",
			"table", tableName, "column", colName, "sortBy", sortBy)
		return "id"
	}
	return colName
}

// projectionFilterClause builds the WHERE fragment for one condition on a
// projection listing. qualifier prefixes a projection column ("" or
// "<table>."), and dataExpr yields the stored document for a DocumentProperty
// condition. ok is false when the condition cannot be applied — an unknown
// operator, or a field with no projection column — and the caller skips it,
// which is what the REST listing has always done.
func (r *ResourceRepository) projectionFilterClause(
	ctx context.Context, typeSlug, tableName, qualifier, dataExpr string, f repositories.FilterCondition,
) (clause string, args []any, ok bool) {
	sqlOp, ok := operatorMap[f.Operator]
	if !ok {
		return "", nil, false
	}
	if f.DocumentProperty {
		clause, args = documentFilterClause(r.db.Name(), dataExpr, f)
		return clause, args, true
	}
	fc := utils.CamelToSnake(f.Field)
	if !standardColumnNames[fc] && fc != "id" && !columnExists(ctx, r.db, r.logger, tableName, fc) {
		// The listing comes back unfiltered on this condition. Log it, so a
		// "the filter returns everything" report leads straight to the
		// missing projection column.
		r.logger.Warn(ctx, "projection filter dropped: the table has no column for the field",
			"table", tableName, "column", fc, "field", f.Field)
		return "", nil, false
	}
	clause, args = r.referenceFilterClause(typeSlug, qualifier, fc, sqlOp, f.Value)
	if sqlOp == "!=" && f.NeIncludesMissing {
		clause = "(" + qualifier + fc + " IS NULL OR " + clause + ")"
	}
	return clause, args, true
}

func (r *ResourceRepository) FindAllByTypeWithFilters(
	ctx context.Context, typeSlug string, filters []repositories.FilterCondition,
	cursor string, limit int, sort repositories.SortOptions, scope *repositories.VisibilityScope,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	if r.projMgr.HasProjectionTable(typeSlug) {
		return r.findAllFromProjectionWithFilters(ctx, typeSlug, filters, cursor, limit, sort, scope)
	}
	return r.findAllFromGenericWithFilters(ctx, typeSlug, filters, cursor, limit, sort, scope)
}

//nolint:dupl // raw SQL row processing differs in sort/filter logic
func (r *ResourceRepository) findAllFromProjectionWithFilters(
	ctx context.Context, typeSlug string, filters []repositories.FilterCondition,
	cursor string, limit int, sort repositories.SortOptions, scope *repositories.VisibilityScope,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	tableName := r.projMgr.TableName(typeSlug)
	sortBy, sortOrder := normalizeSortOptions(sort)
	colName := r.projectionSortColumn(ctx, tableName, sortBy)

	tbl := tableName
	selectCols := fmt.Sprintf(
		"%s.id, %s.type_slug, resources.data, %s.status, %s.sequence_no, %s.created_at, "+
			"%s.created_by, %s.account_id",
		tbl, tbl, tbl, tbl, tbl, tbl, tbl)
	if !standardColumnNames[colName] && colName != "id" {
		selectCols += fmt.Sprintf(", %s.%s", tbl, colName)
	}

	qualifiedCol := tbl + "." + colName
	query := r.db.WithContext(ctx).Table(tableName).Select(selectCols).
		Joins(fmt.Sprintf("JOIN resources ON %s.id = resources.id", tbl))
	query = r.scopeRead(ctx, query, scope, typeSlug, tbl)
	query = r.recordAgrees(ctx, query, scope, tbl, true)

	for _, f := range filters {
		if clause, args, ok := r.projectionFilterClause(ctx, typeSlug, tableName, tbl+".", "resources.data", f); ok {
			query = query.Where(clause, args...)
		}
	}

	if cursor != "" {
		cd, err := decodeCursor(cursor)
		if err == nil {
			query = applyCursorCondition(query, qualifiedCol, sortOrder, cd)
		}
	}

	orderClause := fmt.Sprintf("%s %s, %s.id %s", qualifiedCol, sortOrder, tbl, sortOrder)
	if colName == "id" {
		orderClause = fmt.Sprintf("%s.id %s", tbl, sortOrder)
	}

	var rows []map[string]any
	if err := query.Order(orderClause).Limit(limit + 1).Find(&rows).Error; err != nil {
		return repositories.PaginatedResponse[*entities.Resource]{},
			fmt.Errorf("failed to list filtered resources from %s: %w", tableName, err)
	}

	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}

	result := make([]*entities.Resource, 0, len(rows))
	var nextCursor string
	for _, row := range rows {
		id := fmt.Sprint(row["id"])
		e := &entities.Resource{}
		if err := e.Restore(
			id, fmt.Sprint(row["type_slug"]), fmt.Sprint(row["status"]),
			json.RawMessage(fmt.Sprint(row["data"])),
			toString(row["created_by"]), toString(row["account_id"]),
			parseTime(row["created_at"]), toInt(row["sequence_no"]),
		); err != nil {
			return repositories.PaginatedResponse[*entities.Resource]{}, err
		}
		result = append(result, e)
		sortVal := row[colName]
		if sortVal == nil {
			sortVal = row["id"]
		}
		nextCursor = encodeCursor(fmt.Sprint(sortVal), id)
	}
	if !hasMore {
		nextCursor = ""
	}

	return repositories.PaginatedResponse[*entities.Resource]{
		Data: result, Cursor: nextCursor, Limit: limit, HasMore: hasMore,
	}, nil
}

func (r *ResourceRepository) FindAllByTypeFlat(
	ctx context.Context, typeSlug, cursor string, limit int,
	sort repositories.SortOptions, scope *repositories.VisibilityScope,
) (repositories.PaginatedResponse[map[string]any], error) {
	if !r.projMgr.HasProjectionTable(typeSlug) {
		return repositories.PaginatedResponse[map[string]any]{},
			fmt.Errorf("%w: %q", repositories.ErrNoProjectionTable, typeSlug)
	}
	return r.findAllFlatFromProjection(ctx, typeSlug, nil, cursor, limit, sort, scope)
}

func (r *ResourceRepository) FindAllByTypeFlatWithFilters(
	ctx context.Context, typeSlug string, filters []repositories.FilterCondition,
	cursor string, limit int, sort repositories.SortOptions, scope *repositories.VisibilityScope,
) (repositories.PaginatedResponse[map[string]any], error) {
	if !r.projMgr.HasProjectionTable(typeSlug) {
		return repositories.PaginatedResponse[map[string]any]{},
			fmt.Errorf("%w: %q", repositories.ErrNoProjectionTable, typeSlug)
	}
	return r.findAllFlatFromProjection(ctx, typeSlug, filters, cursor, limit, sort, scope)
}

// FindFlatByID returns a single flat projection row by ID with snake_case→camelCase
// key conversion (matching FindAllByTypeFlat's output shape).
//
// Error contract (detectable via errors.Is):
//   - repositories.ErrNoProjectionTable — type has no dedicated projection table;
//     caller should fall back to FindByID.
//   - repositories.ErrNotFound — projection table exists but the row is missing.
//
// All other errors indicate a real database failure and should surface to the
// caller so the handler can return 500 rather than silently falling through.
func (r *ResourceRepository) FindFlatByID(
	ctx context.Context, typeSlug, id string,
) (map[string]any, error) {
	if !r.projMgr.HasProjectionTable(typeSlug) {
		return nil, fmt.Errorf("%w: %q", repositories.ErrNoProjectionTable, typeSlug)
	}
	tableName := r.projMgr.TableName(typeSlug)
	// The read fence, as FindByID applies it: a caller in no account is
	// refused before the row is loaded, so the refusal confirms no id.
	fenced := r.fencedScope(ctx, nil)
	if fenced != nil {
		if err := noActiveAccount(fenced); err != nil {
			return nil, err
		}
	}
	var row map[string]any
	if err := r.db.WithContext(ctx).Table(tableName).
		Where("id = ?", id).Take(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("flat resource %s in %s: %w", id, tableName, repositories.ErrNotFound)
		}
		return nil, fmt.Errorf("failed to load flat resource %s from %s: %w", id, tableName, err)
	}
	// A row that names no account is in the fence only when it is a person
	// who shares the account (personInFence). A row whose account disagrees
	// with its record's is out of it (recordAgrees).
	if fenced != nil {
		owner, _ := row["account_id"].(string)
		if !inFence(fenced, owner) && (owner != "" || !r.personInFence(ctx, fenced, id)) {
			return nil, fmt.Errorf("flat resource %s in %s: %w", id, tableName, repositories.ErrNotFound)
		}
		if owner != "" {
			var n int64
			if err := r.db.WithContext(ctx).Table("resources").
				Where("id = ? AND account_id = ?", id, owner).Count(&n).Error; err != nil {
				return nil, fmt.Errorf("read the account of resource %s: %w", id, err)
			}
			if n == 0 {
				return nil, fmt.Errorf("flat resource %s in %s: %w", id, tableName, repositories.ErrNotFound)
			}
		}
	}
	// The caller's own scope, not the account-wide one the fence reads the
	// row under: the service judges the row, and the labels it caches are
	// judged here (hideUnreadableLabels).
	if r.fenceArmed() {
		if err := r.hideUnreadableLabels(ctx, typeSlug, []map[string]any{row},
			r.readFence.ScopeFromContext(ctx)); err != nil {
			return nil, err
		}
	}
	camelRow := make(map[string]any, len(row))
	for k, v := range row {
		camelRow[utils.SnakeToCamel(k)] = v
	}
	r.decodeListReferences(typeSlug, camelRow)
	return camelRow, nil
}

// hideUnreadableLabels clears, on flat projection rows (snake_case keys) read
// under scope, the cached display label of each reference whose target the
// reader cannot read (Copilot review 6318509329).
//
// A row's labels are resolved when the row is written, as its creator. Inside
// an armed fence a row of an account-shared type is read by every member, so
// the label of a member-private record it references — a goal's name — would
// reach a member who cannot read that record herself. A label is kept when
// the target passes the read a listing of it draws for the reader (scopeRead:
// the account and the instance, the per-member rule where it applies, each
// target's own type), or when the target is not a canonical record at all (a
// person's row, which the label lookup judges by the account's members). The
// reference itself is the row's, and stays.
//
// One query per referenced type for the whole page, never one per row. It
// changes nothing unarmed, nor for a scope that reads every row of its account
// (memberRuleApplies), nor when every type is shared in the account.
func (r *ResourceRepository) hideUnreadableLabels(
	ctx context.Context, typeSlug string, rows []map[string]any, scope *repositories.VisibilityScope,
) error {
	fenced := r.fencedScope(ctx, scope)
	if fenced == nil || !memberRuleApplies(fenced) || len(rows) == 0 {
		return nil
	}
	if rule, ok := r.readFence.(repositories.AccountSharingRule); ok {
		if byDefault, exceptions := rule.AccountSharing(); byDefault && len(exceptions) == 0 {
			return nil
		}
	}
	type cachedLabel struct {
		row    map[string]any
		column string
		target string
	}
	var labels []cachedLabel
	idsByType := map[string][]string{}
	for _, ref := range r.projMgr.ForwardReferences(typeSlug) {
		if !r.projMgr.HasColumn(typeSlug, ref.DisplayColumn) {
			continue
		}
		for _, row := range rows {
			if display, _ := row[ref.DisplayColumn].(string); display == "" {
				continue
			}
			fk, _ := row[ref.FKColumn].(string)
			if fk = firstReferenceID(fk); fk == "" {
				continue
			}
			labels = append(labels, cachedLabel{row: row, column: ref.DisplayColumn, target: fk})
			idsByType[ref.TargetTypeSlug] = append(idsByType[ref.TargetTypeSlug], fk)
		}
	}
	hidden := map[string]bool{}
	for target, ids := range idsByType {
		readable := r.scopeRead(ctx, r.db.WithContext(ctx).Table("resources").Select("id").
			Where("id IN ?", ids), fenced, target, "")
		var unreadable []string
		if err := r.db.WithContext(ctx).Table("resources").
			Where("id IN ?", ids).Where("id NOT IN (?)", readable).
			Pluck("id", &unreadable).Error; err != nil {
			return fmt.Errorf("check the labels of %s references to %s: %w", typeSlug, target, err)
		}
		for _, id := range unreadable {
			hidden[id] = true
		}
	}
	for _, l := range labels {
		if hidden[l.target] {
			l.row[l.column] = nil
		}
	}
	return nil
}

// decodeListReferences turns a list-valued reference back into a []string on
// the way out.
//
// A list reference is STORED as a JSON array in its single TEXT column (issue
// #513). This is the flat read every non-JSON-LD API response goes through, so
// without decoding here the column would reach clients as the literal string
// `["urn:a","urn:b"]` — which is not what the schema says the property is, and
// breaks any client that iterates it. Only declared reference columns are
// considered, so a literal property whose text happens to look like a JSON
// array is left exactly as the operator wrote it.
func (r *ResourceRepository) decodeListReferences(typeSlug string, camelRow map[string]any) {
	for _, ref := range r.projMgr.ForwardReferences(typeSlug) {
		key := utils.SnakeToCamel(ref.FKColumn)
		raw, ok := camelRow[key].(string)
		if !ok || !strings.HasPrefix(strings.TrimSpace(raw), "[") {
			continue
		}
		var ids []string
		if err := json.Unmarshal([]byte(raw), &ids); err != nil {
			continue
		}
		camelRow[key] = ids
	}
}

// findAllFlatFromProjection queries the projection table directly and returns flat rows
// with all columns (including _display). No JOIN with the resources table.
// Column names are converted from snake_case to camelCase for JSON API responses.
func (r *ResourceRepository) findAllFlatFromProjection(
	ctx context.Context, typeSlug string, filters []repositories.FilterCondition,
	cursor string, limit int, sort repositories.SortOptions, scope *repositories.VisibilityScope,
) (repositories.PaginatedResponse[map[string]any], error) {
	tableName := r.projMgr.TableName(typeSlug)
	sortBy, sortOrder := normalizeSortOptions(sort)
	colName := r.projectionSortColumn(ctx, tableName, sortBy)

	query := r.db.WithContext(ctx).Table(tableName)
	query = r.scopeRead(ctx, query, scope, typeSlug, "")
	query = r.recordAgrees(ctx, query, scope, tableName, false)

	// The flat listing reads the projection alone, so a document property's
	// document comes from the resources row through a scalar subquery.
	dataExpr := "(SELECT resources.data FROM resources WHERE resources.id = " + tableName + ".id)"
	for _, f := range filters {
		if clause, args, ok := r.projectionFilterClause(ctx, typeSlug, tableName, "", dataExpr, f); ok {
			query = query.Where(clause, args...)
		}
	}

	if cursor != "" {
		cd, err := decodeCursor(cursor)
		if err == nil && cd.Seek {
			cd.Value, err = r.seekSortValue(ctx, tableName, colName, typeSlug, cd.ID, scope)
			if err != nil {
				return repositories.PaginatedResponse[map[string]any]{}, err
			}
		}
		if err == nil {
			query = applyCursorCondition(query, colName, sortOrder, cd)
		}
	}

	orderClause := fmt.Sprintf("%s %s, id %s", colName, sortOrder, sortOrder)
	if colName == "id" {
		orderClause = fmt.Sprintf("id %s", sortOrder)
	}

	var rows []map[string]any
	if err := query.Order(orderClause).Limit(limit + 1).Find(&rows).Error; err != nil {
		return repositories.PaginatedResponse[map[string]any]{},
			fmt.Errorf("failed to list flat resources from %s: %w", tableName, err)
	}

	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	// The page's last row sorts by the value the table holds. When the label
	// check below clears it, the cursor cannot carry it (the reader may not
	// see it) and must not carry the id in its place (the next page would
	// skip every row that sorts after it): it asks the next page to read the
	// row's sort value server-side (Copilot review 6318969683).
	var lastSortVal any
	if len(rows) > 0 {
		lastSortVal = rows[len(rows)-1][colName]
	}
	if err := r.hideUnreadableLabels(ctx, typeSlug, rows, scope); err != nil {
		return repositories.PaginatedResponse[map[string]any]{}, err
	}

	// Convert snake_case keys to camelCase and build cursor.
	result := make([]map[string]any, 0, len(rows))
	var nextCursor string
	for _, row := range rows {
		camelRow := make(map[string]any, len(row))
		for k, v := range row {
			camelRow[utils.SnakeToCamel(k)] = v
		}
		r.decodeListReferences(typeSlug, camelRow)
		result = append(result, camelRow)
		sortVal := row[colName]
		if sortVal == nil {
			sortVal = row["id"]
		}
		nextCursor = encodeCursor(fmt.Sprint(sortVal), fmt.Sprint(row["id"]))
	}
	if len(rows) > 0 && lastSortVal != nil && rows[len(rows)-1][colName] == nil {
		nextCursor = encodeSeekCursor(fmt.Sprint(rows[len(rows)-1]["id"]))
	}
	if !hasMore {
		nextCursor = ""
	}

	return repositories.PaginatedResponse[map[string]any]{
		Data: result, Cursor: nextCursor, Limit: limit, HasMore: hasMore,
	}, nil
}

// encodeSeekCursor is the cursor of a page whose last row's sort value the
// reader may not see: it names the row, and the next page reads the value.
func encodeSeekCursor(id string) string {
	data, err := json.Marshal(cursorData{ID: id, Seek: true})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(data)
}

// seekSortValue reads, for a seek cursor, the sort value the table holds for
// row id. The row is read under the listing's own scope, so a cursor can seek
// only from a row the reader lists: a forged one naming a row she cannot list
// (another account's) finds nothing, and the page seeks from the empty value,
// as it does when the row was deleted between pages. The value is used in the
// next page's WHERE clause and never returned.
func (r *ResourceRepository) seekSortValue(
	ctx context.Context, tableName, colName, typeSlug, id string, scope *repositories.VisibilityScope,
) (string, error) {
	query := r.db.WithContext(ctx).Table(tableName)
	query = r.scopeRead(ctx, query, scope, typeSlug, "")
	query = r.recordAgrees(ctx, query, scope, tableName, false)
	var values []any
	if err := query.Where("id = ?", id).Limit(1).Pluck(colName, &values).Error; err != nil {
		return "", fmt.Errorf("read the sort position of %s in %s: %w", id, tableName, err)
	}
	if len(values) == 0 || values[0] == nil {
		return "", nil
	}
	return fmt.Sprint(values[0]), nil
}

// genericFilterColumns are the canonical resources table's columns a
// condition can name, in snake_case.
var genericFilterColumns = map[string]bool{
	"id": true, "status": true, "created_by": true, "account_id": true,
	"sequence_no": true, "created_at": true, "updated_at": true,
}

// typedFilterCondition reports whether a condition carries any of the flags
// only the MCP resource_list tool sets. The REST listing sets none of them,
// so a condition without them keeps the reading the REST listing has always
// had.
func typedFilterCondition(f repositories.FilterCondition) bool {
	return f.DocumentProperty || f.ValueType != "" || f.NeIncludesMissing
}

// referenceProperties returns the names of a type's x-resource-type
// properties. A document keeps a reference in its edges node rather than on
// the entity node, so the generic path cannot compare one.
func (r *ResourceRepository) referenceProperties(ctx context.Context, typeSlug string) (map[string]bool, error) {
	var rt models.ResourceType
	err := r.db.WithContext(ctx).Where("slug = ? AND deleted_at IS NULL", typeSlug).Limit(1).Find(&rt).Error
	if err != nil {
		return nil, fmt.Errorf("failed to read the schema of type %q: %w", typeSlug, err)
	}
	refs := map[string]bool{}
	if strings.TrimSpace(rt.Schema) == "" {
		return refs, nil
	}
	var schema struct {
		Properties map[string]struct {
			XResourceType string `json:"x-resource-type"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(rt.Schema), &schema); err != nil {
		return nil, fmt.Errorf("schema of type %q is not valid JSON: %w", typeSlug, err)
	}
	for name, p := range schema.Properties {
		if p.XResourceType != "" {
			refs[name] = true
		}
	}
	return refs, nil
}

// genericFilterClause builds the WHERE fragment for one condition on the
// canonical resources table, for a type with no projection table. ok is false
// when the operator is unknown, and the caller skips the condition, as the
// REST listing always has. A condition from the MCP tool on a reference is an
// error; isReference reports whether a field is one, and is asked only for a
// condition that reads the document.
func genericFilterClause(
	dialect, typeSlug string, f repositories.FilterCondition, isReference func(field string) (bool, error),
) (clause string, args []any, ok bool, err error) {
	sqlOp, ok := operatorMap[f.Operator]
	if !ok {
		return "", nil, false, nil
	}
	if !typedFilterCondition(f) {
		// The REST listing's reading, kept as it was: the top level of the
		// document, compared as SQLite compares it.
		return "json_extract(data, ?) " + sqlOp + " ?", []any{"$." + f.Field, f.Value}, true, nil
	}
	if col := utils.CamelToSnake(f.Field); !f.DocumentProperty && genericFilterColumns[col] {
		clause = col + " " + sqlOp + " ?"
		if sqlOp == "!=" && f.NeIncludesMissing {
			clause = "(" + col + " IS NULL OR " + clause + ")"
		}
		return clause, []any{f.Value}, true, nil
	}
	ref, err := isReference(f.Field)
	if err != nil {
		return "", nil, false, err
	}
	if ref {
		return "", nil, false, fmt.Errorf(
			"filter on %q cannot be applied: it is a reference, and type %q has no projection table "+
				"to match a reference in", f.Field, typeSlug)
	}
	clause, args = documentFilterClause(dialect, "data", f)
	return clause, args, true, nil
}

// findAllFromGenericWithFilters lists a type that has no projection table from
// the canonical resources table. A condition from the MCP resource_list tool
// (typedFilterCondition) is applied the way the projection applies it: a
// standard column is compared as a column, and any other field is read from
// the stored document by documentFilterClause, in its JSON type, on SQLite and
// PostgreSQL alike. A condition on a reference is refused rather than
// dropped. A condition without those flags keeps the REST listing's reading.
func (r *ResourceRepository) findAllFromGenericWithFilters(
	ctx context.Context, typeSlug string, filters []repositories.FilterCondition,
	cursor string, limit int, sort repositories.SortOptions, scope *repositories.VisibilityScope,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	sortBy, sortOrder := normalizeSortOptions(sort)
	colName := sortBy
	if !genericSortableColumns[colName] {
		colName = "id"
	}

	query := r.db.WithContext(ctx).Model(&models.Resource{}).
		Where("type_slug = ?", typeSlug)
	query = r.scopeRead(ctx, query, scope, typeSlug, "")

	var references map[string]bool
	isReference := func(field string) (bool, error) {
		if references == nil {
			var err error
			if references, err = r.referenceProperties(ctx, typeSlug); err != nil {
				return false, err
			}
		}
		return references[field], nil
	}
	for _, f := range filters {
		clause, args, ok, err := genericFilterClause(r.db.Name(), typeSlug, f, isReference)
		if err != nil {
			return repositories.PaginatedResponse[*entities.Resource]{}, err
		}
		if ok {
			query = query.Where(clause, args...)
		}
	}

	if cursor != "" {
		cd, err := decodeCursor(cursor)
		if err == nil {
			query = applyCursorCondition(query, colName, sortOrder, cd)
		}
	}

	var dbModels []models.Resource
	orderClause := fmt.Sprintf("%s %s, id %s", colName, sortOrder, sortOrder)
	if colName == "id" {
		orderClause = fmt.Sprintf("id %s", sortOrder)
	}
	if err := query.Order(orderClause).Limit(limit + 1).Find(&dbModels).Error; err != nil {
		return repositories.PaginatedResponse[*entities.Resource]{},
			fmt.Errorf("failed to list filtered resources: %w", err)
	}

	hasMore := len(dbModels) > limit
	if hasMore {
		dbModels = dbModels[:limit]
	}

	result := make([]*entities.Resource, 0, len(dbModels))
	var nextCursor string
	for _, m := range dbModels {
		e, err := m.ToResource()
		if err != nil {
			return repositories.PaginatedResponse[*entities.Resource]{}, err
		}
		result = append(result, e)
		nextCursor = encodeCursor(m.ID, m.ID)
	}
	if !hasMore {
		nextCursor = ""
	}

	return repositories.PaginatedResponse[*entities.Resource]{
		Data: result, Cursor: nextCursor, Limit: limit, HasMore: hasMore,
	}, nil
}

func (r *ResourceRepository) UpdateData(
	ctx context.Context, id string, data json.RawMessage, sequenceNo int,
) error {
	updates := map[string]any{"data": string(data)}
	if sequenceNo > 0 {
		updates["sequence_no"] = sequenceNo
	}
	if err := r.writeDB(ctx).Model(&models.Resource{}).
		Where("id = ?", id).Updates(updates).Error; err != nil {
		return fmt.Errorf("failed to update resource data: %w", err)
	}

	typeSlug := identity.ExtractResourceTypeSlug(id)
	if typeSlug == "" {
		return nil
	}
	// Update own projection table.
	if r.projMgr.HasProjectionTable(typeSlug) {
		if err := r.updateDataInProjection(ctx, id, data, sequenceNo, typeSlug); err != nil {
			return err
		}
	}
	// Dual-projection: also update ancestor tables.
	for _, ancestorSlug := range r.projMgr.AncestorSlugs(typeSlug) {
		if !r.projMgr.HasProjectionTable(ancestorSlug) {
			continue
		}
		if err := r.updateDataInProjection(ctx, id, data, sequenceNo, ancestorSlug); err != nil {
			return err
		}
	}
	return nil
}

func (r *ResourceRepository) updateDataInProjection(
	ctx context.Context, id string, data json.RawMessage, sequenceNo int, targetSlug string,
) error {
	tableName := r.projMgr.TableName(targetSlug)
	row := map[string]any{}
	if sequenceNo > 0 {
		row["sequence_no"] = sequenceNo
	}
	ldCtx := r.projMgr.Context(targetSlug)
	report := ExtractFlatColumns(data, ldCtx, row)
	// A partial patch never clears by absence, so an unread property here just
	// does not get patched. Say so anyway — the cause is the same drift.
	r.logIncompleteExtract(ctx, targetSlug, id, report, "those fields not patched")
	r.dropMissingColumns(targetSlug, row)
	// updateDataInProjection runs partial patches that don't include
	// account_id/created_by, so we have to load the row owner ourselves to
	// scope display lookups. Without this, populateDisplayColumns would run
	// in unscoped (system context) mode and reintroduce the cross-account /
	// per-agent display leak the scoped lookup logic exists to prevent.
	//
	// Fail closed: a real DB error from loadRowOwnerScope aborts the write
	// rather than silently degrading to an unscoped lookup. A row-missing
	// result (scope == nil, err == nil) is fine — the UPDATE below will
	// affect 0 rows anyway.
	scope, err := r.loadRowOwnerScope(ctx, id)
	if err != nil {
		return err
	}
	r.populateDisplayColumns(ctx, targetSlug, row, scope)
	if len(row) == 0 {
		return nil
	}
	result := r.writeDB(ctx).Table(tableName).
		Where("id = ?", id).Updates(row)
	if result.Error != nil {
		return fmt.Errorf("failed to update projection data in %s: %w", tableName, result.Error)
	}
	// If ancestor row doesn't exist yet, skip (UpdateData is a partial update).
	return nil
}

func (r *ResourceRepository) Update(
	ctx context.Context, entity *entities.Resource,
) error {
	// Always update the generic resources table.
	model := models.FromResource(entity)
	if err := r.writeDB(ctx).Save(model).Error; err != nil {
		return fmt.Errorf("failed to update resource: %w", err)
	}
	// Also update the projection table if one exists.
	if r.projMgr.HasProjectionTable(entity.TypeSlug()) {
		if err := r.updateProjectionBySlug(ctx, entity, entity.TypeSlug()); err != nil {
			return err
		}
	}
	// Dual-projection: also update ancestor tables.
	for _, ancestorSlug := range r.projMgr.AncestorSlugs(entity.TypeSlug()) {
		if !r.projMgr.HasProjectionTable(ancestorSlug) {
			continue
		}
		if err := r.updateProjectionBySlug(ctx, entity, ancestorSlug); err != nil {
			return err
		}
	}
	return nil
}

func (r *ResourceRepository) Delete(ctx context.Context, id string) error {
	// Always delete from the generic resources table.
	err := r.writeDB(ctx).Where("id = ?", id).Delete(&models.Resource{}).Error
	if err != nil {
		return fmt.Errorf("failed to delete resource: %w", err)
	}
	// Also delete from the projection table and ancestor tables.
	typeSlug := identity.ExtractResourceTypeSlug(id)
	if typeSlug == "" {
		return nil
	}
	if r.projMgr.HasProjectionTable(typeSlug) {
		if err := r.deleteFromProjectionTable(ctx, id, typeSlug); err != nil {
			return err
		}
	}
	for _, ancestorSlug := range r.projMgr.AncestorSlugs(typeSlug) {
		if !r.projMgr.HasProjectionTable(ancestorSlug) {
			continue
		}
		if err := r.deleteFromProjectionTable(ctx, id, ancestorSlug); err != nil {
			return err
		}
	}
	return nil
}

func (r *ResourceRepository) deleteFromProjectionTable(
	ctx context.Context, id, targetSlug string,
) error {
	tableName := r.projMgr.TableName(targetSlug)
	err := r.writeDB(ctx).Table(tableName).
		Where("id = ?", id).Delete(map[string]any{}).Error
	if err != nil {
		return fmt.Errorf("failed to delete resource from %s: %w", tableName, err)
	}
	return nil
}
