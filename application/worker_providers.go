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
	"fmt"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	weosgorm "github.com/wepala/weos/v3/infrastructure/database/gorm"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
	"go.uber.org/fx"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// subscriberGroupTag is the Fx value-group name through which providers
// contribute SubscriberGroup definitions. The Manager collects the whole group.
const subscriberGroupTag = `group:"subscriber_groups"`

// WorkerModule provides the background subscriber runtime: the checkpoint and
// parking stores, the in-process wake notifier, the Manager, and the lifecycle
// hook that runs/drains the workers (gated by WorkerConfig.RunInProcess).
//
// It is part of the application Module so every entry point (serve, CLI, tests)
// can construct the Manager — but only processes that set RunInProcess actually
// start background processing.
func WorkerModule() fx.Option {
	return fx.Options(
		fx.Provide(ProvideInProcessNotifier),
		fx.Provide(ProvideCheckpointStore),
		fx.Provide(ProvideAtLeastOnceCheckpointStore),
		fx.Provide(ProvideEnsureCheckpoint),
		fx.Provide(ProvideCheckpointPositions),
		fx.Provide(ProvideRunningGroups),
		fx.Provide(ProvideParkingLot),
		fx.Provide(ProvideAtLeastOnceParkingLot),
		fx.Provide(ProvideWorkerManager),
		fx.Invoke(runWorkerManager),
	)
}

// ProvideInProcessNotifier supplies the singleton in-process commit notifier.
// On SQLite it is wired to the event store (see DecorateNotifyingEventStore) so
// background subscribers wake on commit; on Postgres it is unused (the database
// NOTIFYs on commit itself) but harmless to provide.
func ProvideInProcessNotifier() *subscriptions.InProcessNotifier {
	return subscriptions.NewInProcessNotifier()
}

// ProvideCheckpointStore supplies the GORM checkpoint store, auto-migrating the
// subscriber_checkpoints table.
func ProvideCheckpointStore(db *gorm.DB) (subscriptions.CheckpointStore, error) {
	store, err := subscriptions.NewGormCheckpointStore(db)
	if err != nil {
		return nil, fmt.Errorf("failed to create checkpoint store: %w", err)
	}
	return store, nil
}

// ProvideAtLeastOnceCheckpointStore supplies the checkpoint store for
// CheckpointAtLeastOnce groups: no transaction around the handlers, one short
// write to advance. It shares the subscriber_checkpoints table with the GORM
// checkpoint store. On Postgres no group uses it (see CheckpointAtLeastOnce),
// and it is still built so the Manager's wiring is the same on both backends.
func ProvideAtLeastOnceCheckpointStore(db *gorm.DB) (*weosgorm.AtLeastOnceCheckpointStore, error) {
	store, err := weosgorm.NewAtLeastOnceCheckpointStore(db)
	if err != nil {
		return nil, fmt.Errorf("failed to create at-least-once checkpoint store: %w", err)
	}
	return store, nil
}

// ProvideEnsureCheckpoint supplies the create-if-missing checkpoint primitive
// behind SubscriberGroup.StartAtHead. It writes the same subscriber_checkpoints
// table the GORM checkpoint store owns (pericarp exports the model), with an
// insert that does nothing when the row exists — so it can never move a
// checkpoint, only seed a brand-new one.
func ProvideEnsureCheckpoint(db *gorm.DB) EnsureCheckpointFunc {
	return func(ctx context.Context, subscriber string, position int64) error {
		err := db.WithContext(ctx).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "subscriber"}},
			DoNothing: true,
		}).Create(&subscriptions.GormCheckpointModel{
			Subscriber: subscriber,
			Position:   position,
			UpdatedAt:  time.Now(),
		}).Error
		if err != nil {
			return fmt.Errorf("ensure checkpoint for %q at %d: %w", subscriber, position, err)
		}
		return nil
	}
}

// ProvideCheckpointPositions reads every subscriber checkpoint row, for the
// erasure drain. It reads the table rather than asking the Manager, because
// a group another process runs — a separate worker on Postgres, an overlay's
// subscriber — still projects the feed, and its checkpoint is the only sign
// of it here. The row's updated_at comes along: it is how the drain tells a
// row somebody is advancing from one nobody is.
func ProvideCheckpointPositions(db *gorm.DB) CheckpointPositionsFunc {
	return func(ctx context.Context) ([]SubscriberCheckpoint, error) {
		var rows []subscriptions.GormCheckpointModel
		if err := db.WithContext(ctx).Find(&rows).Error; err != nil {
			return nil, fmt.Errorf("read subscriber checkpoints: %w", err)
		}
		out := make([]SubscriberCheckpoint, 0, len(rows))
		for _, row := range rows {
			out = append(out, SubscriberCheckpoint{Name: row.Subscriber, Position: row.Position, UpdatedAt: row.UpdatedAt})
		}
		return out, nil
	}
}

// ProvideRunningGroups names, for the erasure drain, the groups this process
// actually runs: the Manager's registered groups when RunInProcess is set,
// and none otherwise — the Manager is constructed in every process so the
// CLI can inspect checkpoints, but only the serve command starts it.
func ProvideRunningGroups(m *Manager, cfg config.Config) RunningGroupsFunc {
	return func() []string {
		if !cfg.Worker.RunInProcess {
			return nil
		}
		return m.Names()
	}
}

// ProvideParkingLot supplies the GORM parking lot, auto-migrating the
// parked_events table. Poison events that exhaust their retries land here so
// the events behind them keep flowing; operators list and replay them via the
// worker CLI.
func ProvideParkingLot(db *gorm.DB) (subscriptions.ParkingLot, error) {
	lot, err := subscriptions.NewGormParkingLot(db)
	if err != nil {
		return nil, fmt.Errorf("failed to create parking lot: %w", err)
	}
	return lot, nil
}

// ProvideAtLeastOnceParkingLot supplies the parking lot for
// CheckpointAtLeastOnce groups: pericarp's, except that Replay runs the
// handler outside a write transaction.
func ProvideAtLeastOnceParkingLot(
	db *gorm.DB, lot subscriptions.ParkingLot,
) (*weosgorm.AtLeastOnceParkingLot, error) {
	p, err := weosgorm.NewAtLeastOnceParkingLot(db, lot)
	if err != nil {
		return nil, fmt.Errorf("failed to create at-least-once parking lot: %w", err)
	}
	return p, nil
}

// workerManagerParams collects the Manager's dependencies, including every
// SubscriberGroup contributed via the value group.
type workerManagerParams struct {
	fx.In
	EventStore  domain.EventStore
	Checkpoints subscriptions.CheckpointStore
	AtLeastOnce *weosgorm.AtLeastOnceCheckpointStore
	// AtLeastOnceParking is optional so a graph without it keeps pericarp's
	// replay rather than failing to build the Manager.
	AtLeastOnceParking *weosgorm.AtLeastOnceParkingLot `optional:"true"`
	Ensure             EnsureCheckpointFunc
	Parking            subscriptions.ParkingLot
	Notifier           *subscriptions.InProcessNotifier
	Config             config.Config
	Logger             entities.Logger
	Groups             []SubscriberGroup `group:"subscriber_groups"`
}

// ProvideWorkerManager constructs the subscriber Manager from the registered
// groups. It does not start processing — runWorkerManager wires that into the
// Fx lifecycle.
func ProvideWorkerManager(p workerManagerParams) (*Manager, error) {
	var rebuild []string
	// OXIGRAPH_REBUILD is now a checkpoint reset: the serving process resets the
	// oxigraph checkpoint at startup so its catch-up replays history into a
	// freshly-cleared graph — the same replay mechanism as recovery and the CLI.
	// Gate on the group actually being registered (not just config.Active()): a
	// per-account store that degraded to nop leaves Oxigraph.Active() true but
	// contributes no "oxigraph" group, and scheduling a rebuild for an
	// unregistered subscriber logs a misleading "unknown subscriber" error.
	// On a cell the group is "oxigraph@<cell>" (OxigraphGroupName).
	graphGroup := OxigraphGroupName(p.Config.CellID)
	if p.Config.Oxigraph.Active() && p.Config.Oxigraph.Rebuild && hasSubscriberGroup(p.Groups, graphGroup) {
		rebuild = append(rebuild, graphGroup)
	}
	return NewManager(ManagerParams{
		EventStore:  p.EventStore,
		Checkpoints: p.Checkpoints,
		// A nil pointer must stay a nil interface, or checkpointsFor would
		// pick a store it cannot call.
		AtLeastOnceCheckpoints: atLeastOnceStore(p.AtLeastOnce),
		AtLeastOnceParking:     atLeastOnceParking(p.AtLeastOnceParking),
		Parking:                p.Parking,
		Notifier:               p.Notifier,
		Config:                 p.Config,
		Logger:                 p.Logger,
		Groups:                 p.Groups,
		RebuildOnStart:         rebuild,
		EnsureCheckpoint:       p.Ensure,
	})
}

// atLeastOnceStore converts the concrete store to the interface, keeping nil
// as a nil interface rather than a typed nil.
func atLeastOnceStore(s *weosgorm.AtLeastOnceCheckpointStore) subscriptions.CheckpointStore {
	if s == nil {
		return nil
	}
	return s
}

// atLeastOnceParking converts the concrete lot to the interface, keeping nil
// as a nil interface rather than a typed nil.
func atLeastOnceParking(p *weosgorm.AtLeastOnceParkingLot) subscriptions.ParkingLot {
	if p == nil {
		return nil
	}
	return p
}

// hasSubscriberGroup reports whether a group with the given name was registered,
// so rebuild-on-start only schedules subscribers that actually exist.
func hasSubscriberGroup(groups []SubscriberGroup, name string) bool {
	for _, g := range groups {
		if g.Name == name {
			return true
		}
	}
	return false
}

// AsSubscriberGroup tags a SubscriberGroup constructor so its result joins the
// "subscriber_groups" value group the Manager collects. Use it to register a
// peripheral handler group:
//
//	fx.Provide(application.AsSubscriberGroup(provideOxigraphGroup))
func AsSubscriberGroup(constructor any) any {
	return fx.Annotate(constructor, fx.ResultTags(subscriberGroupTag))
}

// AsSubscriberGroups tags a constructor returning []SubscriberGroup so its
// elements are flattened into the "subscriber_groups" value group. Use it for
// providers that contribute zero or more groups depending on configuration
// (e.g. an Oxigraph group only when the store is active).
func AsSubscriberGroups(constructor any) any {
	return fx.Annotate(constructor, fx.ResultTags(`group:"subscriber_groups,flatten"`))
}

// runWorkerManager wires the Manager into the Fx lifecycle. Background
// processing only starts when WorkerConfig.RunInProcess is set (the serve
// command enables it); otherwise the Manager is still constructed — so CLI
// commands can inspect and reset checkpoints — but no workers run.
func runWorkerManager(lc fx.Lifecycle, m *Manager, cfg config.Config, logger entities.Logger) {
	if !cfg.Worker.RunInProcess {
		logger.Debug(context.Background(),
			"worker: RunInProcess is false, background subscribers will not start in this process")
		return
	}
	lc.Append(fx.Hook{
		OnStart: m.Start,
		OnStop:  m.Stop,
	})
}

// DecorateNotifyingEventStore wraps the event store so each successful Append
// wakes background subscribers immediately, on SQLite / single-process
// deployments. On Postgres the store NOTIFYs on commit itself, so the store is
// returned unwrapped and PostgresListener handles cross-process wake-ups.
func DecorateNotifyingEventStore(
	primary domain.EventStore,
	notifier *subscriptions.InProcessNotifier,
	cfg config.Config,
) domain.EventStore {
	if cfg.IsPostgres() {
		return primary
	}
	return subscriptions.NewNotifyingEventStore(primary, notifier.Notify)
}
