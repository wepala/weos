package mcp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"reflect"
	"strings"
	"syscall"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/application/presets"
	"github.com/wepala/weos/v3/internal/config"
	"github.com/wepala/weos/v3/internal/version"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/open-feature/go-sdk/openfeature"
	"go.uber.org/fx"
)

// DeletedOutput is the standard MCP output for delete operations.
type DeletedOutput struct {
	Success bool `json:"success"`
}

// ServiceName identifies an MCP tool group.
type ServiceName string

const (
	ServicePerson         ServiceName = "person"
	ServiceOrganization   ServiceName = "organization"
	ServiceResourceType   ServiceName = "resource-type"
	ServiceResource       ServiceName = "resource"
	ServiceKnowledgeGraph ServiceName = "knowledge-graph"
	ServiceMemory         ServiceName = "memory"
	ServiceFeature        ServiceName = "feature"
)

// StdioOptInServices are services that `weos mcp` does NOT enable unless the
// operator names them.
//
// The feature tools change instance-wide state, and the stdio transport is
// trusted without a permission check — so leaving them on by default would put
// the instance switchboard in reach of any local MCP client, including an LLM
// pointed at the graph for something else entirely. Naming the group turns
// them on: `weos mcp --services resource,feature`.
//
// This applies to STDIO only. The HTTP MCP surface is permission-checked
// exactly like the REST API, so there is nothing to protect it from there and
// the admin UI and in-app agent keep the tools.
var StdioOptInServices = map[ServiceName]bool{
	ServiceFeature: true,
}

// AllServices is the ordered list of every available service.
var AllServices = []ServiceName{
	ServicePerson,
	ServiceOrganization,
	ServiceResourceType,
	ServiceResource,
	ServiceKnowledgeGraph,
	ServiceMemory,
	ServiceFeature,
}

// ValidServiceNames returns the service names as strings (useful for help text).
func ValidServiceNames() []string {
	names := make([]string, len(AllServices))
	for i, s := range AllServices {
		names[i] = string(s)
	}
	return names
}

// ValidateServiceNames returns an error if any name is not a known service.
func ValidateServiceNames(names []string) error {
	valid := make(map[string]bool, len(AllServices))
	for _, s := range AllServices {
		valid[string(s)] = true
	}
	var invalid []string
	for _, n := range names {
		if !valid[n] {
			invalid = append(invalid, n)
		}
	}
	if len(invalid) > 0 {
		return fmt.Errorf(
			"unknown service(s): %s (valid: %s)",
			strings.Join(invalid, ", "),
			strings.Join(ValidServiceNames(), ", "),
		)
	}
	return nil
}

// resolveEnabled returns a set of enabled services. If the input is nil or empty, all services are enabled.
func resolveEnabled(services []string) map[ServiceName]bool {
	return resolveEnabledFor(services, false)
}

// resolveEnabledFor resolves the enabled set. stdio marks the trusted local
// transport, where some groups must be asked for by name.
func resolveEnabledFor(services []string, stdio bool) map[ServiceName]bool {
	enabled := make(map[ServiceName]bool, len(AllServices))
	if len(services) == 0 {
		for _, s := range AllServices {
			if stdio && StdioOptInServices[s] {
				continue
			}
			enabled[s] = true
		}
		return enabled
	}
	for _, s := range services {
		enabled[ServiceName(s)] = true
	}
	return enabled
}

// NewMCPServer creates a configured MCP server with the specified tool groups registered.
// If enabledServices is nil or empty, all tool groups are registered.
//
// kgService may be nil. When nil, the knowledge-graph tool group is omitted
// entirely (calls surface as "tool not found"). When non-nil but wrapping an
// inactive store (Oxigraph not configured), the tools ARE registered and each
// call returns ErrKGUnavailable so the LLM gets a clear "knowledge graph not
// configured" signal instead of a missing-tool error.
func NewMCPServer(
	resourceTypeService application.ResourceTypeService,
	resourceService application.ResourceService,
	kgService application.KnowledgeGraphService,
	lexicalSearch application.LexicalSearch,
	episodicRecall application.EpisodicRecall,
	featureAdmin *application.FeatureAdminService,
	featureGate FeatureGate,
	enabledServices []string,
) (*mcp.Server, error) {
	server, _, err := newServerWithGates(
		resourceTypeService, resourceService, kgService, lexicalSearch, episodicRecall,
		featureAdmin, featureGate, enabledServices)
	return server, err
}

// newServerWithGates is NewMCPServer plus the gate index it built. The index
// is what a downstream configurer needs to gate a tool of its own, and the
// two transports pass it on through ConfigurerDeps. It is not returned from
// NewMCPServer because every caller would have to accept a value only this
// package's two transports use.
func newServerWithGates(
	resourceTypeService application.ResourceTypeService,
	resourceService application.ResourceService,
	kgService application.KnowledgeGraphService,
	lexicalSearch application.LexicalSearch,
	episodicRecall application.EpisodicRecall,
	featureAdmin *application.FeatureAdminService,
	featureGate FeatureGate,
	enabledServices []string,
) (*mcp.Server, *FeatureGates, error) {
	if isNilInterface(resourceTypeService) {
		return nil, nil, fmt.Errorf("resourceTypeService must not be nil")
	}
	if isNilInterface(resourceService) {
		return nil, nil, fmt.Errorf("resourceService must not be nil")
	}
	if len(enabledServices) > 0 {
		if err := ValidateServiceNames(enabledServices); err != nil {
			return nil, nil, err
		}
	}

	server := mcp.NewServer(&mcp.Implementation{
		Name:    "weos",
		Title:   "WeOS MCP Server",
		Version: version.Version(),
	}, serverOptions())

	// The gate index is built here and shared with every registrar and with
	// the downstream configurers, so a tool added anywhere can declare its
	// feature at its own AddTool call site. The middleware reads the index at
	// request time, so a configurer that runs after this still gates.
	gates := NewFeatureGates()
	server.AddReceivingMiddleware(featureGateMiddleware(gates, featureGate))

	enabled := resolveEnabled(enabledServices)

	if enabled[ServicePerson] {
		registerPersonTools(server, resourceService)
	}
	if enabled[ServiceOrganization] {
		registerOrganizationTools(server, resourceService)
	}
	if enabled[ServiceResourceType] {
		registerResourceTypeTools(server, resourceTypeService)
		registerResourceTypePresetTools(server, resourceTypeService)
	}
	if enabled[ServiceResource] {
		registerResourceTools(server, resourceService, resourceTypeService)
	}
	if enabled[ServiceKnowledgeGraph] && !isNilInterface(kgService) {
		registerKnowledgeGraphTools(server, kgService)
	}
	if enabled[ServiceFeature] && featureAdmin != nil {
		registerFeatureTools(server, featureAdmin)
	}
	if enabled[ServiceMemory] {
		// The playbook and recall services are thin stateless wrappers over
		// services this constructor already receives, so they are built here
		// rather than threaded through every NewMCPServer caller. A nil
		// kgService means recall serves from the working set alone. The
		// lexical search needs the full-text index and IS threaded in; when nil
		// (tests, minimal wiring) memory_search is simply not registered.
		kg := kgService
		if isNilInterface(kgService) {
			kg = nil
		}
		recall := application.NewMemoryRecall(kg, application.NewWorkingMemory(resourceService))
		var search application.LexicalSearch
		if !isNilInterface(lexicalSearch) {
			search = lexicalSearch
		}
		registerMemoryTools(server, application.NewPlaybookService(resourceService), recall, search)
		// Episodic recall needs the event-log repository and IS threaded in;
		// when nil (tests, minimal wiring) episodic_recall is not registered.
		if !isNilInterface(episodicRecall) {
			registerEpisodicTools(server, gates, episodicRecall)
		}
	}

	return server, gates, nil
}

// RunOption adjusts a stdio session.
type RunOption func(*runOptions)

type runOptions struct {
	account string
}

// WithAccount names the account every record the stdio session writes belongs
// to. The transport has no signed-in person, so without it a write names no
// account and is judged by the instance's ACCOUNT_MODE.
func WithAccount(accountID string) RunOption {
	return func(o *runOptions) { o.account = accountID }
}

// Run starts the MCP server on stdio, registering only the tool groups listed in enabledServices.
// If enabledServices is nil or empty, all tool groups are registered.
func Run(enabledServices []string, opts ...RunOption) error {
	cfg := loadConfig()
	var options runOptions
	for _, opt := range opts {
		opt(&options)
	}
	var accountFence *application.AccountFence
	var partition application.AccountPartition

	var resourceTypeService application.ResourceTypeService
	var resourceService application.ResourceService
	var kgService application.KnowledgeGraphService
	var lexicalSearch application.LexicalSearch
	var episodicRecall application.EpisodicRecall
	var featureAdmin *application.FeatureAdminService
	var featureClient *openfeature.Client

	app := fx.New(
		fx.NopLogger,
		application.Module(cfg, presets.NewDefaultRegistry()),
		fx.Populate(&resourceTypeService),
		fx.Populate(&resourceService),
		fx.Populate(&kgService),
		fx.Populate(&lexicalSearch),
		fx.Populate(&episodicRecall),
		fx.Populate(&featureAdmin),
		fx.Populate(&featureClient),
		fx.Populate(&accountFence),
		fx.Populate(&partition),
	)

	startCtx, startCancel := context.WithTimeout(context.Background(), fx.DefaultTimeout)
	defer startCancel()

	if err := app.Start(startCtx); err != nil {
		return fmt.Errorf("failed to start application: %w", err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), fx.DefaultTimeout)
		defer stopCancel()
		if stopErr := app.Stop(stopCtx); stopErr != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to stop application: %v\n", stopErr)
		}
	}()

	// The session's account is resolved once, here, before the server is
	// built and long before the transport starts, so a session this cell
	// must not run for never answers a single tool call.
	sessionAccount, err := sessionAccountOnThisCell(context.Background(), accountFence, partition, options.account)
	if err != nil {
		return err
	}

	// The stdio path opts out of the trusted-transport groups unless the
	// operator named them; see StdioOptInServices.
	if len(enabledServices) == 0 {
		for _, s := range AllServices {
			if StdioOptInServices[s] {
				continue
			}
			enabledServices = append(enabledServices, string(s))
		}
	}
	// On stdio the gate reaches the instance layer and stops. There is no
	// session, no bearer token and no active account here, so no account
	// override and no personal grant can apply — gating on this transport is
	// instance-wide and cannot be anything else until the local transport
	// carries an identity.
	//
	// The gate is required here for the same reason NewConfiguredServer
	// requires one: newServerWithGates reads a nil gate as "nothing is gated",
	// so a build that ever yields a nil client would silently un-gate every
	// tool on the surface mini-me actually uses, while `weos serve` refused to
	// start. Checked rather than trusted, because the two paths must fail the
	// same way.
	gate := application.ToolFeatureGate(featureClient)
	if gate == nil {
		return fmt.Errorf("the feature gate is not wired; gated tools would be open on this transport")
	}
	server, gates, err := newServerWithGates(
		resourceTypeService, resourceService, kgService, lexicalSearch, episodicRecall,
		featureAdmin, gate, enabledServices)
	if err != nil {
		return fmt.Errorf("failed to create MCP server: %w", err)
	}
	// Custom tools registered by downstream binaries run on every
	// transport; the stdio path applies them here. Use an explicit stderr
	// logger rather than slog.Default(): the default can be redirected to
	// stdout by downstream code, which would corrupt the stdio MCP
	// protocol stream.
	applyConfigurers(server, ConfigurerDeps{
		ResourceService:     resourceService,
		ResourceTypeService: resourceTypeService,
		Logger:              slog.New(slog.NewTextHandler(os.Stderr, nil)),
		Gates:               gates,
	})
	// A tool call that resolves no account is refused before any tool runs,
	// on an instance that fences by account (caller.go), and so is a call
	// made after the session's account left this cell. Added after the
	// configurers, so they run before theirs.
	guardStdioSession(server, accountFence, partition, sessionAccount)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// The stdio transport is a single local caller with no per-request identity.
	// Mark the session so per-account knowledge-graph mode serves the local graph
	// (the stdio exception) instead of failing closed on an unresolved account.
	ctx = application.WithLocalTransport(ctx)
	// Every tool — core's and a downstream binary's — writes for the session's
	// account. The session keeps no identity: its reads stay the system's.
	if sessionAccount != "" {
		ctx = application.WithWriteRail(application.SystemForAccount(ctx, sessionAccount, ""), "the stdio MCP server")
	} else {
		ctx = application.WithWriteRail(ctx, "the stdio MCP server")
	}

	if err := server.Run(ctx, &mcp.StdioTransport{}); err != nil && !isCleanShutdown(ctx, err) {
		return err
	}
	return nil
}

// sessionAccountOnThisCell resolves the stdio session's account (the one
// --account names, or the instance's one account in ACCOUNT_MODE=single) and,
// on a cell (CELL_ID), refuses an account this cell does not hold: one another
// cell holds, and one with no cell record, which an operator command never
// records (application.RefuseOperatorAccountOffCell). Without it a session
// on the wrong cell would write for an account another cell serves. A cell
// runs only ACCOUNT_MODE=shared (config.ValidateCell refuses the partition
// before this is reached), so on a cell the account is always the one
// --account names. With no CELL_ID it is the account fence's answer alone.
func sessionAccountOnThisCell(
	ctx context.Context, fence *application.AccountFence, partition application.AccountPartition, named string,
) (string, error) {
	account, err := fence.SessionAccount(ctx, named)
	if err != nil {
		return "", fmt.Errorf("the MCP session's account: %w", err)
	}
	if err := application.RefuseOperatorAccountOffCell(ctx, partition, account); err != nil {
		return "", fmt.Errorf("the MCP session's account: %w", err)
	}
	return account, nil
}

// guardStdioSession adds the stdio session's guards to server: AccountGuard,
// then, on a cell with a session account, SessionCellGuard. go-sdk runs the
// middleware added last first, so the cell check runs before AccountGuard.
func guardStdioSession(server *mcp.Server, fence AccountFenceState, partition application.AccountPartition, account string) {
	server.AddReceivingMiddleware(AccountGuard(fence))
	if account != "" && partition != nil && partition.Cell() != "" {
		server.AddReceivingMiddleware(SessionCellGuard(partition, account))
	}
}

// SessionCellGuard refuses each tool call of a stdio session whose account
// this cell no longer holds. The session's account is checked once when it
// starts (sessionAccountOnThisCell), but a session can stay open for hours,
// and "weos account move-cell" can move the account to another cell while it
// is open. So the check runs again before every tools/call, with the same
// rule: application.RefuseOperatorAccountOffCell reads the record with no
// cache, refuses an account another cell holds and an account with no cell
// record, and records nothing. A record that cannot be read refuses the call
// too. The refusal is a tool result that names the account and the cell that
// holds it, so the operator knows where to run the session.
//
// Other methods (initialize, tools/list) pass: they act for no account.
func SessionCellGuard(partition application.AccountPartition, account string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != methodCallTool {
				return next(ctx, method, req)
			}
			if err := application.RefuseOperatorAccountOffCell(ctx, partition, account); err != nil {
				return refusal("This session can no longer act for its account on this cell: " + err.Error()), nil
			}
			return next(ctx, method, req)
		}
	}
}

// isCleanShutdown reports whether err is the normal end of a stdio MCP session
// rather than a real failure, so the caller can exit 0 instead of surfacing it.
// Two signals count as clean:
//
//   - ctx was canceled — the process got SIGINT/SIGTERM and server.Run returned
//     ctx.Err(). This is the common interactive-shutdown path.
//   - the client closed stdin mid-handshake — the SDK returns an error whose
//     message is "server is closing: EOF". The EOF cause is joined with %v (not
//     %w), so errors.Is(err, io.EOF) can't see it; we match the message but also
//     require the EOF cause, so a non-EOF transport failure wrapped in the same
//     "server is closing" prefix (e.g. a broken pipe) still propagates as a real
//     error rather than being mistaken for a clean exit.
//
// Note: a clean stdin EOF on an already-established session does NOT reach here.
// The SDK's jsonrpc2 wait() swallows a bare io.EOF read error and server.Run
// returns nil, which the caller treats as success before calling this. The
// errors.Is(io.EOF) check below is only defensive cover for wrapped-EOF variants.
//
// Verified against modelcontextprotocol/go-sdk v1.4.1.
func isCleanShutdown(ctx context.Context, err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return true
	}
	if errors.Is(err, io.EOF) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "server is closing") && strings.Contains(msg, "EOF")
}

// isNilInterface returns true if v is nil or a typed-nil (interface wrapping a nil pointer).
func isNilInterface(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

func loadConfig() config.Config {
	cfg := config.Default()
	cfg.LoadFromEnvironment()
	return cfg
}
