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

package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	esapp "github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	esinfra "github.com/akeemphilbert/pericarp/pkg/eventsourcing/infrastructure"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/internal/config"
)

// The tests in this file change pericarp's process-wide dispatch defaults, so
// none of them is parallel: Go runs every non-parallel top-level test before it
// releases the parallel ones, so no other test commits while they hold the
// defaults. Each one puts the previous defaults back.

// loggedError is one Error call a dispatchLogger saw.
type loggedError struct {
	msg    string
	fields map[string]any
}

// dispatchLogger records Error and Warn calls; the other levels are dropped.
type dispatchLogger struct {
	noopLogger
	mu       sync.Mutex
	errors   []loggedError
	warnings []loggedError
}

func (l *dispatchLogger) Warn(_ context.Context, msg string, fields ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warnings = append(l.warnings, loggedError{msg: msg, fields: pairs(fields)})
}

func (l *dispatchLogger) warned() []loggedError {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]loggedError(nil), l.warnings...)
}

// pairs turns a logger's key-value fields into a map.
func pairs(fields []any) map[string]any {
	f := map[string]any{}
	for i := 0; i+1 < len(fields); i += 2 {
		if k, ok := fields[i].(string); ok {
			f[k] = fields[i+1]
		}
	}
	return f
}

func (l *dispatchLogger) Error(_ context.Context, msg string, fields ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, loggedError{msg: msg, fields: pairs(fields)})
}

func (l *dispatchLogger) logged() []loggedError {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]loggedError(nil), l.errors...)
}

// installForTest installs the dispatch defaults for one test and puts the
// previous ones back when it ends.
func installForTest(t *testing.T, cfg config.Config, logger entities.Logger) {
	t.Helper()
	previous := InstallDispatchDefaults(cfg, logger)
	t.Cleanup(func() { esapp.SetDispatchDefaults(previous) })
}

// commitOneResource commits one Resource.Created event through a real pericarp
// unit of work that dispatches to d, and returns the stored event.
func commitOneResource(t *testing.T, d *domain.EventDispatcher) domain.EventEnvelope[any] {
	t.Helper()
	event, err := commitOne(d)
	if err != nil {
		t.Fatal(err)
	}
	return event
}

// commitOne is commitOneResource without the *testing.T, so it can run on a
// goroutine of its own.
func commitOne(d *domain.EventDispatcher) (domain.EventEnvelope[any], error) {
	const id = "urn:weos:resource:dispatch-test"
	store := esinfra.NewMemoryStore()
	resource, err := new(entities.Resource).With(
		id, "note", json.RawMessage(`{"name":"Groceries"}`), "agent-1", "account-1")
	if err != nil {
		return domain.EventEnvelope[any]{}, fmt.Errorf("build resource: %w", err)
	}
	uow := esapp.NewSimpleUnitOfWork(store, d)
	if err := uow.Track(resource); err != nil {
		return domain.EventEnvelope[any]{}, fmt.Errorf("track: %w", err)
	}
	if err := uow.Commit(context.Background()); err != nil {
		return domain.EventEnvelope[any]{}, fmt.Errorf("a dispatch failure must not fail the commit, got %w", err)
	}
	stored, err := store.GetEvents(context.Background(), id)
	if err != nil || len(stored) != 1 {
		return domain.EventEnvelope[any]{}, fmt.Errorf("expected the one event stored, got %d (err %v)", len(stored), err)
	}
	return stored[0], nil
}

func TestInstallDispatchDefaults_SetsHandlerAndTimeout(t *testing.T) {
	cfg := config.Default()
	cfg.EventDispatchTimeout = 7 * time.Second
	installForTest(t, cfg, &dispatchLogger{})

	got := esapp.CurrentDispatchDefaults()
	if got.Timeout != 7*time.Second {
		t.Errorf("Timeout = %s, want 7s", got.Timeout)
	}
	if got.ErrorHandler == nil {
		t.Error("ErrorHandler is nil: dispatch failures would bypass weos's logger")
	}
}

func TestInstallDispatchDefaults_ZeroTimeoutIsTheDefault(t *testing.T) {
	// A Config built without Default() must still be bounded.
	installForTest(t, config.Config{}, &dispatchLogger{})
	if got := esapp.CurrentDispatchDefaults().Timeout; got != config.DefaultEventDispatchTimeout {
		t.Errorf("Timeout = %s, want the default %s", got, config.DefaultEventDispatchTimeout)
	}
}

func TestInstallDispatchDefaults_NilLoggerKeepsPericarpsHandler(t *testing.T) {
	installForTest(t, config.Default(), nil)
	if esapp.CurrentDispatchDefaults().ErrorHandler != nil {
		t.Error("a nil logger must leave pericarp's built-in handler in place, not install one that panics")
	}
}

// TestDispatchFailureReachesWeosLogger is the guard on the reason the seam is
// wired: a projection that fails after its event is stored used to vanish
// without a trace. It must now arrive at weos's logger, once, naming the event.
func TestDispatchFailureReachesWeosLogger(t *testing.T) {
	logger := &dispatchLogger{}
	installForTest(t, config.Default(), logger)

	projectionErr := errors.New("no such table: note")
	d := domain.NewEventDispatcher()
	if err := d.SubscribeWildcard(func(context.Context, domain.EventEnvelope[any]) error {
		return projectionErr
	}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	event := commitOneResource(t, d)

	logged := logger.logged()
	if len(logged) != 1 {
		t.Fatalf("want exactly one error line for one failed event, got %d: %+v", len(logged), logged)
	}
	line := logged[0]
	if line.msg != dispatchFailedMessage {
		t.Errorf("message = %q, want %q", line.msg, dispatchFailedMessage)
	}
	for key, want := range map[string]any{
		"event_id":       event.ID,
		"event_type":     "Resource.Created",
		"aggregate_id":   "urn:weos:resource:dispatch-test",
		"sequence_no":    event.SequenceNo,
		"transaction_id": event.TransactionID,
	} {
		if got := line.fields[key]; got != want {
			t.Errorf("field %s = %v, want %v", key, got, want)
		}
	}
	err, _ := line.fields["error"].(error)
	if !errors.Is(err, projectionErr) {
		t.Errorf("logged error %v does not wrap the projection's error", line.fields["error"])
	}
}

// TestDispatchTimeoutCutsOffAHungProjection proves the configured timeout
// reaches the handlers: a projection waiting on a lock that never frees must
// release the commit, and its failure must be logged as a timeout.
func TestDispatchTimeoutCutsOffAHungProjection(t *testing.T) {
	logger := &dispatchLogger{}
	cfg := config.Default()
	cfg.EventDispatchTimeout = 50 * time.Millisecond
	installForTest(t, cfg, logger)

	d := domain.NewEventDispatcher()
	if err := d.SubscribeWildcard(func(ctx context.Context, _ domain.EventEnvelope[any]) error {
		<-ctx.Done() // a lock wait that only the context ends
		return ctx.Err()
	}); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := commitOne(d)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Commit still blocked 10s after a 50ms dispatch timeout")
	}

	logged := logger.logged()
	if len(logged) != 1 {
		t.Fatalf("want one error line for the cut-off event, got %d", len(logged))
	}
	err, _ := logged[0].fields["error"].(error)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("logged error %v does not report the timeout", logged[0].fields["error"])
	}
}

func TestDispatchFailedMessageSaysTheServerMustBeStopped(t *testing.T) {
	// worker reproject races a live server's writes (internal/cli/worker.go),
	// and this line is the only thing that sends an operator to it. The
	// stale-row heal (#589) repairs only a row that exists: a cut-off Created
	// projection leaves no row, so the next write finds nothing and heals
	// nothing (wm-u6jeuz). The line must not promise more than that.
	const want = "event stored but its projection failed; " +
		"a missing row needs `worker reproject` with the server stopped; " +
		"an existing stale row heals on its next write where the stale-row heal is present"
	if dispatchFailedMessage != want {
		t.Errorf("message = %q\nwant      %q", dispatchFailedMessage, want)
	}
}

// TestInstallDispatchDefaults_WarnsOnAnIgnoredEnvValue: a value such as "5m"
// keeps the default, and the operator who set it must be told it did not take.
func TestInstallDispatchDefaults_WarnsOnAnIgnoredEnvValue(t *testing.T) {
	logger := &dispatchLogger{}
	cfg := config.Default()
	cfg.EventDispatchTimeoutIgnored = "5m"
	installForTest(t, cfg, logger)

	warned := logger.warned()
	if len(warned) != 1 {
		t.Fatalf("want one warning for the ignored value, got %d: %+v", len(warned), warned)
	}
	if !strings.Contains(warned[0].msg, "EVENT_DISPATCH_TIMEOUT_SECONDS") {
		t.Errorf("warning %q does not name the variable", warned[0].msg)
	}
	if got := warned[0].fields["value"]; got != "5m" {
		t.Errorf("value = %v, want the ignored %q", got, "5m")
	}
	if got := warned[0].fields["kept"]; got != config.DefaultEventDispatchTimeout.String() {
		t.Errorf("kept = %v, want the default %s", got, config.DefaultEventDispatchTimeout)
	}
}

func TestInstallDispatchDefaults_NoWarningForAValidValue(t *testing.T) {
	logger := &dispatchLogger{}
	installForTest(t, config.Default(), logger)
	if warned := logger.warned(); len(warned) != 0 {
		t.Errorf("want no warning, got %+v", warned)
	}
}

func TestInstallDispatchDefaults_SentinelTurnsTheBoundOff(t *testing.T) {
	cfg := config.Default()
	cfg.EventDispatchTimeout = config.DispatchTimeoutDisabled
	installForTest(t, cfg, &dispatchLogger{})
	if got := esapp.CurrentDispatchDefaults().Timeout; got != 0 {
		t.Errorf("Timeout = %s, want 0 (no bound) for DispatchTimeoutDisabled", got)
	}
}

// TestInstallDispatchDefaultsHook_StopRestoresThePreviousDefaults: a stopped
// app must not stay installed, pointing every later commit at its logger.
func TestInstallDispatchDefaultsHook_StopRestoresThePreviousDefaults(t *testing.T) {
	original := esapp.SetDispatchDefaults(esapp.DispatchDefaults{Timeout: 3 * time.Second})
	t.Cleanup(func() { esapp.SetDispatchDefaults(original) })

	cfg := config.Default()
	cfg.EventDispatchTimeout = 7 * time.Second
	lc := fxtest.NewLifecycle(t)
	new(dispatchDefaultsInstall).invoke(lc, cfg, &dispatchLogger{})
	if got := esapp.CurrentDispatchDefaults().Timeout; got != 7*time.Second {
		t.Fatalf("installed Timeout = %s, want 7s", got)
	}

	lc.RequireStart()
	lc.RequireStop()

	got := esapp.CurrentDispatchDefaults()
	if got.Timeout != 3*time.Second || got.ErrorHandler != nil {
		t.Errorf("after stop, defaults = {Timeout: %s, handler set: %v}, want the previous {3s, no handler}",
			got.Timeout, got.ErrorHandler != nil)
	}
}

// TestInstallDispatchDefaultsHook_OutOfOrderStopKeepsTheLiveApp: two apps in
// one process (the e2e harness, a downstream binary). The first one to stop
// must not take the defaults away from the one still running.
func TestInstallDispatchDefaultsHook_OutOfOrderStopKeepsTheLiveApp(t *testing.T) {
	original := esapp.SetDispatchDefaults(esapp.DispatchDefaults{Timeout: 3 * time.Second})
	t.Cleanup(func() { esapp.SetDispatchDefaults(original) })

	cfgA, cfgB := config.Default(), config.Default()
	cfgA.EventDispatchTimeout = 7 * time.Second
	cfgB.EventDispatchTimeout = 11 * time.Second
	lcA, lcB := fxtest.NewLifecycle(t), fxtest.NewLifecycle(t)
	new(dispatchDefaultsInstall).invoke(lcA, cfgA, &dispatchLogger{})
	new(dispatchDefaultsInstall).invoke(lcB, cfgB, &dispatchLogger{})
	lcA.RequireStart()
	lcB.RequireStart()

	lcA.RequireStop()
	if got := esapp.CurrentDispatchDefaults().Timeout; got != 11*time.Second {
		t.Errorf("after A stopped, Timeout = %s, want B's 11s: B is still running", got)
	}
	lcB.RequireStop()
	if got := esapp.CurrentDispatchDefaults().Timeout; got != 3*time.Second {
		t.Errorf("after both stopped, Timeout = %s, want the original 3s", got)
	}
}

// TestDispatchDefaultsOption_FailedConstructionLeavesThePreviousDefaults: the
// defaults are installed during fx.New, so a boot commit inside a later invoke
// dispatches under them. When a later invoke or provider then fails, fx.New
// returns an app that never starts and never stops, so OnStop cannot take the
// install back out. The failed app's logger and timeout must not stay in place
// for every later commit in the process, and must not stay in the list of
// live installs, where a running app's stop would hand the defaults to it.
func TestDispatchDefaultsOption_FailedConstructionLeavesThePreviousDefaults(t *testing.T) {
	original := esapp.SetDispatchDefaults(esapp.DispatchDefaults{Timeout: 3 * time.Second})
	t.Cleanup(func() { esapp.SetDispatchDefaults(original) })

	// App A boots and runs.
	cfgA := config.Default()
	cfgA.EventDispatchTimeout = 7 * time.Second
	lcA := fxtest.NewLifecycle(t)
	new(dispatchDefaultsInstall).invoke(lcA, cfgA, &dispatchLogger{})
	lcA.RequireStart()

	// App B installs its defaults, then a later invoke fails.
	cfgB := config.Default()
	cfgB.EventDispatchTimeout = 11 * time.Second
	var installedDuringB time.Duration
	boom := errors.New("a later provider failed")
	app := fx.New(
		fx.NopLogger,
		fx.Supply(cfgB),
		fx.Provide(func() entities.Logger { return &dispatchLogger{} }),
		dispatchDefaultsOption(),
		fx.Invoke(func() { installedDuringB = esapp.CurrentDispatchDefaults().Timeout }),
		fx.Invoke(func() error { return boom }),
	)
	if !errors.Is(app.Err(), boom) {
		t.Fatalf("app.Err() = %v, want the failing invoke's error", app.Err())
	}
	if installedDuringB != 11*time.Second {
		t.Fatalf("during B's construction Timeout = %s, want B's 11s: the install must still precede later invokes",
			installedDuringB)
	}

	if got := esapp.CurrentDispatchDefaults().Timeout; got != 7*time.Second {
		t.Errorf("after B failed to construct, Timeout = %s, want running A's 7s", got)
	}
	lcA.RequireStop()
	if got := esapp.CurrentDispatchDefaults().Timeout; got != 3*time.Second {
		t.Errorf("after A stopped, Timeout = %s, want the original 3s: the failed B is still listed as live", got)
	}
}
