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
	"testing"
	"time"

	weosgorm "github.com/wepala/weos/v3/infrastructure/database/gorm"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
)

func noopHandler(context.Context, domain.EventEnvelope[any]) error { return nil }

// TestManager_CheckpointStorePerGroup pins the per-group choice: only a
// CheckpointAtLeastOnce group on SQLite runs on the at-least-once store;
// every other group, and every group on Postgres, keeps the batch store.
func TestManager_CheckpointStorePerGroup(t *testing.T) {
	t.Parallel()

	inBatch := subscriptions.NewMemoryCheckpointStore()
	atLeastOnce := subscriptions.NewMemoryCheckpointStore()
	groups := []SubscriberGroup{
		{Name: "display-values", Handler: noopHandler},
		{Name: "consolidation", Handler: noopHandler, Checkpoint: CheckpointAtLeastOnce},
	}

	cases := []struct {
		name        string
		dsn         string
		atLeastOnce subscriptions.CheckpointStore
		group       int
		want        subscriptions.CheckpointStore
	}{
		{"default group on sqlite", "weos.db", atLeastOnce, 0, inBatch},
		{"at-least-once group on sqlite", "weos.db", atLeastOnce, 1, atLeastOnce},
		{"at-least-once group on postgres", "postgres://u:p@localhost/weos", atLeastOnce, 1, inBatch},
		{"at-least-once group, no store wired", "weos.db", nil, 1, inBatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := sqliteWorkerConfig()
			cfg.DatabaseDSN = tc.dsn
			logger := &capturingLogger{}
			m, err := NewManager(ManagerParams{
				Checkpoints:            inBatch,
				AtLeastOnceCheckpoints: tc.atLeastOnce,
				Config:                 cfg,
				Logger:                 logger,
				Groups:                 groups,
			})
			if err != nil {
				t.Fatalf("new manager: %v", err)
			}
			if got := m.checkpointsFor(groups[tc.group]); got != tc.want {
				t.Fatalf("group %q got the wrong checkpoint store", groups[tc.group].Name)
			}
			if tc.atLeastOnce == nil && !logger.hasLevel("warn",
				"worker: no at-least-once checkpoint store wired; group keeps the batch transaction, "+
					"so its handlers hold the SQLite writer while they run") {
				t.Error("falling back from an unwired at-least-once store must warn")
			}
		})
	}
}

// TestManager_AtLeastOnceGroupReplaysParkedOutsideATransaction is finding
// wm-du7fra: `worker parked replay` for an at-least-once group on SQLite runs
// the handler with no transaction attached, while an in-batch group keeps
// pericarp's transactional replay.
func TestManager_AtLeastOnceGroupReplaysParkedOutsideATransaction(t *testing.T) {
	env := newWorkerTestEnv(t)
	env.appendEvents(t, 0, 2)
	atLeastOnce, err := weosgorm.NewAtLeastOnceCheckpointStore(env.db)
	if err != nil {
		t.Fatal(err)
	}
	parking, err := weosgorm.NewAtLeastOnceParkingLot(env.db, env.parking)
	if err != nil {
		t.Fatal(err)
	}
	inTx := map[string]bool{}
	var mu sync.Mutex
	record := func(group string) subscriptions.Handler {
		return func(ctx context.Context, _ domain.EventEnvelope[any]) error {
			mu.Lock()
			inTx[group] = subscriptions.TxFromContext(ctx) != nil
			mu.Unlock()
			return nil
		}
	}
	m, err := NewManager(ManagerParams{
		EventStore:             env.eventStore,
		Checkpoints:            env.checkpoints,
		AtLeastOnceCheckpoints: atLeastOnce,
		AtLeastOnceParking:     parking,
		Parking:                env.parking,
		Config:                 sqliteWorkerConfig(),
		Groups: []SubscriberGroup{
			{Name: "consolidation", Handler: record("consolidation"), Checkpoint: CheckpointAtLeastOnce},
			{Name: "display-values", Handler: record("display-values")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, group := range []string{"consolidation", "display-values"} {
		if err := env.parking.Park(ctx, subscriptions.ParkedEvent{
			Subscriber: group, EventID: "evt-0001", EventType: "Test.Happened", Position: 1,
			Error: "boom", Attempts: 1, ParkedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := m.ReplayParked(ctx, group, "evt-0001"); err != nil {
			t.Fatalf("replay %s: %v", group, err)
		}
	}
	if inTx["consolidation"] {
		t.Error("the at-least-once group's replay ran inside a transaction")
	}
	if !inTx["display-values"] {
		t.Error("the in-batch group's replay lost pericarp's transaction")
	}
}

// TestManager_ReportsParkedEventsAtStart is finding wm-9cxh32: a start names
// each launched group's parked events — through the group's own report when it
// has one, and with a generic warning otherwise.
func TestManager_ReportsParkedEventsAtStart(t *testing.T) {
	env := newWorkerTestEnv(t)
	ctx := context.Background()
	for _, p := range []subscriptions.ParkedEvent{
		{Subscriber: "consolidation", EventID: "e1", Error: ErrFactExtractionTimeout.Error() + " after 2m0s"},
		{Subscriber: "consolidation", EventID: "e2", Error: "quota exceeded"},
		{Subscriber: "display-values", EventID: "e3", Error: "boom"},
	} {
		p.ParkedAt, p.Attempts = time.Now(), 1
		if err := env.parking.Park(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	logger := &capturingLogger{}
	m, err := NewManager(ManagerParams{
		EventStore:  env.eventStore,
		Checkpoints: env.checkpoints,
		Parking:     env.parking,
		Notifier:    subscriptions.NewInProcessNotifier(),
		Config:      sqliteWorkerConfig(),
		Logger:      logger,
		Groups: []SubscriberGroup{
			{Name: "consolidation", Handler: noopHandler, ReportParked: reportParkedEpisodes(logger)},
			{Name: "display-values", Handler: noopHandler},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	// Stop only once both subscribers' first checkpoint write has landed:
	// pericarp does not wait for it when Stop cancels the Acquire.
	env.waitCheckpointRows(t, "consolidation", "display-values")
	stopManager(t, m)

	if v, ok := logger.field(parkedEpisodesMessage, "parked"); !ok || v != 2 {
		t.Errorf("consolidation parked count = %v (logged %v); want 2", v, ok)
	}
	if v, _ := logger.field(parkedEpisodesMessage, "extraction_timed_out"); v != 1 {
		t.Errorf("timed-out count = %v; want 1", v)
	}
	if v, ok := logger.field("worker: parked events await replay; list them with `weos worker parked list`",
		"count"); !ok || v != 1 {
		t.Errorf("generic parked warning count = %v (logged %v); want 1", v, ok)
	}
}
