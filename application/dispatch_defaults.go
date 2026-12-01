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

	esapp "github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/internal/config"
)

// dispatchFailedMessage is the one line a failed projection logs. It says what
// the operator has to know — the write is safe, the read side is not — and the
// command that brings the read side back.
const dispatchFailedMessage = "event stored but its projection failed; " +
	"the read model is behind the event store until `worker reproject` runs"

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
// replaced, so a test can put them back.
//
// The setting is process-wide, and pericarp reads it at every Commit, so it
// reaches every unit of work — weos's services and pericarp's own auth
// services alike — without touching any call site. It is installed from
// Module, the composition root every entrypoint that commits events builds:
// serve, the MCP stdio server, the worker commands and every one-shot CLI
// command that writes.
func InstallDispatchDefaults(cfg config.Config, logger entities.Logger) esapp.DispatchDefaults {
	return esapp.SetDispatchDefaults(esapp.DispatchDefaults{
		ErrorHandler: NewDispatchErrorLogger(logger),
		Timeout:      cfg.DispatchTimeout(),
	})
}

// installDispatchDefaults is InstallDispatchDefaults as an fx invoke. Module
// runs it before any invoke that can commit an event.
func installDispatchDefaults(cfg config.Config, logger entities.Logger) {
	InstallDispatchDefaults(cfg, logger)
}
