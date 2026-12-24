package config

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// A trusted issuer takes the API out of dev mode as OAuth and password sign-in
// do, from the first of its settings: a partial or unusable one locks the API
// rather than leaving the dev user signed in for everyone.
func TestAuthEnabled(t *testing.T) {
	door := TrustedIssuerConfig{
		Issuer:   "https://money.weos.cloud",
		JWKSURL:  "https://money.weos.cloud/door/jwks.json",
		Audience: "a1b2c3d4",
	}
	cases := map[string]struct {
		cfg  Config
		want bool
	}{
		"nothing configured":             {Default(), false},
		"password sign-in":               {Config{PasswordAuthEnabled: true}, true},
		"google":                         {Config{OAuth: OAuthConfig{GoogleClientID: "id", GoogleClientSecret: "secret"}}, true},
		"trusted issuer only":            {Config{SessionSecret: "a-secret-of-this-instance-alone", TrustedIssuer: door}, true},
		"trusted issuer, default secret": {Config{SessionSecret: DefaultSessionSecret, TrustedIssuer: door}, true},
		"one trusted-issuer setting":     {Config{TrustedIssuer: TrustedIssuerConfig{Issuer: door.Issuer}}, true},
		"unusable key-list address":      {Config{TrustedIssuer: TrustedIssuerConfig{Issuer: door.Issuer, JWKSURL: "jwks.json", Audience: door.Audience}}, true},
		"trusted-issuer settings of only spaces": {
			Config{TrustedIssuer: TrustedIssuerConfig{Issuer: "  ", JWKSURL: " ", Audience: "\t"}}, false,
		},
	}
	for name, c := range cases {
		cfg := c.cfg
		if got := cfg.AuthEnabled(); got != c.want {
			t.Errorf("%s: AuthEnabled() = %v, want %v", name, got, c.want)
		}
	}
}

func TestUsesPublicSessionSecret(t *testing.T) {
	for secret, want := range map[string]bool{
		DefaultSessionSecret:              true,
		"  " + DefaultSessionSecret + " ": true,
		"":                                true,
		"   ":                             true,
		"a-secret-of-this-instance-alone": false,
	} {
		cfg := Config{SessionSecret: secret}
		if got := cfg.UsesPublicSessionSecret(); got != want {
			t.Errorf("UsesPublicSessionSecret() with SESSION_SECRET %q = %v, want %v", secret, got, want)
		}
	}
	if cfg := Default(); !cfg.UsesPublicSessionSecret() {
		t.Errorf("Default() must use the public session secret, got %q", cfg.SessionSecret)
	}
}

func TestLoadFromEnvironment_SMTP(t *testing.T) {
	t.Setenv("SMTP_HOST", "mail.example.com")
	t.Setenv("SMTP_PORT", "2525")
	t.Setenv("SMTP_USERNAME", "user")
	t.Setenv("SMTP_PASSWORD", "pass")
	t.Setenv("SMTP_FROM", "noreply@example.com")

	cfg := Default()
	cfg.LoadFromEnvironment()

	if cfg.SMTP.Host != "mail.example.com" {
		t.Fatalf("expected Host mail.example.com, got %s", cfg.SMTP.Host)
	}
	if cfg.SMTP.Port != "2525" {
		t.Fatalf("expected Port 2525, got %s", cfg.SMTP.Port)
	}
	if cfg.SMTP.Username != "user" {
		t.Fatalf("expected Username user, got %s", cfg.SMTP.Username)
	}
	if cfg.SMTP.Password != "pass" {
		t.Fatalf("expected Password pass, got %s", cfg.SMTP.Password)
	}
	if cfg.SMTP.From != "noreply@example.com" {
		t.Fatalf("expected From noreply@example.com, got %s", cfg.SMTP.From)
	}
}

func TestLoadFromEnvironment_SMTP_NotSet(t *testing.T) {
	cfg := Default()
	cfg.LoadFromEnvironment()

	if cfg.SMTP.Host != "" {
		t.Fatalf("expected empty Host, got %s", cfg.SMTP.Host)
	}
	if cfg.SMTP.Port != "" {
		t.Fatalf("expected empty Port, got %s", cfg.SMTP.Port)
	}
}

func TestLoadFromEnvironment_NetSuiteScopes(t *testing.T) {
	tests := []struct {
		name string
		env  string
		want []string
	}{
		{"comma-separated", "rest_webservices,openid", []string{"rest_webservices", "openid"}},
		{"space-separated", "rest_webservices openid", []string{"rest_webservices", "openid"}},
		{"mixed with whitespace", " rest_webservices ,  openid\trestlets ", []string{"rest_webservices", "openid", "restlets"}},
		{"single scope", "openid", []string{"openid"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NETSUITE_SCOPES", tc.env)
			cfg := Default()
			cfg.LoadFromEnvironment()
			if !reflect.DeepEqual(cfg.OAuth.NetSuiteScopes, tc.want) {
				t.Fatalf("NetSuiteScopes = %#v, want %#v", cfg.OAuth.NetSuiteScopes, tc.want)
			}
		})
	}
}

func TestLoadFromEnvironment_NetSuiteScopes_NotSet(t *testing.T) {
	cfg := Default()
	cfg.LoadFromEnvironment()
	if cfg.OAuth.NetSuiteScopes != nil {
		t.Fatalf("expected nil NetSuiteScopes when env not set, got %#v", cfg.OAuth.NetSuiteScopes)
	}
}

func TestDefaultOAuthProvider(t *testing.T) {
	tests := []struct {
		name string
		mut  func(*Config)
		want string
	}{
		{
			name: "explicit override wins",
			mut: func(c *Config) {
				c.OAuth.DefaultProvider = "netsuite"
				c.OAuth.GoogleClientID = "g"
				c.OAuth.GoogleClientSecret = "s"
			},
			want: "netsuite",
		},
		{
			name: "google preferred when configured",
			mut: func(c *Config) {
				c.OAuth.GoogleClientID = "g"
				c.OAuth.GoogleClientSecret = "s"
				c.OAuth.NetSuiteClientID = "n"
				c.OAuth.NetSuiteClientSecret = "ns"
				c.OAuth.NetSuiteAccountID = "1234567"
			},
			want: "google",
		},
		{
			name: "netsuite-only deployment",
			mut: func(c *Config) {
				c.OAuth.NetSuiteClientID = "n"
				c.OAuth.NetSuiteClientSecret = "ns"
				c.OAuth.NetSuiteAccountID = "1234567"
			},
			want: "netsuite",
		},
		{
			name: "apple-only deployment",
			mut: func(c *Config) {
				c.OAuth.AppleClientID = "app.finexity.web"
				c.OAuth.AppleTeamID = "TEAM123"
				c.OAuth.AppleKeyID = "KEY123"
				c.OAuth.ApplePrivateKey = "pem"
			},
			want: "apple",
		},
		{
			name: "google wins over apple",
			mut: func(c *Config) {
				c.OAuth.GoogleClientID = "g"
				c.OAuth.GoogleClientSecret = "s"
				c.OAuth.AppleClientID = "app.finexity.web"
				c.OAuth.AppleTeamID = "TEAM123"
				c.OAuth.AppleKeyID = "KEY123"
				c.OAuth.ApplePrivateKey = "pem"
			},
			want: "google",
		},
		{
			name: "netsuite wins over apple",
			mut: func(c *Config) {
				c.OAuth.NetSuiteClientID = "n"
				c.OAuth.NetSuiteClientSecret = "ns"
				c.OAuth.NetSuiteAccountID = "1234567"
				c.OAuth.AppleClientID = "app.finexity.web"
				c.OAuth.AppleTeamID = "TEAM123"
				c.OAuth.AppleKeyID = "KEY123"
				c.OAuth.ApplePrivateKey = "pem"
			},
			want: "netsuite",
		},
		{
			name: "fallback when nothing configured",
			mut:  func(*Config) {},
			want: "google",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			tc.mut(&cfg)
			if got := cfg.DefaultOAuthProvider(); got != tc.want {
				t.Fatalf("DefaultOAuthProvider() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLoadFromEnvironment_DefaultOAuthProvider(t *testing.T) {
	t.Setenv("OAUTH_DEFAULT_PROVIDER", "netsuite")
	cfg := Default()
	cfg.LoadFromEnvironment()
	if cfg.OAuth.DefaultProvider != "netsuite" {
		t.Fatalf("DefaultProvider = %q, want %q", cfg.OAuth.DefaultProvider, "netsuite")
	}
}

func TestLoadFromEnvironment_OxigraphURLAutoEnables(t *testing.T) {
	t.Setenv("OXIGRAPH_URL", "http://localhost:7878")
	cfg := Default()
	cfg.LoadFromEnvironment()

	if cfg.Oxigraph.URL != "http://localhost:7878" {
		t.Fatalf("URL = %q, want http://localhost:7878", cfg.Oxigraph.URL)
	}
	if !cfg.Oxigraph.Enabled {
		t.Fatal("setting OXIGRAPH_URL must auto-enable the projection")
	}
	if !cfg.Oxigraph.Active() {
		t.Fatal("Active() should be true when URL is set and auto-enabled")
	}
}

func TestLoadFromEnvironment_OxigraphEnabledFalseOverridesURL(t *testing.T) {
	// Staged-rollout path: URL configured but the projection explicitly held
	// off. OXIGRAPH_ENABLED is parsed after the URL auto-enable, so it wins.
	t.Setenv("OXIGRAPH_URL", "http://localhost:7878")
	t.Setenv("OXIGRAPH_ENABLED", "false")
	cfg := Default()
	cfg.LoadFromEnvironment()

	if cfg.Oxigraph.URL != "http://localhost:7878" {
		t.Fatalf("URL = %q, want it preserved", cfg.Oxigraph.URL)
	}
	if cfg.Oxigraph.Enabled {
		t.Fatal("OXIGRAPH_ENABLED=false must override the URL auto-enable")
	}
	if cfg.Oxigraph.Active() {
		t.Fatal("Active() must be false when Enabled is overridden to false")
	}
}

func TestLoadFromEnvironment_OxigraphAccountStorePathEnablesPerAccount(t *testing.T) {
	t.Setenv("OXIGRAPH_ACCOUNT_STORE_PATH", "/data/graph")
	cfg := Default()
	cfg.LoadFromEnvironment()

	if cfg.Oxigraph.AccountStorePath != "/data/graph" {
		t.Fatalf("AccountStorePath = %q, want /data/graph", cfg.Oxigraph.AccountStorePath)
	}
	if !cfg.Oxigraph.PerAccount() {
		t.Fatal("PerAccount() must be true when AccountStorePath is set")
	}
	if !cfg.Oxigraph.Active() {
		t.Fatal("Active() must be true in per-account mode")
	}
}

func TestOxigraphConfig_PerAccountAndActiveDefaults(t *testing.T) {
	var o OxigraphConfig // zero value: no per-account, not active
	if o.PerAccount() {
		t.Error("zero-value config must not be per-account")
	}
	if o.Active() {
		t.Error("zero-value config must be inactive")
	}
	// A single embedded path is active but NOT per-account.
	o.Path = "/data/graph.db"
	if o.PerAccount() {
		t.Error("a single Path must not report per-account mode")
	}
	if !o.Active() {
		t.Error("a single Path must be active")
	}
}

func TestLoadFromEnvironment_OxigraphOptions(t *testing.T) {
	t.Setenv("OXIGRAPH_URL", "http://localhost:7878")
	t.Setenv("OXIGRAPH_USERNAME", "neo")
	t.Setenv("OXIGRAPH_PASSWORD", "trinity")
	t.Setenv("OXIGRAPH_QUERY_TIMEOUT_SECONDS", "15")
	t.Setenv("OXIGRAPH_REBUILD", "true")
	cfg := Default()
	cfg.LoadFromEnvironment()

	if cfg.Oxigraph.Username != "neo" || cfg.Oxigraph.Password != "trinity" {
		t.Errorf("creds = %q/%q, want neo/trinity", cfg.Oxigraph.Username, cfg.Oxigraph.Password)
	}
	if cfg.Oxigraph.QueryTimeoutSeconds != 15 {
		t.Errorf("QueryTimeoutSeconds = %d, want 15", cfg.Oxigraph.QueryTimeoutSeconds)
	}
	if !cfg.Oxigraph.Rebuild {
		t.Error("OXIGRAPH_REBUILD=true should set Rebuild")
	}
}

func TestLoadFromEnvironment_OxigraphInvalidNumericIgnored(t *testing.T) {
	// A non-numeric / non-positive timeout is ignored, leaving the default.
	t.Setenv("OXIGRAPH_QUERY_TIMEOUT_SECONDS", "not-a-number")
	cfg := Default()
	cfg.LoadFromEnvironment()
	if cfg.Oxigraph.QueryTimeoutSeconds != 0 {
		t.Errorf("invalid timeout should be ignored (kept default 0); got %d", cfg.Oxigraph.QueryTimeoutSeconds)
	}
}

func TestLoadFromEnvironment_OxigraphNotSet(t *testing.T) {
	cfg := Default()
	cfg.LoadFromEnvironment()
	if cfg.Oxigraph.URL != "" || cfg.Oxigraph.Enabled {
		t.Fatalf("unset Oxigraph env must leave URL empty and disabled; got %q/%v",
			cfg.Oxigraph.URL, cfg.Oxigraph.Enabled)
	}
	if cfg.Oxigraph.Active() {
		t.Fatal("Active() must be false when nothing is configured")
	}
}

// A whitespace-only override (common in templated env files) must not
// wipe pericarp's default scope list — empty parsing keeps Scopes nil
// so the default kicks in downstream.
func TestLoadFromEnvironment_WorkerTunables(t *testing.T) {
	// WORKER_RUN_IN_PROCESS is deliberately NOT read by LoadFromEnvironment so
	// short-lived CLI commands can't be made to start workers via the env; only
	// the serve command honors it. Set it here to prove it has no effect.
	t.Setenv("WORKER_RUN_IN_PROCESS", "true")
	t.Setenv("WORKER_BATCH_SIZE", "250")
	t.Setenv("WORKER_POLL_INTERVAL_MS", "500")
	t.Setenv("WORKER_MAX_RETRIES", "9")
	t.Setenv("WORKER_RETRY_BACKOFF_MS", "200")
	t.Setenv("WORKER_MAX_RETRY_BACKOFF_MS", "8000")
	t.Setenv("WORKER_LAG_LOG_INTERVAL_SECONDS", "60")
	cfg := Default()
	cfg.LoadFromEnvironment()

	w := cfg.Worker
	if w.RunInProcess {
		t.Error("LoadFromEnvironment must NOT read WORKER_RUN_IN_PROCESS (serve owns that decision)")
	}
	if w.BatchSize != 250 {
		t.Errorf("BatchSize = %d, want 250", w.BatchSize)
	}
	if w.PollInterval != 500*time.Millisecond {
		t.Errorf("PollInterval = %s, want 500ms", w.PollInterval)
	}
	if w.MaxRetries != 9 {
		t.Errorf("MaxRetries = %d, want 9", w.MaxRetries)
	}
	if w.RetryBackoff != 200*time.Millisecond {
		t.Errorf("RetryBackoff = %s, want 200ms", w.RetryBackoff)
	}
	if w.MaxRetryBackoff != 8*time.Second {
		t.Errorf("MaxRetryBackoff = %s, want 8s", w.MaxRetryBackoff)
	}
	if w.LagLogInterval != 60*time.Second {
		t.Errorf("LagLogInterval = %s, want 60s", w.LagLogInterval)
	}
}

// Unset/invalid backoff overrides must leave the Default() values intact so
// operators who tune nothing keep pericarp's 100ms→5s backoff curve.
func TestLoadFromEnvironment_WorkerBackoffDefaultsPreserved(t *testing.T) {
	t.Setenv("WORKER_RETRY_BACKOFF_MS", "0")        // non-positive: ignored
	t.Setenv("WORKER_MAX_RETRY_BACKOFF_MS", "nope") // non-numeric: ignored
	cfg := Default()
	cfg.LoadFromEnvironment()

	if cfg.Worker.RetryBackoff != 100*time.Millisecond {
		t.Errorf("RetryBackoff = %s, want default 100ms", cfg.Worker.RetryBackoff)
	}
	if cfg.Worker.MaxRetryBackoff != 5*time.Second {
		t.Errorf("MaxRetryBackoff = %s, want default 5s", cfg.Worker.MaxRetryBackoff)
	}
}

func TestLoadFromEnvironment_NetSuiteScopes_WhitespaceOnly(t *testing.T) {
	for _, value := range []string{" ", "\t", " , \t , ", ",,"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("NETSUITE_SCOPES", value)
			cfg := Default()
			cfg.LoadFromEnvironment()
			if cfg.OAuth.NetSuiteScopes != nil {
				t.Fatalf("expected nil NetSuiteScopes for whitespace-only env, got %#v", cfg.OAuth.NetSuiteScopes)
			}
		})
	}
}

func TestDispatchTimeout(t *testing.T) {
	for name, c := range map[string]struct {
		set  time.Duration
		want time.Duration
	}{
		"set":                                  {12 * time.Second, 12 * time.Second},
		"unset is the default":                 {0, DefaultEventDispatchTimeout},
		"DispatchTimeoutDisabled turns it off": {DispatchTimeoutDisabled, 0},
		"any negative turns it off":            {-5 * time.Second, 0},
	} {
		cfg := Config{EventDispatchTimeout: c.set}
		if got := cfg.DispatchTimeout(); got != c.want {
			t.Errorf("%s: DispatchTimeout() = %s, want %s", name, got, c.want)
		}
	}
	if got := Default().DispatchTimeout(); got != 5*time.Minute {
		t.Errorf("Default().DispatchTimeout() = %s, want 5m0s", got)
	}
}

func TestLoadFromEnvironment_EventDispatchTimeout(t *testing.T) {
	cases := []struct {
		value   string
		want    time.Duration
		ignored string // the value LoadFromEnvironment reports it ignored
	}{
		{"45", 45 * time.Second, ""},
		{" 45 ", 45 * time.Second, ""},
		{"0", 0, ""}, // turned off
		{"-5", DefaultEventDispatchTimeout, "-5"},
		{"30s", DefaultEventDispatchTimeout, "30s"}, // not a number of seconds
		{"5m", DefaultEventDispatchTimeout, "5m"},
		{"lots", DefaultEventDispatchTimeout, "lots"},
		// The largest whole number of seconds a time.Duration holds is
		// math.MaxInt64 / 1e9 = 9223372036. One more overflows the multiply to
		// a negative Duration, which DispatchTimeout reads as "no bound": a
		// value that large must be ignored and warned about, not turn the
		// bound off without a word.
		{"9223372036", 9223372036 * time.Second, ""},
		{"9223372037", DefaultEventDispatchTimeout, "9223372037"},
		{"18446744073", DefaultEventDispatchTimeout, "18446744073"},
	}
	for _, c := range cases {
		t.Run(c.value, func(t *testing.T) {
			t.Setenv("EVENT_DISPATCH_TIMEOUT_SECONDS", c.value)
			cfg := Default()
			cfg.LoadFromEnvironment()
			if got := cfg.DispatchTimeout(); got != c.want {
				t.Errorf("EVENT_DISPATCH_TIMEOUT_SECONDS=%q: DispatchTimeout() = %s, want %s", c.value, got, c.want)
			}
			if cfg.EventDispatchTimeoutIgnored != c.ignored {
				t.Errorf("EVENT_DISPATCH_TIMEOUT_SECONDS=%q: EventDispatchTimeoutIgnored = %q, want %q",
					c.value, cfg.EventDispatchTimeoutIgnored, c.ignored)
			}
		})
	}
}

func TestLoadFromEnvironment_EventDispatchTimeoutZeroSetsTheSentinel(t *testing.T) {
	t.Setenv("EVENT_DISPATCH_TIMEOUT_SECONDS", "0")
	cfg := Default()
	cfg.LoadFromEnvironment()
	if cfg.EventDispatchTimeout != DispatchTimeoutDisabled {
		t.Errorf("EVENT_DISPATCH_TIMEOUT_SECONDS=0 stored %s, want DispatchTimeoutDisabled", cfg.EventDispatchTimeout)
	}
}

func TestLoadFromEnvironment_ConsolidationExtractionTimeout(t *testing.T) {
	cases := []struct {
		value   string
		want    time.Duration
		ignored string // the value LoadFromEnvironment reports it ignored
	}{
		{"30", 30 * time.Second, ""},
		{" 30 ", 30 * time.Second, ""},
		{"0", DefaultFactExtractionTimeout, "0"}, // no "off": an unbounded model call is what this prevents
		{"-5", DefaultFactExtractionTimeout, "-5"},
		{"2m", DefaultFactExtractionTimeout, "2m"},
		{"9223372037", DefaultFactExtractionTimeout, "9223372037"},
	}
	for _, c := range cases {
		t.Run(c.value, func(t *testing.T) {
			t.Setenv("CONSOLIDATION_EXTRACTION_TIMEOUT_SECONDS", c.value)
			cfg := Default()
			cfg.LoadFromEnvironment()
			if got := cfg.LLM.ExtractionTimeout(); got != c.want {
				t.Errorf("CONSOLIDATION_EXTRACTION_TIMEOUT_SECONDS=%q: ExtractionTimeout() = %s, want %s",
					c.value, got, c.want)
			}
			if cfg.LLM.FactExtractionTimeoutIgnored != c.ignored {
				t.Errorf("CONSOLIDATION_EXTRACTION_TIMEOUT_SECONDS=%q: FactExtractionTimeoutIgnored = %q, want %q",
					c.value, cfg.LLM.FactExtractionTimeoutIgnored, c.ignored)
			}
		})
	}
}

func TestLoadFromEnvironment_OxigraphAccountStoreMaxOpen(t *testing.T) {
	cases := []struct {
		env     string
		want    int
		ignored string // the value recorded so boot can warn that it did not take
	}{
		{"", 0, ""},                     // unset: unbounded, today's behavior
		{"8", 8, ""},                    // a cap
		{" 8 ", 8, ""},                  // surrounding spaces are fine
		{"0", 0, ""},                    // explicit unbounded
		{"-3", 0, "-3"},                 // negative: ignored, and recorded
		{"several", 0, "several"},       // not a number: ignored, and recorded
		{"1_000", 0, "1_000"},           // a Go literal is not a number here
		{"100 stores", 0, "100 stores"}, // a unit is not a number either
	}
	for _, c := range cases {
		t.Run(c.env, func(t *testing.T) {
			if c.env != "" {
				t.Setenv("OXIGRAPH_ACCOUNT_STORE_MAX_OPEN", c.env)
			}
			cfg := Default()
			cfg.LoadFromEnvironment()
			if cfg.Oxigraph.AccountStoreMaxOpen != c.want {
				t.Errorf("OXIGRAPH_ACCOUNT_STORE_MAX_OPEN=%q -> AccountStoreMaxOpen %d, want %d",
					c.env, cfg.Oxigraph.AccountStoreMaxOpen, c.want)
			}
			if cfg.Oxigraph.AccountStoreMaxOpenIgnored != c.ignored {
				t.Errorf("OXIGRAPH_ACCOUNT_STORE_MAX_OPEN=%q -> AccountStoreMaxOpenIgnored %q, want %q",
					c.env, cfg.Oxigraph.AccountStoreMaxOpenIgnored, c.ignored)
			}
		})
	}
}

func TestLoadFromEnvironment_AccountMode(t *testing.T) {
	cases := []struct {
		env, want string
	}{
		{"", AccountModeOff},
		{"single", AccountModeSingle},
		{" Shared ", AccountModeShared},
		{"off", AccountModeOff},
	}
	for _, tc := range cases {
		t.Setenv("ACCOUNT_MODE", tc.env)
		cfg := Default()
		cfg.LoadFromEnvironment()
		if err := cfg.Validate(); err != nil {
			t.Fatalf("ACCOUNT_MODE=%q: %v", tc.env, err)
		}
		if got := cfg.EffectiveAccountMode(); got != tc.want {
			t.Errorf("ACCOUNT_MODE=%q: mode = %q, want %q", tc.env, got, tc.want)
		}
	}
}

func TestValidate_RefusesAnAccountModeNobodyDefined(t *testing.T) {
	cfg := Default()
	cfg.AccountMode = "everyone"
	if err := cfg.Validate(); !errors.Is(err, ErrInvalidAccountMode) {
		t.Fatalf("err = %v, want ErrInvalidAccountMode", err)
	}
}

func TestLoadFromEnvironment_AccountVisibility(t *testing.T) {
	for _, tc := range []struct{ env, want string }{
		{"", AccountVisibilityMember},
		{"member", AccountVisibilityMember},
		{" Account ", AccountVisibilityAccount},
	} {
		t.Setenv("ACCOUNT_VISIBILITY", tc.env)
		cfg := Default()
		cfg.LoadFromEnvironment()
		if err := cfg.ValidateAccountMode(); err != nil {
			t.Fatalf("ACCOUNT_VISIBILITY=%q: %v", tc.env, err)
		}
		if got := cfg.EffectiveAccountVisibility(); got != tc.want {
			t.Errorf("ACCOUNT_VISIBILITY=%q: visibility = %q, want %q", tc.env, got, tc.want)
		}
	}
}

func TestValidateAccountMode_RefusesAnAccountVisibilityNobodyDefined(t *testing.T) {
	cfg := Default()
	cfg.AccountVisibility = "household"
	if err := cfg.ValidateAccountMode(); !errors.Is(err, ErrInvalidAccountVisibility) {
		t.Fatalf("err = %v, want ErrInvalidAccountVisibility", err)
	}
}

// The value is read as its two neighbors are: case and surrounding spaces do
// not matter, and an empty value is an unset one.
func TestLoadFromEnvironment_AccountImpersonation(t *testing.T) {
	for _, tc := range []struct {
		env string
		off bool
	}{
		{"", false},
		{"  ", false},
		{"on", false},
		{"off", true},
		{" OFF ", true},
	} {
		t.Setenv("ACCOUNT_IMPERSONATION", tc.env)
		cfg := Default()
		cfg.LoadFromEnvironment()
		if err := cfg.ValidateAccountMode(); err != nil {
			t.Fatalf("ACCOUNT_IMPERSONATION=%q: %v", tc.env, err)
		}
		if got := cfg.ImpersonationOff(); got != tc.off {
			t.Errorf("ACCOUNT_IMPERSONATION=%q: off = %v, want %v", tc.env, got, tc.off)
		}
	}
}

func TestValidateAccountMode_RefusesAnImpersonationSettingNobodyDefined(t *testing.T) {
	for _, value := range []string{"of", "false", "disabled", "0"} {
		cfg := Default()
		cfg.AccountImpersonation = value
		if err := cfg.ValidateAccountMode(); !errors.Is(err, ErrInvalidAccountImpersonation) {
			t.Errorf("%q: err = %v, want ErrInvalidAccountImpersonation", value, err)
		}
	}
	// A valid visibility does not end the check before the switch is read.
	cfg := Default()
	cfg.AccountVisibility, cfg.AccountImpersonation = AccountVisibilityAccount, "of"
	if err := cfg.Validate(); !errors.Is(err, ErrInvalidAccountImpersonation) {
		t.Errorf("beside a valid visibility: err = %v, want ErrInvalidAccountImpersonation", err)
	}
}

// wm-fhaf6h. Only shared mode with a sign-in needs INSTANCE_ADMIN_ACCOUNT.
func TestValidateSharedInstanceAdmin(t *testing.T) {
	for _, tc := range []struct {
		name, mode, admin string
		signIn            bool
		refused           bool
	}{
		{"shared, sign-in, unset", AccountModeShared, "", true, true},
		{"shared, sign-in, spaces", AccountModeShared, "  ", true, true},
		{"shared, sign-in, set", AccountModeShared, "ops-account", true, false},
		{"shared, no sign-in, unset", AccountModeShared, "", false, false},
		{"single, sign-in, unset", AccountModeSingle, "", true, false},
		{"off, sign-in, unset", AccountModeOff, "", true, false},
		{"empty mode, sign-in, unset", "", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			cfg.AccountMode = tc.mode
			cfg.InstanceAdminAccountID = tc.admin
			cfg.PasswordAuthEnabled = tc.signIn
			err := cfg.ValidateSharedInstanceAdmin()
			if tc.refused && !errors.Is(err, ErrInstanceAdminAccountRequired) {
				t.Fatalf("err = %v, want ErrInstanceAdminAccountRequired", err)
			}
			if !tc.refused && err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
		})
	}
}

// A cell needs per-account graph stores: a single store (a path or a URL)
// keeps no account apart, so it is refused, and per-account stores or no graph
// at all pass. With no CELL_ID nothing is checked.
func TestValidateCell(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cell    string
		graph   func(*OxigraphConfig)
		refused bool
	}{
		{"cell, embedded single store", "cell-a", func(o *OxigraphConfig) { o.Path = "/var/lib/weos/graph" }, true},
		{"cell, remote single store", "cell-a", func(o *OxigraphConfig) { o.URL, o.Enabled = "http://graph:7878", true }, true},
		{"cell, per-account stores", "cell-a", func(o *OxigraphConfig) { o.AccountStorePath = "/var/lib/weos/accounts" }, false},
		{"cell, per-account stores beside a path", "cell-a", func(o *OxigraphConfig) {
			o.AccountStorePath, o.Path = "/var/lib/weos/accounts", "/var/lib/weos/graph"
		}, false},
		{"cell, URL set but disabled", "cell-a", func(o *OxigraphConfig) { o.URL = "http://graph:7878" }, false},
		{"cell, no graph", "cell-a", func(*OxigraphConfig) {}, false},
		{"no cell, single store", "", func(o *OxigraphConfig) { o.URL, o.Enabled = "http://graph:7878", true }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			cfg.CellID = tc.cell
			cfg.AccountMode = AccountModeShared
			tc.graph(&cfg.Oxigraph)
			err := cfg.ValidateCell()
			if tc.refused {
				if !errors.Is(err, ErrCellNeedsPerAccountGraph) {
					t.Fatalf("err = %v, want ErrCellNeedsPerAccountGraph", err)
				}
				for _, name := range []string{"CELL_ID", "OXIGRAPH_ACCOUNT_STORE_PATH", "OXIGRAPH_STORE_PATH", "OXIGRAPH_URL"} {
					if !strings.Contains(err.Error(), name) {
						t.Errorf("the refusal %q does not name %s", err, name)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
		})
	}
}

// A cell holds many accounts, so it runs ACCOUNT_MODE=shared and no other
// mode: off (or unset) does not fence a read by account, and single writes for
// the instance's one account with no check of the cell. Both are refused, and
// the refusal names CELL_ID and ACCOUNT_MODE and says a cell must run
// ACCOUNT_MODE=shared. shared passes, and with no CELL_ID the mode is not
// checked.
func TestValidateCellNeedsSharedAccountMode(t *testing.T) {
	for _, tc := range []struct {
		cell, mode string
		refused    bool
	}{
		{"cell-a", "", true},
		{"cell-a", AccountModeOff, true},
		{"cell-a", AccountModeSingle, true},
		{"cell-a", AccountModeShared, false},
		{"", "", false},
		{"", AccountModeOff, false},
		{"", AccountModeSingle, false},
		{"", AccountModeShared, false},
	} {
		cfg := Default()
		cfg.CellID, cfg.AccountMode = tc.cell, tc.mode
		err := cfg.ValidateCell()
		if !tc.refused {
			if err != nil {
				t.Errorf("cell %q mode %q: err = %v, want nil", tc.cell, tc.mode, err)
			}
			continue
		}
		if !errors.Is(err, ErrCellNeedsSharedAccountMode) {
			t.Errorf("cell %q mode %q: err = %v, want ErrCellNeedsSharedAccountMode", tc.cell, tc.mode, err)
			continue
		}
		for _, words := range []string{"CELL_ID", "ACCOUNT_MODE", "a cell must run ACCOUNT_MODE=shared",
			"ACCOUNT_MODE=" + cfg.EffectiveAccountMode()} {
			if !strings.Contains(err.Error(), words) {
				t.Errorf("the refusal %q does not say %q", err, words)
			}
		}
	}
}

// A cell with sign-in needs one signing key that every cell shares: unset or
// "auto" makes each cell sign with a key of its own, so a valid token from one
// cell is refused on another. The refusal names CELL_ID and JWT_SIGNING_KEY
// and says the key is shared. A cell with no sign-in issues no tokens and is
// not asked for a key, and with no CELL_ID nothing is checked.
func TestValidateCellNeedsASharedSigningKey(t *testing.T) {
	const pemKey = "-----BEGIN RSA PRIVATE KEY-----\nMIIB\n-----END RSA PRIVATE KEY-----"
	for _, tc := range []struct {
		name    string
		cell    string
		signIn  bool
		key     string
		refused bool
	}{
		{"cell, sign-in, key unset", "cell-a", true, "", true},
		{"cell, sign-in, key auto", "cell-a", true, "auto", true},
		{"cell, sign-in, key blank", "cell-a", true, "  ", true},
		{"cell, sign-in, key set", "cell-a", true, pemKey, false},
		{"cell, no sign-in, key unset", "cell-a", false, "", false},
		{"no cell, sign-in, key unset", "", true, "", false},
		{"no cell, sign-in, key auto", "", true, "auto", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			cfg.CellID, cfg.AccountMode = tc.cell, AccountModeShared
			cfg.PasswordAuthEnabled = tc.signIn
			cfg.OAuth.JWTSigningKey = tc.key
			err := cfg.ValidateCell()
			if !tc.refused {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, ErrCellNeedsSigningKey) {
				t.Fatalf("err = %v, want ErrCellNeedsSigningKey", err)
			}
			for _, words := range []string{"CELL_ID", "JWT_SIGNING_KEY", "every cell"} {
				if !strings.Contains(err.Error(), words) {
					t.Errorf("the refusal %q does not say %q", err, words)
				}
			}
		})
	}
}

// Story wm-lj4hjr.5: the background job leases read their instance name and
// their TTL from the environment; a TTL that is not a positive duration is
// left at zero, which the runner reads as its default.
func TestLoadFromEnv_JobLeaseSettings(t *testing.T) {
	t.Setenv("WEOS_INSTANCE_ID", " replica-a ")
	t.Setenv("JOB_LEASE_TTL", "90s")
	c := Default()
	c.LoadFromEnvironment()
	if c.JobInstanceID != "replica-a" || c.JobLeaseTTL != 90*time.Second {
		t.Fatalf("instance %q, ttl %v; want replica-a, 90s", c.JobInstanceID, c.JobLeaseTTL)
	}
	t.Setenv("JOB_LEASE_TTL", "soon")
	c = Default()
	c.LoadFromEnvironment()
	if c.JobLeaseTTL != 0 || c.JobLeaseTTLIgnored != "soon" {
		t.Fatalf("ttl %v, ignored %q from an unreadable JOB_LEASE_TTL; want 0, recorded", c.JobLeaseTTL, c.JobLeaseTTLIgnored)
	}
	// A TTL under the floor cannot be split into renewals; it is ignored too.
	t.Setenv("JOB_LEASE_TTL", "2ns")
	c = Default()
	c.LoadFromEnvironment()
	if c.JobLeaseTTL != 0 || c.JobLeaseTTLIgnored != "2ns" {
		t.Fatalf("ttl %v, ignored %q from JOB_LEASE_TTL=2ns; want 0, recorded", c.JobLeaseTTL, c.JobLeaseTTLIgnored)
	}
}

func TestLoadFromEnvironment_StorageReadThroughTimeout(t *testing.T) {
	cases := []struct {
		value string
		want  time.Duration
	}{
		{"", DefaultStorageReadThroughTimeout},
		{"90s", 90 * time.Second},
		{" 2m ", 2 * time.Minute},
		{"0", DefaultStorageReadThroughTimeout},
		{"-5s", DefaultStorageReadThroughTimeout},
		{"soon", DefaultStorageReadThroughTimeout},
		{"30", DefaultStorageReadThroughTimeout}, // a bare number names no unit
	}
	for _, c := range cases {
		t.Run(c.value, func(t *testing.T) {
			t.Setenv("STORAGE_READ_THROUGH_TIMEOUT", c.value)
			cfg := Default()
			cfg.LoadFromEnvironment()
			if cfg.Storage.ReadThroughTimeout != c.want {
				t.Errorf("STORAGE_READ_THROUGH_TIMEOUT=%q: ReadThroughTimeout = %s, want %s",
					c.value, cfg.Storage.ReadThroughTimeout, c.want)
			}
		})
	}
}
