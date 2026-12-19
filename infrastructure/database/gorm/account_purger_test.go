package gorm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	authmodels "github.com/akeemphilbert/pericarp/pkg/auth/infrastructure/models"
	esinfra "github.com/akeemphilbert/pericarp/pkg/eventsourcing/infrastructure"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"

	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/models"
	"github.com/wepala/weos/v3/internal/oauth"
)

// purgeFixture is a store holding two accounts that share a person, laid out
// the way the running application lays it out: pericarp's auth tables, the
// event log, the core projections and the connector tables.
type purgeFixture struct {
	t  *testing.T
	db *gorm.DB
	pm repositories.ProjectionManager
}

func newPurgeFixture(t *testing.T) *purgeFixture {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), gormConfig())
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	return newPurgeFixtureOn(t, db)
}

// newPurgeFixtureOn lays the fixture's store out on db, an empty database of
// either dialect.
func newPurgeFixtureOn(t *testing.T, db *gorm.DB) *purgeFixture {
	t.Helper()
	if err := db.AutoMigrate(
		&esinfra.GormEventModel{}, &subscriptions.GormParkedEventModel{},
		&authmodels.AgentModel{}, &authmodels.CredentialModel{}, &authmodels.PasswordCredentialModel{},
		&authmodels.AuthSessionModel{}, &authmodels.AccountModel{}, &authmodels.AccountMemberModel{},
		&authmodels.InviteModel{},
		&models.ResourceType{}, &models.Resource{}, &models.Triple{}, &models.EventReference{},
		&models.ResourcePermission{}, &models.BehaviorSettings{}, &models.FeatureSetting{},
		&models.FeatureGrant{}, &models.AccountErasure{},
		&oauth.OAuthClient{}, &oauth.OAuthAuthorizationCode{}, &oauth.OAuthRefreshToken{},
	); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// The casbin gorm adapter's table, by name: the purge reads it by name too.
	idCol := "id INTEGER PRIMARY KEY"
	if db.Name() == "postgres" {
		idCol = "id SERIAL PRIMARY KEY"
	}
	if err := db.Exec("CREATE TABLE casbin_rule (" + idCol + ", ptype TEXT, v0 TEXT, v1 TEXT, v2 TEXT, v3 TEXT, v4 TEXT, v5 TEXT)").Error; err != nil {
		t.Fatalf("create casbin_rule: %v", err)
	}
	pm := &projectionManager{db: db, logger: &testLogger{}}
	schema := json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}}}`)
	if err := pm.EnsureTable(context.Background(), "recipe", schema, nil); err != nil {
		t.Fatalf("ensure recipes table: %v", err)
	}
	if err := db.Create(&models.ResourceType{ID: "urn:type:recipe", Name: "Recipe", Slug: "recipe", Status: "active"}).Error; err != nil {
		t.Fatalf("create resource type: %v", err)
	}
	return &purgeFixture{t: t, db: db, pm: pm}
}

func (f *purgeFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *purgeFixture) account(id string) {
	f.must(f.db.Create(&authmodels.AccountModel{ID: id, Name: id, AccountType: "personal", Active: true}).Error)
}

// person creates an agent with a password credential and a session in each
// of the accounts named.
func (f *purgeFixture) person(agentID string, accounts ...string) {
	f.must(f.db.Create(&authmodels.AgentModel{ID: agentID, Name: agentID, AgentType: "foaf:Person", Status: "active"}).Error)
	credID := "cred-" + agentID
	f.must(f.db.Create(&authmodels.CredentialModel{ID: credID, AgentID: agentID, Provider: "password",
		ProviderUserID: agentID + "@example", Email: agentID + "@example", Active: true}).Error)
	f.must(f.db.Create(&authmodels.PasswordCredentialModel{ID: "pw-" + agentID, CredentialID: credID,
		Algorithm: "bcrypt", Hash: "x"}).Error)
	for _, account := range accounts {
		f.must(f.db.Create(&authmodels.AccountMemberModel{AccountID: account, AgentID: agentID, RoleID: "owner"}).Error)
		f.must(f.db.Create(&authmodels.AuthSessionModel{ID: "sess-" + agentID + "-" + account, AgentID: agentID,
			AccountID: account, CredentialID: credID, Active: true, ExpiresAt: time.Now().Add(time.Hour)}).Error)
		f.must(f.db.Exec("INSERT INTO casbin_rule (ptype, v0, v1, v2) VALUES ('g', ?, 'owner', ?)", agentID, account).Error)
	}
}

func (f *purgeFixture) event(id, aggregate, txID, account string) {
	payload := esinfra.JSONB{"Timestamp": time.Now().Format(time.RFC3339)}
	if account != "" {
		payload["AccountID"] = account
	}
	var position int64
	f.must(f.db.Model(&esinfra.GormEventModel{}).Select("COALESCE(MAX(position), 0) + 1").Scan(&position).Error)
	f.must(f.db.Create(&esinfra.GormEventModel{ID: id, AggregateID: aggregate, EventType: "Resource.Published",
		SequenceNo: int(position), TransactionID: txID, Position: position, Payload: payload}).Error)
}

func (f *purgeFixture) recipe(urn, account, agent string) {
	f.must(f.db.Create(&models.Resource{ID: urn, TypeSlug: "recipe", Data: `{"name":"x"}`, Status: "active",
		CreatedBy: agent, AccountID: account}).Error)
	f.must(f.db.Exec("INSERT INTO recipes (id, type_slug, status, account_id, created_by, name) VALUES (?, 'recipe', 'active', ?, ?, 'x')",
		urn, account, agent).Error)
	f.must(f.db.Create(&models.Triple{Subject: urn, Predicate: "schema:name", Object: "x"}).Error)
	f.must(f.db.Create(&models.EventReference{EventID: "ev-ref-" + urn, ResourceURN: urn}).Error)
	f.must(f.db.Create(&models.ResourcePermission{ID: "perm-" + urn, ResourceID: urn, AgentID: "someone", Actions: `["read"]`, GrantedBy: agent}).Error)
}

func (f *purgeFixture) count(table, where string, args ...any) int64 {
	f.t.Helper()
	var n int64
	f.must(f.db.Table(table).Where(where, args...).Count(&n).Error)
	return n
}

func TestAccountPurger_TakesOnlyEventsOfAggregatesBeingDeleted(t *testing.T) {
	f := newPurgeFixture(t)
	f.account("acct-harbor")
	f.account("acct-cedar")
	f.person("ops", "acct-harbor")                   // belongs to nothing else
	f.person("counsel", "acct-harbor", "acct-cedar") // shared: survives
	f.recipe("urn:recipe:h1", "acct-harbor", "ops")
	f.recipe("urn:recipe:c1", "acct-cedar", "counsel")

	// One transaction carries an event of Harbor Legal's recipe and an event of
	// Cedar Realty's: the surviving aggregate's event must stay.
	f.event("ev-h1", "urn:recipe:h1", "tx-shared", "acct-harbor")
	f.event("ev-c1", "urn:recipe:c1", "tx-shared", "acct-cedar")
	// The account's own aggregate, and counsel's agent aggregate committed in
	// the same transaction as the membership (the invite shape).
	f.event("ev-acct", "acct-harbor", "tx-member", "")
	f.event("ev-counsel", "counsel", "tx-member", "")
	// ops's own auth aggregates go with them.
	f.event("ev-ops", "ops", "tx-ops", "")
	f.event("ev-ops-cred", "cred-ops", "tx-ops", "")
	// counsel's sessions are aggregates of their own: the one scoped to the
	// deleted account goes with it, the one in the other account stays.
	f.event("ev-sess-counsel-harbor", "sess-counsel-acct-harbor", "tx-sess-h", "")
	f.event("ev-sess-counsel-cedar", "sess-counsel-acct-cedar", "tx-sess-c", "")
	// A resource whose row is already gone still names the account in its
	// payload, so it is enumerated by the payload rather than the row.
	f.event("ev-gone", "urn:recipe:gone", "tx-gone", "acct-harbor")
	f.must(f.db.Create(&subscriptions.GormParkedEventModel{Subscriber: "oxigraph", EventID: "ev-h1", EventType: "Resource.Published", Position: 1}).Error)
	f.must(f.db.Create(&subscriptions.GormParkedEventModel{Subscriber: "oxigraph", EventID: "ev-c1", EventType: "Resource.Published", Position: 2}).Error)

	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})
	report, err := purger.Purge(context.Background(), "acct-harbor")
	if err != nil {
		t.Fatalf("Purge: %v", err)
	}

	if report.Members != 2 {
		t.Errorf("report.Members = %d, want 2", report.Members)
	}
	if len(report.DeletedAgents) != 1 || report.DeletedAgents[0] != "ops" {
		t.Errorf("report.DeletedAgents = %v, want [ops]", report.DeletedAgents)
	}
	for _, gone := range []string{"ev-h1", "ev-acct", "ev-ops", "ev-ops-cred", "ev-gone", "ev-sess-counsel-harbor"} {
		if f.count("events", "id = ?", gone) != 0 {
			t.Errorf("event %s of a deleted aggregate survived", gone)
		}
	}
	for _, kept := range []string{"ev-c1", "ev-counsel", "ev-sess-counsel-cedar"} {
		if f.count("events", "id = ?", kept) != 1 {
			t.Errorf("event %s of a surviving aggregate was deleted through the shared transaction", kept)
		}
	}
	if f.count("parked_events", "event_id = ?", "ev-h1") != 0 {
		t.Error("the parked copy of a deleted event survived")
	}
	if f.count("parked_events", "event_id = ?", "ev-c1") != 1 {
		t.Error("the parked copy of a surviving event was deleted")
	}
	if f.count("agents", "id = ?", "counsel") != 1 || f.count("credentials", "agent_id = ?", "counsel") != 1 {
		t.Error("the shared person lost their agent or credential")
	}
	if f.count("account_members", "agent_id = ? AND account_id = ?", "counsel", "acct-cedar") != 1 {
		t.Error("the shared person lost their other membership")
	}
	// wm-1lbdz: the account's sessions go, the shared person's one in it
	// included; only their session in the other account stays.
	if f.count("auth_sessions", "id = ?", "sess-counsel-acct-harbor") != 0 {
		t.Error("the shared person's session in the deleted account survived")
	}
	if f.count("auth_sessions", "account_id = ?", "acct-harbor") != 0 {
		t.Error("a session scoped to the deleted account survived")
	}
	if f.count("auth_sessions", "id = ?", "sess-counsel-acct-cedar") != 1 {
		t.Error("the shared person's session in the other account was deleted")
	}
	if f.count("agents", "id = ?", "ops") != 0 || f.count("credentials", "agent_id = ?", "ops") != 0 ||
		f.count("password_credentials", "credential_id = ?", "cred-ops") != 0 {
		t.Error("the member who belonged to nothing else kept an agent, credential or password")
	}
	if f.count("auth_sessions", "agent_id = ?", "ops") != 0 {
		t.Error("the deleted member's session survived")
	}
	if f.count("accounts", "id = ?", "acct-harbor") != 0 || f.count("account_members", "account_id = ?", "acct-harbor") != 0 {
		t.Error("the account row or its memberships survived")
	}
	if f.count("casbin_rule", "v2 = ?", "acct-harbor") != 0 || f.count("casbin_rule", "v2 = ?", "acct-cedar") != 1 {
		t.Error("grouping policies were not confined to the deleted account's domain")
	}
	for _, table := range []string{"resources", "recipes"} {
		if f.count(table, "account_id = ?", "acct-harbor") != 0 || f.count(table, "account_id = ?", "acct-cedar") != 1 {
			t.Errorf("%s rows were not confined to the deleted account", table)
		}
	}
	if f.count("triples", "subject = ?", "urn:recipe:h1") != 0 || f.count("triples", "subject = ?", "urn:recipe:c1") != 1 {
		t.Error("triples were not confined to the deleted account's subjects")
	}
	if f.count("event_references", "resource_urn = ?", "urn:recipe:h1") != 0 || f.count("resource_permissions", "resource_id = ?", "urn:recipe:h1") != 0 {
		t.Error("references or permissions keyed by the deleted account's resources survived")
	}
}

func TestAccountPurger_ConnectorRegistrationSurvivesWhileAnotherAccountNamesIt(t *testing.T) {
	f := newPurgeFixture(t)
	f.account("acct-harbor")
	f.account("acct-cedar")
	f.person("ops", "acct-harbor")
	f.person("counsel", "acct-cedar")
	for _, client := range []string{"claude", "only-harbor"} {
		f.must(f.db.Create(&oauth.OAuthClient{ClientID: client, ClientName: client, RedirectURIs: "[]", GrantTypes: "[]", ResponseTypes: "[]"}).Error)
	}
	f.must(f.db.Create(&oauth.OAuthAuthorizationCode{Code: "code-h", ClientID: "claude", AgentID: "ops", AccountID: "acct-harbor",
		RedirectURI: "x", CodeChallenge: "x", Status: "exchanged", ExpiresAt: time.Now()}).Error)
	f.must(f.db.Create(&oauth.OAuthRefreshToken{ID: "rt-h", TokenHash: "h1", AgentID: "ops", AccountID: "acct-harbor", ClientID: "claude", FamilyID: "rt-h"}).Error)
	f.must(f.db.Create(&oauth.OAuthRefreshToken{ID: "rt-h2", TokenHash: "h2", AgentID: "ops", AccountID: "acct-harbor", ClientID: "only-harbor", FamilyID: "rt-h2"}).Error)
	f.must(f.db.Create(&oauth.OAuthRefreshToken{ID: "rt-c", TokenHash: "c1", AgentID: "counsel", AccountID: "acct-cedar", ClientID: "claude", FamilyID: "rt-c"}).Error)

	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})
	if _, err := purger.Purge(context.Background(), "acct-harbor"); err != nil {
		t.Fatalf("Purge: %v", err)
	}

	if f.count("oauth_authorization_codes", "account_id = ?", "acct-harbor") != 0 ||
		f.count("oauth_refresh_tokens", "account_id = ?", "acct-harbor") != 0 {
		t.Error("the deleted account's connector access survived")
	}
	if f.count("oauth_refresh_tokens", "id = ?", "rt-c") != 1 {
		t.Error("the other account's refresh token was deleted")
	}
	if f.count("oauth_clients", "client_id = ?", "claude") != 1 {
		t.Error("a registration another account's token still names was deleted")
	}
	if f.count("oauth_clients", "client_id = ?", "only-harbor") != 0 {
		t.Error("a registration nothing names any more survived")
	}
}

func TestAccountPurger_DeletesInChunksUnderTheBoundParameterCap(t *testing.T) {
	f := newPurgeFixture(t)
	f.account("acct-harbor")
	f.person("ops", "acct-harbor")
	const many = purgeChunk*2 + 37
	for i := range many {
		urn := fmt.Sprintf("urn:recipe:%05d", i)
		f.recipe(urn, "acct-harbor", "ops")
		f.event("ev-"+urn, urn, "tx-"+urn, "acct-harbor")
	}

	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})
	report, err := purger.Purge(context.Background(), "acct-harbor")
	if err != nil {
		t.Fatalf("Purge over %d resources: %v", many, err)
	}
	if report.Resources != many || report.Events != many {
		t.Errorf("report = %d resources, %d events; want %d of each", report.Resources, report.Events, many)
	}
	for _, table := range []string{"resources", "recipes", "events", "triples", "event_references", "resource_permissions"} {
		var n int64
		f.must(f.db.Table(table).Count(&n).Error)
		if n != 0 {
			t.Errorf("%s still holds %d rows", table, n)
		}
	}
}

func TestAccountPurger_SettingsAndLockGoWithTheAccount(t *testing.T) {
	f := newPurgeFixture(t)
	f.account("acct-harbor")
	f.person("ops", "acct-harbor")
	f.must(f.db.Create(&models.BehaviorSettings{AccountID: "acct-harbor", TypeSlug: "pantry", EnabledBehaviors: "[]"}).Error)
	f.must(f.db.Create(&models.FeatureGrant{SubjectType: "agent", SubjectID: "ops", AccountID: "acct-harbor", FeatureKey: "export"}).Error)
	f.must(f.db.Create(&models.FeatureSetting{ScopeType: "account", ScopeID: "acct-harbor", FeatureKey: "export", Enabled: true}).Error)
	f.must(f.db.Create(&models.FeatureSetting{ScopeType: "instance", ScopeID: "", FeatureKey: "export", Enabled: true}).Error)
	f.must(f.db.Create(&authmodels.InviteModel{ID: "inv-1", AccountID: "acct-harbor", Email: "new@example", RoleID: "member",
		InviterAgentID: "ops", InviteeAgentID: "skeleton", Status: "pending"}).Error)

	locks := ProvideAccountErasureLocks(f.db)
	ctx := context.Background()
	if err := locks.Lock(ctx, "acct-harbor", "ops"); err != nil {
		t.Fatal(err)
	}
	if err := locks.Lock(ctx, "acct-harbor", "ops-again"); err != nil {
		t.Fatalf("a second lock of the same account must not fail: %v", err)
	}
	if locked, err := locks.IsLocked(ctx, "acct-harbor"); err != nil || !locked {
		t.Fatalf("IsLocked = %v, %v; want true", locked, err)
	}

	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})
	if _, err := purger.Purge(ctx, "acct-harbor"); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	for table, where := range map[string]string{
		"behavior_settings": "account_id = 'acct-harbor'",
		"feature_grants":    "account_id = 'acct-harbor'",
		"feature_settings":  "scope_id = 'acct-harbor'",
		"invites":           "account_id = 'acct-harbor'",
		"account_erasures":  "account_id = 'acct-harbor'",
	} {
		if f.count(table, where) != 0 {
			t.Errorf("%s still holds rows for the account", table)
		}
	}
	if f.count("feature_settings", "scope_type = 'instance'") != 1 {
		t.Error("the instance-level setting was deleted with the account")
	}
	if locked, err := locks.IsLocked(ctx, "acct-harbor"); err != nil || locked {
		t.Fatalf("IsLocked after the purge = %v, %v; want false", locked, err)
	}
}

func TestAccountPurger_EnumerateReadsWithoutDeleting(t *testing.T) {
	f := newPurgeFixture(t)
	f.account("acct-harbor")
	f.person("ops", "acct-harbor")
	f.person("counsel", "acct-harbor")
	f.recipe("urn:recipe:h1", "acct-harbor", "ops")

	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})
	got, err := purger.Enumerate(context.Background(), "acct-harbor")
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	if got.Members != 2 || len(got.ResourceURNs) != 1 || got.ResourceURNs[0] != "urn:recipe:h1" {
		t.Errorf("Enumerate = %+v, want 2 members and the one recipe", got)
	}
	if f.count("resources", "account_id = ?", "acct-harbor") != 1 {
		t.Error("Enumerate deleted something")
	}
}

// wm-4cysr: two deletions that arrive together both reach the purge; the
// second finds the account row gone and nothing left, and says so.
func TestAccountPurger_ASecondPurgeOfAGoneAccountIsNothingToPurge(t *testing.T) {
	f := newPurgeFixture(t)
	f.account("acct-harbor")
	f.person("ops", "acct-harbor")
	f.recipe("urn:recipe:1", "acct-harbor", "ops")
	f.event("ev-1", "urn:recipe:1", "tx-1", "acct-harbor")
	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})

	if _, err := purger.Purge(context.Background(), "acct-harbor"); err != nil {
		t.Fatalf("first Purge: %v", err)
	}
	left, err := purger.Remains(context.Background(), "acct-harbor")
	if err != nil || left {
		t.Fatalf("Remains after the purge = %v, %v; want false", left, err)
	}
	_, err = purger.Purge(context.Background(), "acct-harbor")
	if !errors.Is(err, repositories.ErrNothingToPurge) {
		t.Fatalf("second Purge error = %v, want ErrNothingToPurge", err)
	}
}

// wm-mnry2: rows that name an account whose row is gone are orphans; the
// purge takes them rather than refusing.
func TestAccountPurger_SweepsTheOrphansOfAGoneAccount(t *testing.T) {
	f := newPurgeFixture(t)
	f.account("acct-harbor")
	f.person("ops", "acct-harbor")
	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})
	if _, err := purger.Purge(context.Background(), "acct-harbor"); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	// A request admitted before the lock lands its resource and event now.
	f.recipe("urn:recipe:late", "acct-harbor", "ops")
	f.event("ev-late", "urn:recipe:late", "tx-late", "acct-harbor")

	left, err := purger.Remains(context.Background(), "acct-harbor")
	if err != nil || !left {
		t.Fatalf("Remains with a late resource = %v, %v; want true", left, err)
	}
	report, err := purger.Purge(context.Background(), "acct-harbor")
	if err != nil {
		t.Fatalf("Purge of the orphans: %v", err)
	}
	if report.Resources != 1 || report.Events != 1 {
		t.Errorf("report = %+v, want the late resource and its event", report)
	}
	if n := f.count("resources", "account_id = ?", "acct-harbor") + f.count("events", "aggregate_id = ?", "urn:recipe:late") +
		f.count("triples", "subject = ?", "urn:recipe:late"); n != 0 {
		t.Errorf("%d orphan row(s) remain after the sweep", n)
	}
	if left, _ := purger.Remains(context.Background(), "acct-harbor"); left {
		t.Error("Remains still true after the orphans were swept")
	}
}

// wm-wrnzb: the groupings the purge deletes are reported, so the caller can
// revoke the running enforcer's copy of them.
func TestAccountPurger_ReportsTheGroupingsItDeleted(t *testing.T) {
	f := newPurgeFixture(t)
	f.account("acct-harbor")
	f.account("acct-cedar")
	f.person("ops", "acct-harbor")
	f.person("counsel", "acct-harbor", "acct-cedar")
	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})

	report, err := purger.Purge(context.Background(), "acct-harbor")
	if err != nil {
		t.Fatalf("Purge: %v", err)
	}
	got := map[string]bool{}
	for _, g := range report.Groupings {
		got[g.AgentID+":"+g.RoleID] = true
	}
	if len(got) != 2 || !got["ops:owner"] || !got["counsel:owner"] {
		t.Fatalf("report.Groupings = %v, want ops and counsel as owner of acct-harbor", report.Groupings)
	}
	if n := f.count("casbin_rule", "ptype = 'g' AND v2 = ?", "acct-cedar"); n != 1 {
		t.Errorf("counsel's grouping in acct-cedar: %d row(s), want 1 kept", n)
	}
}

// wm-i2oni: an invitation from another account that names a deleted person
// — by the skeleton agent it minted, or by their email — goes with them.
func TestAccountPurger_TakesInvitesFromOtherAccountsThatNameADeletedPerson(t *testing.T) {
	f := newPurgeFixture(t)
	f.account("acct-harbor")
	f.account("acct-cedar")
	f.person("ops", "acct-harbor")   // belongs to nothing else: deleted
	f.person("broker", "acct-cedar") // survives
	invite := func(id, account, email, invitee string) {
		f.must(f.db.Create(&authmodels.InviteModel{ID: id, AccountID: account, Email: email, RoleID: "member",
			InviterAgentID: "broker", InviteeAgentID: invitee, Status: "pending", ExpiresAt: time.Now().Add(time.Hour)}).Error)
		f.event("ev-"+id, id, "tx-"+id, "")
	}
	invite("inv-by-agent", "acct-cedar", "other@example", "ops")
	invite("inv-by-email", "acct-cedar", "ops@example", "someone-else")
	invite("inv-unrelated", "acct-cedar", "guest@example", "guest")
	invite("inv-own", "acct-harbor", "friend@example", "friend")
	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})

	if _, err := purger.Purge(context.Background(), "acct-harbor"); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	for _, gone := range []string{"inv-by-agent", "inv-by-email", "inv-own"} {
		if n := f.count("invites", "id = ?", gone); n != 0 {
			t.Errorf("invite %s still exists", gone)
		}
		if n := f.count("events", "aggregate_id = ?", gone); n != 0 {
			t.Errorf("the events of invite %s still exist", gone)
		}
	}
	if n := f.count("invites", "id = ?", "inv-unrelated"); n != 1 {
		t.Errorf("an invite naming nobody deleted was removed")
	}
	if n := f.count("events", "aggregate_id = ?", "inv-unrelated"); n != 1 {
		t.Errorf("the events of an invite naming nobody deleted were removed")
	}
}

// typedEvent stores one event of the given type on aggregate with payload,
// at the next sequence number of that aggregate.
func (f *purgeFixture) typedEvent(id, aggregate, eventType string, payload esinfra.JSONB) {
	var position, seq int64
	f.must(f.db.Model(&esinfra.GormEventModel{}).Select("COALESCE(MAX(position), 0) + 1").Scan(&position).Error)
	f.must(f.db.Model(&esinfra.GormEventModel{}).Where("aggregate_id = ?", aggregate).
		Select("COALESCE(MAX(sequence_no), 0) + 1").Scan(&seq).Error)
	f.must(f.db.Create(&esinfra.GormEventModel{ID: id, AggregateID: aggregate, EventType: eventType,
		SequenceNo: int(seq), TransactionID: "tx-" + id, Position: position, Payload: payload}).Error)
}

// wm-myzy4t: a resource moved out of an account by Resource.AccountAdopted
// still has its Resource.Created naming that account. Erasing the emptied
// account afterwards must leave the moved resource's whole stream, its rows
// and its indexes alone: it belongs to the account it moved to. Only what is
// still the erased account's goes.
func TestAccountPurger_LeavesTheHistoryOfAResourceThatMovedOut(t *testing.T) {
	f := newPurgeFixture(t)
	f.account("acct-orphaned")
	f.account("acct-target")
	f.person("owner", "acct-target")

	// Moved: created in the orphaned account, now in the target.
	f.recipe("urn:recipe:moved", "acct-target", "writer")
	f.typedEvent("ev-moved-1", "urn:recipe:moved", "Resource.Created", esinfra.JSONB{"AccountID": "acct-orphaned"})
	f.typedEvent("ev-moved-2", "urn:recipe:moved", "Triple.Created", esinfra.JSONB{"AccountID": "acct-orphaned"})
	f.typedEvent("ev-moved-3", "urn:recipe:moved", "Resource.AccountAdopted",
		esinfra.JSONB{"FromAccountID": "acct-orphaned", "AccountID": "acct-target"})
	f.typedEvent("ev-moved-4", "urn:recipe:moved", "Resource.Updated", esinfra.JSONB{"AccountID": "acct-target"})

	// Moved, but its canonical record never caught up (left for a reproject):
	// the history decides, so its events stay.
	f.recipe("urn:recipe:stale", "acct-orphaned", "writer")
	f.typedEvent("ev-stale-1", "urn:recipe:stale", "Resource.Created", esinfra.JSONB{"AccountID": "acct-orphaned"})
	f.typedEvent("ev-stale-2", "urn:recipe:stale", "Resource.AccountAdopted",
		esinfra.JSONB{"FromAccountID": "acct-orphaned", "AccountID": "acct-target"})

	// Moved out and back again: it is the orphaned account's, and goes.
	f.recipe("urn:recipe:back", "acct-orphaned", "writer")
	f.typedEvent("ev-back-1", "urn:recipe:back", "Resource.Created", esinfra.JSONB{"AccountID": "acct-orphaned"})
	f.typedEvent("ev-back-2", "urn:recipe:back", "Resource.AccountAdopted",
		esinfra.JSONB{"FromAccountID": "acct-orphaned", "AccountID": "acct-target"})
	f.typedEvent("ev-back-3", "urn:recipe:back", "Resource.AccountAdopted",
		esinfra.JSONB{"FromAccountID": "acct-target", "AccountID": "acct-orphaned"})

	// Still the orphaned account's, and a deleted one whose rows are gone:
	// both go, as before.
	f.recipe("urn:recipe:stays", "acct-orphaned", "writer")
	f.typedEvent("ev-stays-1", "urn:recipe:stays", "Resource.Created", esinfra.JSONB{"AccountID": "acct-orphaned"})
	f.typedEvent("ev-gone-1", "urn:recipe:gone", "Resource.Created", esinfra.JSONB{"AccountID": "acct-orphaned"})

	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})
	if _, err := purger.Purge(context.Background(), "acct-orphaned"); err != nil {
		t.Fatalf("Purge: %v", err)
	}

	if n := f.count("events", "aggregate_id = ?", "urn:recipe:moved"); n != 4 {
		t.Errorf("the moved resource keeps %d of its 4 events", n)
	}
	if n := f.count("events", "aggregate_id = ?", "urn:recipe:stale"); n != 2 {
		t.Errorf("the moved resource with a stale record keeps %d of its 2 events", n)
	}
	if n := f.count("resources", "id = ? AND account_id = ?", "urn:recipe:moved", "acct-target"); n != 1 {
		t.Error("the moved resource's canonical record is gone")
	}
	if n := f.count("recipes", "id = ?", "urn:recipe:moved"); n != 1 {
		t.Error("the moved resource's projection row is gone")
	}
	for _, table := range []string{"triples", "resource_permissions"} {
		col := "subject"
		if table == "resource_permissions" {
			col = "resource_id"
		}
		for _, urn := range []string{"urn:recipe:moved", "urn:recipe:stale"} {
			if n := f.count(table, col+" = ?", urn); n != 1 {
				t.Errorf("%s of %s: %d row(s) left, want 1", table, urn, n)
			}
		}
	}
	for _, urn := range []string{"urn:recipe:back", "urn:recipe:stays", "urn:recipe:gone"} {
		if n := f.count("events", "aggregate_id = ?", urn); n != 0 {
			t.Errorf("%s still has %d event(s); it was the erased account's", urn, n)
		}
	}
	if n := f.count("resources", "id IN ?", []string{"urn:recipe:back", "urn:recipe:stays"}); n != 0 {
		t.Errorf("%d canonical record(s) of the erased account remain", n)
	}
	left, err := purger.Remains(context.Background(), "acct-orphaned")
	if err != nil || left {
		t.Fatalf("Remains after the purge = %v, %v; want false — the moved resources are not the account's", left, err)
	}
	if _, err := purger.Purge(context.Background(), "acct-orphaned"); !errors.Is(err, repositories.ErrNothingToPurge) {
		t.Errorf("second Purge = %v, want ErrNothingToPurge", err)
	}
}

// Copilot 4580547756: Enumerate lists the resource URNs whose graph data the
// erasure deletes, so it leaves out a resource whose history moved it out of
// the account even while its canonical record still names the account (a
// reproject is due). A resource moved out and back is the account's again.
func TestAccountPurger_EnumerateLeavesOutAResourceThatMovedOut(t *testing.T) {
	f := newPurgeFixture(t)
	f.account("acct-orphaned")
	f.account("acct-target")

	f.recipe("urn:recipe:stale", "acct-orphaned", "writer")
	f.typedEvent("ev-stale-1", "urn:recipe:stale", "Resource.Created", esinfra.JSONB{"AccountID": "acct-orphaned"})
	f.typedEvent("ev-stale-2", "urn:recipe:stale", "Resource.AccountAdopted",
		esinfra.JSONB{"FromAccountID": "acct-orphaned", "AccountID": "acct-target"})

	f.recipe("urn:recipe:back", "acct-orphaned", "writer")
	f.typedEvent("ev-back-1", "urn:recipe:back", "Resource.Created", esinfra.JSONB{"AccountID": "acct-orphaned"})
	f.typedEvent("ev-back-2", "urn:recipe:back", "Resource.AccountAdopted",
		esinfra.JSONB{"FromAccountID": "acct-orphaned", "AccountID": "acct-target"})
	f.typedEvent("ev-back-3", "urn:recipe:back", "Resource.AccountAdopted",
		esinfra.JSONB{"FromAccountID": "acct-target", "AccountID": "acct-orphaned"})

	f.recipe("urn:recipe:stays", "acct-orphaned", "writer")
	f.typedEvent("ev-stays-1", "urn:recipe:stays", "Resource.Created", esinfra.JSONB{"AccountID": "acct-orphaned"})

	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})
	got, err := purger.Enumerate(context.Background(), "acct-orphaned")
	if err != nil {
		t.Fatalf("Enumerate: %v", err)
	}
	urns := append([]string(nil), got.ResourceURNs...)
	sort.Strings(urns)
	if want := []string{"urn:recipe:back", "urn:recipe:stays"}; !reflect.DeepEqual(urns, want) {
		t.Errorf("Enumerate resource URNs = %v, want %v — a moved resource's graph data is not the account's", urns, want)
	}
}

// TestAccountPurger_ConsolidationPlanGoesWhenTheProjectionRowIsMissing: a
// resource whose projection row is already gone is known only by the events
// that name the account. Its consolidation plan holds the account's private
// statements, so erasure removes it with those events; a plan for a resource
// that moved to another account stays.
func TestAccountPurger_ConsolidationPlanGoesWhenTheProjectionRowIsMissing(t *testing.T) {
	f := newPurgeFixture(t)
	f.account("acct-harbor")
	f.account("acct-quay")
	f.person("ops", "acct-harbor")
	// urn:note:gone has events naming acct-harbor and no resources row.
	f.event("ev-gone", "urn:note:gone", "tx-gone", "acct-harbor")
	j, err := NewConsolidationJournal(f.db)
	f.must(err)
	ctx := context.Background()
	_, err = j.Begin(ctx, "ev-gone", "urn:note:gone", 1, []byte(`[{"statement":"Harbor's private plan"}]`))
	f.must(err)
	_, err = j.Begin(ctx, "ev-other", "urn:note:quay", 2, []byte(`[{"statement":"Quay's plan"}]`))
	f.must(err)

	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})
	if _, err := purger.Purge(ctx, "acct-harbor"); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if n := f.count("events", "aggregate_id = ?", "urn:note:gone"); n != 0 {
		t.Fatalf("the resource's events survived (%d); the test needs them erased", n)
	}
	if n := f.count(consolidationJournalTable, "resource_id = ?", "urn:note:gone"); n != 0 {
		t.Errorf("a plan for a resource with no projection row survived erasure (%d rows)", n)
	}
	if n := f.count(consolidationJournalTable, "resource_id = ?", "urn:note:quay"); n != 1 {
		t.Errorf("another account's plan was deleted (%d rows left)", n)
	}
}

// TestAccountPurger_ConsolidationPlansGoWithTheAccount: an in-flight
// consolidation plan holds statements distilled from the account's notes, so
// erasure removes it with the account's resources and leaves others' alone.
func TestAccountPurger_ConsolidationPlansGoWithTheAccount(t *testing.T) {
	f := newPurgeFixture(t)
	f.account("acct-harbor")
	f.account("acct-quay")
	f.person("ops", "acct-harbor")
	f.person("dock", "acct-quay")
	f.recipe("urn:recipe:h1", "acct-harbor", "ops")
	f.recipe("urn:recipe:q1", "acct-quay", "dock")
	f.event("ev-h1", "urn:recipe:h1", "tx-h1", "acct-harbor")
	f.event("ev-q1", "urn:recipe:q1", "tx-q1", "acct-quay")
	j, err := NewConsolidationJournal(f.db)
	f.must(err)
	ctx := context.Background()
	_, err = j.Begin(ctx, "ev-h1", "urn:recipe:h1", 1, []byte(`[{"statement":"Harbor's private plan"}]`))
	f.must(err)
	// A completed episode's marker outlives its plan until the checkpoint
	// passes it; erasure removes it too.
	_, err = j.Begin(ctx, "ev-h1-done", "urn:recipe:h1", 2, []byte(`[{"statement":"Harbor's finished plan"}]`))
	f.must(err)
	f.must(j.Complete(ctx, "ev-h1-done"))
	_, err = j.Begin(ctx, "ev-q1", "urn:recipe:q1", 3, []byte(`[{"statement":"Quay's plan"}]`))
	f.must(err)

	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})
	if _, err := purger.Purge(ctx, "acct-harbor"); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if n := f.count(consolidationJournalTable, "resource_id = ?", "urn:recipe:h1"); n != 0 {
		t.Errorf("the erased account's consolidation plan or completion marker survived (%d rows)", n)
	}
	if n := f.count(consolidationJournalTable, "resource_id = ?", "urn:recipe:q1"); n != 1 {
		t.Errorf("another account's consolidation plan was deleted (%d rows left)", n)
	}
}

// Copilot 4898122418: the id fallback read the account's resources from the
// canonical table alone. A resource whose canonical row is gone, or still
// names the account it was adopted from, is the erased account's by its
// events — and those events are deleted. Its row in a table that cannot
// name an account must go with them. A resource whose history moved it out
// of the account stays, and so does any row whose id is not a resource the
// account's resource events name (a surviving person's identity row).
func TestAccountPurger_DeletesByIDTheResourcesTheAccountsEventsName(t *testing.T) {
	f := newPurgeFixture(t)
	f.account("acct-harbor")
	f.account("acct-other")
	f.person("agent-survivor", "acct-harbor", "acct-other")
	f.must(f.db.Create(&models.ResourceType{ID: "urn:type:agent", Name: "Agent", Slug: "agent", Status: "active"}).Error)
	row := func(id string) { f.must(f.db.Exec("INSERT INTO agents (id, name) VALUES (?, 'x')", id).Error) }

	// No canonical row at all; its events name the account.
	row("urn:agent:canonical-gone")
	f.typedEvent("ev-gone-1", "urn:agent:canonical-gone", "Resource.Created", esinfra.JSONB{"AccountID": "acct-harbor"})
	// Adopted into the account; the canonical row still names the old one.
	f.must(f.db.Create(&models.Resource{ID: "urn:agent:stale", TypeSlug: "agent", Data: `{"name":"x"}`,
		Status: "active", CreatedBy: "agent-1", AccountID: "acct-other"}).Error)
	row("urn:agent:stale")
	f.typedEvent("ev-stale-1", "urn:agent:stale", "Resource.Created", esinfra.JSONB{"AccountID": "acct-other"})
	f.typedEvent("ev-stale-2", "urn:agent:stale", "Resource.AccountAdopted",
		esinfra.JSONB{"FromAccountID": "acct-other", "AccountID": "acct-harbor"})
	// Moved out of the account: another account's now.
	row("urn:agent:moved")
	f.typedEvent("ev-moved-1", "urn:agent:moved", "Resource.Created", esinfra.JSONB{"AccountID": "acct-harbor"})
	f.typedEvent("ev-moved-2", "urn:agent:moved", "Resource.AccountAdopted",
		esinfra.JSONB{"FromAccountID": "acct-harbor", "AccountID": "acct-other"})
	// A surviving member's identity row, whose own event names the account.
	f.must(f.db.Model(&authmodels.AgentModel{}).Where("id = ?", "agent-survivor").Update("name", "Ruth").Error)
	f.typedEvent("ev-survivor-1", "agent-survivor", "Agent.JoinedAccount", esinfra.JSONB{"AccountID": "acct-harbor"})

	if _, err := NewAccountPurgerForTest(f.db, f.pm, &testLogger{}).Purge(context.Background(), "acct-harbor"); err != nil {
		t.Fatalf("purge: %v", err)
	}
	for _, id := range []string{"urn:agent:canonical-gone", "urn:agent:stale"} {
		if n := f.count("agents", "id = ?", id); n != 0 {
			t.Errorf("%s, the erased account's by its events, is still in the table with no account_id", id)
		}
	}
	for _, id := range []string{"urn:agent:moved", "agent-survivor"} {
		if n := f.count("agents", "id = ?", id); n != 1 {
			t.Errorf("%s was deleted, but it is not the erased account's", id)
		}
	}
}

// A purged account's job leases go with it (story wm-lj4hjr.5): a lease row
// names the account the background work ran for, and a lease left behind would
// keep a recreated account's first pass from running. Another account's lease
// stays.
func TestAccountPurger_JobLeasesGoWithTheAccount(t *testing.T) {
	f := newPurgeFixture(t)
	f.must(f.db.AutoMigrate(&models.JobLease{}))
	f.account("acct-harbor")
	f.person("ops", "acct-harbor")
	f.must(f.db.Create(&models.JobLease{Job: "category-backfill", LeaseKey: "acct-harbor", AccountID: "acct-harbor", Outcome: "succeeded"}).Error)
	f.must(f.db.Create(&models.JobLease{Job: "category-backfill", LeaseKey: "acct-other", AccountID: "acct-other", Outcome: "succeeded"}).Error)

	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})
	if _, err := purger.Purge(context.Background(), "acct-harbor"); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if f.count("job_leases", "account_id = 'acct-harbor'") != 0 {
		t.Error("job_leases still holds the purged account's lease")
	}
	if f.count("job_leases", "account_id = 'acct-other'") != 1 {
		t.Error("another account's lease was deleted with the account")
	}
}

// A partitioned instance records which cell holds each account. The purge
// deletes the account's cell record with the account, and leaves every other
// account's record where it was.
func TestAccountPurger_TheCellRecordGoesWithTheAccount(t *testing.T) {
	f := newPurgeFixture(t)
	f.must(f.db.AutoMigrate(&models.AccountCell{}))
	f.account("acct-harbor")
	f.account("acct-other")
	f.person("ops", "acct-harbor")
	f.person("guest", "acct-other")
	f.must(f.db.Create(&models.AccountCell{AccountID: "acct-harbor", CellID: "n4h7k2qd", RecordedAt: 1}).Error)
	f.must(f.db.Create(&models.AccountCell{AccountID: "acct-other", CellID: "n4h7k2qd", RecordedAt: 1}).Error)
	f.must(f.db.Create(&models.AccountCell{AccountID: "acct-third", CellID: "q8z3m5vw", RecordedAt: 1}).Error)

	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})
	if _, err := purger.Purge(context.Background(), "acct-harbor"); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if f.count("account_cells", "account_id = 'acct-harbor'") != 0 {
		t.Error("account_cells still holds the purged account's record")
	}
	if f.count("account_cells", "account_id IN ('acct-other', 'acct-third')") != 2 {
		t.Error("another account's cell record was deleted with the account")
	}
	if left, err := purger.Remains(context.Background(), "acct-harbor"); err != nil || left {
		t.Fatalf("Remains after the purge = %v, %v; want false", left, err)
	}
}

// A cell record that names an account whose row is gone is an orphan: the
// purge finds it and sweeps it.
func TestAccountPurger_SweepsAnOrphanCellRecord(t *testing.T) {
	f := newPurgeFixture(t)
	f.must(f.db.AutoMigrate(&models.AccountCell{}))
	f.must(f.db.Create(&models.AccountCell{AccountID: "acct-gone", CellID: "n4h7k2qd", RecordedAt: 1}).Error)
	f.must(f.db.Create(&models.AccountCell{AccountID: "acct-other", CellID: "n4h7k2qd", RecordedAt: 1}).Error)

	purger := NewAccountPurgerForTest(f.db, f.pm, &testLogger{})
	left, err := purger.Remains(context.Background(), "acct-gone")
	if err != nil || !left {
		t.Fatalf("Remains with an orphan cell record = %v, %v; want true", left, err)
	}
	if _, err := purger.Purge(context.Background(), "acct-gone"); err != nil {
		t.Fatalf("Purge of the orphan: %v", err)
	}
	if f.count("account_cells", "account_id = 'acct-gone'") != 0 {
		t.Error("the orphan cell record was not swept")
	}
	if f.count("account_cells", "account_id = 'acct-other'") != 1 {
		t.Error("another account's cell record was swept with the orphan")
	}
}
