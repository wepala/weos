package application

import (
	"context"

	"github.com/open-feature/go-sdk/openfeature"

	appagents "github.com/wepala/weos/v3/application/agents"
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	infraagents "github.com/wepala/weos/v3/infrastructure/agents"
	"github.com/wepala/weos/v3/infrastructure/auth"
	"github.com/wepala/weos/v3/infrastructure/database/gorm"
	"github.com/wepala/weos/v3/infrastructure/email"
	"github.com/wepala/weos/v3/infrastructure/events"
	"github.com/wepala/weos/v3/infrastructure/graph"
	"github.com/wepala/weos/v3/infrastructure/logging"
	storageprovider "github.com/wepala/weos/v3/infrastructure/storage/provider"
	"github.com/wepala/weos/v3/internal/config"

	authapp "github.com/akeemphilbert/pericarp/pkg/auth/application"
	authrepos "github.com/akeemphilbert/pericarp/pkg/auth/domain/repositories"
	authgorm "github.com/akeemphilbert/pericarp/pkg/auth/infrastructure/database/gorm"
	"github.com/gorilla/sessions"
	"go.uber.org/fx"
)

// Module provides all application dependencies.
// It accepts a Config parameter that must be provided by the calling application.
func Module(cfg config.Config, registry *PresetRegistry) fx.Option {
	if registry == nil {
		panic("application.Module: PresetRegistry must not be nil — use presets.NewDefaultRegistry()")
	}
	return fx.Module("application",
		// Provide the config and preset registry to all providers
		fx.Provide(func() config.Config {
			return cfg
		}),
		fx.Provide(func() *PresetRegistry {
			return registry
		}),

		// Logging providers
		fx.Provide(logging.ProvideZapLogger),
		fx.Provide(logging.ProvideLogger),

		// pericarp's process-wide dispatch defaults: a projection that fails
		// after its event is stored logs through the logger above, and each
		// event's synchronous projection is bounded by EVENT_DISPATCH_TIMEOUT_SECONDS.
		// Invoked first, ahead of every invoke that can commit an event
		// (ensureBuiltInResourceTypes, the preset reconciles), so no commit in
		// any entrypoint built from this module dispatches without them. The
		// app's OnStop takes them back out, and so does a failure later in
		// fx.New, when OnStop never runs.
		dispatchDefaultsOption(),

		// Event dispatcher provider
		fx.Provide(events.ProvideEventDispatcher),

		// Database providers
		fx.Provide(gorm.ProvideGormDB),

		// Event store provider, decorated so a commit wakes the background
		// subscribers: on SQLite via NotifyingEventStore + the in-process
		// notifier, on Postgres a pass-through (the store NOTIFYs itself).
		fx.Provide(gorm.ProvideEventStore),
		fx.Decorate(DecorateNotifyingEventStore),

		// Session store provider (for pericarp auth integration)
		fx.Provide(func(cfg config.Config) sessions.Store {
			return sessions.NewCookieStore([]byte(cfg.SessionSecret))
		}),

		// Repository providers
		fx.Provide(gorm.ProvideResourceTypeRepository),
		fx.Provide(gorm.ProvideProjectionManager),
		fx.Provide(gorm.ProvideResourceRepository),
		fx.Provide(gorm.ProvideSidebarSettingsRepository),
		fx.Provide(gorm.ProvideRoleSettingsRepository),
		fx.Provide(gorm.ProvideRoleResourceAccessRepository),
		fx.Provide(gorm.ProvideTripleRepository),
		// The store transaction a WriteBatch chunk runs in: N resource writes
		// and their synchronous projections, committed once (wm-l8jtn8).
		fx.Provide(gorm.ProvideWriteTransactor),
		fx.Provide(gorm.ProvideResourcePermissionRepository),
		// Account erasure (story wm-kb6sg.3): the lock that tells a deletion
		// in progress from a suspension, and the one purger allowed to delete
		// event rows — the Article I exception, confined to that type.
		fx.Provide(gorm.ProvideAccountErasureLocks),
		fx.Provide(gorm.ProvideAccountPurger),

		// Optional knowledge-graph stores (Oxigraph over SPARQL HTTP, an
		// embedded on-disk store, or — in multi-tenant per-account mode — one
		// embedded store per account). When not configured, the resolver wraps a
		// nop store so downstream projectors and MCP tools become silent no-ops.
		// Flavors contribute per-account store migrations with
		// AsGraphStoreMigration.
		fx.Provide(graph.ProvideKnowledgeGraphStoresFx),

		// Auth repositories (from pericarp)
		fx.Provide(authgorm.NewAgentRepository),
		fx.Provide(authgorm.NewCredentialRepository),
		fx.Provide(authgorm.NewAuthSessionRepository),
		fx.Provide(authgorm.NewAccountRepository),
		fx.Provide(authgorm.NewInviteRepository),
		fx.Provide(authgorm.NewPasswordCredentialRepository),

		// Auth infrastructure
		fx.Provide(ProvideOAuthProviderRegistry),
		fx.Provide(ProvideAuthorizationChecker),
		fx.Provide(ProvideAuthenticationService),
		fx.Provide(ProvideSessionManager),
		// Trusted-issuer sign-in (story wm-63gg0.2): whom an accepted login
		// assertion signs in, with owner binding by email whether or not the
		// instance has an allowlist.
		fx.Provide(gorm.ProvideCredentialEmailQuery),
		fx.Provide(gorm.ProvideCredentialRowDeleter),
		fx.Provide(gorm.ProvideSignInLock),
		fx.Provide(ProvideAssertedSignIn),
		fx.Provide(auth.ProvideInviteTokenService),
		fx.Provide(func(
			invites authrepos.InviteRepository,
			agents authrepos.AgentRepository,
			accounts authrepos.AccountRepository,
			creds authrepos.CredentialRepository,
			tokenSvc authapp.InviteTokenService,
			logger entities.Logger,
		) *authapp.InviteService {
			return authapp.NewInviteService(invites, agents, accounts, creds, tokenSvc,
				authapp.WithInviteLogger(logger),
			)
		}),

		// Resource behavior registries (must come before ProvideResourceService).
		// The lazy resource writer breaks the construction cycle between
		// ResourceService and ResourceBehaviorRegistry; WireResourceWriter
		// (fx.Invoke below) installs the real service into it at startup.
		fx.Provide(newLazyResourceWriter),
		fx.Provide(ProvideResourceBehaviorRegistry),
		fx.Provide(ProvideBehaviorMetaRegistry),
		fx.Provide(ProvidePresetHTTPHandlers),
		fx.Provide(gorm.ProvideBehaviorSettingsRepository),

		// Feature flags (epic #480). The resolver owns the per-caller cache
		// and IS the in-process invalidator — on SQLite that is the complete
		// implementation, not a fallback, because SQLite is single-process by
		// construction. ProvideFeatureCacheInvalidator wraps it with a
		// Postgres broadcast only when the deployment can actually have
		// replicas.
		fx.Provide(fx.Annotate(
			NewFeatureRegistry,
			fx.ParamTags(``, ``, ``, `group:"feature_declarations"`),
		)),
		fx.Provide(AsFeatureDeclarations(CoreFeatureDeclarations)),
		fx.Provide(gorm.ProvideFeatureSettingsRepository),
		fx.Provide(gorm.ProvideFeatureGrantRepository),
		fx.Provide(gorm.ProvideAccountMemberQuery),
		fx.Provide(gorm.ProvideAccountMemberDirectory),
		fx.Provide(gorm.ProvideAccountUsageReader),
		fx.Provide(gorm.ProvideAccountMembershipAudit),
		fx.Provide(NewFeatureResolver),
		fx.Provide(ProvideFeatureCacheInvalidator),
		fx.Provide(NewFeatureProvider),
		fx.Provide(RegisterFeatureProvider),
		// fx builds only what something depends on. Without this Invoke the
		// provider is never constructed and never registered, so the OpenFeature
		// domain falls through to the SDK's no-op provider and every evaluation
		// silently returns the caller's default.
		fx.Invoke(func(*openfeature.Client) {}),
		fx.Provide(NewFeatureService),
		fx.Provide(NewFeatureAdminService),

		// Email sender
		fx.Provide(email.ProvideEmailSender),

		// LinkRegistry seeded from preset.Links + package-init RegisterLink calls.
		// Both entry points converge here so the service wiring sees one
		// authoritative registry. Also exposed as a repositories.LinkSource so
		// the projection manager can replay link refs after schema re-parse.
		fx.Provide(buildLinkRegistry),
		fx.Provide(func(r *LinkRegistry) repositories.LinkSource { return r }),
		fx.Provide(ProvideLinkActivator),

		// Service providers
		fx.Provide(ProvideResourceTypeService),
		// The account fence (ACCOUNT_MODE): the account of a write that named
		// none, and whether the instance's history is fully owned.
		fx.Provide(gorm.ProvideAccountFenceReader),
		fx.Provide(ProvideAccountFence),
		// Background work once per account across processes: the job lease
		// table and the runner over it (ForEachAccount, Acquire).
		fx.Provide(gorm.ProvideJobLeaseRepository),
		// The partition of a cell (CELL_ID): the account -> cell record and
		// the one question every rail asks of it. No CELL_ID, no partition.
		fx.Provide(gorm.ProvideAccountCellRepository),
		fx.Provide(ProvideAccountPartition),
		fx.Provide(ProvideSignInCell),
		fx.Provide(ProvideJobRunner),
		fx.Invoke(func(r *JobRunner, p AccountPartition) { r.WithPartition(p) }),
		// On a cell, every account that signs in with no cell is recorded on it.
		fx.Decorate(recordNewAccountsOnCell),
		// The read half of the fence: the repository fences every scoped read
		// by account once the fence is armed.
		fx.Invoke(wireReadFence),
		fx.Provide(ProvideResourceService),
		fx.Provide(ProvideResourcePermissionService),
		fx.Provide(ProvideKnowledgeGraphService),
		fx.Provide(storageprovider.ProvideFileService),
		fx.Provide(ProvideAccountErasureService),
		// Operator backfill of the owner on ownerless resources (wm-4kdhro),
		// behind `weos maintenance assign-owner`.
		fx.Provide(ProvideOwnerBackfillService),
		// Operator move of the resources of an account with no members
		// (wm-c7xehr), behind `weos maintenance adopt-account`.
		fx.Provide(ProvideAccountAdoptionService),
		// Generic notification store + inbox (#427): production and mark-read
		// route through ResourceService, so writes hit the behavior/event
		// pipeline and inbox reads inherit the ownership visibility scope.
		fx.Provide(ProvideAccountNotificationService),

		// Install the real ResourceService into the lazy writer proxy now that
		// both exist. Behaviors close over the proxy at factory time; this
		// invoke must run before any hook can be called.
		fx.Invoke(WireResourceWriter),

		// Subscribe the synchronous, critical read-model projections (resource,
		// resource-type, triple) — the SPA depends on these being written before
		// the POST returns.
		fx.Invoke(subscribeEventHandlers),

		// Ensure built-in resource types and projection tables at startup
		fx.Invoke(ensureBuiltInResourceTypes),
		fx.Invoke(ensureProjectionTables),

		// Background subscriber runtime (epic #365): checkpoint/parking stores,
		// the Manager, and the lifecycle hook that runs/drains workers. Always
		// constructed; only runs background processing when
		// WorkerConfig.RunInProcess is set (the serve command enables it).
		WorkerModule(),
		// Peripheral handlers run as background subscriber groups, off the write
		// path: Oxigraph knowledge-graph sync (only when configured) and
		// reverse-reference display-value denormalization.
		fx.Provide(AsSubscriberGroups(ProvideOxigraphGroup)),
		fx.Provide(AsSubscriberGroups(ProvideDisplayValuesGroup)),
		// Memory consolidation (epic #386): the BYOK LLM port (ADK/Gemini when
		// configured, nil otherwise) and the background policy that distills
		// episodic events into fact resources with PROV-O provenance.
		fx.Provide(infraagents.ProvideADKConfig),
		fx.Provide(ProvideFactExtractor),
		// The journal that makes an episode's fact writes resumable under the
		// group's at-least-once checkpoint (wm-56nzax.5).
		fx.Provide(gorm.ProvideConsolidationJournal),
		fx.Provide(AsSubscriberGroups(ProvideConsolidationGroup)),
		// Working memory: just-written facts read from the synchronous SQL
		// projection so recall sees them before the graph checkpoint catches up.
		fx.Provide(NewWorkingMemory),
		// Lexical recall (epic #386): a full-text index over resource text
		// literals (SQLite FTS5, PostgreSQL tsvector — wm-irqzji), maintained
		// by a checkpointed subscriber; search degrades to graph label search
		// where the index is inactive.
		fx.Provide(gorm.ProvideLexicalIndex),
		// The read half of the fence on search: once armed, a keyword search
		// reads only what a listing of the same caller reads.
		fx.Invoke(wireLexicalReadFence),
		fx.Provide(AsSubscriberGroups(ProvideLexicalGroup)),
		fx.Provide(NewLexicalSearch),
		// Episodic recall (epic #409): scoped, deterministic queries over the
		// event store — time-windowed, filterable, paginated. Read-side only.
		// The event-reference projection ("event-references" subscriber)
		// records which resources each event touches; recall joins it in.
		// The log is fenced as it is built (provideFencedEventLog), so a
		// command that never recalls an episode never builds it.
		fx.Provide(provideFencedEventLog),
		fx.Provide(gorm.ProvideEventReferenceRepository),
		fx.Provide(AsSubscriberGroups(ProvideEventReferenceGroup)),
		fx.Provide(NewEpisodicRecall),
		// In-app agent skills (epic #397): declarative agent-skill resources
		// loaded into a registry the orchestrator builds sub-agents from;
		// invalidated on skill resource events so changes apply live.
		fx.Provide(NewSkillRegistry),
		fx.Invoke(subscribeSkillRegistry),
		// The in-app agent: a coordinator that routes requests to skill
		// sub-agents. Unconfigured (no LLM key) it degrades to a clear
		// "not configured" signal. The tool surface is wired by the serve
		// command once the MCP server exists.
		fx.Provide(infraagents.ProvideOrchestrator),
		fx.Provide(func(o *appagents.Orchestrator) ConversationalAgent { return o }),
		fx.Invoke(func(
			o *appagents.Orchestrator, r *SkillRegistry, rs ResourceService,
			client *openfeature.Client, features *FeatureRegistry, logger entities.Logger,
		) {
			o.SetSkillSource(r.Skills)
			// A gated skill is not offered to the coordinator and cannot be
			// named directly (#485). Wired here rather than left to a caller
			// for the reason #481 learned the hard way: a gate nothing depends
			// on is a gate that never runs.
			o.SetSkillGate(SkillFeatureGate(client, features, logger))
			// Completed turns become note resources — the episodic memory
			// that #386 consolidation distills facts from.
			o.SetEpisodeRecorder(RecordAgentTurn(rs))
		}),
	)
}

func ensureProjectionTables(params struct {
	fx.In
	ProjMgr repositories.ProjectionManager
}) error {
	return params.ProjMgr.EnsureExistingTables(context.Background())
}

// buildLinkRegistry seeds a process-local LinkRegistry from two sources:
// every link declared in a registered preset's PresetDefinition.Links slice,
// and every link added to DefaultLinkRegistry() via application.RegisterLink
// before the Fx container starts up. The same (SourceType, PropertyName)
// key dedups within the registry — last write wins — so a preset-declared
// link is effectively replaced if a package-init RegisterLink for the same
// key runs later.
func buildLinkRegistry(registry *PresetRegistry, logger entities.Logger) *LinkRegistry {
	out := NewLinkRegistry()
	if registry != nil {
		for _, def := range registry.List() {
			for _, link := range def.Links {
				if err := out.Add(link); err != nil {
					if logger != nil {
						logger.Error(context.Background(),
							"invalid preset link definition ignored",
							"preset", def.Name, "error", err)
					}
				}
			}
		}
	}
	for _, link := range DefaultLinkRegistry().All() {
		if err := out.Add(link); err != nil {
			if logger != nil {
				logger.Error(context.Background(),
					"invalid RegisterLink definition ignored",
					"error", err)
			}
		}
	}
	return out
}

// ProvideLinkActivator constructs the activator used to reconcile link
// definitions after resource types are installed. It depends on the
// ProjectionManager and the ResourceTypeRepository because activation needs
// to know which types are installed (repo) and where to add FK columns
// (projection manager). Returns an error (surfaced by Fx) if any dependency
// is missing — preferable to a runtime panic in Reconcile.
func ProvideLinkActivator(params struct {
	fx.In
	Registry *LinkRegistry
	ProjMgr  repositories.ProjectionManager
	TypeRepo repositories.ResourceTypeRepository
	Logger   entities.Logger
}) (*LinkActivator, error) {
	return NewLinkActivator(params.Registry, params.ProjMgr, params.TypeRepo, params.Logger)
}
