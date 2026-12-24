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

package config

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
)

// OAuthConfig holds configuration for OAuth authentication.
//
// Provider credentials are independent — set whichever providers you
// want available to the auth registry. OAuthEnabled returns true if at
// least one provider is fully configured.
type OAuthConfig struct {
	GoogleClientID     string
	GoogleClientSecret string

	// NetSuite OAuth 2.0 (SuiteTalk REST). AccountID accepts the bare
	// account number for production (e.g. "1234567") or the underscore
	// suffix for sandboxes (e.g. "1234567_SB1") — pericarp derives the
	// auth/token endpoints from it.
	NetSuiteClientID     string
	NetSuiteClientSecret string
	NetSuiteAccountID    string
	// NetSuiteScopes overrides pericarp's default scope list. Leave nil/empty
	// to fall back to ["rest_webservices"]. Include "openid" when the binary
	// needs to call NetSuite's userinfo endpoint — without it, the token
	// exchange succeeds but the userinfo fetch returns 400 "Unable to
	// authenticate", because NetSuite's userinfo is gated behind OIDC.
	NetSuiteScopes []string

	// Sign in with Apple. ClientID is the Apple Services ID (e.g.
	// "app.finexity.web"), NOT the app bundle id. PrivateKey is the PEM
	// contents of the .p8 key downloaded from the Apple Developer portal —
	// pericarp's provider signs the client-secret JWT (ES256) from it.
	//
	// Apple delivers the authorization code via an HTTP POST (response_mode=
	// form_post), not a GET query string, so the /api/auth/callback route is
	// registered for both methods.
	//
	// KNOWN LIMITATION: Apple's callback is a cross-site top-level POST, on
	// which the browser does NOT send a SameSite=Lax cookie. pericarp currently
	// hardcodes the short-lived OAuth flow cookie to SameSite=Lax
	// (flowCookieOptions in gorilla_session_manager.go), so the callback can't
	// read the flow state and Apple sign-in won't complete in production until
	// pericarp issues that cookie SameSite=None; Secure. Tracked as upstream
	// follow-up; everything else for Apple (config, provider, form_post
	// handling, new-account signal) is in place here.
	AppleClientID   string
	AppleTeamID     string
	AppleKeyID      string
	ApplePrivateKey string

	FrontendURL string
	BaseURL     string // Public URL for OAuth metadata/endpoints (e.g. https://example.com)
	// JWTSigningKey (JWT_SIGNING_KEY) signs the authorization server's access
	// tokens, the bearer tokens MCP connectors present: a PEM-encoded RSA
	// private key, or "auto" to generate an ephemeral key. It is honored
	// whenever the instance has any sign-in (AuthEnabled: an OAuth provider,
	// password sign-in or a trusted issuer), so tokens survive a restart only
	// when it is set; with no sign-in it is ignored. A cell (CELL_ID) with
	// sign-in must set it, to the same key on every cell (ValidateCell).
	JWTSigningKey       string
	DynamicRegistration bool // Enable OAuth Dynamic Client Registration (RFC 7591)

	// AllowedEmails, when non-empty, restricts OAuth login to identities whose
	// verified email is in this list (case-insensitive). The /oauth/callback
	// rejects anyone else before an account is created; empty (the default)
	// allows any authenticated user. Set via OAUTH_ALLOWED_EMAILS (comma-separated).
	//
	// The same list, compared the same way, governs a trusted issuer's login
	// assertions (POST /api/auth/assert, see Config.TrustedIssuer): an
	// assertion whose email is not on it is refused 401 with the reason
	// allowlist, and nobody is created, signed in or linked.
	AllowedEmails []string

	// DefaultProvider is the provider used by /api/auth/login when the
	// caller doesn't pass a provider query param (the admin SPA does
	// this). Empty means "auto-pick from the configured registry" —
	// see DefaultOAuthProvider below.
	DefaultProvider string
}

// parseAllowedEmails splits a comma-separated OAUTH_ALLOWED_EMAILS value into a
// normalized allowlist: each entry trimmed and lowercased, blanks dropped.
func parseAllowedEmails(raw string) []string {
	parts := strings.Split(raw, ",")
	emails := make([]string, 0, len(parts))
	for _, p := range parts {
		if e := strings.ToLower(strings.TrimSpace(p)); e != "" {
			emails = append(emails, e)
		}
	}
	return emails
}

// SMTPConfig holds configuration for outbound email via SMTP.
// An SMTPSender is created only when Host is set, From is set and parses as a
// valid email address, and the configured port is accepted by the SMTP sender.
// If Port is left empty, the SMTP sender uses the default port "587" (STARTTLS);
// port "465" is rejected and will prevent SMTP from being enabled.
type SMTPConfig struct {
	Host     string // SMTP server hostname (required to enable email)
	Port     string // SMTP server port; if empty, SMTPSender uses default "587"
	Username string // SMTP auth username (optional — skips auth if empty)
	Password string // SMTP auth password
	From     string // Sender email address (required to enable email)
}

// Config holds the standard configuration used by all applications.
// Each application is responsible for providing a Config instance,
// which may be populated from environment variables, command flags, or other sources.
type Config struct {
	// DatabaseDSN is the database connection string.
	// For SQLite: "weos.db" or "file:weos.db?_pragma=busy_timeout(30000)". The
	// pure-Go driver reads pragmas only as _pragma=name(value); the cgo driver's
	// _journal_mode=WAL or _foreign_keys=1 is ignored.
	// For PostgreSQL: "host=localhost user=postgres password=postgres dbname=weos port=5432 sslmode=disable"
	DatabaseDSN string

	// LogLevel specifies the logging level.
	// Valid values: "debug", "info", "warn", "error"
	// Default: "info"
	LogLevel string

	// AccountMode says how the instance treats the account on a record
	// (ACCOUNT_MODE): "off", "single" or "shared". Empty means "off". See
	// AccountModeOff and its siblings.
	AccountMode string

	// AccountVisibility (ACCOUNT_VISIBILITY) says who inside one account reads
	// a record of a type that declares no visibility of its own, once the read
	// fence is armed: "member" (the default) keeps the per-member rule — the
	// record's creator, or a member holding a read grant — inside the account
	// predicate; "account" lets every member and agent of the account read it.
	// It changes nothing while ACCOUNT_MODE is off or the fence is not armed.
	AccountVisibility string

	// AccountImpersonation (ACCOUNT_IMPERSONATION) says whether an owner or
	// admin of an account may act as a member of it: "on" (the default) or
	// "off", which refuses every start and ends an impersonation under way. It
	// holds under every ACCOUNT_MODE, armed fence or not. Read it through
	// ImpersonationOff.
	AccountImpersonation string

	// CellID (CELL_ID) names the cell this process is, on an instance whose
	// accounts are partitioned across processes (cells) that share one
	// database. Empty — every product's default — means no partition: the
	// process serves, projects and works for every account, as before. Set,
	// the process serves, projects and works only for the accounts the
	// account -> cell record (account_cells) names on it, refuses a request
	// for any other with 421, and names its knowledge-graph subscriber
	// "oxigraph@<CellID>" so every cell keeps its own place in the history.
	CellID string

	// JobInstanceID (WEOS_INSTANCE_ID) names this instance to the background
	// job leases (application.JobRunner): a process that starts again takes
	// back the leases its own instance left running. Empty means the host name
	// and the HTTP port.
	//
	// The value must be unique per process slot: one running process at a
	// time, and the same value for the process that replaces it. Do not set
	// one value in an environment every replica shares. A starting process
	// never takes a lease its holder still renews, but a shared value costs
	// that protection for a holder that has just stopped renewing.
	//
	// The leases compare each process's own clock, so the clocks of every
	// host on one database must agree to well within the lease TTL (NTP
	// does): a host whose clock runs ahead can take a lease early.
	JobInstanceID string

	// JobLeaseTTL (JOB_LEASE_TTL, a Go duration) is how long a background job
	// lease holds without renewal. Zero means application.DefaultJobLeaseTTL.
	JobLeaseTTL time.Duration

	// JobLeaseTTLIgnored holds a JOB_LEASE_TTL that did not take — not a Go
	// duration, or under MinJobLeaseTTL — so boot can warn that it was
	// ignored (application.ProvideJobRunner).
	JobLeaseTTLIgnored string

	// Server holds configuration for the HTTP server.
	Server ServerConfig

	// SessionSecret is the secret key for session cookies (SESSION_SECRET).
	//
	// A deployed instance must set its own. Core's default,
	// DefaultSessionSecret, is public, so a session cookie signed with it
	// can be forged; and serve turns the Secure flag off on the session and
	// token cookies while the default is in use. A fleet instance behind a
	// trusted issuer (see TrustedIssuer) is no exception: POST /api/auth/assert
	// is not mounted while UsesPublicSessionSecret reports true.
	SessionSecret string

	// PasswordAuthEnabled toggles the email + password login endpoint.
	// Off by default — enabling it without a non-default SessionSecret is
	// a footgun because sessions become forgeable. Callers should ensure
	// SessionSecret is set to a production-safe value before enabling
	// password authentication.
	PasswordAuthEnabled bool

	// PasswordRegistrationEnabled toggles the self-service registration
	// endpoint (POST /api/auth/register). Off by default, and independent
	// of PasswordAuthEnabled: an instance can offer password sign-in to
	// accounts it already has without letting anyone who reaches the
	// hostname create another. When off the route is never mounted, so the
	// path 404s exactly like one the server has never had — there is no
	// handler to probe and no allowlist to keep correct.
	//
	// Registration still requires PasswordAuthEnabled: opening this alone
	// would mint accounts that have no way to sign in.
	PasswordRegistrationEnabled bool

	// LLM holds configuration for LLM integrations.
	LLM LLMConfig

	// OAuth holds configuration for OAuth authentication.
	OAuth OAuthConfig

	// TrustedIssuer names the one service — a fleet's front door — whose
	// signed login assertions this instance accepts at POST /api/auth/assert.
	// Three keys configure it, and all three are needed:
	//
	//   - TRUSTED_ISSUER: the iss an assertion carries, and the door's host.
	//     Spaces and trailing slashes are trimmed once, at load, and that one
	//     value is both what iss is compared with (an iss that differs only by
	//     trailing slashes is accepted) and the base of the door's sign-in
	//     address: GET /api/auth/providers offers the provider "issuer" with
	//     the login_url <TRUSTED_ISSUER>/door/start, so a person whose session
	//     expired is sent back to the door. It must be an absolute https URL
	//     (plain http only to a loopback host) with a host and no query,
	//     fragment or user information; otherwise boot warns, mounts nothing
	//     and offers no issuer provider.
	//   - TRUSTED_ISSUER_JWKS_URL: where the issuer publishes its signing keys;
	//     https, or http to a loopback host.
	//   - TRUSTED_ISSUER_AUDIENCE: the exact aud an assertion carries — this
	//     one instance's own id, never shared with another instance.
	//
	// With none set, the instance has no assertion route and offers no issuer
	// provider. With one or two set, boot logs one warning naming the missing
	// keys, mounts nothing and offers no issuer provider. OAUTH_ALLOWED_EMAILS
	// applies to assertions as it applies to OAuth sign-in (see
	// OAuthConfig.AllowedEmails).
	//
	// A fourth key is not a setting of the route but an opt-in for owner
	// binding, which runs with or without an allowlist:
	//
	//   - TRUSTED_ISSUER_LINK_PASSWORD_OWNERS (default false): a password
	//     credential proves who owns its email, so the owner's first door
	//     sign-in links to the password account the operator made. Without it
	//     a password credential proves nothing, and an email held only by
	//     credentials that prove nothing is refused 409 unproven-owner. Set it
	//     only where the operator made every password account: nothing
	//     verifies a password account's email. See
	//     TrustedIssuerConfig.LinkPasswordOwners.
	//
	// The route also needs the instance's own SESSION_SECRET. With all three
	// set but SESSION_SECRET left at core's public default, or empty, boot logs
	// one error naming SESSION_SECRET, mounts nothing and offers no issuer
	// provider: a session the route issued could be forged.
	//
	// Any one of the three settings makes the API require a sign-in (see
	// AuthEnabled), mounted or not: a door that cannot be used locks the API
	// rather than leaving it in dev mode. See SessionSecret,
	// TrustedIssuerConfig and docs/decisions/trusted-issuer-login-assertion.md.
	TrustedIssuer TrustedIssuerConfig

	// SMTP holds configuration for outbound email.
	SMTP SMTPConfig

	// Storage holds configuration for file storage backends.
	Storage StorageConfig

	// Oxigraph holds configuration for the optional knowledge-graph projection.
	// When Oxigraph.URL is set, resource and triple events are mirrored to a
	// SPARQL endpoint alongside the existing read-models, and the
	// `knowledge-graph` MCP tool group is enabled.
	Oxigraph OxigraphConfig

	// Worker holds configuration for the background subscriber runtime that
	// runs peripheral event handlers (knowledge-graph sync, denormalization)
	// off checkpointed feeds, isolated from the synchronous write path.
	Worker WorkerConfig

	// Features tunes feature-flag resolution (epic #480).
	Features FeaturesConfig

	// EventDispatchTimeout (EVENT_DISPATCH_TIMEOUT_SECONDS) bounds the
	// synchronous projection of each committed event. Once a commit has stored
	// its events, pericarp dispatches them to the read-model handlers detached
	// from the request — a client that hangs up must not leave the read model
	// behind the store — so this is the only bound on a handler that waits:
	// on SQLite, a projection write queued behind the one writer, or held up
	// by busy_timeout. The bound works through the handler's context, so it
	// cuts off only a handler that honors its ctx. A handler cut off by it is
	// logged at error level with the event and is not retried. A row it left
	// missing (a cut-off Created) stays missing until `worker reproject` runs
	// with the server stopped; a row it left stale is also repaired by the
	// next write to it where the stale-row heal is present.
	//
	// Inside a resource write batch (application.WriteBatch) the events of a
	// chunk are projected in the chunk's transaction, before its commit, and
	// the bound is applied to each of those events in turn — it is never the
	// budget of the chunk as a whole. A handler cut off there fails the chunk,
	// which rolls back: nothing is stored, so nothing is left unprojected. So
	// does an event whose handlers return after the bound has passed, whatever
	// they return: a chunk never commits on an event that outlasted it. A
	// chunk of E events can therefore hold the store's writer for up to E
	// times this bound before a slow projection fails it — where its handlers
	// honor their ctx. A handler that does not is waited for, as everywhere,
	// and holds the writer until it returns; its event then fails the chunk.
	//
	// Zero means the default, DefaultEventDispatchTimeout, so a Config built
	// without Default() is still bounded. DispatchTimeoutDisabled (or any
	// other negative value) turns the bound off; EVENT_DISPATCH_TIMEOUT_SECONDS=0
	// sets that. So a Go caller that wants no bound sets
	// DispatchTimeoutDisabled, never 0. Read it through DispatchTimeout, which
	// resolves both.
	EventDispatchTimeout time.Duration

	// EventDispatchTimeoutIgnored holds an EVENT_DISPATCH_TIMEOUT_SECONDS
	// value that LoadFromEnvironment ignored because it is not a whole number
	// of seconds (for example "30s" or "-5"), or is more seconds than a
	// time.Duration holds (above 9223372036); EventDispatchTimeout kept its
	// value. Empty when nothing was ignored. Kept on the config because
	// LoadFromEnvironment has no logger and cannot return an error;
	// application.InstallDispatchDefaults logs it as one warning.
	EventDispatchTimeoutIgnored string

	// InstanceAdminAccountID (INSTANCE_ADMIN_ACCOUNT) names the account whose
	// owners and admins, acting in it, may change what every account on the
	// instance shares: create, update and delete resource types, and install
	// presets over HTTP. A type's behaviors are set per account, so they are
	// not covered: each account's owners and admins set their own.
	//
	// Resource types are instance-wide, not per account, and on an instance
	// with sign-in every first sign-in makes its person the owner of an
	// account of their own. So "owner or admin" alone means "anyone who signed
	// in". With this set, serve answers 403 to every other caller on those
	// routes; reads stay open.
	//
	// Unset, the routes behave as they always have, and serve logs one warning
	// at boot when sign-in is on — except with ACCOUNT_MODE=shared, where serve
	// refuses to start (ValidateSharedInstanceAdmin, wm-fhaf6h). With no sign-in configured at all (local
	// development) it is ignored. The command line is not affected: whoever
	// can run `weos resource-type` already holds the database. Surrounding
	// spaces are trimmed at load.
	InstanceAdminAccountID string
}

// FeaturesConfig tunes the feature-flag resolver. Feature flags themselves are
// declared in code or by a preset and stored in the database — nothing here
// turns a feature on or off.
type FeaturesConfig struct {
	// CacheMaxAge bounds how long a resolved feature set may be served from
	// memory before it is re-resolved, whether or not an invalidation arrived.
	//
	// On a single-process instance invalidation is exact, so this only matters
	// as a backstop and the default is generous. Under Postgres replicas it is
	// load-bearing: cross-replica invalidation rides LISTEN/NOTIFY, which is
	// not durable — a replica whose LISTEN connection drops misses those
	// messages entirely — so this is what stops a missed notification becoming
	// permanent staleness. Shorten it when running replicas.
	CacheMaxAge time.Duration

	// NotifyChannel is the Postgres NOTIFY channel used to broadcast cache
	// invalidations between replicas. Ignored on SQLite, which is
	// single-process by construction and needs no broadcast.
	NotifyChannel string

	// PrimaryAccountID names the account whose owners and admins may change
	// INSTANCE-wide feature state.
	//
	// It exists because "owner or admin" alone is not a meaningful bar on a
	// multi-user instance: registration mints every new user as owner of their
	// own personal account, so without this anyone who signs up could turn a
	// feature off for everybody.
	//
	// Unset is safe rather than permissive. With exactly one account — the
	// mini-me shape — that account is the instance and no configuration is
	// needed. With more than one and nothing named, instance-scope changes are
	// refused over HTTP and the operator is told to set this; the command line
	// still works, because whoever has the box already has the database.
	PrimaryAccountID string

	// Declared holds features declared by configuration, alongside those
	// declared in code and by presets.
	//
	// This is not persistence, and it does not weaken the rule that the
	// registry is rebuilt from scratch on every boot: these are re-read from
	// the environment each start, exactly as a code declaration is re-read
	// from the binary. What it adds is a way to declare a feature without
	// recompiling — which is what lets `weos feature` act on the same features
	// a running server knows about, since the two are separate processes that
	// can only agree by both reading the same declarations.
	Declared []entities.FeatureMeta

	// DeclarationError records a malformed FEATURES value so the boot can
	// refuse rather than silently gating nothing. Kept on the config because
	// LoadFromEnvironment has no way to return an error.
	DeclarationError error
}

// WorkerConfig tunes the background subscriber runtime (epic #365). Subscribers
// process the event store's global feed asynchronously off named checkpoints,
// recovering from crashes by resuming at their last committed position. These
// knobs control batching, polling, retry/backoff, and whether the workers run
// inside this process.
type WorkerConfig struct {
	// RunInProcess controls whether background subscribers run in this
	// process. The `serve` command sets it true so workers run alongside the
	// API; short-lived CLI commands leave it false so they can inspect or
	// reset checkpoints and parked events without starting processing.
	RunInProcess bool
	// BatchSize is how many events a subscriber reads per cycle. Default 100.
	BatchSize int
	// PollInterval is how long an idle subscriber waits before re-checking the
	// feed; it is also the retry delay after a failed batch (per-event poison
	// retries use RetryBackoff instead). Default 1s.
	PollInterval time.Duration
	// MaxRetries is how many times a failing handler is retried per event
	// (after the initial attempt) before the event is parked. Default 5.
	MaxRetries int
	// RetryBackoff is the first retry delay; it doubles per attempt up to
	// MaxRetryBackoff. Defaults 100ms and 5s.
	RetryBackoff    time.Duration
	MaxRetryBackoff time.Duration
	// LagLogInterval is how often each subscriber's checkpoint lag is logged.
	// Zero disables lag logging. Default 30s.
	LagLogInterval time.Duration
	// ErasureDrainTimeout bounds how long an account erasure waits for every
	// subscriber group's checkpoint to reach the head of the event log before
	// it purges. A group that never catches up turns the deletion into a
	// failure that keeps the account locked, rather than a purge a late
	// projection undoes. Default 30s.
	ErasureDrainTimeout time.Duration
	// ErasureDrainStaleAfter is how long a checkpoint row that no group in
	// this process runs may go unwritten before the erasure drain stops
	// waiting on it. A group that was turned off, renamed or retired leaves
	// its row where it stopped, and nothing else prunes it; without this
	// every deletion on the instance would time out on it. Default 10m.
	ErasureDrainStaleAfter time.Duration
	// ErasureTimeout bounds a whole account erasure. The run is detached
	// from the request that asked for it — a client that hangs up must not
	// abort a deletion it asked for — so this is its only deadline. It has to
	// cover a bucket walk of every file the account ever stored. Default 15m.
	ErasureTimeout time.Duration
	// ErasureParticipantTimeout bounds one erasure participant's step — a
	// step an embedding service registered, which commonly calls an external
	// API — within ErasureTimeout. One step that hangs must not spend the
	// whole deletion's budget, because every retry is answered "a deletion is
	// already running" until it does. Default 2m.
	ErasureParticipantTimeout time.Duration
}

// IsPostgresDSN reports whether dsn targets PostgreSQL — a "host=" libpq DSN
// or a postgres(ql):// URI. Everything else is treated as SQLite. This is the
// single dialect predicate — every DSN-driven driver decision (e.g. the GORM
// provider's DialectorForDSN, the worker runtime's wake-mechanism choice)
// must call it so those decisions never diverge between consumers.
func IsPostgresDSN(dsn string) bool {
	return strings.HasPrefix(dsn, "host=") ||
		strings.Contains(dsn, "postgres://") ||
		strings.Contains(dsn, "postgresql://")
}

// IsPostgres reports whether the configured DSN targets PostgreSQL.
func (c Config) IsPostgres() bool {
	return IsPostgresDSN(c.DatabaseDSN)
}

// OxigraphConfig holds configuration for the optional Oxigraph knowledge-graph
// projection, over either of two backends: the HTTP SPARQL 1.1 protocol
// against a separately-run `oxigraph serve` (URL), or an in-process embedded
// store on a local directory (Path, the desktop case). The projection runs
// when an embedded Path is set, or when both URL and Enabled are set — see
// Active().
type OxigraphConfig struct {
	URL string // e.g. http://localhost:7878 — empty disables the projection
	// Path selects the EMBEDDED backend: an in-process oxigraph store opened
	// on this local directory, no external endpoint. When set it takes
	// precedence over URL (the desktop/embedded case). Requires a binary
	// built with the `oxigraph_embedded` tag; otherwise the provider logs
	// and falls back to nop, like an unreachable endpoint.
	Path string
	// AccountStorePath enables PER-ACCOUNT knowledge graphs for a multi-tenant
	// deployment (one process, one shared database, many accounts). When set,
	// each account gets its own embedded oxigraph store under
	// <AccountStorePath>/<accountID>, and every kg_* query is scoped to the
	// caller's account so it only ever sees that account's graph. Opt-in and
	// takes precedence over Path/URL when set; leaving it empty keeps the
	// single-store behavior (Path/URL/nop) unchanged. Uses the embedded backend,
	// so it requires a binary built with the `oxigraph_embedded` tag (otherwise
	// the provider logs once and falls back to nop, like an unopenable path).
	AccountStorePath string
	// AccountStoreMaxOpen caps how many per-account stores are open at once
	// (OXIGRAPH_ACCOUNT_STORE_MAX_OPEN). Past the cap, the least recently used
	// store that no operation is using is closed; it reopens on its next use.
	// 0, the default, is unbounded: every store opened stays open until
	// shutdown, as before. Only read in per-account mode. Size it above the
	// number of accounts active at the same moment (concurrent requests plus
	// background projections): a smaller cap closes and reopens a store on
	// almost every request, and each such close is logged at info.
	AccountStoreMaxOpen int
	// AccountStoreMaxOpenIgnored holds an OXIGRAPH_ACCOUNT_STORE_MAX_OPEN
	// value that LoadFromEnvironment ignored because it is not a whole number
	// of 0 or more (for example "1_000" or "-5"); AccountStoreMaxOpen kept its
	// value. Empty when nothing was ignored. LoadFromEnvironment has no logger,
	// so the knowledge-graph provider logs it as one warning.
	AccountStoreMaxOpenIgnored string
	// Enabled gates the projection independently of URL so operators can
	// stage a rollout (set URL but keep Enabled=false). LoadFromEnvironment
	// flips Enabled=true automatically when OXIGRAPH_URL is present so the
	// common env-var path "just works"; programmatic callers (tests,
	// embedders) must set both fields explicitly.
	Enabled  bool
	Username string // optional HTTP basic auth
	Password string
	// QueryTimeout is the per-request timeout for SPARQL queries/updates.
	// Default: 10s.
	QueryTimeoutSeconds int
	// Rebuild requests a full graph rebuild on startup. The Oxigraph projector
	// now runs as a checkpointed subscriber whose initial catch-up backfills the
	// graph, so a rebuild is "reset the oxigraph checkpoint to 0" — wired to this
	// flag in story #371.
	Rebuild bool
}

// Active reports whether the Oxigraph projection should run. It's active when
// an embedded store Path is set (the in-process backend, no gate — the
// provider selects it whenever a path is configured), or for the HTTP backend
// when both URL and Enabled are set. LoadFromEnvironment auto-sets Enabled when
// OXIGRAPH_URL is present; programmatic callers of the HTTP path must set both
// explicitly. Keeping Path in sync with the provider's selection is what lets
// OXIGRAPH_REBUILD (gated on Active()) fire for embedded stores too.
func (o OxigraphConfig) Active() bool {
	return o.Path != "" || o.AccountStorePath != "" || (o.URL != "" && o.Enabled)
}

// PerAccount reports whether per-account knowledge graphs are enabled — the
// opt-in multi-tenant mode where each account gets its own isolated embedded
// store under AccountStorePath. When false the single-store selection
// (Path/URL/nop) applies and no account scoping happens.
func (o OxigraphConfig) PerAccount() bool {
	return o.AccountStorePath != ""
}

// StorageConfig holds configuration for pluggable file storage backends.
// At most one cloud backend (GCS or S3) may be configured. If both are set,
// the application will log a warning and use GCS as primary.
type StorageConfig struct {
	// LocalPath is the local filesystem directory for uploads.
	// Default: "./uploads"
	LocalPath string

	// GCSBucket is the Google Cloud Storage bucket name.
	// When set, the GCS backend is activated as the primary storage: the
	// bucket is the store of record and LocalPath a read-through cache in front
	// of it. The instance's identity needs storage.objects.create, .list,
	// .delete and .get on the bucket — .get is what reads a file back when the
	// local copy is gone (roles/storage.objectAdmin carries all four).
	GCSBucket string

	// S3Bucket is the AWS S3 bucket name.
	// When set (and GCSBucket is empty), the S3 backend is activated as the primary
	// storage, with LocalPath a read-through cache in front of it. The instance's
	// identity needs s3:PutObject, s3:DeleteObject and s3:GetObject on the
	// bucket's objects and s3:ListBucket on the bucket. Without s3:ListBucket a
	// read of a missing key answers 403 AccessDenied, which the read route
	// answers 502, not 404.
	S3Bucket string

	// S3Region is the AWS region for the S3 bucket.
	// Default: "us-east-1"
	S3Region string

	// MaxUploadBytes is the maximum allowed upload size in bytes.
	// Default: 50 MB (52428800)
	MaxUploadBytes int64

	// ReadThroughTimeout bounds a read of an upload from the bucket when the
	// local copy is gone: opening the object and copying all of it. A read
	// that has not finished by then answers 502, instead of holding the
	// request open while the bucket stalls or its client retries. Reads of a
	// local copy are not bounded by it. A value that is not a positive Go
	// duration is ignored.
	// Default: 1m (DefaultStorageReadThroughTimeout)
	ReadThroughTimeout time.Duration
}

// DefaultStorageReadThroughTimeout is StorageConfig.ReadThroughTimeout's
// default. It leaves a largest upload (50 MB by default) time to arrive from a
// bucket at under 1 MB/s.
const DefaultStorageReadThroughTimeout = time.Minute

// OAuthEnabled returns true when at least one OAuth provider is fully
// configured. The auth registry is gated on this so a binary without
// any provider creds doesn't expose half-wired login routes.
func (c *Config) OAuthEnabled() bool {
	if c.OAuth.GoogleClientID != "" && c.OAuth.GoogleClientSecret != "" {
		return true
	}
	if c.OAuth.NetSuiteClientID != "" && c.OAuth.NetSuiteClientSecret != "" && c.OAuth.NetSuiteAccountID != "" {
		return true
	}
	if c.OAuth.AppleConfigured() {
		return true
	}
	return false
}

// AppleConfigured reports whether all four Apple sign-in credentials are set.
// Apple requires every field (Services ID, team, key id, and the .p8 key) to
// sign the client-secret JWT, so a partial config is treated as "off".
func (c OAuthConfig) AppleConfigured() bool {
	return c.AppleClientID != "" && c.AppleTeamID != "" && c.AppleKeyID != "" && c.ApplePrivateKey != ""
}

// DefaultSessionSecret is the SESSION_SECRET Default sets. It is published in
// this source, so anyone can sign a session cookie with it.
const DefaultSessionSecret = "change-me-in-production"

// UsesPublicSessionSecret reports whether session cookies are signed with a
// key anyone can know: DefaultSessionSecret, or no key at all. Surrounding
// spaces are ignored. POST /api/auth/assert, which issues a session on another
// service's word, is not mounted while this is true.
func (c *Config) UsesPublicSessionSecret() bool {
	secret := strings.TrimSpace(c.SessionSecret)
	return secret == "" || secret == DefaultSessionSecret
}

// AuthEnabled returns true when any real authentication mechanism is
// configured: an OAuth provider, password sign-in, or a trusted issuer. Drives
// whether the API is mounted with RequireAuth or the dev-mode SoftAuth
// fallback — without this, a deployment would mount login endpoints on top of
// routes that were still effectively unauthenticated, and SoftAuth answers
// every caller as the seeded dev user.
//
// A trusted issuer counts as soon as any one of its settings is set, whether
// or not POST /api/auth/assert can be mounted. An operator who set one asked
// for sign-in through a door; a door that is partly configured, or refused
// for its key-list address or its SESSION_SECRET, must leave the API locked
// with the reason logged at boot, never open.
func (c *Config) AuthEnabled() bool {
	return c.OAuthEnabled() || c.PasswordAuthEnabled || !c.TrustedIssuer.Unset()
}

// DefaultOAuthProvider returns the provider name to use when the caller
// of /api/auth/login doesn't pass a `provider` query param (the admin
// SPA does this). Honors OAUTH_DEFAULT_PROVIDER when set, otherwise
// auto-picks from the configured registry — preferring google for
// backward-compat, then netsuite. Falls back to "google" so the
// behavior is unchanged when nothing is configured.
func (c *Config) DefaultOAuthProvider() string {
	if c.OAuth.DefaultProvider != "" {
		return c.OAuth.DefaultProvider
	}
	if c.OAuth.GoogleClientID != "" && c.OAuth.GoogleClientSecret != "" {
		return "google"
	}
	if c.OAuth.NetSuiteClientID != "" && c.OAuth.NetSuiteClientSecret != "" && c.OAuth.NetSuiteAccountID != "" {
		return "netsuite"
	}
	if c.OAuth.AppleConfigured() {
		return "apple"
	}
	return "google"
}

// DefaultGeminiModel is the Gemini model used when GEMINI_MODEL is not set.
const DefaultGeminiModel = "gemini-3.8-flash"

// LLMConfig holds configuration for LLM providers.
type LLMConfig struct {
	// GeminiAPIKey is the API key for Google Gemini.
	GeminiAPIKey string

	// GeminiModel is the Gemini model ID to use.
	// Default: DefaultGeminiModel
	GeminiModel string

	// FactExtractionTimeout (CONSOLIDATION_EXTRACTION_TIMEOUT_SECONDS) bounds
	// one memory-consolidation model call (FactExtractor.ExtractFacts). A call
	// that outruns it is abandoned and fails the episode, which the subscriber
	// retries and then parks — so a hung model cannot hold the consolidation
	// subscriber for ever. Zero or less means DefaultFactExtractionTimeout.
	FactExtractionTimeout time.Duration

	// FactExtractionTimeoutIgnored holds a CONSOLIDATION_EXTRACTION_TIMEOUT_SECONDS
	// value that was not a positive whole number of seconds a time.Duration
	// holds; FactExtractionTimeout kept its value. The consolidation group logs
	// it once at boot, because the config is loaded before any logger exists.
	FactExtractionTimeoutIgnored string
}

// DefaultFactExtractionTimeout is the bound on one consolidation model call
// when CONSOLIDATION_EXTRACTION_TIMEOUT_SECONDS is not set. It sits well past
// a healthy extraction (seconds) and below DefaultEventDispatchTimeout, so
// even where a model call still shares a write transaction with other work a
// hung call is abandoned before a projection queued behind it is cut off.
const DefaultFactExtractionTimeout = 2 * time.Minute

// ExtractionTimeout returns the bound on one consolidation model call:
// FactExtractionTimeout when positive, DefaultFactExtractionTimeout otherwise.
func (l LLMConfig) ExtractionTimeout() time.Duration {
	if l.FactExtractionTimeout > 0 {
		return l.FactExtractionTimeout
	}
	return DefaultFactExtractionTimeout
}

// ServerConfig holds configuration for the HTTP server.
type ServerConfig struct {
	// Port is the port the HTTP server listens on.
	// Default: 8080
	Port int

	// Host is the host address the HTTP server binds to.
	// Default: "0.0.0.0"
	Host string
}

// The values of ACCOUNT_MODE. It is a deployment setting, not a tenant concept.
const (
	// AccountModeOff keeps the behavior before the setting existed: a write
	// with no account is stored with none. It is the default, so a product that
	// never sets ACCOUNT_MODE is unchanged.
	AccountModeOff = "off"
	// AccountModeSingle is an instance that holds one person's account. A write
	// with no account is stored under that account and logged as an error; once
	// the instance holds a second account it is refused.
	AccountModeSingle = "single"
	// AccountModeShared is an instance that may hold many accounts. A write
	// with no account is refused.
	AccountModeShared = "shared"
)

// The values of ACCOUNT_VISIBILITY: who inside one account reads a record of a
// type that declares no visibility of its own.
const (
	// AccountVisibilityMember keeps the per-member rule inside the account
	// fence: the record's creator, or a member holding a read grant. It is the
	// default, so a product that sets only ACCOUNT_MODE gains only the account
	// predicate.
	AccountVisibilityMember = "member"
	// AccountVisibilityAccount lets every member and agent of the account read
	// the account's records.
	AccountVisibilityAccount = "account"
)

// The values of ACCOUNT_IMPERSONATION: whether an owner or admin of an account
// may act as a member of it.
const (
	// AccountImpersonationOn is the default, so a service that never sets
	// ACCOUNT_IMPERSONATION is unchanged.
	AccountImpersonationOn = "on"
	// AccountImpersonationOff lets nobody act as anybody else.
	AccountImpersonationOff = "off"
)

// EffectiveAccountImpersonation is AccountImpersonation with the empty value
// read as "on".
func (c Config) EffectiveAccountImpersonation() string {
	if c.AccountImpersonation == "" {
		return AccountImpersonationOn
	}
	return c.AccountImpersonation
}

// ImpersonationOff reports whether the instance switches impersonation off.
func (c Config) ImpersonationOff() bool {
	return c.EffectiveAccountImpersonation() == AccountImpersonationOff
}

// EffectiveAccountVisibility is AccountVisibility with the empty value read as
// "member".
func (c Config) EffectiveAccountVisibility() string {
	if c.AccountVisibility == "" {
		return AccountVisibilityMember
	}
	return c.AccountVisibility
}

// EffectiveAccountMode is AccountMode with the empty value read as "off".
func (c Config) EffectiveAccountMode() string {
	if c.AccountMode == "" {
		return AccountModeOff
	}
	return c.AccountMode
}

// ValidateAccountMode refuses an ACCOUNT_MODE, an ACCOUNT_VISIBILITY or an
// ACCOUNT_IMPERSONATION that is not one of the defined values. The start path
// calls it on its own (the account fence's provider) because nothing on that
// path calls Validate: an unknown value must stop the start rather than be read
// as one of the others. A mistyped "off" read as "on" would leave impersonation
// open on a service that meant to close it.
func (c Config) ValidateAccountMode() error {
	switch c.AccountMode {
	case "", AccountModeOff, AccountModeSingle, AccountModeShared:
	default:
		return fmt.Errorf("%w (got %q)", ErrInvalidAccountMode, c.AccountMode)
	}
	switch c.AccountVisibility {
	case "", AccountVisibilityMember, AccountVisibilityAccount:
	default:
		return fmt.Errorf("%w (got %q)", ErrInvalidAccountVisibility, c.AccountVisibility)
	}
	switch c.AccountImpersonation {
	case "", AccountImpersonationOn, AccountImpersonationOff:
		return nil
	default:
		return fmt.Errorf("%w (got %q)", ErrInvalidAccountImpersonation, c.AccountImpersonation)
	}
}

// ValidateSharedInstanceAdmin refuses ACCOUNT_MODE=shared with sign-in on and
// no INSTANCE_ADMIN_ACCOUNT (wm-fhaf6h). Unset, the owner or admin of ANY
// account may change the records the instance owns, and on an instance with
// sign-in every person owns the account their first sign-in made. single keeps
// that fallback (one person's instance) and off has no instance records. With
// no sign-in the setting is ignored — every caller is the dev user — so it is
// not asked for. serve calls this before it starts; a command-line run is a
// system caller and is not affected.
func (c Config) ValidateSharedInstanceAdmin() error {
	if c.EffectiveAccountMode() != AccountModeShared || !c.AuthEnabled() {
		return nil
	}
	if strings.TrimSpace(c.InstanceAdminAccountID) == "" {
		return ErrInstanceAdminAccountRequired
	}
	return nil
}

// ValidateCell refuses a cell (CELL_ID) whose knowledge graph is a single
// store (OXIGRAPH_STORE_PATH or OXIGRAPH_URL, with no
// OXIGRAPH_ACCOUNT_STORE_PATH). A cell projects only the accounts recorded on
// it, and the projector can tell an event's account apart only when each
// account has its own store; a single store drops the account, so every cell
// would write every account into it. Per-account stores, or no graph at all,
// pass.
//
// It also refuses a cell with any ACCOUNT_MODE other than shared, because a
// cell holds many accounts by definition. With the account fence off
// (ACCOUNT_MODE off or unset) a cell's request check admits only its own
// accounts, but a read inside an unfenced repository is filtered by creator
// and grants, not by account, so a person who belongs to accounts on two
// cells could read the other cell's records. ACCOUNT_MODE=single is for an
// instance with one account: the resource, person and organization commands
// write for that account and never check the cell. Whether the fence is
// armed is known only once the store is open; the account partition checks
// that when the cell starts.
//
// And it refuses a cell with sign-in (AuthEnabled) whose JWT_SIGNING_KEY is
// unset or "auto": each cell would make its own key, so an access token
// signed on one cell would be refused on every other. Every cell must be
// given the same key. A cell with no sign-in issues no tokens, and its key is
// ignored, so it is not asked for.
//
// With CELL_ID unset nothing is checked.
func (c Config) ValidateCell() error {
	if c.CellID == "" {
		return nil
	}
	if c.Oxigraph.Active() && !c.Oxigraph.PerAccount() {
		return ErrCellNeedsPerAccountGraph
	}
	if mode := c.EffectiveAccountMode(); mode != AccountModeShared {
		return fmt.Errorf("%w (CELL_ID=%s, ACCOUNT_MODE=%s)", ErrCellNeedsSharedAccountMode, c.CellID, mode)
	}
	if c.AuthEnabled() {
		if key := strings.TrimSpace(c.OAuth.JWTSigningKey); key == "" || key == "auto" {
			return ErrCellNeedsSigningKey
		}
	}
	return nil
}

// Validate checks that the configuration is valid.
// Returns an error if any required fields are missing or invalid.
func (c *Config) Validate() error {
	if c.DatabaseDSN == "" {
		return ErrMissingDatabaseDSN
	}

	if err := c.ValidateAccountMode(); err != nil {
		return err
	}

	if c.LogLevel != "" {
		validLevels := map[string]bool{
			"debug": true,
			"info":  true,
			"warn":  true,
			"error": true,
		}
		if !validLevels[c.LogLevel] {
			return ErrInvalidLogLevel
		}
	}

	return nil
}

// Default returns a Config with default values for local development.
// MinJobLeaseTTL is the smallest JOB_LEASE_TTL that takes: a lease is renewed
// every third of its TTL, and a renewal must have time to land.
const MinJobLeaseTTL = time.Second

func Default() Config {
	return Config{
		DatabaseDSN: "weos.db",
		LogLevel:    "info",
		Server: ServerConfig{
			Port: 8080,
			Host: "0.0.0.0",
		},
		SessionSecret: DefaultSessionSecret,
		LLM: LLMConfig{
			GeminiModel:           DefaultGeminiModel,
			FactExtractionTimeout: DefaultFactExtractionTimeout,
		},
		OAuth: OAuthConfig{
			DynamicRegistration: false,
		},
		Storage: StorageConfig{
			LocalPath:          "./uploads",
			S3Region:           "us-east-1",
			MaxUploadBytes:     50 << 20, // 50 MB
			ReadThroughTimeout: DefaultStorageReadThroughTimeout,
		},
		Worker: WorkerConfig{
			RunInProcess:              false,
			BatchSize:                 100,
			PollInterval:              time.Second,
			MaxRetries:                5,
			RetryBackoff:              100 * time.Millisecond,
			MaxRetryBackoff:           5 * time.Second,
			LagLogInterval:            30 * time.Second,
			ErasureDrainTimeout:       30 * time.Second,
			ErasureDrainStaleAfter:    10 * time.Minute,
			ErasureTimeout:            15 * time.Minute,
			ErasureParticipantTimeout: 2 * time.Minute,
		},
		Features: FeaturesConfig{
			CacheMaxAge:   15 * time.Minute,
			NotifyChannel: "weos_feature_cache",
		},
		EventDispatchTimeout: DefaultEventDispatchTimeout,
	}
}

// DefaultEventDispatchTimeout is the bound on one committed event's
// synchronous projection when EVENT_DISPATCH_TIMEOUT_SECONDS is not set.
//
// The bound exists to free a handler that is truly hung — a lock that is never
// released — so its request and goroutine are not held for ever. It is not
// meant to bound a healthy wait, and no value can: on SQLite the in-process
// write gate only warns after 10s and then waits as long as the queue holds
// the writer. A healthy projection can queue behind a subscriber batch that
// holds the writer across an LLM call (wm-hgjrgp, the fix for that wait), and
// a cut-off there leaves a write that was saved missing from reads, which is
// worse than a slow request. So the default is a generous 5 minutes: far past
// any healthy wait seen, still finite. The knowledge graph is not on this
// path: graph sync runs as a background subscriber, not a synchronous handler.
const DefaultEventDispatchTimeout = 5 * time.Minute

// maxDispatchTimeoutSeconds is the largest EVENT_DISPATCH_TIMEOUT_SECONDS a
// time.Duration can hold (about 292 years). One more second overflows to a
// negative Duration, which DispatchTimeout would read as no bound at all.
const maxDispatchTimeoutSeconds = int64(math.MaxInt64 / int64(time.Second))

// DispatchTimeoutDisabled, set as Config.EventDispatchTimeout, turns the bound
// on each event's synchronous projection off. A Go caller uses it instead of
// 0, which means the default. EVENT_DISPATCH_TIMEOUT_SECONDS=0 stores it.
const DispatchTimeoutDisabled time.Duration = -1

// DispatchTimeout returns the bound to put on each committed event's
// synchronous projection: EventDispatchTimeout when it is positive, the
// default when it is zero, and zero — no bound — when it is negative.
func (c Config) DispatchTimeout() time.Duration {
	switch {
	case c.EventDispatchTimeout > 0:
		return c.EventDispatchTimeout
	case c.EventDispatchTimeout == 0:
		return DefaultEventDispatchTimeout
	default:
		return 0
	}
}

// LoadFromEnvironment loads configuration values from environment variables.
// This should be called after creating a Config to populate values from the environment.
func (c *Config) LoadFromEnvironment() {
	if dsn := os.Getenv("DATABASE_DSN"); dsn != "" {
		c.DatabaseDSN = dsn
	}

	if logLevel := os.Getenv("LOG_LEVEL"); logLevel != "" {
		c.LogLevel = logLevel
	}

	if portStr := os.Getenv("SERVER_PORT"); portStr != "" {
		if port, err := strconv.Atoi(portStr); err == nil && port > 0 {
			c.Server.Port = port
		}
	}

	if host := os.Getenv("SERVER_HOST"); host != "" {
		c.Server.Host = host
	}

	if secret := os.Getenv("SESSION_SECRET"); secret != "" {
		c.SessionSecret = secret
	}

	if v := os.Getenv("PASSWORD_AUTH_ENABLED"); v != "" {
		if enabled, err := strconv.ParseBool(v); err == nil {
			c.PasswordAuthEnabled = enabled
		}
	}

	// A positive number of seconds sets the bound; 0 turns it off. Anything
	// else is ignored and keeps the current value, the same rule the WORKER_*
	// tunables follow: a typo must not unbound a write path. Unlike them, the
	// ignored value is recorded, so boot can warn that "5m" did not take. A
	// count of seconds past maxDispatchTimeoutSeconds is ignored the same way:
	// the multiply would overflow to a negative Duration, which reads as "off".
	if v := os.Getenv("EVENT_DISPATCH_TIMEOUT_SECONDS"); v != "" {
		c.EventDispatchTimeoutIgnored = ""
		n, err := strconv.Atoi(strings.TrimSpace(v))
		switch {
		case err != nil || n < 0 || int64(n) > maxDispatchTimeoutSeconds:
			c.EventDispatchTimeoutIgnored = v
		case n > 0:
			c.EventDispatchTimeout = time.Duration(n) * time.Second
		default:
			c.EventDispatchTimeout = DispatchTimeoutDisabled
		}
	}

	if v := os.Getenv("PASSWORD_REGISTRATION_ENABLED"); v != "" {
		if enabled, err := strconv.ParseBool(v); err == nil {
			c.PasswordRegistrationEnabled = enabled
		}
	}

	if apiKey := os.Getenv("GEMINI_API_KEY"); apiKey != "" {
		c.LLM.GeminiAPIKey = apiKey
	}

	if model := os.Getenv("GEMINI_MODEL"); model != "" {
		c.LLM.GeminiModel = model
	}

	// A positive number of seconds sets the bound; anything else keeps the
	// current value. There is deliberately no "off": an unbounded model call
	// is what this bound exists to prevent.
	if v := os.Getenv("CONSOLIDATION_EXTRACTION_TIMEOUT_SECONDS"); v != "" {
		c.LLM.FactExtractionTimeoutIgnored = ""
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 && int64(n) <= maxDispatchTimeoutSeconds {
			c.LLM.FactExtractionTimeout = time.Duration(n) * time.Second
		} else {
			c.LLM.FactExtractionTimeoutIgnored = v
		}
	}

	if clientID := os.Getenv("GOOGLE_CLIENT_ID"); clientID != "" {
		c.OAuth.GoogleClientID = clientID
	}

	if clientSecret := os.Getenv("GOOGLE_CLIENT_SECRET"); clientSecret != "" {
		c.OAuth.GoogleClientSecret = clientSecret
	}

	if clientID := os.Getenv("NETSUITE_CLIENT_ID"); clientID != "" {
		c.OAuth.NetSuiteClientID = clientID
	}

	if clientSecret := os.Getenv("NETSUITE_CLIENT_SECRET"); clientSecret != "" {
		c.OAuth.NetSuiteClientSecret = clientSecret
	}

	if accountID := os.Getenv("NETSUITE_ACCOUNT_ID"); accountID != "" {
		c.OAuth.NetSuiteAccountID = accountID
	}

	if scopes := os.Getenv("NETSUITE_SCOPES"); strings.TrimSpace(scopes) != "" {
		parsed := strings.FieldsFunc(scopes, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t'
		})
		// Only override pericarp's default scope list if parsing actually
		// produced something — a whitespace-only override (common in
		// templated env files) would otherwise wipe the defaults.
		if len(parsed) > 0 {
			c.OAuth.NetSuiteScopes = parsed
		}
	}

	if clientID := os.Getenv("APPLE_CLIENT_ID"); clientID != "" {
		c.OAuth.AppleClientID = clientID
	}

	if teamID := os.Getenv("APPLE_TEAM_ID"); teamID != "" {
		c.OAuth.AppleTeamID = teamID
	}

	if keyID := os.Getenv("APPLE_KEY_ID"); keyID != "" {
		c.OAuth.AppleKeyID = keyID
	}

	if privateKey := os.Getenv("APPLE_PRIVATE_KEY"); privateKey != "" {
		// .p8 contents are multi-line PEM. When supplied through a single-line
		// env var (the usual case for CI/secret managers) the newlines arrive
		// escaped as the two characters "\n" — restore them so the ES256
		// signer can parse the PEM block.
		c.OAuth.ApplePrivateKey = strings.ReplaceAll(privateKey, "\\n", "\n")
	}

	if frontendURL := os.Getenv("FRONTEND_URL"); frontendURL != "" {
		c.OAuth.FrontendURL = frontendURL
	}

	if baseURL := os.Getenv("BASE_URL"); baseURL != "" {
		c.OAuth.BaseURL = baseURL
	}

	if jwtKey := os.Getenv("JWT_SIGNING_KEY"); jwtKey != "" {
		c.OAuth.JWTSigningKey = jwtKey
	}

	if dynReg := os.Getenv("OAUTH_DYNAMIC_REGISTRATION"); dynReg != "" {
		if enabled, err := strconv.ParseBool(dynReg); err == nil {
			c.OAuth.DynamicRegistration = enabled
		}
	}

	if allowed := os.Getenv("OAUTH_ALLOWED_EMAILS"); allowed != "" {
		c.OAuth.AllowedEmails = parseAllowedEmails(allowed)
	}

	if provider := os.Getenv("OAUTH_DEFAULT_PROVIDER"); provider != "" {
		c.OAuth.DefaultProvider = provider
	}

	// Normalized once, here, so the door's sign-in address and the iss check
	// read one value. A value that is only slashes is not set.
	if issuer := NormalizeTrustedIssuer(os.Getenv(EnvTrustedIssuer)); issuer != "" {
		c.TrustedIssuer.Issuer = issuer
	}
	if jwksURL := strings.TrimSpace(os.Getenv(EnvTrustedIssuerJWKSURL)); jwksURL != "" {
		c.TrustedIssuer.JWKSURL = jwksURL
	}
	if audience := strings.TrimSpace(os.Getenv(EnvTrustedIssuerAudience)); audience != "" {
		c.TrustedIssuer.Audience = audience
	}
	if v := strings.TrimSpace(os.Getenv(EnvTrustedIssuerLinkPasswordOwners)); v != "" {
		if enabled, err := strconv.ParseBool(v); err == nil {
			c.TrustedIssuer.LinkPasswordOwners = enabled
		}
	}

	if smtpHost := os.Getenv("SMTP_HOST"); smtpHost != "" {
		c.SMTP.Host = smtpHost
	}
	if smtpPort := os.Getenv("SMTP_PORT"); smtpPort != "" {
		c.SMTP.Port = smtpPort
	}
	if smtpUser := os.Getenv("SMTP_USERNAME"); smtpUser != "" {
		c.SMTP.Username = smtpUser
	}
	if smtpPass := os.Getenv("SMTP_PASSWORD"); smtpPass != "" {
		c.SMTP.Password = smtpPass
	}
	if smtpFrom := os.Getenv("SMTP_FROM"); smtpFrom != "" {
		c.SMTP.From = smtpFrom
	}

	if v := os.Getenv("STORAGE_LOCAL_PATH"); v != "" {
		c.Storage.LocalPath = v
	}
	if v := os.Getenv("STORAGE_GCS_BUCKET"); v != "" {
		c.Storage.GCSBucket = v
	}
	if v := os.Getenv("STORAGE_S3_BUCKET"); v != "" {
		c.Storage.S3Bucket = v
	}
	if v := os.Getenv("STORAGE_S3_REGION"); v != "" {
		c.Storage.S3Region = v
	}
	if v := os.Getenv("STORAGE_MAX_UPLOAD_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			c.Storage.MaxUploadBytes = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("STORAGE_READ_THROUGH_TIMEOUT")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			c.Storage.ReadThroughTimeout = d
		}
	}

	if v := strings.ToLower(strings.TrimSpace(os.Getenv("ACCOUNT_MODE"))); v != "" {
		c.AccountMode = v
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("ACCOUNT_VISIBILITY"))); v != "" {
		c.AccountVisibility = v
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("ACCOUNT_IMPERSONATION"))); v != "" {
		c.AccountImpersonation = v
	}
	if v := strings.TrimSpace(os.Getenv("CELL_ID")); v != "" {
		c.CellID = v
	}
	if v := strings.TrimSpace(os.Getenv("WEOS_INSTANCE_ID")); v != "" {
		c.JobInstanceID = v
	}
	if v := strings.TrimSpace(os.Getenv("JOB_LEASE_TTL")); v != "" {
		c.JobLeaseTTLIgnored = ""
		if d, err := time.ParseDuration(v); err == nil && d >= MinJobLeaseTTL {
			c.JobLeaseTTL = d
		} else {
			c.JobLeaseTTLIgnored = v
		}
	}

	if v := os.Getenv("OXIGRAPH_URL"); v != "" {
		c.Oxigraph.URL = v
		c.Oxigraph.Enabled = true
	}
	if v := os.Getenv("OXIGRAPH_STORE_PATH"); v != "" {
		c.Oxigraph.Path = v
	}
	if v := os.Getenv("OXIGRAPH_ACCOUNT_STORE_PATH"); v != "" {
		c.Oxigraph.AccountStorePath = v
	}
	if v := os.Getenv("OXIGRAPH_ACCOUNT_STORE_MAX_OPEN"); v != "" {
		c.Oxigraph.AccountStoreMaxOpenIgnored = ""
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 0 {
			c.Oxigraph.AccountStoreMaxOpen = n
		} else {
			// A typo must not quietly leave the cap unbounded: record it so
			// boot warns (Article XI).
			c.Oxigraph.AccountStoreMaxOpenIgnored = v
		}
	}
	if v := os.Getenv("OXIGRAPH_ENABLED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Oxigraph.Enabled = b
		}
	}
	if v := os.Getenv("FEATURE_CACHE_MAX_AGE_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Features.CacheMaxAge = time.Duration(n) * time.Second
		}
	}
	if v := os.Getenv("FEATURE_NOTIFY_CHANNEL"); v != "" {
		c.Features.NotifyChannel = v
	}
	if v := os.Getenv("FEATURE_PRIMARY_ACCOUNT_ID"); v != "" {
		c.Features.PrimaryAccountID = v
	}
	if v := os.Getenv("FEATURES"); v != "" {
		c.Features.Declared, c.Features.DeclarationError = parseFeatureDeclarations(v)
	}
	if v := strings.TrimSpace(os.Getenv("INSTANCE_ADMIN_ACCOUNT")); v != "" {
		c.InstanceAdminAccountID = v
	}

	if v := os.Getenv("OXIGRAPH_USERNAME"); v != "" {
		c.Oxigraph.Username = v
	}
	if v := os.Getenv("OXIGRAPH_PASSWORD"); v != "" {
		c.Oxigraph.Password = v
	}
	if v := os.Getenv("OXIGRAPH_QUERY_TIMEOUT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Oxigraph.QueryTimeoutSeconds = n
		}
	}
	if v := os.Getenv("OXIGRAPH_REBUILD"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Oxigraph.Rebuild = b
		}
	}

	c.loadWorkerFromEnvironment()
}

// loadWorkerFromEnvironment reads the WORKER_* tunables. It deliberately does
// NOT read WORKER_RUN_IN_PROCESS: whether this process runs the background
// subscribers is decided per-command (the serve command opts in via
// loadServeConfig), not globally here. Reading it here would let any
// short-lived CLI command that builds the Fx graph (resource, person, …)
// accidentally start workers when the var is set in a shared environment.
func (c *Config) loadWorkerFromEnvironment() {
	if v := os.Getenv("WORKER_BATCH_SIZE"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Worker.BatchSize = n
		}
	}
	if v := os.Getenv("WORKER_POLL_INTERVAL_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Worker.PollInterval = time.Duration(n) * time.Millisecond
		}
	}
	if v := os.Getenv("WORKER_MAX_RETRIES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			c.Worker.MaxRetries = n
		}
	}
	if v := os.Getenv("WORKER_RETRY_BACKOFF_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Worker.RetryBackoff = time.Duration(n) * time.Millisecond
		}
	}
	if v := os.Getenv("WORKER_MAX_RETRY_BACKOFF_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Worker.MaxRetryBackoff = time.Duration(n) * time.Millisecond
		}
	}
	if v := os.Getenv("WORKER_LAG_LOG_INTERVAL_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			c.Worker.LagLogInterval = time.Duration(n) * time.Second
		}
	}
	if v := os.Getenv("ACCOUNT_ERASURE_DRAIN_TIMEOUT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Worker.ErasureDrainTimeout = time.Duration(n) * time.Second
		}
	}
	if v := os.Getenv("ACCOUNT_ERASURE_DRAIN_STALE_AFTER_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Worker.ErasureDrainStaleAfter = time.Duration(n) * time.Second
		}
	}
	if v := os.Getenv("ACCOUNT_ERASURE_TIMEOUT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Worker.ErasureTimeout = time.Duration(n) * time.Second
		}
	}
	if v := os.Getenv("ACCOUNT_ERASURE_PARTICIPANT_TIMEOUT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.Worker.ErasureParticipantTimeout = time.Duration(n) * time.Second
		}
	}
}

// parseFeatureDeclarations reads the FEATURES environment variable: a JSON
// array of declarations, matching the shape a code declaration has.
//
//	FEATURES='[{"key":"ledger-export","displayName":"Ledger export","default":false,"manageable":true}]'
//
// A malformed value is an error rather than an empty list. Silently declaring
// nothing would leave every call site answering its own default, which looks
// exactly like a working instance with every feature off — the failure mode
// hardest to notice and hardest to explain.
func parseFeatureDeclarations(raw string) ([]entities.FeatureMeta, error) {
	var declared []entities.FeatureMeta
	if err := json.Unmarshal([]byte(raw), &declared); err != nil {
		return nil, fmt.Errorf(
			"FEATURES must be a JSON array of feature declarations: %w", err)
	}
	for i, m := range declared {
		if err := m.Validate(); err != nil {
			return nil, fmt.Errorf("FEATURES entry %d: %w", i, err)
		}
	}
	return declared, nil
}
