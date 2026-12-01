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
	"sync"

	esapp "github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"go.uber.org/fx"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/internal/config"
)

// dispatchFailedMessage is the one line a failed projection logs. It says what
// the operator has to know — the write is safe, the read side is not — and
// what brings the read side back. `worker reproject` races a live server's
// writes (see its help in internal/cli/worker.go), so the line says to stop
// the server first. The stale-row heal (#589) repairs only a row that exists,
// on the next write's concurrency conflict: a cut-off Created projection leaves
// no row, the next write finds nothing to update, and nothing heals. So the
// line offers the next write only for an existing stale row.
const dispatchFailedMessage = "event stored but its projection failed; " +
	"a missing row needs `worker reproject` with the server stopped; " +
	"an existing stale row heals on its next write where the stale-row heal is present"

// dispatchTimeoutIgnoredMessage is the warning for an
// EVENT_DISPATCH_TIMEOUT_SECONDS value that is not a whole number of seconds.
const dispatchTimeoutIgnoredMessage = "EVENT_DISPATCH_TIMEOUT_SECONDS ignored: " +
	"not a whole number of seconds; the dispatch timeout keeps its value"

// NewDispatchErrorLogger returns the pericarp dispatch error handler that logs
// each failed event at error level through weos's own logger, with the event's
// id, type, aggregate id, sequence number and transaction id. Without it
// pericarp logs through slog.Default(), a second stream beside weos's
// structured log that nothing else in weos writes to.
//
// A nil logger returns nil, which leaves pericarp's built-in handler in place.
func NewDispatchErrorLogger(logger entities.Logger) esapp.DispatchErrorHandler {
	if logger == nil {
		return nil
	}
	return func(ctx context.Context, event domain.EventEnvelope[any], err error) {
		logger.Error(ctx, dispatchFailedMessage,
			"event_id", event.ID,
			"event_type", event.EventType,
			"aggregate_id", event.AggregateID,
			"sequence_no", event.SequenceNo,
			"transaction_id", event.TransactionID,
			"error", err,
		)
	}
}

// InstallDispatchDefaults configures how every pericarp SimpleUnitOfWork in
// the process dispatches the events it commits: failures go to weos's logger,
// and each event's synchronous projection is bounded by the configured
// timeout (config.Config.DispatchTimeout). It returns the defaults it
// replaced, so a test can put them back. An EVENT_DISPATCH_TIMEOUT_SECONDS
// value the config ignored is logged here as one warning, because the config
// is loaded before any logger exists.
//
// The setting is process-wide, and pericarp reads it at every Commit, so it
// reaches every unit of work — weos's services and pericarp's own auth
// services alike — without touching any call site. It is installed from
// Module, the composition root every entrypoint that commits events builds:
// serve, the MCP stdio server, the worker commands and every one-shot CLI
// command that writes.
func InstallDispatchDefaults(cfg config.Config, logger entities.Logger) esapp.DispatchDefaults {
	timeout := cfg.DispatchTimeout()
	if cfg.EventDispatchTimeoutIgnored != "" && logger != nil {
		kept := timeout.String()
		if timeout == 0 {
			kept = "off"
		}
		logger.Warn(context.Background(), dispatchTimeoutIgnoredMessage,
			"value", cfg.EventDispatchTimeoutIgnored,
			"kept", kept,
		)
	}
	return esapp.SetDispatchDefaults(esapp.DispatchDefaults{
		ErrorHandler: NewDispatchErrorLogger(logger),
		Timeout:      timeout,
	})
}

// liveInstall is one fx app's install of the dispatch defaults, and the
// defaults that were in effect before it.
type liveInstall struct {
	previous esapp.DispatchDefaults
}

// liveInstalls lists the installs of fx apps that have not stopped, oldest
// first. The last one is in effect.
var (
	liveInstallsMu sync.Mutex
	liveInstalls   []*liveInstall
)

// installDispatchDefaults is InstallDispatchDefaults as an fx invoke. Module
// runs it before any invoke that can commit an event. When the app stops it
// takes its install back out, so a stopped app's logger does not stay
// installed for every later commit in the process: the defaults go back to
// the ones before it, or — when a later app installed over it and is still
// running — stay with that app, which then restores what this one replaced.
func installDispatchDefaults(lc fx.Lifecycle, cfg config.Config, logger entities.Logger) {
	liveInstallsMu.Lock()
	mine := &liveInstall{previous: InstallDispatchDefaults(cfg, logger)}
	liveInstalls = append(liveInstalls, mine)
	liveInstallsMu.Unlock()

	lc.Append(fx.Hook{OnStop: func(context.Context) error {
		liveInstallsMu.Lock()
		defer liveInstallsMu.Unlock()
		for i, install := range liveInstalls {
			if install != mine {
				continue
			}
			if i == len(liveInstalls)-1 {
				esapp.SetDispatchDefaults(mine.previous)
			} else {
				liveInstalls[i+1].previous = mine.previous
			}
			liveInstalls = append(liveInstalls[:i], liveInstalls[i+1:]...)
			break
		}
		return nil
	}})
}
