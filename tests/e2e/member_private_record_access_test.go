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

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/wepala/weos/v3/api/handlers"
	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/application/presets"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	"github.com/cucumber/godog"
	"github.com/labstack/echo/v4"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/fx"
)

// TestMemberPrivateRecordAccess runs the acceptance contract for the by-id
// half of story wm-pv20o7.1, over the two generic surfaces a person reaches a
// record through: the resource API and the MCP server, both over HTTP with a
// real session.
//
//	GODOG_TAGS=@story-pv20o7-1 go test ./tests/e2e/ -run TestMemberPrivateRecordAccess
func TestMemberPrivateRecordAccess(t *testing.T) {
	tags := "~@wip"
	if override := os.Getenv("GODOG_TAGS"); override != "" {
		tags = override
	}
	suite := godog.TestSuite{
		Name:                "member-private-record-access",
		ScenarioInitializer: initMemberPrivateScenario,
		Options: &godog.Options{
			Format:   "pretty",
			Paths:    []string{"features/member_private_record_access.feature"},
			Tags:     tags,
			Strict:   true,
			TestingT: t,
		},
	}
	if suite.Run() != 0 {
		t.Fatal("member-private record access acceptance scenarios failed")
	}
}

// answer is what one caller was told, on either surface.
type answer struct {
	notFound bool
	refused  bool
	raw      string
	name     string
}

type memberPrivateWorld struct {
	*mcpOverHTTPWorld

	permissions application.ResourcePermissionService

	accountMode   string
	memberPrivate []string
	account       string
	// mountAlso lets a suite built on this world mount more routes.
	mountAlso func(api *echo.Group, guards []echo.MiddlewareFunc)

	// recordID, recordType, recordName and creator describe "that diary".
	recordID, recordType, recordName, creator string

	last answer
}

func newMemberPrivateWorld() *memberPrivateWorld {
	w := &memberPrivateWorld{mcpOverHTTPWorld: newMCPOverHTTPWorld()}
	w.extraOptions = append(w.extraOptions, fx.Populate(&w.permissions))
	return w
}

func initMemberPrivateScenario(sc *godog.ScenarioContext) {
	w := newMemberPrivateWorld()
	sc.After(func(ctx context.Context, _ *godog.Scenario, _ error) (context.Context, error) {
		w.close()
		return ctx, nil
	})

	// The instance starts when the account is staged, once the scenario has
	// said how it fences records and what it declares.
	sc.Given(`^a WeOS instance where password sign-in is enabled and requests are authenticated by their session$`,
		func() error { return nil })
	sc.Given(`^the instance keeps every record inside an account, so the account fence is armed$`, func() error {
		w.accountMode = config.AccountModeShared
		return nil
	})
	sc.Given(`^the instance stores records with no account, so the account fence is not armed$`, func() error {
		w.accountMode = config.AccountModeOff
		return nil
	})
	sc.Given(`^the instance declares the type "([^"]*)" member-private$`, func(slug string) error {
		w.memberPrivate = append(w.memberPrivate, slug)
		return nil
	})
	sc.Given(`^the account "([^"]*)", whose owner "([^"]*)" signs in with password "([^"]*)"$`, w.accountOwnedBy)
	sc.Given(`^"([^"]*)" also belongs to "([^"]*)"$`, func(email, account string) error {
		return w.addMember(email, account, "member")
	})
	sc.Given(`^"([^"]*)" also belongs to "([^"]*)" with the role "([^"]*)"$`, w.addMember)
	sc.Given(`^"([^"]*)" has a "([^"]*)" named "([^"]*)" in "([^"]*)"$`, w.hasRecord)
	sc.Given(`^"([^"]*)" holds a "([^"]*)" named "([^"]*)" that names no creator$`, w.holdsCreatorless)
	sc.Given(`^"([^"]*)" has granted "([^"]*)" read on that diary$`, w.creatorGranted)

	sc.When(`^"([^"]*)" asks for that (?:diary|project) by its id over MCP$`, w.asksOverMCP)
	sc.When(`^"([^"]*)" asks for that diary by its id through the resource API$`, w.asksOverAPI)
	sc.When(`^"([^"]*)" lists the permissions on that diary through the resource API$`, w.listsPermissions)
	sc.When(`^"([^"]*)" grants themselves read on that diary through the resource API$`, func(email string) error {
		return w.grants(email, email)
	})
	sc.When(`^"([^"]*)" grants "([^"]*)" read on that diary through the resource API$`, w.grants)
	sc.When(`^"([^"]*)" renames that diary to "([^"]*)" through the resource API$`, w.renames)
	sc.When(`^"([^"]*)" deletes that diary through the resource API$`, w.deletes)

	sc.Then(`^the request is refused as not found$`, w.refusedAsNotFound)
	sc.Then(`^the answer carries none of the diary's contents$`, w.carriesNoContents)
	sc.Then(`^the (?:diary|project) they are given is named "([^"]*)"$`, w.givenRecordNamed)
	sc.Then(`^the attempt is refused$`, w.attemptRefused)
	sc.Then(`^"([^"]*)" is still told that diary is not found$`, w.stillNotFound)
	sc.Then(`^the (?:rename|deletion) succeeds$`, w.changeSucceeded)
	sc.Then(`^"([^"]*)" sees that diary named "([^"]*)" in their own listing$`, w.listingShows)
	sc.Then(`^"([^"]*)" no longer sees "([^"]*)" in their own listing$`, w.listingOmits)
}

// --- the instance -----------------------------------------------------------

// privateTypesPreset is the preset under which the harness declares the
// member-private types a scenario names. Core ships none but notification,
// which the rule leaves out.
const privateTypesPreset = "acceptance-private"

func (w *memberPrivateWorld) presetRegistry() (*application.PresetRegistry, error) {
	registry := presets.NewDefaultRegistry()
	if len(w.memberPrivate) == 0 {
		return registry, nil
	}
	def := application.PresetDefinition{Name: privateTypesPreset, AutoInstall: true}
	for _, slug := range w.memberPrivate {
		shipped, err := declareShippedPrivate(registry, slug)
		if err != nil {
			return nil, err
		}
		if shipped {
			continue
		}
		def.Types = append(def.Types, application.NewPresetType(
			strings.ToUpper(slug[:1])+slug[1:], slug, "A type only its creator reads",
			`{"@vocab":"https://schema.org/"}`,
			`{"type":"object","properties":{"name":{"type":"string"}}}`,
		).WithAccountScope(application.AccountScopeMember))
	}
	if err := registry.Add(def); err != nil {
		return nil, err
	}
	return registry, nil
}

// declareShippedPrivate declares a type a shipped preset already defines
// member-private, and reports whether one does.
func declareShippedPrivate(registry *application.PresetRegistry, slug string) (bool, error) {
	for _, def := range registry.List() {
		for i, t := range def.Types {
			if t.Slug != slug {
				continue
			}
			def.Types = append([]application.PresetResourceType(nil), def.Types...)
			def.Types[i] = t.WithAccountScope(application.AccountScopeMember)
			return true, registry.Add(def)
		}
	}
	return false, nil
}

func (w *memberPrivateWorld) accountOwnedBy(name, email, password string) error {
	if w.app == nil {
		if err := w.start(); err != nil {
			return err
		}
	}
	w.account = name
	return w.accountWithOwner(name, email, password)
}

func (w *memberPrivateWorld) start() error {
	if w.accountMode == "" {
		return fmt.Errorf("the scenario does not say whether the account fence is armed")
	}
	w.configure = func(cfg *config.Config) {
		trustADoor(cfg)
		cfg.AccountMode = w.accountMode
	}
	w.registry = w.presetRegistry
	var mountErr error
	w.mountExtraRoutes = func(api *echo.Group, guards []echo.MiddlewareFunc) {
		records := handlers.NewResourceHandler(w.resourceService, w.resourceTypeService, w.logger)
		api.PUT("/:typeSlug/:id", records.Update, guards...)
		api.DELETE("/:typeSlug/:id", records.Delete, guards...)
		perms := handlers.NewResourcePermissionHandler(w.permissions, w.logger)
		api.POST("/:typeSlug/:id/permissions", perms.Grant, guards...)
		api.GET("/:typeSlug/:id/permissions", perms.List, guards...)
		mountErr = w.mountMCP(api)
		if w.mountAlso != nil {
			w.mountAlso(api, guards)
		}
	}
	if err := w.boot(false); err != nil {
		return err
	}
	if mountErr != nil {
		return mountErr
	}
	if armed := w.accountMode != config.AccountModeOff; w.fence.Armed() != armed {
		return fmt.Errorf("the account fence is armed: %v, but the scenario needs %v", w.fence.Armed(), armed)
	}
	// Whether a role may touch a type at all is not what is measured here, so
	// a plain member is let through as an owner is; see boot.
	for _, action := range application.ODRLActions {
		if err := w.authzChecker.AddPermission("member", action, "*"); err != nil {
			return fmt.Errorf("could not seed the member policies: %w", err)
		}
	}
	return nil
}

// --- records ----------------------------------------------------------------

func (w *memberPrivateWorld) create(ctx context.Context, typeSlug, name string) error {
	body, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return err
	}
	record, err := w.resourceService.Create(ctx, application.CreateResourceCommand{TypeSlug: typeSlug, Data: body})
	if err != nil {
		return fmt.Errorf("could not stage a %q named %q: %w", typeSlug, name, err)
	}
	w.recordID, w.recordType, w.recordName, w.creator = record.GetID(), typeSlug, name, record.CreatedBy()
	return nil
}

// hasRecord makes the person a member of the account when the scenario has not
// already said so: nobody has a record in an account they are not in.
func (w *memberPrivateWorld) hasRecord(email, typeSlug, name, account string) error {
	if _, met := w.people[email]; !met {
		if err := w.addMember(email, account, "member"); err != nil {
			return err
		}
	}
	p, id := w.people[email], w.accounts[account]
	return w.create(auth.ContextWithAgent(context.Background(), &auth.Identity{
		AgentID: p.agentID, AccountIDs: []string{id}, ActiveAccountID: id,
	}), typeSlug, name)
}

// holdsCreatorless writes for the account with nobody signed in, as a boot
// pass or the stdio server does.
func (w *memberPrivateWorld) holdsCreatorless(account, typeSlug, name string) error {
	if err := w.create(application.SystemForAccount(context.Background(), w.accounts[account], ""), typeSlug, name); err != nil {
		return err
	}
	if w.creator != "" {
		return fmt.Errorf("the staged record names %q as its creator", w.creator)
	}
	return nil
}

// --- the resource API -------------------------------------------------------

func (w *memberPrivateWorld) api(email, method, path, body string) (*capturedAnswer, error) {
	p, err := w.signedInTo(email, w.account)
	if err != nil {
		return nil, err
	}
	if err := w.request(p, method, path, body); err != nil {
		return nil, err
	}
	a := p.lastAnswer
	w.last = answer{
		notFound: a.status == http.StatusNotFound,
		refused:  a.status == http.StatusForbidden || a.status == http.StatusNotFound,
		raw:      a.body,
	}
	return a, nil
}

func (w *memberPrivateWorld) recordPath() string { return "/api/" + w.recordType + "/" + w.recordID }

func (w *memberPrivateWorld) asksOverAPI(email string) error {
	return w.askAPI(email, w.recordID)
}

func (w *memberPrivateWorld) askAPI(email, id string) error {
	a, err := w.api(email, http.MethodGet, "/api/"+w.recordType+"/"+id, "")
	if err != nil {
		return err
	}
	var body struct {
		Data struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if a.status == http.StatusOK {
		if err := json.Unmarshal([]byte(a.body), &body); err != nil {
			return fmt.Errorf("could not read the record: %w (%s)", err, a.body)
		}
	}
	w.last.name = body.Data.Name
	return nil
}

func (w *memberPrivateWorld) listsPermissions(email string) error {
	_, err := w.api(email, http.MethodGet, w.recordPath()+"/permissions", "")
	return err
}

// grants makes the grantee a member first, so a refusal is about who grants
// and not about a grantee the fence would refuse anyway.
func (w *memberPrivateWorld) grants(email, grantee string) error {
	if _, met := w.people[grantee]; !met {
		if err := w.addMember(grantee, w.account, "member"); err != nil {
			return err
		}
	}
	_, err := w.api(email, http.MethodPost, w.recordPath()+"/permissions",
		fmt.Sprintf(`{"agent_id":%q,"actions":["read"]}`, w.people[grantee].agentID))
	return err
}

func (w *memberPrivateWorld) creatorGranted(email, grantee string) error {
	if w.people[email] == nil || w.people[email].agentID != w.creator {
		return fmt.Errorf("%q is not the record's creator", email)
	}
	if err := w.grants(email, grantee); err != nil {
		return err
	}
	if a := w.people[email].lastAnswer; a.status != http.StatusCreated {
		return fmt.Errorf("the creator could not grant a read: %s", describe(a))
	}
	return nil
}

func (w *memberPrivateWorld) renames(email, name string) error {
	_, err := w.api(email, http.MethodPut, w.recordPath(), fmt.Sprintf(`{"name":%q}`, name))
	return err
}

func (w *memberPrivateWorld) deletes(email string) error {
	_, err := w.api(email, http.MethodDelete, w.recordPath(), "")
	return err
}

// --- over MCP ---------------------------------------------------------------

func (w *memberPrivateWorld) asksOverMCP(email string) error { return w.askMCP(email, w.recordID) }

func (w *memberPrivateWorld) askMCP(email, id string) error {
	client, err := w.mcpClient(email, w.account)
	if err != nil {
		return err
	}
	res, err := client.CallTool(context.Background(), &gomcp.CallToolParams{
		Name: "resource_get", Arguments: map[string]any{"id": id},
	})
	if err != nil {
		return fmt.Errorf("the call was not answered: %w", err)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	w.last = answer{
		notFound: res.IsError && strings.Contains(mcpText(res), "not found"),
		refused:  res.IsError,
		raw:      string(raw),
	}
	if !res.IsError {
		w.last.name = nameIn(res.StructuredContent)
	}
	return nil
}

// nameIn finds a record's name in resource_get's answer, whose data is the
// record's JSON-LD: the name is on a node of its @graph, or at the top.
func nameIn(v any) string {
	switch v := v.(type) {
	case map[string]any:
		if name, ok := v["name"].(string); ok {
			return name
		}
		for _, inner := range v {
			if name := nameIn(inner); name != "" {
				return name
			}
		}
	case []any:
		for _, inner := range v {
			if name := nameIn(inner); name != "" {
				return name
			}
		}
	}
	return ""
}

// --- outcomes ---------------------------------------------------------------

// refusedAsNotFound also asks for an id no record has, on the same surface,
// and requires the same answer: one that differs would tell the caller the
// record exists.
func (w *memberPrivateWorld) refusedAsNotFound() error {
	got := w.last
	if !got.notFound {
		return fmt.Errorf("the request was not refused as not found: %s", got.raw)
	}
	asker := w.people[w.asker()]
	if asker == nil {
		return errors.New("nobody asked for the record")
	}
	missing := "urn:" + w.recordType + ":0ujsszwN8NRY24YaXiTIE2VWDTS"
	ask := w.askAPI
	if _, overMCP := w.clients[asker.email]; overMCP {
		ask = w.askMCP
	}
	if err := ask(asker.email, missing); err != nil {
		return err
	}
	absent := w.last
	w.last = got
	if strings.ReplaceAll(got.raw, w.recordID, "ID") != strings.ReplaceAll(absent.raw, missing, "ID") {
		return fmt.Errorf("the refusal %s differs from the answer for a record that does not exist, %s",
			got.raw, absent.raw)
	}
	return nil
}

// asker is who asked last: every scenario that is refused has one person who
// asks, and they are the only one holding a session.
func (w *memberPrivateWorld) asker() string {
	for email, p := range w.people {
		if p.cookie != "" {
			return email
		}
	}
	return ""
}

func (w *memberPrivateWorld) carriesNoContents() error {
	for _, secret := range []string{w.recordName, w.creator} {
		if secret != "" && strings.Contains(w.last.raw, secret) {
			return fmt.Errorf("the refusal gives away %q: %s", secret, w.last.raw)
		}
	}
	return nil
}

func (w *memberPrivateWorld) givenRecordNamed(name string) error {
	if w.last.refused || w.last.name != name {
		return fmt.Errorf("they were given %q, want %q: %s", w.last.name, name, w.last.raw)
	}
	return nil
}

// attemptRefused also reads the record's grants as the system does, so a
// refusal that wrote the grant anyway fails.
func (w *memberPrivateWorld) attemptRefused() error {
	if !w.last.refused {
		return fmt.Errorf("the attempt was not refused: %s", w.last.raw)
	}
	held, err := w.permissions.ListForResource(context.Background(), w.recordID)
	if err != nil {
		return err
	}
	if len(held) != 0 {
		return fmt.Errorf("the refused attempt left %d grants on the record", len(held))
	}
	return nil
}

func (w *memberPrivateWorld) stillNotFound(email string) error {
	for _, ask := range []func(string) error{w.asksOverAPI, w.asksOverMCP} {
		if err := ask(email); err != nil {
			return err
		}
		if !w.last.notFound {
			return fmt.Errorf("%q was told %s, want not found", email, w.last.raw)
		}
	}
	return nil
}

func (w *memberPrivateWorld) changeSucceeded() error {
	if w.last.refused {
		return fmt.Errorf("the change was refused: %s", w.last.raw)
	}
	for _, p := range w.people {
		if p.lastAnswer != nil && p.lastAnswer.status/100 != 2 {
			return fmt.Errorf("the change did not succeed: %s", describe(p.lastAnswer))
		}
	}
	return nil
}

func (w *memberPrivateWorld) listing(email string) (map[string]string, error) {
	a, err := w.api(email, http.MethodGet, "/api/"+w.recordType, "")
	if err != nil {
		return nil, err
	}
	var body struct {
		Data []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"data"`
	}
	if a.status != http.StatusOK {
		return nil, fmt.Errorf("%q could not list their records: %s", email, describe(a))
	}
	if err := json.Unmarshal([]byte(a.body), &body); err != nil {
		return nil, fmt.Errorf("could not read the listing: %w (%s)", err, a.body)
	}
	names := make(map[string]string, len(body.Data))
	for _, row := range body.Data {
		names[row.ID] = row.Name
	}
	return names, nil
}

func (w *memberPrivateWorld) listingShows(email, name string) error {
	names, err := w.listing(email)
	if err != nil {
		return err
	}
	if names[w.recordID] != name {
		return fmt.Errorf("their listing shows %q for the record, want %q: %v", names[w.recordID], name, names)
	}
	return nil
}

func (w *memberPrivateWorld) listingOmits(email, name string) error {
	names, err := w.listing(email)
	if err != nil {
		return err
	}
	for id, got := range names {
		if id == w.recordID || got == name {
			return fmt.Errorf("their listing still shows %q: %v", name, names)
		}
	}
	return nil
}
