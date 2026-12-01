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
	"sync"
	"testing"
	"time"

	esapp "github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	esinfra "github.com/akeemphilbert/pericarp/pkg/eventsourcing/infrastructure"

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

// dispatchLogger records Error calls; the other levels are dropped.
type dispatchLogger struct {
	noopLogger
	mu     sync.Mutex
	errors []loggedError
}

func (l *dispatchLogger) Error(_ context.Context, msg string, fields ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := map[string]any{}
	for i := 0; i+1 < len(fields); i += 2 {
		if k, ok := fields[i].(string); ok {
			f[k] = fields[i+1]
		}
	}
	l.errors = append(l.errors, loggedError{msg: msg, fields: f})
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
