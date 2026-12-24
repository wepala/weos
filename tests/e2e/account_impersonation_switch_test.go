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
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wepala/weos/v3/api/handlers"
	apimw "github.com/wepala/weos/v3/api/middleware"
	"github.com/wepala/weos/v3/internal/config"

	authhttp "github.com/akeemphilbert/pericarp/pkg/auth/infrastructure/http"
	"github.com/cucumber/godog"
	"github.com/labstack/echo/v4"
)

// TestAccountImpersonationSwitch runs the acceptance contract for the
// ACCOUNT_IMPERSONATION half of story wm-pv20o7.1. The switch reaches the
// instance through the environment, as an operator sets it. The scenarios that
// ask whether an instance starts run `weos serve` itself.
//
//	GODOG_TAGS=@story-pv20o7-1 go test ./tests/e2e/ -run TestAccountImpersonationSwitch
func TestAccountImpersonationSwitch(t *testing.T) {
	tags := "~@wip"
	if override := os.Getenv("GODOG_TAGS"); override != "" {
		tags = override
	}
	suite := godog.TestSuite{
		Name:                "account-impersonation-switch",
		ScenarioInitializer: initImpersonationSwitchScenario,
		Options: &godog.Options{
			Format:   "pretty",
			Paths:    []string{"features/account_impersonation_switch.feature"},
			Tags:     tags,
			Strict:   true,
			TestingT: t,
		},
	}
	if suite.Run() != 0 {
		t.Fatal("account impersonation switch acceptance scenarios failed")
	}
}

const impersonationSwitchEnv = "ACCOUNT_IMPERSONATION"

// Two ids of the shape the instance mints, which no person here has.
const (
	unknownAgentID      = "2Zq7mQb0Xn9YpR4sT1vW8kLcE3dA"
	otherUnknownAgentID = "2Zq7mQb0Xn9YpR4sT1vW8kLcE3dB"
)

type impersonationSwitchWorld struct {
	*memberPrivateWorld

	// acting is the impersonation cookie each person's browser holds, by
	// email. send keeps it the way a browser does: a cookie an answer sets is
	// sent from then on, and one it expires is not.
	acting map[string]string
	// caller made the last request, and answered is its header.
	caller   *person
	answered http.Header

	// started is what `weos serve` printed, and startErr how it ended.
	started  string
	startErr error
}

func initImpersonationSwitchScenario(sc *godog.ScenarioContext) {
	w := &impersonationSwitchWorld{
		memberPrivateWorld: newMemberPrivateWorld(),
		acting:             map[string]string{},
	}
	// The setting does not depend on the account fence, so a scenario that
	// does not mention the fence runs an instance that leaves it off.
	w.accountMode = config.AccountModeOff
	w.mountAlso = w.mountImpersonation
	sc.After(func(ctx context.Context, _ *godog.Scenario, _ error) (context.Context, error) {
		w.close()
		return ctx, nil
	})

	sc.Given(`^a WeOS instance where password sign-in is enabled and requests are authenticated by their session$`,
		func() error { return nil })
	sc.Given(`^the instance does not set the impersonation switch$`, func() error {
		w.setEnv(impersonationSwitchEnv, nil)
		return nil
	})
	sc.Given(`^the instance sets the impersonation switch to "([^"]*)"$`, func(value string) error {
		w.setEnv(impersonationSwitchEnv, &value)
		return nil
	})
	sc.Given(`^the instance keeps every record inside an account, so the account fence is armed$`, func() error {
		w.accountMode = config.AccountModeShared
		return nil
	})
	sc.Given(`^the instance declares the type "([^"]*)" member-private$`, func(slug string) error {
		w.memberPrivate = append(w.memberPrivate, slug)
		return nil
	})
	sc.Given(`^the account "([^"]*)", whose owner "([^"]*)" signs in with password "([^"]*)"$`, w.accountOwnedBy)
	sc.Given(`^"([^"]*)" also belongs to "([^"]*)" with the role "([^"]*)"$`, w.addMember)
	sc.Given(`^"([^"]*)" belongs to "([^"]*)" as an ordinary member$`, func(email, account string) error {
		return w.addMember(email, account, "member")
	})
	sc.Given(`^"([^"]*)" and "([^"]*)" belong to "([^"]*)" as ordinary members$`, func(a, b, account string) error {
		return errors.Join(w.addMember(a, account, "member"), w.addMember(b, account, "member"))
	})
	sc.Given(`^"([^"]*)" has a "([^"]*)" named "([^"]*)" in "([^"]*)"$`, w.hasRecord)
	sc.Given(`^the instance is restarted with the impersonation switch set to "([^"]*)"$`, w.restartedWith)
	sc.Given(`^a WeOS instance whose impersonation switch is set to "([^"]*)"$`, func(value string) error {
		w.setEnv(impersonationSwitchEnv, &value)
		return nil
	})

	sc.Step(`^"([^"]*)" impersonates "([^"]*)"$`, w.impersonates)
	sc.When(`^"([^"]*)" asks to impersonate "([^"]*)"$`, w.asksToImpersonate)
	sc.When(`^"([^"]*)" makes a request with the session they already held$`, w.lists)
	sc.When(`^"([^"]*)" lists the projects they can see$`, w.lists)
	sc.When(`^they make a further request with that session$`, func() error { return w.createsProject(w.caller.email) })
	sc.When(`^the instance is started$`, w.instanceStarted)

	sc.Then(`^the requests they make afterwards are answered as "([^"]*)"$`, func(email string) error {
		return w.actsAs(w.caller.email, email)
	})
	sc.Then(`^"([^"]*)" is still acting as themselves$`, func(email string) error { return w.actsAs(email, email) })
	sc.Then(`^the further request is answered as "([^"]*)"$`, w.projectCreatedBy)
	sc.Then(`^the request is refused as forbidden$`, w.refusedAsForbidden)
	sc.Then(`^the refusal carries the code "([^"]*)"$`, w.refusalCarries)
	sc.Then(`^the refusal says nothing about whether "([^"]*)" has an identity on the instance$`, w.refusalTellsNothingOf)
	sc.Then(`^they are not served anything belonging to "([^"]*)"$`, w.servedNothingOf)
	sc.Then(`^"([^"]*)" is still told that diary is not found$`, w.stillNotFound)
	sc.Then(`^the instance does not start$`, w.didNotStart)
	sc.Then(`^the failure names the impersonation switch and the value "([^"]*)"$`, w.failureNames)
}

// --- the instance -----------------------------------------------------------

// mountImpersonation mounts the start route and the identity read as serve.go
// does.
func (w *impersonationSwitchWorld) mountImpersonation(api *echo.Group, guards []echo.MiddlewareFunc) {
	impersonation := handlers.NewImpersonationHandler(handlers.ImpersonationHandlerConfig{
		Store: w.sessionStore, AccountRepo: w.accountRepo, AgentRepo: w.agentRepo, CredRepo: w.credRepo,
		SessionManager: w.sessionManager, AuthService: w.authService, ErasureLocks: w.erasureLocks,
		ImpersonationOff: w.impersonationOff, Logger: w.logger,
	})
	authHandlers := authhttp.NewAuthHandlers(authhttp.HandlerConfig{
		AuthService: w.authService, SessionManager: w.sessionManager, Credentials: w.credRepo, Logger: w.logger,
	})
	api.GET("/auth/me", impersonation.Me(authHandlers))
	api.POST("/admin/impersonate", impersonation.Start, guards...)
}

// accountOwnedBy keeps the first account a scenario names as the one its
// people act in; a second account is there only for who belongs to it.
func (w *impersonationSwitchWorld) accountOwnedBy(name, email, password string) error {
	first := w.account
	if err := w.memberPrivateWorld.accountOwnedBy(name, email, password); err != nil {
		return err
	}
	if first != "" {
		w.account = first
	}
	return nil
}

// restartedWith stops the instance and starts it again on the same database.
// The sessions are stored there and the cookies are signed with the same
// secret, so everybody keeps the cookies they hold.
func (w *impersonationSwitchWorld) restartedWith(value string) error {
	w.stopServer()
	w.setEnv(impersonationSwitchEnv, &value)
	return w.start()
}

// instanceStarted runs `weos serve` in a process of its own. An instance that
// starts would serve until it is stopped, so the run has a time limit.
func (w *impersonationSwitchWorld) instanceStarted() error {
	bin, err := weosBinary()
	if err != nil {
		return err
	}
	if w.tmpDir, err = os.MkdirTemp("", "weos-impersonation-switch-e2e-"); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "serve")
	cmd.Dir = w.tmpDir
	cmd.Env = append(os.Environ(),
		"DATABASE_DSN="+filepath.Join(w.tmpDir, "serve.db"),
		"SERVER_HOST=127.0.0.1",
		"LOG_LEVEL=error",
	)
	out, err := cmd.CombinedOutput()
	w.started, w.startErr = string(out), err
	if ctx.Err() != nil {
		return fmt.Errorf("the instance was still running after a minute, so it started: %s", out)
	}
	return nil
}

// --- requests ---------------------------------------------------------------

// send makes a request as the person's browser would: with the session they
// hold, opened on their first request, and any impersonation cookie beside it.
func (w *impersonationSwitchWorld) send(email, method, path, body string) (*capturedAnswer, error) {
	p, ok := w.people[email]
	if !ok {
		return nil, fmt.Errorf("%q has not been staged", email)
	}
	if p.cookie == "" {
		if _, err := w.signedInTo(email, w.account); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequest(method, w.server.URL+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", p.cookie)
	if held := w.acting[email]; held != "" {
		req.Header.Set("Cookie", p.cookie+"; "+held)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = res.Body.Close() }() // the body is read in full below; closing only frees the connection
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	for _, c := range res.Cookies() {
		if c.Name != apimw.ImpersonationSessionName {
			continue
		}
		if c.MaxAge < 0 {
			delete(w.acting, email)
			continue
		}
		w.acting[email] = c.Name + "=" + c.Value
	}
	p.lastAnswer = &capturedAnswer{status: res.StatusCode, body: string(raw), code: refusalCode(raw)}
	w.caller, w.answered = p, res.Header
	return p.lastAnswer, nil
}

// agentIDOf is a person's id, or one nobody has for a person the scenario
// never gave an identity.
func (w *impersonationSwitchWorld) agentIDOf(email string) string {
	if p, ok := w.people[email]; ok {
		return p.agentID
	}
	return unknownAgentID
}

func (w *impersonationSwitchWorld) asksToImpersonate(caller, target string) error {
	_, err := w.send(caller, http.MethodPost, impersonatePath, fmt.Sprintf(`{"agent_id":%q}`, w.agentIDOf(target)))
	return err
}

func (w *impersonationSwitchWorld) impersonates(caller, target string) error {
	if err := w.asksToImpersonate(caller, target); err != nil {
		return err
	}
	if a := w.caller.lastAnswer; a.status != http.StatusOK || w.acting[caller] == "" {
		return fmt.Errorf("%q could not impersonate %q: %s", caller, target, describe(a))
	}
	return nil
}

func (w *impersonationSwitchWorld) lists(email string) error {
	_, err := w.send(email, http.MethodGet, projectsPath, "")
	return err
}

func (w *impersonationSwitchWorld) createsProject(email string) error {
	_, err := w.send(email, http.MethodPost, projectsPath, `{"name":"Who made this"}`)
	return err
}

// --- outcomes ---------------------------------------------------------------

// projectCreatedBy reads who the instance recorded as the creator of the
// project the last request made. That is who the request was answered as.
func (w *impersonationSwitchWorld) projectCreatedBy(email string) error {
	a := w.caller.lastAnswer
	if a.status != http.StatusCreated {
		return fmt.Errorf("the request was not served: %s", describe(a))
	}
	var body struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(a.body), &body); err != nil || body.Data.ID == "" {
		return fmt.Errorf("the answer names no project (%v): %s", err, describe(a))
	}
	record, err := w.resourceService.GetByID(context.Background(), body.Data.ID)
	if err != nil {
		return err
	}
	if want := w.people[email].agentID; record.CreatedBy() != want {
		return fmt.Errorf("the request was answered as %q, want %q (%s)", record.CreatedBy(), want, email)
	}
	return nil
}

// actsAs checks who caller's requests are answered as, by a protected write
// and by the identity read an app shows.
func (w *impersonationSwitchWorld) actsAs(caller, email string) error {
	if err := w.createsProject(caller); err != nil {
		return err
	}
	if err := w.projectCreatedBy(email); err != nil {
		return err
	}
	a, err := w.send(caller, http.MethodGet, "/api/auth/me", "")
	if err != nil {
		return err
	}
	var me struct {
		Data struct {
			ID            string `json:"id"`
			Impersonating bool   `json:"impersonating"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(a.body), &me); err != nil {
		return fmt.Errorf("could not read the identity: %w (%s)", err, describe(a))
	}
	if want := w.people[email].agentID; me.Data.ID != want || me.Data.Impersonating != (caller != email) {
		return fmt.Errorf("the identity read answers for %q, impersonating %v; want %q, %v",
			me.Data.ID, me.Data.Impersonating, want, caller != email)
	}
	return nil
}

func (w *impersonationSwitchWorld) refusedAsForbidden() error {
	if a := w.caller.lastAnswer; a.status != http.StatusForbidden {
		return fmt.Errorf("the request was not refused as forbidden: %s", describe(a))
	}
	return nil
}

func (w *impersonationSwitchWorld) refusalCarries(code string) error {
	if a := w.caller.lastAnswer; a.code != code {
		return fmt.Errorf("the refusal carries the code %q, want %q: %s", a.code, code, describe(a))
	}
	return nil
}

// refusalTellsNothingOf asks again for a person nobody has heard of and
// requires the same answer, cookies included.
func (w *impersonationSwitchWorld) refusalTellsNothingOf(target string) error {
	caller, got, cookies := w.caller.email, w.caller.lastAnswer, w.answered.Values("Set-Cookie")
	for _, told := range []string{target, w.agentIDOf(target)} {
		if strings.Contains(got.body, told) {
			return fmt.Errorf("the refusal repeats %q: %s", told, describe(got))
		}
	}
	absent, err := w.send(caller, http.MethodPost, impersonatePath, fmt.Sprintf(`{"agent_id":%q}`, otherUnknownAgentID))
	if err != nil {
		return err
	}
	if *got != *absent {
		return fmt.Errorf("the refusal for %q is %s; for somebody unknown it is %s", target, describe(got), describe(absent))
	}
	if len(cookies) != 0 || len(w.answered.Values("Set-Cookie")) != 0 {
		return fmt.Errorf("a refused start set a cookie: %v and %v", cookies, w.answered.Values("Set-Cookie"))
	}
	return nil
}

func (w *impersonationSwitchWorld) servedNothingOf(email string) error {
	a, member := w.caller.lastAnswer, w.people[email]
	if member == nil || member.agentID != w.creator {
		return fmt.Errorf("%q created none of the records the scenario stages", email)
	}
	for _, theirs := range []string{w.recordName, w.recordID, member.agentID, email} {
		if strings.Contains(a.body, theirs) {
			return fmt.Errorf("the answer gives away %q: %s", theirs, describe(a))
		}
	}
	return nil
}

func (w *impersonationSwitchWorld) didNotStart() error {
	var exit *exec.ExitError
	if !errors.As(w.startErr, &exit) {
		return fmt.Errorf("the instance did not fail to start (%v): %s", w.startErr, w.started)
	}
	return nil
}

func (w *impersonationSwitchWorld) failureNames(value string) error {
	for _, want := range []string{impersonationSwitchEnv, fmt.Sprintf("%q", value)} {
		if !strings.Contains(w.started, want) {
			return fmt.Errorf("the failure does not name %s: %s", want, w.started)
		}
	}
	return nil
}
