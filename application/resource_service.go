package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"
	"github.com/wepala/weos/v3/pkg/identity"
	"github.com/wepala/weos/v3/pkg/jsonld"
	"github.com/wepala/weos/v3/pkg/utils"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	authrepos "github.com/akeemphilbert/pericarp/pkg/auth/domain/repositories"
	esapp "github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"go.uber.org/fx"
)

type ResourceService interface {
	// FilterAccessibleResourceIDs returns the subset of `ids` that the
	// caller is allowed to read. Used by the knowledge-graph permission
	// filter to drop forbidden subjects/objects from query results before
	// they leave the MCP server. Nil identity (system context) returns the
	// input unchanged. `urn:person:*` and `urn:org:*` ARE gated alongside
	// regular resources because they carry FOAF/vCard PII; `urn:type:*` /
	// `urn:theme:*`, full ontology IRIs, blank nodes, and literals pass
	// through unchanged.
	FilterAccessibleResourceIDs(ctx context.Context, ids []string) ([]string, error)
	Create(ctx context.Context, cmd CreateResourceCommand) (*entities.Resource, error)
	GetByID(ctx context.Context, id string) (*entities.Resource, error)
	// GetFlat returns a single resource as a flat projection row (camelCase keys),
	// including denormalized _display columns for x-resource-type references.
	// Used by detail views so the frontend can render reference names without a
	// client-side ID→name lookup cache. Returns an error for types with no
	// projection table; caller should fall back to GetByID.
	GetFlat(ctx context.Context, typeSlug, id string) (map[string]any, error)
	List(ctx context.Context, typeSlug, cursor string, limit int, sort repositories.SortOptions) (
		repositories.PaginatedResponse[*entities.Resource], error)
	ListFlat(ctx context.Context, typeSlug, cursor string, limit int, sort repositories.SortOptions) (
		repositories.PaginatedResponse[map[string]any], error)
	ListByField(ctx context.Context, typeSlug, fieldName, fieldValue string) (
		repositories.PaginatedResponse[*entities.Resource], error)
	ListWithFilters(ctx context.Context, typeSlug string, filters []repositories.FilterCondition,
		cursor string, limit int, sort repositories.SortOptions) (
		repositories.PaginatedResponse[*entities.Resource], error)
	ListFlatWithFilters(ctx context.Context, typeSlug string, filters []repositories.FilterCondition,
		cursor string, limit int, sort repositories.SortOptions) (
		repositories.PaginatedResponse[map[string]any], error)
	Update(ctx context.Context, cmd UpdateResourceCommand) (*entities.Resource, error)
	Delete(ctx context.Context, cmd DeleteResourceCommand) error
}

// ResourceIDLister is implemented by a ResourceService that reads many
// resources of one type by identifier in a single query, under the caller's
// visibility scope. It is an interface of its own rather than a
// ResourceService method so that adding it breaks no service implemented
// outside this module; a caller type-asserts for it.
type ResourceIDLister interface {
	// ListByIDs returns the resources of typeSlug among ids that the caller
	// can read, with their stored documents, in no set order. An identifier
	// with no such resource is left out.
	ListByIDs(ctx context.Context, typeSlug string, ids []string) ([]*entities.Resource, error)
}

type resourceService struct {
	repo             repositories.ResourceRepository
	typeRepo         repositories.ResourceTypeRepository
	tripleRepo       repositories.TripleRepository
	permRepo         repositories.ResourcePermissionRepository
	accountRepo      authrepos.AccountRepository
	eventStore       domain.EventStore
	dispatcher       *domain.EventDispatcher
	logger           entities.Logger
	behaviors        ResourceBehaviorRegistry
	behaviorMeta     BehaviorMetaRegistry
	behaviorSettings repositories.BehaviorSettingsRepository
	linkRegistry     *LinkRegistry
	// batches opens the store transaction a WriteBatch chunk runs in. It is
	// optional: without it WriteBatch writes one by one (resource_batch.go).
	batches repositories.WriteTransactor
	// fence decides the account of a write that named none (ACCOUNT_MODE).
	// Nil, as in a service built by hand for a test, behaves as "off".
	fence *AccountFence
}

// referencePropsFor returns the merged list of schema-declared and
// link-declared reference properties for the given resource type. Centralized
// so Create/Update use the same rules. Every link registered against this
// source slug is surfaced — including dormant ones whose target isn't
// installed yet — so triple extraction is consistent regardless of install
// order. The FK/display columns added by LinkActivator are a separate concern;
// until they exist, only the triple is recorded.
func (s *resourceService) referencePropsFor(rt *entities.ResourceType) []ReferencePropertyDef {
	var links []PresetLinkDefinition
	if s.linkRegistry != nil {
		links = s.linkRegistry.BySource(rt.Slug())
	}
	return ExtractReferencePropertiesWithLinks(rt.Schema(), rt.Context(), links)
}

// maxBehaviorRecursionDepth caps how deep a behavior cascade can go. Behaviors
// can legitimately create/update/delete other resources (via
// BehaviorServices.Writer), and those cross-resource writes run the target's
// own behaviors, so cascades are expected (e.g. course-instance creates
// education-events, which create attendance-records). A small depth limit
// catches accidental cycles fast instead of blowing the stack or hanging on
// exponential fan-out.
const maxBehaviorRecursionDepth = 8

type behaviorDepthKey struct{}

// enterResourceCall increments the cascade depth counter in ctx and returns
// the updated context. It fails if the depth would exceed
// maxBehaviorRecursionDepth — an indicator of a cycle or runaway cascade.
// On failure it returns the original (unchanged) ctx alongside the error so a
// caller that forgets to guard the error still gets a usable context.
//
// Because context values are immutable, sibling writes from the same hook
// each see the parent's depth N (not N+1 and N+2) — only true nesting
// inflates the counter, which is the intended accounting.
func enterResourceCall(ctx context.Context) (context.Context, error) {
	depth, _ := ctx.Value(behaviorDepthKey{}).(int)
	nextDepth := depth + 1
	if depth >= maxBehaviorRecursionDepth {
		return ctx, fmt.Errorf(
			"resource behavior recursion depth reached max %d; attempted next depth %d would exceed it (likely cycle)",
			maxBehaviorRecursionDepth, nextDepth,
		)
	}
	return context.WithValue(ctx, behaviorDepthKey{}, nextDepth), nil
}

func (s *resourceService) behaviorFor(ctx context.Context, rt *entities.ResourceType) entities.ResourceBehavior {
	if rt == nil {
		return entities.DefaultBehavior{}
	}

	enabledSet := s.resolveEnabledBehaviors(ctx, rt.Slug())

	var chain []entities.ResourceBehavior
	visited := map[string]bool{rt.Slug(): true}
	current := rt

	for current != nil {
		if b, ok := s.behaviors[current.Slug()]; ok {
			if s.isBehaviorEnabled(current.Slug(), enabledSet) {
				chain = append(chain, b)
			}
		}
		parentSlug := jsonld.SubClassOf(current.Context())
		if parentSlug == "" || visited[parentSlug] {
			break
		}
		visited[parentSlug] = true
		parentRT, err := s.typeRepo.FindBySlug(ctx, parentSlug)
		if err != nil {
			s.logger.Warn(ctx, "parent type not found for behavior inheritance",
				"child", current.Slug(), "parent", parentSlug)
			break
		}
		current = parentRT
	}

	switch len(chain) {
	case 0:
		return entities.DefaultBehavior{}
	case 1:
		return chain[0]
	default:
		return entities.NewCompositeBehavior(chain)
	}
}

// resolveEnabledBehaviors returns the set of enabled behavior slugs for the
// given resource type in the caller's account context. Returns nil when no
// account override exists (use preset defaults).
func (s *resourceService) resolveEnabledBehaviors(ctx context.Context, typeSlug string) map[string]bool {
	accountID := ""
	if ident := auth.AgentFromCtx(ctx); ident != nil {
		accountID = ident.ActiveAccountID
	}
	if accountID == "" {
		return nil // no account context — use defaults
	}
	if s.behaviorSettings == nil {
		return nil // no settings repo configured — use defaults
	}

	slugs, err := s.behaviorSettings.GetByAccountAndType(ctx, accountID, typeSlug)
	if err != nil {
		s.logger.Error(ctx, "failed to load behavior settings, using defaults",
			"account", accountID, "type", typeSlug, "error", err)
		return nil
	}
	if slugs == nil {
		return nil // no override — use defaults
	}

	set := make(map[string]bool, len(slugs))
	for _, slug := range slugs {
		set[slug] = true
	}
	return set
}

// isBehaviorEnabled checks whether a behavior slug should be active.
// Account overrides only apply to manageable behaviors.
// Non-manageable behaviors always use preset defaults.
// When no metadata exists for the slug, the behavior fires (backward compat).
func (s *resourceService) isBehaviorEnabled(slug string, enabledSet map[string]bool) bool {
	meta, ok := s.behaviorMeta[slug]
	if !ok {
		return true // no metadata — legacy behavior, always fire
	}

	if enabledSet != nil && meta.Manageable {
		return enabledSet[slug]
	}
	return meta.Default
}

func ProvideResourceService(params struct {
	fx.In
	Repo             repositories.ResourceRepository
	TypeRepo         repositories.ResourceTypeRepository
	TripleRepo       repositories.TripleRepository
	PermRepo         repositories.ResourcePermissionRepository
	AccountRepo      authrepos.AccountRepository
	EventStore       domain.EventStore
	Dispatcher       *domain.EventDispatcher
	Logger           entities.Logger
	Behaviors        ResourceBehaviorRegistry
	BehaviorMeta     BehaviorMetaRegistry
	BehaviorSettings repositories.BehaviorSettingsRepository
	LinkRegistry     *LinkRegistry                `optional:"true"`
	Batches          repositories.WriteTransactor `optional:"true"`
	Fence            *AccountFence                `optional:"true"`
}) ResourceService {
	return &resourceService{
		repo:             params.Repo,
		typeRepo:         params.TypeRepo,
		tripleRepo:       params.TripleRepo,
		permRepo:         params.PermRepo,
		accountRepo:      params.AccountRepo,
		eventStore:       params.EventStore,
		dispatcher:       params.Dispatcher,
		logger:           params.Logger,
		behaviors:        params.Behaviors,
		behaviorMeta:     params.BehaviorMeta,
		behaviorSettings: params.BehaviorSettings,
		linkRegistry:     params.LinkRegistry,
		batches:          params.Batches,
		fence:            params.Fence,
	}
}

func (s *resourceService) Create(
	ctx context.Context, cmd CreateResourceCommand,
) (*entities.Resource, error) {
	ctx, err := enterResourceCall(ctx)
	if err != nil {
		return nil, err
	}
	// Seed a per-call scratch bag so a behavior's BeforeCreate can stash data
	// (e.g. a field it strips from the payload) for this same call's
	// AfterCreate to consume; behaviors are shared singletons so this cannot
	// live on the behavior itself.
	ctx = withBehaviorScratch(ctx)
	rt, err := s.typeRepo.FindBySlug(ctx, cmd.TypeSlug)
	if err != nil {
		return nil, fmt.Errorf("resource type %q not found: %w", cmd.TypeSlug, err)
	}
	if jsonld.IsAbstract(rt.Context()) {
		return nil, fmt.Errorf("cannot create resource of abstract type %q: use a concrete subtype instead", cmd.TypeSlug)
	}

	var createdBy, accountID string
	if ident := auth.AgentFromCtx(ctx); ident != nil {
		createdBy = ident.AgentID
		accountID = ident.ActiveAccountID
	}
	// A write that names no account is stamped or refused by the instance's
	// ACCOUNT_MODE, and an instance-scoped record is the instance's own. It is
	// decided BEFORE the type's behaviors run: a write the fence refuses is
	// refused as a write with no account, never as whatever a behavior's own
	// rule happened to say first, and no behavior acts on it.
	if accountID, err = s.fence.WriteAccount(ctx, cmd.TypeSlug, accountID); err != nil {
		return nil, err
	}
	// A record a person creates under the instance's account is a change to
	// the instance's records, so it takes the rule an update or a delete of
	// one does: only the instance's owner or admin (Copilot review
	// 6318165484). A preset's fixtures (WithInstanceWrite) and the system are
	// the instance writing for itself, and are not asked.
	if accountID == InstanceAccountID && !isInstanceWrite(ctx) && s.fence.Mode() != config.AccountModeOff {
		if ident := auth.AgentFromCtx(ctx); ident != nil {
			if err := s.checkInstanceRecordAccess(ctx, ident, "create"); err != nil {
				return nil, err
			}
		}
	}

	// The type's behaviors act in the account the record is stored under.
	// The caller's own context is left as it is.
	hookCtx := s.behaviorContext(ctx, accountID)
	behavior := s.behaviorFor(hookCtx, rt)

	data, err := behavior.BeforeCreate(hookCtx, cmd.Data, rt)
	if err != nil {
		return nil, fmt.Errorf("behavior BeforeCreate rejected: %w", err)
	}

	if err := validateAgainstSchema(rt.Schema(), data); err != nil {
		return nil, fmt.Errorf("schema validation failed: %w", err)
	}
	// A write made FOR the instance (WithInstanceWrite: a preset's fixtures)
	// is the instance's, not the person's who happened to install the preset.
	// Stored under InstanceAccountID with that person as creator, only they
	// could read it: no one is a member of the instance's account, so the
	// account admin bypass reaches nobody. It names no creator instead, which
	// is how a fixture seeded at the start is stored. With ACCOUNT_MODE=off
	// the fence never answers InstanceAccountID, so nothing changes there.
	if accountID == InstanceAccountID && isInstanceWrite(ctx) {
		createdBy = ""
	}

	entityID := identity.NewResource(cmd.TypeSlug)
	refProps := s.referencePropsFor(rt)

	// Extract reference triples for atomic UoW commit alongside the entity.
	// BuildResourceGraph below consumes the original data (refs intact), so
	// the stripping variant would just throw away its marshaled output.
	refs, err := ExtractReferenceTriples(data, refProps)
	if err != nil {
		return nil, fmt.Errorf("failed to parse resource data: %w", err)
	}

	graphData, err := BuildResourceGraph(data, refProps, entityID, rt.Name(), rt.Context())
	if err != nil {
		return nil, fmt.Errorf("failed to build resource graph: %w", err)
	}

	entity, err := new(entities.Resource).With(entityID, cmd.TypeSlug, graphData, createdBy, accountID)
	if err != nil {
		return nil, fmt.Errorf("failed to create resource: %w", err)
	}

	// Record triple events on the entity so they commit in the same UoW.
	for _, ref := range refs {
		tripleEvent := entities.TripleCreated{}.With(entityID, ref.Predicate, ref.Object, accountID)
		if err := entity.RecordEvent(tripleEvent, tripleEvent.EventType()); err != nil {
			return nil, fmt.Errorf("failed to record triple event: %w", err)
		}
	}

	published := entities.ResourcePublished{}.With(cmd.TypeSlug, accountID)
	if err := entity.RecordEvent(published, published.EventType()); err != nil {
		return nil, fmt.Errorf("failed to record resource published event: %w", err)
	}

	if err := behavior.BeforeCreateCommit(hookCtx, entity); err != nil {
		return nil, fmt.Errorf("behavior BeforeCreateCommit rejected: %w", err)
	}

	uow := esapp.NewSimpleUnitOfWork(s.commitTargets(ctx))
	if err := uow.Track(entity); err != nil {
		return nil, fmt.Errorf("failed to track resource: %w", err)
	}
	if err := uow.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit resource: %w", err)
	}

	// Inside a WriteBatch chunk this runs once the chunk has committed.
	s.afterCommit(hookCtx, func(ctx context.Context) {
		if err := behavior.AfterCreate(ctx, entity); err != nil {
			s.logger.Error(ctx, "behavior AfterCreate failed", "id", entity.GetID(), "error", err)
		}
		s.logger.Info(ctx, "resource created", "id", entity.GetID(), "type", cmd.TypeSlug)
	})
	return entity, nil
}

// behaviorContext is ctx for the behaviors of a create stored under
// accountID. It differs from ctx in one case only: the fence is armed and
// ACCOUNT_MODE=single stored the create of a signed-in caller who acts in no
// account under the instance's one account. The hooks then act as that caller
// in that account, on a copy of the identity: under the accountless identity
// every read a hook makes is refused with ErrNoActiveAccount, so a hook that
// keeps an invariant (one default pantry) silently fails to (Copilot review
// 6318969683). Unarmed, and with ACCOUNT_MODE=off, nothing changes; a record
// of the instance's own is not an account a person acts in.
func (s *resourceService) behaviorContext(ctx context.Context, accountID string) context.Context {
	ident := auth.AgentFromCtx(ctx)
	if ident == nil || ident.ActiveAccountID != "" || accountID == "" ||
		accountID == InstanceAccountID || !s.fence.Armed() {
		return ctx
	}
	clone := *ident
	clone.AccountIDs = append(append([]string(nil), ident.AccountIDs...), accountID)
	clone.ActiveAccountID = accountID
	return auth.ContextWithAgent(ctx, &clone)
}

// buildVisibilityScope is the read scope of a listing: ScopeFromContext, which
// the repository applies inside the account fence once it is armed.
func (s *resourceService) buildVisibilityScope(ctx context.Context) *repositories.VisibilityScope {
	return ScopeFromContext(ctx)
}

// visibilityScopeFromContext is the read scope of the caller on ctx: nil for a
// system caller (no identity — CLI, stdio, a background subscriber), else the
// caller's agent and active account. Resource lists, the knowledge-graph
// filter and lexical search all derive their scope here, so they draw one
// boundary.
func visibilityScopeFromContext(ctx context.Context) *repositories.VisibilityScope {
	identity := auth.AgentFromCtx(ctx)
	if identity == nil {
		return nil
	}
	return &repositories.VisibilityScope{
		AgentID:   identity.AgentID,
		AccountID: identity.ActiveAccountID,
		IsAdmin:   false, // per-user scoping: lists always filter by creator + permissions
	}
}

// FilterAccessibleResourceIDs partitions ids into "gated resource URNs" and
// "everything else", asks the repo for the readable subset of the gated
// part, and returns the union with everything else preserved (ontology
// IRIs, type/theme URNs, blank nodes, literals — none of which are gated
// by ResourcePermission). System context (no identity and no account named)
// returns the input unchanged. The repo path is a single SQL round-trip regardless of input
// size, so the KG filter doesn't need to batch.
//
// Known divergence from checkInstanceAccess: the account-admin/owner
// bypass is NOT applied here — an admin querying the knowledge graph
// won't see colleague resources via the graph that they would see via
// GetByID (a member-private one is closed to them there too, once the fence
// is armed). This is the strict-but-safe direction (we never EXPOSE more
// than we should). Reconciling requires reverse-looking-up admin
// accounts for the agent, which the current AccountRepository surface
// doesn't expose; revisit when that becomes available.
func (s *resourceService) FilterAccessibleResourceIDs(
	ctx context.Context, ids []string,
) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	// The graph filter keeps the per-agent rule of the identity. Work named
	// for an account with no actor (SystemForAccount) has no identity, so its
	// scope is nil, but it still goes to the repository: armed, the fence
	// reads the account off the context and keeps another account's records
	// out (finding wm-x15ai8); unarmed, a nil scope reads every id, as it
	// always did. Only the system — no identity, no account — skips the query.
	scope := visibilityScopeFromContext(ctx)
	if scope == nil && writeAccountFrom(ctx) == "" {
		out := make([]string, len(ids))
		copy(out, ids)
		return out, nil
	}
	gated, passthrough := partitionGatedResourceURNs(ids)
	if len(gated) == 0 {
		return passthrough, nil
	}
	allowed, err := s.repo.FindAccessibleIDs(ctx, gated, scope)
	if err != nil {
		return nil, err
	}
	return append(passthrough, allowed...), nil
}

// readFenceArmed reports whether reads are fenced by account. The graph
// service asks it (readFenceArmedOf) to decide whether work named for an
// account is guarded like a signed-in caller on a graph store every account
// shares.
func (s *resourceService) readFenceArmed() bool {
	return s.fence.Armed()
}

// recordsHeldOnlyBy reports whether every record belongs to account or to the
// instance, and no other account exists (AccountFence.recordsHeldOnlyBy). The graph service asks it
// (recordsHeldOnlyByOf) before it runs a guarded caller's free-form query on a
// graph store every account shares.
func (s *resourceService) recordsHeldOnlyBy(ctx context.Context, account string) (bool, error) {
	return s.fence.recordsHeldOnlyBy(ctx, account)
}

// partitionGatedResourceURNs separates ids into (gated, passthrough) using
// isGatedResourceURN. Gated ids are `urn:<typeSlug>:<ksuid>` resources AND
// the `urn:person:*` / `urn:org:*` forms (they carry FOAF/vCard PII). Only
// configuration/system URNs (`urn:type:*`, `urn:theme:*`), full ontology
// IRIs, blank nodes, and literals pass through — the KG filter shouldn't try
// to gate ontology terms or public configuration entities.
func partitionGatedResourceURNs(ids []string) (gated, passthrough []string) {
	for _, id := range ids {
		if isGatedResourceURN(id) {
			gated = append(gated, id)
		} else {
			passthrough = append(passthrough, id)
		}
	}
	return gated, passthrough
}

// isGatedResourceURN reports whether id is a URN that must pass the resource
// permission filter before being shown to the caller. We gate everything
// `identity.ExtractResourceTypeSlug` recognizes (`urn:<typeSlug>:<ksuid>`)
// PLUS the `urn:person:*` and `urn:org:*` forms — those carry user PII
// (FOAF data) and earlier versions of the filter let them slip through.
// `urn:type:*` and `urn:theme:*` are configuration / system entities;
// admin-only access is enforced upstream so we let them pass through.
func isGatedResourceURN(id string) bool {
	if identity.ExtractResourceTypeSlug(id) != "" {
		return true
	}
	parts := strings.Split(id, ":")
	if len(parts) == 3 && parts[0] == "urn" {
		switch parts[1] {
		case "person", "org":
			return true
		}
	}
	return false
}

func (s *resourceService) checkInstanceAccess(
	ctx context.Context, entity *entities.Resource, action string,
) error {
	identity := auth.AgentFromCtx(ctx)
	if identity == nil {
		return nil // system context (CLI/MCP) — allow
	}
	if entity.AccountID() == InstanceAccountID && s.fence.Mode() != config.AccountModeOff {
		return s.checkInstanceRecordAccess(ctx, identity, action)
	}
	if !s.fence.Armed() {
		return s.checkMemberAccess(ctx, identity, entity, action)
	}
	// The read fence. The repository already answers a record outside the
	// caller's account as not found; this is the same rule for a record handed
	// in some other way.
	if entity.AccountID() != identity.ActiveAccountID {
		return fmt.Errorf("resource %q: %w", entity.GetID(), repositories.ErrNotFound)
	}
	if action == "read" && s.fence.SharedInAccount(entity.TypeSlug()) {
		return nil
	}
	err := s.checkMemberAccess(ctx, identity, entity, action)
	if action == "read" && errors.Is(err, entities.ErrAccessDenied) {
		// A record the caller may not read is not confirmed to exist.
		return fmt.Errorf("resource %q: %w", entity.GetID(), repositories.ErrNotFound)
	}
	return err
}

// checkInstanceRecordAccess decides access to a record the instance owns
// (InstanceAccountID): every caller reads it; only the instance's owner or
// admin changes it (system context, which never reaches here, always may).
//
// The instance's owner or admin is an owner or admin of the instance's admin
// account (INSTANCE_ADMIN_ACCOUNT), acting in it. An instance that names no
// admin account has only the account a person acts in to go by, so an owner or
// admin of that account changes it — on a single-account instance exactly its
// owner. A plain member never does. Before finding wm-f00lq0 the record's empty
// creator let anyone with write permission on the type change it.
func (s *resourceService) checkInstanceRecordAccess(
	ctx context.Context, identity *auth.Identity, action string,
) error {
	if action == "read" {
		return nil
	}
	return checkInstanceAdmin(ctx, s.fence, s.accountRepo, identity, s.logger)
}

// checkInstanceAdmin reports whether identity is the instance's owner or admin
// (checkInstanceRecordAccess): an owner or admin of INSTANCE_ADMIN_ACCOUNT,
// acting in it, or — on an instance that names none — of the account it acts
// in. It is the rule for a change to a record the instance owns, and for the
// permissions on one (resourcePermissionService.canManagePermissions).
func checkInstanceAdmin(
	ctx context.Context, fence *AccountFence, accounts authrepos.AccountRepository, identity *auth.Identity,
	logger entities.Logger,
) error {
	account := fence.InstanceAdminAccount()
	if account == "" {
		account = identity.ActiveAccountID
	} else if identity.ActiveAccountID != account {
		return entities.ErrAccessDenied
	}
	if account == "" || accounts == nil {
		return entities.ErrAccessDenied
	}
	role, err := accounts.FindMemberRole(ctx, account, identity.AgentID)
	if err != nil {
		return accessUnchecked(ctx, logger, "role", err, "agentID", identity.AgentID, "account", account)
	}
	if role != "owner" && role != "admin" {
		return entities.ErrAccessDenied
	}
	return nil
}

// accessUnchecked logs a lookup of the caller's role or grant that failed, and
// returns entities.ErrAccessUnchecked in place of err. Every rail hands that
// error's text to its caller — a route, an MCP tool, a behavior that wraps it
// — and err names the agent, the account and the driver, so err stays in the
// log. It is not in the returned error's chain either: a cause that matched
// "not found" would turn the fault back into one.
func accessUnchecked(ctx context.Context, logger entities.Logger, lookup string, err error, fields ...any) error {
	if logger != nil {
		logger.Error(ctx, "the caller's access to a record could not be checked",
			append([]any{"lookup", lookup, "error", err}, fields...)...)
	}
	return entities.ErrAccessUnchecked
}

// checkMemberAccess is the per-member rule: the record's creator, an owner or
// admin of its account, a holder of a grant, or anyone for a record with no
// creator. A role does not open a read of a member-private record its fence
// closes to roles (AccountFence.closedToRoles).
//
// The creator is checked first: it needs no query, so a lookup that fails does
// not refuse the person who made the record. For anybody else a role or a
// grant that cannot be read is a fault to surface (accessUnchecked), never a
// refusal: a person who holds a grant would be told their record does not
// exist, with nothing logged.
func (s *resourceService) checkMemberAccess(
	ctx context.Context, identity *auth.Identity, entity *entities.Resource, action string,
) error {
	if entity.CreatedBy() == identity.AgentID {
		return nil
	}
	// Admin/owner bypass: only if the caller is admin/owner in the RESOURCE's account.
	// A notification is its recipient's alone and is never reached this way:
	// outside ACCOUNT_MODE=off it names the recipient's account, and an admin
	// of that account must still not read a member's notification.
	// Nor is a read of a member-private record. A change to one still is: who
	// changes or deletes a record by role is the same for every type.
	roleOpens := entity.TypeSlug() != NotificationTypeSlug &&
		(action != "read" || !s.fence.closedToRoles(entity))
	if entity.AccountID() != "" && roleOpens {
		role, err := s.accountRepo.FindMemberRole(ctx, entity.AccountID(), identity.AgentID)
		if err != nil {
			return accessUnchecked(ctx, s.logger, "role", err,
				"agentID", identity.AgentID, "account", entity.AccountID(), "resource", entity.GetID())
		}
		if role == "admin" || role == "owner" {
			return nil
		}
	}
	// Explicit permission grant, whoever made it: see closedToRoles.
	has, err := s.permRepo.HasPermission(ctx, entity.GetID(), identity.AgentID, action)
	if err != nil {
		return accessUnchecked(ctx, s.logger, "grant", err, "agentID", identity.AgentID, "resource", entity.GetID())
	}
	if has {
		return nil
	}
	// Backward compatibility: pre-migration resources with no owner. Once
	// the fence is armed a creatorless record is its account's, not every
	// caller's, and a read of a type that is not shared in the account keeps
	// the per-member rule — as a listing of it does (Copilot review
	// 6318165484). Who changes such a record is unchanged.
	if entity.CreatedBy() == "" && (action != "read" || !s.fence.Armed()) {
		return nil
	}
	return entities.ErrAccessDenied
}

func (s *resourceService) GetByID(
	ctx context.Context, id string,
) (*entities.Resource, error) {
	entity, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.checkInstanceAccess(ctx, entity, "read"); err != nil {
		return nil, err
	}
	return entity, nil
}

func (s *resourceService) List(
	ctx context.Context, typeSlug, cursor string, limit int, sort repositories.SortOptions,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	return s.repo.FindAllByType(ctx, typeSlug, cursor, limit, sort, s.buildVisibilityScope(ctx))
}

func (s *resourceService) ListByField(
	ctx context.Context, typeSlug, fieldName, fieldValue string,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	items, err := s.repo.FindAllByTypeAndField(ctx, typeSlug, fieldName, fieldValue)
	if err != nil {
		return repositories.PaginatedResponse[*entities.Resource]{}, err
	}
	return repositories.PaginatedResponse[*entities.Resource]{
		Data:    items,
		HasMore: false,
	}, nil
}

func (s *resourceService) ListFlat(
	ctx context.Context, typeSlug, cursor string, limit int, sort repositories.SortOptions,
) (repositories.PaginatedResponse[map[string]any], error) {
	return s.repo.FindAllByTypeFlat(ctx, typeSlug, cursor, limit, sort, s.buildVisibilityScope(ctx))
}

func (s *resourceService) GetFlat(
	ctx context.Context, typeSlug, id string,
) (map[string]any, error) {
	// Reuse GetByID for the access check — centralizes ErrAccessDenied
	// semantics so the flat path and entity path enforce ownership identically.
	entity, err := s.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	// Reject cross-type lookups: a URL like /resources/course/<id-of-a-product>
	// must not leak a product row through the course projection table. Without
	// this check, GetByID would approve access based on the product's ACL while
	// FindFlatByID queries the wrong table, risking data bleed if IDs collide.
	if entity.TypeSlug() != typeSlug {
		return nil, fmt.Errorf(
			"resource %q is of type %q, not %q: %w",
			id, entity.TypeSlug(), typeSlug, repositories.ErrNotFound,
		)
	}
	return s.repo.FindFlatByID(ctx, typeSlug, id)
}

func (s *resourceService) ListFlatWithFilters(
	ctx context.Context, typeSlug string, filters []repositories.FilterCondition,
	cursor string, limit int, sort repositories.SortOptions,
) (repositories.PaginatedResponse[map[string]any], error) {
	if err := s.checkAccountFilter(ctx, filters); err != nil {
		return repositories.PaginatedResponse[map[string]any]{}, err
	}
	scope := s.buildVisibilityScope(ctx)
	return s.repo.FindAllByTypeFlatWithFilters(ctx, typeSlug, filters, cursor, limit, sort, scope)
}

func (s *resourceService) ListWithFilters(
	ctx context.Context, typeSlug string, filters []repositories.FilterCondition,
	cursor string, limit int, sort repositories.SortOptions,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	if err := s.checkAccountFilter(ctx, filters); err != nil {
		return repositories.PaginatedResponse[*entities.Resource]{}, err
	}
	scope := s.buildVisibilityScope(ctx)
	return s.repo.FindAllByTypeWithFilters(ctx, typeSlug, filters, cursor, limit, sort, scope)
}

// checkAccountFilter refuses a listing that names, by an "eq" or "in"
// condition on the account column (namedAccounts), an account other than the one its caller answers for, once the
// read fence is armed. The armed fence reads the caller's account alone, so
// without the refusal such a listing answers with nothing and does not say
// why: a caller who is not a member of the named account is told so
// (entities.ErrNotAccountMember), and a member who works in another account
// is told that (entities.ErrAccountNotWorkedIn). The system — a caller that
// names no account — and a condition naming the instance's own account pass.
//
// Unarmed — ACCOUNT_MODE=off, or an instance whose old history is not adopted
// yet — nothing is refused: the repository then reads by the per-member rule,
// which has no account predicate, and answers a named account with the
// caller's own records in it, as it always did. Armed is read per listing.
func (s *resourceService) checkAccountFilter(ctx context.Context, filters []repositories.FilterCondition) error {
	if !s.fence.Armed() {
		return nil
	}
	scope := ScopeFromContext(ctx)
	if scope == nil || scope.AccountID == "" {
		return nil
	}
	for _, named := range namedAccounts(filters) {
		if named == scope.AccountID || named == InstanceAccountID {
			continue
		}
		return s.refuseNamedAccount(ctx, scope.AccountID, named)
	}
	return nil
}

// namedAccounts is every account id a listing's conditions name: an "eq" or
// "in" condition on the account column, however the field is spelled — the
// repository maps a field through utils.CamelToSnake, so accountId and
// account_id are the same column. An "in" value is a comma-separated list,
// and names each account in it. The repository applies no "in" operator and
// drops such a condition, so without the refusal the caller would get her own
// account's records under a filter that named another (finding wm-5ls9n3).
func namedAccounts(filters []repositories.FilterCondition) []string {
	var named []string
	for _, f := range filters {
		if f.DocumentProperty || utils.CamelToSnake(f.Field) != "account_id" {
			continue
		}
		switch f.Operator {
		case "eq":
			if f.Value != "" {
				named = append(named, f.Value)
			}
		case "in":
			for _, v := range strings.Split(f.Value, ",") {
				if v = strings.TrimSpace(v); v != "" {
					named = append(named, v)
				}
			}
		}
	}
	return named
}

// refuseNamedAccount is the refusal of a listing that names account named
// while its caller answers for account working: the caller is not a member of
// it, or is a member who works in another. It is an
// *entities.AccountFilterRefusal, which carries both accounts. A membership
// that cannot be read is logged, and the caller gets
// entities.ErrAccountFilterUnchecked, which names neither the agent nor the
// driver's error.
func (s *resourceService) refuseNamedAccount(ctx context.Context, working, named string) error {
	refusal := &entities.AccountFilterRefusal{Kind: entities.ErrAccountNotWorkedIn, Named: named, WorkingIn: working}
	identity := auth.AgentFromCtx(ctx)
	if identity == nil {
		refusal.Reason = fmt.Sprintf("this connection answers for account %s, not %s", working, named)
		return refusal
	}
	role := ""
	if s.accountRepo != nil {
		var err error
		if role, err = s.accountRepo.FindMemberRole(ctx, named, identity.AgentID); err != nil {
			if s.logger != nil {
				s.logger.Error(ctx, "a listing names an account whose membership could not be read",
					"agentID", identity.AgentID, "account", named, "error", err)
			}
			return entities.ErrAccountFilterUnchecked
		}
	}
	if role == "" {
		refusal.Kind = entities.ErrNotAccountMember
		refusal.Reason = fmt.Sprintf("you are not a member of account %s, so its records are not yours to read", named)
		return refusal
	}
	// No signed-in route changes the account a person works in (bead
	// wm-5dkrq3), so the refusal does not tell her to work in the named one;
	// it says what she can do (finding wm-qhlyz3).
	refusal.Reason = fmt.Sprintf("you are working in account %s, not %s; a listing reads only the account "+
		"you are working in, so leave the account out to read %s's records", working, named, working)
	return refusal
}

// ListByIDs reads the named resources through the repository's
// ResourceIDFinder, with the same visibility scope a listing applies. A
// repository without that read is an error, never an empty answer.
func (s *resourceService) ListByIDs(
	ctx context.Context, typeSlug string, ids []string,
) ([]*entities.Resource, error) {
	finder, ok := s.repo.(repositories.ResourceIDFinder)
	if !ok {
		return nil, fmt.Errorf("the resource repository cannot read resources of type %q by id", typeSlug)
	}
	return finder.FindAllByTypeAndIDs(ctx, typeSlug, ids, s.buildVisibilityScope(ctx))
}

var _ ResourceIDLister = (*resourceService)(nil)

func (s *resourceService) Update(
	ctx context.Context, cmd UpdateResourceCommand,
) (*entities.Resource, error) {
	ctx, err := enterResourceCall(ctx)
	if err != nil {
		return nil, err
	}
	// Seed a per-call scratch bag shared by every behavior hook in this update
	// (see withBehaviorScratch / BehaviorScratch for why per-call, not per-behavior).
	attemptCtx := withBehaviorScratch(ctx)
	attempt, err := s.updateOnce(attemptCtx, cmd)
	if attempt.committing && errors.Is(err, domain.ErrConcurrencyConflict) {
		// This write's own commit conflicted, so the row may be stale
		// (wm-9sep4a). Heal it, but never restart: cmd.Data may have been
		// computed by the caller from the stale row, and committing it over
		// the healed row would undo what the heal applied. The conflict is
		// returned; see resource_heal.go.
		if b := writeBatchFrom(ctx); b != nil {
			// Inside a WriteBatch chunk a heal would join the chunk's
			// transaction and be rolled back with this failed item. The chunk
			// heals the row once it has rolled back (healChunkConflicts).
			return nil, b.conflicted(cmd.ID, attempt.loadedSeq, err)
		}
		return nil, s.healForRetry(ctx, cmd.ID, attempt, err)
	}
	if err != nil {
		return nil, err
	}
	entity, behavior := attempt.entity, attempt.behavior

	// Inside a WriteBatch chunk this runs once the chunk has committed.
	s.afterCommit(attemptCtx, func(ctx context.Context) {
		if err := behavior.AfterUpdate(ctx, entity); err != nil {
			s.logger.Error(ctx, "behavior AfterUpdate failed", "id", entity.GetID(), "error", err)
		}
		s.logger.Info(ctx, "resource updated", "id", entity.GetID())
	})
	return entity, nil
}

// writeAttempt is one Update or Delete attempt, from the load to the commit.
type writeAttempt struct {
	entity   *entities.Resource
	behavior entities.ResourceBehavior
	// loadedSeq is the version the row said the aggregate was at when the
	// attempt loaded it. A conflict on commit heals from here.
	loadedSeq int
	// committing is set when the attempt reached its own commit, so an error
	// after it came from committing THIS aggregate. A concurrency conflict a
	// Before hook returns — a child write's, say — leaves it unset, and is
	// never taken for drift on this row (wm-9sep4a review). It is a field
	// rather than a tag on the error because a child written through this
	// same service would carry the same tag up through the hook's wrapping.
	committing bool
	// storeSeq is the event store's version of the aggregate, read right
	// BEFORE the load, or -1 when that read failed or was not taken. Only
	// Delete reads it, since only Delete restarts. It is the restart's basis:
	// events up to it were appended before this attempt began, so they are
	// drift the restart may build on; an event after it was appended by a
	// writer racing this attempt, whose change a restart would overwrite.
	// Reading it after the load would count a writer that appends between the
	// two reads as drift (wm-9sep4a review).
	storeSeq int
}

// storeBasis reads the event store's version of id, the restart's basis (see
// writeAttempt.storeSeq). It must run before the attempt loads the row. A
// failed read returns -1 with the error: it does not fail the write, it only
// rules out a restart.
func (s *resourceService) storeBasis(ctx context.Context, id string) (int, error) {
	v, err := s.eventStore.GetCurrentVersion(ctx, id)
	if err != nil {
		return -1, err
	}
	return v, nil
}

// loadedAttempt starts a writeAttempt for the loaded entity on the basis
// storeBasis read before the load, and logs a failed basis read once the load
// has shown the resource exists.
func (s *resourceService) loadedAttempt(
	ctx context.Context, entity *entities.Resource, storeSeq int, basisErr error,
) writeAttempt {
	if basisErr != nil {
		s.logger.Warn(ctx, "read the event store version; a conflict on this write will not restart it",
			"id", entity.GetID(), "error", basisErr)
	}
	return writeAttempt{entity: entity, loadedSeq: entity.GetSequenceNo(), storeSeq: storeSeq}
}

// updateOnce runs the Update attempt: load, access check, BeforeUpdate, schema
// validation, staging and commit. It returns the attempt with loadedSeq set and
// committing marking whether the error came from the commit, so the caller can
// heal. An Update is never restarted, so it reads no restart basis.
func (s *resourceService) updateOnce(
	ctx context.Context, cmd UpdateResourceCommand,
) (writeAttempt, error) {
	var attempt writeAttempt
	entity, err := s.repo.FindByID(ctx, cmd.ID)
	if err != nil {
		return attempt, err
	}
	attempt = writeAttempt{entity: entity, loadedSeq: entity.GetSequenceNo(), storeSeq: -1}

	if err := s.checkInstanceAccess(ctx, entity, "modify"); err != nil {
		return attempt, err
	}

	rt, err := s.typeRepo.FindBySlug(ctx, entity.TypeSlug())
	if err != nil {
		return attempt, fmt.Errorf("resource type %q not found: %w", entity.TypeSlug(), err)
	}

	behavior := s.behaviorFor(ctx, rt)
	attempt.behavior = behavior

	data := cmd.Data
	if cmd.KeepStatus {
		if data, err = withStoredStatus(entity, data); err != nil {
			return attempt, err
		}
	}
	data, err = behavior.BeforeUpdate(ctx, entity, data, rt)
	if err != nil {
		return attempt, fmt.Errorf("behavior BeforeUpdate rejected: %w", err)
	}

	if err := validateAgainstSchema(rt.Schema(), data); err != nil {
		return attempt, fmt.Errorf("schema validation failed: %w", err)
	}

	refProps := s.referencePropsFor(rt)

	// Extract reference triples for atomic UoW commit alongside the entity.
	// BuildResourceGraph below consumes the original data (refs intact), so
	// the stripping variant would just throw away its marshaled output.
	newRefs, err := ExtractReferenceTriples(data, refProps)
	if err != nil {
		return attempt, fmt.Errorf("failed to parse resource data: %w", err)
	}

	graphData, err := BuildResourceGraph(data, refProps, entity.GetID(), rt.Name(), rt.Context())
	if err != nil {
		return attempt, fmt.Errorf("failed to build resource graph: %w", err)
	}

	if err := s.stageUpdate(ctx, entity, behavior, graphData, refProps, newRefs); err != nil {
		return attempt, err
	}
	attempt.committing = true
	return attempt, s.commitResource(ctx, entity, "resource update")
}

func (s *resourceService) Delete(
	ctx context.Context, cmd DeleteResourceCommand,
) error {
	ctx, err := enterResourceCall(ctx)
	if err != nil {
		return err
	}
	attempt, err := s.deleteOnce(ctx, cmd, false)
	if attempt.committing && errors.Is(err, domain.ErrConcurrencyConflict) {
		// This delete's own commit conflicted, so the row may be stale
		// (wm-9sep4a). Unlike Update, Delete carries no caller-built payload,
		// so it may restart once from the load; see resource_heal.go. A
		// conflict a BeforeDelete cascade returns is a child's, and is
		// returned unchanged below.
		if b := writeBatchFrom(ctx); b != nil {
			// Inside a WriteBatch chunk there is no heal and no restart: the
			// heal would be rolled back with the chunk, and the restart's load
			// would not see it. The chunk heals the row once it has rolled
			// back (healChunkConflicts), and the caller retries the batch.
			return b.conflicted(cmd.ID, attempt.loadedSeq, err)
		}
		if healErr := s.healForRestart(ctx, cmd.ID, attempt, err); healErr != nil {
			return healErr
		}
		// The one restart; deleteOnce never heals.
		attempt, err = s.deleteOnce(ctx, cmd, true)
		if err == nil && attempt.entity == nil {
			// The heal applied a deletion another request recorded. The intent
			// is met, and that request ran AfterDelete, so it does not run again.
			s.logger.Info(ctx, "resource was already deleted", "id", cmd.ID)
			return nil
		}
	}
	if err != nil {
		return err
	}

	// Inside a WriteBatch chunk this runs once the chunk has committed.
	s.afterCommit(ctx, func(ctx context.Context) {
		if err := attempt.behavior.AfterDelete(ctx, attempt.entity); err != nil {
			s.logger.Error(ctx, "behavior AfterDelete failed", "id", attempt.entity.GetID(), "error", err)
		}
		s.logger.Info(ctx, "resource deleted", "id", cmd.ID)
	})
	return nil
}

// deleteOnce runs one Delete attempt: load, access check, BeforeDelete, staging
// and commit. On a commit conflict it returns the attempt with loadedSeq set,
// so the caller can heal. On the restarted attempt a load that finds the
// resource gone returns an attempt with no entity and no error: the heal
// applied another request's deletion.
func (s *resourceService) deleteOnce(
	ctx context.Context, cmd DeleteResourceCommand, restarted bool,
) (writeAttempt, error) {
	var attempt writeAttempt
	storeSeq, basisErr := s.storeBasis(ctx, cmd.ID)
	entity, err := s.repo.FindByID(ctx, cmd.ID)
	if err != nil {
		if restarted && errors.Is(err, repositories.ErrNotFound) {
			return attempt, nil
		}
		return attempt, err
	}
	attempt = s.loadedAttempt(ctx, entity, storeSeq, basisErr)

	if err := s.checkInstanceAccess(ctx, entity, "delete"); err != nil {
		return attempt, err
	}

	rt, rtErr := s.typeRepo.FindBySlug(ctx, entity.TypeSlug())
	if rtErr != nil {
		s.logger.Warn(ctx, "resource type not found for delete behavior",
			"type", entity.TypeSlug(), "error", rtErr)
	}
	behavior := s.behaviorFor(ctx, rt)
	attempt.behavior = behavior

	if err := behavior.BeforeDelete(ctx, entity); err != nil {
		return attempt, fmt.Errorf("behavior BeforeDelete rejected: %w", err)
	}

	if err := s.stageDelete(ctx, entity); err != nil {
		return attempt, err
	}
	attempt.committing = true
	return attempt, s.commitResource(ctx, entity, "resource deletion")
}

// stageUpdate records an update's events on entity: the new data, the triple
// diff, Resource.Published, and whatever BeforeUpdateCommit adds.
func (s *resourceService) stageUpdate(
	ctx context.Context, entity *entities.Resource, behavior entities.ResourceBehavior,
	graphData json.RawMessage, refProps []ReferencePropertyDef, newRefs []repositories.Triple,
) error {
	if err := entity.Update(graphData); err != nil {
		return fmt.Errorf("failed to update resource: %w", err)
	}

	if err := s.reconcileTriples(ctx, entity, refProps, newRefs); err != nil {
		return err
	}

	published := entities.ResourcePublished{}.With(entity.TypeSlug(), entity.AccountID())
	if err := entity.RecordEvent(published, published.EventType()); err != nil {
		return fmt.Errorf("failed to record resource published event: %w", err)
	}

	if err := behavior.BeforeUpdateCommit(ctx, entity); err != nil {
		return fmt.Errorf("behavior BeforeUpdateCommit rejected: %w", err)
	}
	return nil
}

// stageDelete records a deletion's events on entity: Resource.Deleted, a
// TripleDeleted for every triple the resource holds, and Resource.Published.
func (s *resourceService) stageDelete(ctx context.Context, entity *entities.Resource) error {
	if err := entity.MarkDeleted(); err != nil {
		return fmt.Errorf("failed to mark resource deleted: %w", err)
	}

	// Record TripleDeleted events for all existing triples on this resource.
	existing, err := s.tripleRepo.FindBySubject(ctx, entity.GetID())
	if err != nil {
		return fmt.Errorf("failed to load triples for deletion cleanup: %w", err)
	}
	for _, t := range existing {
		ev := entities.TripleDeleted{}.With(entity.GetID(), t.Predicate, t.Object, entity.AccountID())
		if err := entity.RecordEvent(ev, ev.EventType()); err != nil {
			return fmt.Errorf("failed to record triple deleted event: %w", err)
		}
	}

	published := entities.ResourcePublished{}.With(entity.TypeSlug(), entity.AccountID())
	if err := entity.RecordEvent(published, published.EventType()); err != nil {
		return fmt.Errorf("failed to record resource published event: %w", err)
	}
	return nil
}

// commitResource commits entity's recorded events in a unit of work. what
// names the write in the error ("resource update", "resource deletion").
func (s *resourceService) commitResource(ctx context.Context, entity *entities.Resource, what string) error {
	uow := esapp.NewSimpleUnitOfWork(s.commitTargets(ctx))
	if err := uow.Track(entity); err != nil {
		return fmt.Errorf("failed to track resource: %w", err)
	}
	if err := uow.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit %s: %w", what, err)
	}
	return nil
}

// reconcileTriples diffs existing triples against new references and records
// TripleCreated/TripleDeleted events on the entity for atomic UoW commit.
func (s *resourceService) reconcileTriples(
	ctx context.Context,
	entity *entities.Resource,
	refProps []ReferencePropertyDef,
	newRefs []repositories.Triple,
) error {
	existing, err := s.tripleRepo.FindBySubject(ctx, entity.GetID())
	if err != nil {
		return fmt.Errorf("failed to load existing triples for reconciliation: %w", err)
	}
	schemaPredicates := make(map[string]bool, len(refProps))
	for _, rp := range refProps {
		schemaPredicates[rp.PredicateIRI] = true
	}

	newSet := make(map[string]bool, len(newRefs))
	for _, ref := range newRefs {
		newSet[ref.Predicate+"|"+ref.Object] = true
	}
	existingSet := make(map[string]bool, len(existing))
	for _, t := range existing {
		existingSet[t.Predicate+"|"+t.Object] = true
	}

	for _, t := range existing {
		if !schemaPredicates[t.Predicate] {
			continue
		}
		if !newSet[t.Predicate+"|"+t.Object] {
			ev := entities.TripleDeleted{}.With(entity.GetID(), t.Predicate, t.Object, entity.AccountID())
			if err := entity.RecordEvent(ev, ev.EventType()); err != nil {
				return fmt.Errorf("failed to record triple deleted event: %w", err)
			}
		}
	}
	for _, ref := range newRefs {
		if !existingSet[ref.Predicate+"|"+ref.Object] {
			ev := entities.TripleCreated{}.With(entity.GetID(), ref.Predicate, ref.Object, entity.AccountID())
			if err := entity.RecordEvent(ev, ev.EventType()); err != nil {
				return fmt.Errorf("failed to record triple created event: %w", err)
			}
		}
	}
	return nil
}

// schemaResourceID is a stable, in-memory identifier for the compiled schema.
// It is an absolute URI so the validator never resolves a relative name against
// the process working directory — doing so leaked a host file path (e.g.
// file:///…/schema.json#) into error messages (issue #381).
const schemaResourceID = "mem://weos/resource-schema"

// validationError is a client-input validation failure carrying a clean,
// caller-facing message. It satisfies errors.Is(err, ErrValidation) so callers
// (e.g. HTTP handlers) still map it to a 4xx, while Error() stays human-readable
// and free of validator internals or host paths (issue #381).
type validationError struct{ msg string }

func (e *validationError) Error() string { return e.msg }

func (e *validationError) Is(target error) bool { return target == ErrValidation }

func validateAgainstSchema(schema, data json.RawMessage) error {
	if len(schema) == 0 {
		return nil
	}

	var schemaDoc any
	if err := json.Unmarshal(schema, &schemaDoc); err != nil {
		return fmt.Errorf("invalid schema JSON: %w", err)
	}

	c := jsonschema.NewCompiler()
	if err := c.AddResource(schemaResourceID, schemaDoc); err != nil {
		return fmt.Errorf("invalid schema: %w", err)
	}
	sch, err := c.Compile(schemaResourceID)
	if err != nil {
		return fmt.Errorf("failed to compile schema: %w", err)
	}

	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return &validationError{msg: fmt.Sprintf("data is not valid JSON: %v", err)}
	}
	if err := sch.Validate(v); err != nil {
		var ve *jsonschema.ValidationError
		if errors.As(err, &ve) {
			return &validationError{msg: humanizeSchemaError(ve)}
		}
		// Defensive: an unexpected validator error still reads as a validation
		// failure to the caller, without leaking internals.
		return &validationError{msg: "data does not match the resource type schema"}
	}
	return nil
}

// humanizeSchemaError turns a JSON Schema validation failure into a concise,
// actionable message that names the offending field (rooted at the "data"
// argument) and summarizes each violation — never the raw library rendering.
func humanizeSchemaError(ve *jsonschema.ValidationError) string {
	violations := collectSchemaViolations(ve)
	switch len(violations) {
	case 0:
		return "data does not match the resource type schema"
	case 1:
		return violations[0]
	default:
		return "data does not match the resource type schema: " + strings.Join(violations, "; ")
	}
}

// collectSchemaViolations flattens the validation-error tree to its leaf causes
// and renders each as a short, field-qualified sentence (deduplicated).
func collectSchemaViolations(ve *jsonschema.ValidationError) []string {
	var out []string
	seen := make(map[string]bool)
	var walk func(e *jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) > 0 {
			for _, c := range e.Causes {
				walk(c)
			}
			return
		}
		msg := describeSchemaViolation(e)
		if !seen[msg] {
			seen[msg] = true
			out = append(out, msg)
		}
	}
	walk(ve)
	return out
}

func describeSchemaViolation(e *jsonschema.ValidationError) string {
	field := dataFieldRef(e.InstanceLocation)
	switch k := e.ErrorKind.(type) {
	case *kind.Type:
		return fmt.Sprintf("%s must be %s, but got %s", field, wantTypePhrase(k.Want), k.Got)
	case *kind.Required:
		if len(k.Missing) == 1 {
			return fmt.Sprintf("%s is missing required property %q", field, k.Missing[0])
		}
		return fmt.Sprintf("%s is missing required properties: %s", field, strings.Join(k.Missing, ", "))
	case *kind.Enum:
		return fmt.Sprintf("%s must be one of %s", field, enumValues(k.Want))
	default:
		keyword := "schema"
		if path := e.ErrorKind.KeywordPath(); len(path) > 0 {
			keyword = path[0]
		}
		return fmt.Sprintf("%s does not satisfy the %q constraint", field, keyword)
	}
}

// dataFieldRef renders a JSON instance location as a caller-facing reference
// rooted at the "data" argument: [] -> "data", ["name"] -> "data.name".
func dataFieldRef(loc []string) string {
	if len(loc) == 0 {
		return "data"
	}
	var b strings.Builder
	b.WriteString("data")
	for _, seg := range loc {
		b.WriteByte('.')
		b.WriteString(seg)
	}
	return b.String()
}

func wantTypePhrase(want []string) string {
	if len(want) == 1 && want[0] == "object" {
		return "a JSON object"
	}
	return strings.Join(want, " or ")
}

func enumValues(want []any) string {
	parts := make([]string, 0, len(want))
	for _, v := range want {
		parts = append(parts, fmt.Sprintf("%v", v))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
