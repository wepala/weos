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
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	esapp "github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"go.uber.org/fx"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/application/presets"
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/internal/config"
)

// errorCapturingLogger is an entities.Logger that keeps the messages of its
// Error calls; the other levels are dropped.
type errorCapturingLogger struct {
	mu     sync.Mutex
	errors []string
}

func (l *errorCapturingLogger) Debug(context.Context, string, ...any) {}
func (l *errorCapturingLogger) Info(context.Context, string, ...any)  {}
func (l *errorCapturingLogger) Warn(context.Context, string, ...any)  {}
func (l *errorCapturingLogger) Error(_ context.Context, msg string, _ ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, msg)
}

func (l *errorCapturingLogger) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.errors)
}

// bootDispatchRecord is what the first event dispatched during boot saw.
type bootDispatchRecord struct {
	once        sync.Once
	mu          sync.Mutex
	seen        bool
	eventType   string
	timeout     time.Duration
	hasDeadline bool
}

func (r *bootDispatchRecord) record(ctx context.Context, event domain.EventEnvelope[any]) error {
	r.once.Do(func() {
		_, hasDeadline := ctx.Deadline()
		r.mu.Lock()
		defer r.mu.Unlock()
		r.seen = true
		r.eventType = event.EventType
		r.timeout = esapp.CurrentDispatchDefaults().Timeout
		r.hasDeadline = hasDeadline
	})
	return nil
}

// TestModuleInstallsDispatchDefaults proves the composition root every
// entrypoint builds — serve, MCP stdio, the worker and one-shot CLI commands
// all build application.Module — installs pericarp's dispatch defaults from
// the config, routed to the module's own logger, BEFORE the first event it
// commits is dispatched, and takes them back out when the app stops. A compile
// is not evidence: an fx.Invoke left out of the module, or moved below
// ensureBuiltInResourceTypes, would build, pass every unit test, and ship with
// boot commits dispatched with no handler and no bound.
//
// Not parallel: it reads and resets process-wide state.
func TestModuleInstallsDispatchDefaults(t *testing.T) {
	previous := esapp.SetDispatchDefaults(esapp.DispatchDefaults{})
	t.Cleanup(func() { esapp.SetDispatchDefaults(previous) })

	cfg := config.Default()
	cfg.DatabaseDSN = t.TempDir() + "/dispatch-defaults.db"
	cfg.EventDispatchTimeout = 7 * time.Second

	logger := &errorCapturingLogger{}
	boot := &bootDispatchRecord{}
	var sqlDB *sql.DB
	app := fx.New(
		fx.NopLogger,
		application.Module(cfg, presets.NewDefaultRegistry()),
		// Swap the module's logger for one the test can read, so the handler
		// is shown to write to the module's logger rather than to any logger.
		fx.Decorate(func(entities.Logger) entities.Logger { return logger }),
		// Watch every event the module dispatches, from its first commit on:
		// the boot commits (ensureBuiltInResourceTypes on a fresh database)
		// run inside fx.New, so this sees what they were dispatched under.
		fx.Decorate(func(d *domain.EventDispatcher) (*domain.EventDispatcher, error) {
			if err := d.SubscribeWildcard(boot.record); err != nil {
				return nil, err
			}
			return d, nil
		}),
		fx.Populate(&sqlDB),
	)
	if err := app.Err(); err != nil {
		t.Fatalf("fx graph failed to build: %v", err)
	}
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_ = app.Stop(ctx)
		}
		if sqlDB != nil {
			_ = sqlDB.Close()
		}
	})

	boot.mu.Lock()
	seen, eventType, bootTimeout, hasDeadline := boot.seen, boot.eventType, boot.timeout, boot.hasDeadline
	boot.mu.Unlock()
	if !seen {
		t.Fatal("no event was dispatched while the module booted on a fresh database; " +
			"the ordering check below would prove nothing")
	}
	if bootTimeout != 7*time.Second {
		t.Errorf("the first boot event (%s) dispatched with Timeout = %s, want the configured 7s: "+
			"installDispatchDefaults must run before any invoke that commits", eventType, bootTimeout)
	}
	if !hasDeadline {
		t.Errorf("the first boot event (%s) dispatched with no deadline on its context", eventType)
	}

	got := esapp.CurrentDispatchDefaults()
	if got.Timeout != 7*time.Second {
		t.Errorf("Timeout = %s, want the configured 7s", got.Timeout)
	}
	if got.ErrorHandler == nil {
		t.Fatal("Module installed no dispatch error handler")
	}

	before := logger.count()
	got.ErrorHandler(context.Background(),
		domain.NewEventEnvelope[any](struct{}{}, "urn:weos:resource:x", "Resource.Created", 1),
		errors.New("projection failed"))
	if logger.count() != before+1 {
		t.Errorf("the installed handler did not log through the module's logger (%d lines before, %d after)",
			before, logger.count())
	}

	// A stopped app must not stay installed.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := app.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := app.Stop(ctx); err != nil {
		t.Fatalf("stop: %v", err)
	}
	stopped = true
	after := esapp.CurrentDispatchDefaults()
	if after.Timeout != 0 || after.ErrorHandler != nil {
		t.Errorf("after stop, defaults = {Timeout: %s, handler set: %v}, want the ones before the app {0s, none}",
			after.Timeout, after.ErrorHandler != nil)
	}
}

// TestModuleFailedConstructionLeavesThePreviousDefaults: Module installs the
// dispatch defaults during fx.New, so when an invoke after it fails the app
// never starts, never stops, and no OnStop takes them back out. The failed
// app's logger and timeout must not stay installed for the rest of the
// process. A Module that dropped its fx.ErrorHook would build and pass every
// unit test of the option on its own.
//
// Not parallel: it reads and resets process-wide state.
func TestModuleFailedConstructionLeavesThePreviousDefaults(t *testing.T) {
	previous := esapp.SetDispatchDefaults(esapp.DispatchDefaults{Timeout: 3 * time.Second})
	t.Cleanup(func() { esapp.SetDispatchDefaults(previous) })

	cfg := config.Default()
	cfg.DatabaseDSN = t.TempDir() + "/dispatch-defaults-failed.db"
	cfg.EventDispatchTimeout = 7 * time.Second

	boom := errors.New("a later invoke failed")
	var sqlDB *sql.DB
	var installed time.Duration
	app := fx.New(
		fx.NopLogger,
		application.Module(cfg, presets.NewDefaultRegistry()),
		fx.Populate(&sqlDB),
		fx.Invoke(func() { installed = esapp.CurrentDispatchDefaults().Timeout }),
		fx.Invoke(func() error { return boom }),
	)
	t.Cleanup(func() {
		if sqlDB != nil {
			_ = sqlDB.Close()
		}
	})
	if !errors.Is(app.Err(), boom) {
		t.Fatalf("app.Err() = %v, want the failing invoke's error", app.Err())
	}
	if installed != 7*time.Second {
		t.Fatalf("during construction Timeout = %s, want the configured 7s", installed)
	}
	got := esapp.CurrentDispatchDefaults()
	if got.Timeout != 3*time.Second || got.ErrorHandler != nil {
		t.Errorf("after the failed construction, defaults = {Timeout: %s, handler set: %v}, "+
			"want the ones before the app {3s, none}", got.Timeout, got.ErrorHandler != nil)
	}
}
