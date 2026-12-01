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

// TestModuleInstallsDispatchDefaults proves the composition root every
// entrypoint builds — serve, MCP stdio, the worker and one-shot CLI commands
// all build application.Module — installs pericarp's dispatch defaults from
// the config, routed to the module's own logger. A compile is not evidence: an
// fx.Invoke left out of the module would build, pass every unit test, and ship
// with dispatch failures still going to slog.Default() and no timeout.
//
// Not parallel: it reads and resets process-wide state.
func TestModuleInstallsDispatchDefaults(t *testing.T) {
	previous := esapp.SetDispatchDefaults(esapp.DispatchDefaults{})
	t.Cleanup(func() { esapp.SetDispatchDefaults(previous) })

	cfg := config.Default()
	cfg.DatabaseDSN = t.TempDir() + "/dispatch-defaults.db"
	cfg.EventDispatchTimeout = 7 * time.Second

	logger := &errorCapturingLogger{}
	app := fx.New(
		fx.NopLogger,
		application.Module(cfg, presets.NewDefaultRegistry()),
		// Swap the module's logger for one the test can read, so the handler
		// is shown to write to the module's logger rather than to any logger.
		fx.Decorate(func(entities.Logger) entities.Logger { return logger }),
	)
	if err := app.Err(); err != nil {
		t.Fatalf("fx graph failed to build: %v", err)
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
}
