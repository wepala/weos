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
	"testing"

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
