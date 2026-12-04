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

package gorm

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
	"gorm.io/gorm"
)

func newAtLeastOnceParking(t *testing.T) (*AtLeastOnceParkingLot, *gorm.DB) {
	t.Helper()
	db := openGatedTestDB(t)
	inner, err := subscriptions.NewGormParkingLot(db)
	if err != nil {
		t.Fatalf("parking lot: %v", err)
	}
	lot, err := NewAtLeastOnceParkingLot(db, inner)
	if err != nil {
		t.Fatalf("at-least-once parking lot: %v", err)
	}
	return lot, db
}

func parkOne(t *testing.T, lot *AtLeastOnceParkingLot, eventID string) {
	t.Helper()
	if err := lot.Park(context.Background(), subscriptions.ParkedEvent{
		Subscriber: "consolidation", EventID: eventID, EventType: "Resource.Published",
		Position: 7, Error: "consolidation: fact extraction timed out after 2m0s", Attempts: 6, ParkedAt: time.Now(),
	}); err != nil {
		t.Fatalf("park: %v", err)
	}
}

// TestAtLeastOnceParking_ReplayHoldsNoWriter is finding wm-du7fra: the
// replayed handler runs with no transaction around it, so another writer on
// the same SQLite file is not queued behind it, and the row clears on success.
func TestAtLeastOnceParking_ReplayHoldsNoWriter(t *testing.T) {
	lot, db := newAtLeastOnceParking(t)
	parkOne(t, lot, "ev-1")

	handler := func(ctx context.Context, _ domain.EventEnvelope[any]) error {
		if subscriptions.TxFromContext(ctx) != nil {
			return errors.New("the replayed handler runs inside a transaction")
		}
		done := make(chan error, 1)
		go func() {
			done <- db.Transaction(func(tx *gorm.DB) error {
				return tx.Create(&gateTestRow{Name: "written during the replay"}).Error
			})
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(3 * time.Second):
			return errors.New("a write queued behind the replayed handler; the replay holds the writer")
		}
	}
	if err := lot.Replay(context.Background(), "consolidation", "ev-1",
		domain.EventEnvelope[any]{ID: "ev-1"}, handler); err != nil {
		t.Fatalf("replay: %v", err)
	}
	parked, err := lot.List(context.Background(), "consolidation")
	if err != nil || len(parked) != 0 {
		t.Fatalf("after a successful replay parked = %v, %v; want none", parked, err)
	}
}

func TestAtLeastOnceParking_FailedReplayStaysParked(t *testing.T) {
	lot, _ := newAtLeastOnceParking(t)
	parkOne(t, lot, "ev-2")
	err := lot.Replay(context.Background(), "consolidation", "ev-2", domain.EventEnvelope[any]{ID: "ev-2"},
		func(context.Context, domain.EventEnvelope[any]) error { return errors.New("model still down") })
	if err == nil {
		t.Fatal("a failed handler reported success")
	}
	parked, err := lot.List(context.Background(), "consolidation")
	if err != nil || len(parked) != 1 {
		t.Fatalf("after a failed replay parked = %v, %v; want the event still parked", parked, err)
	}
}

func TestAtLeastOnceParking_ReplayOfAnUnparkedEvent(t *testing.T) {
	lot, _ := newAtLeastOnceParking(t)
	called := false
	err := lot.Replay(context.Background(), "consolidation", "ev-none", domain.EventEnvelope[any]{},
		func(context.Context, domain.EventEnvelope[any]) error { called = true; return nil })
	if !errors.Is(err, subscriptions.ErrEventNotParked) || called {
		t.Fatalf("err = %v, handler called = %v; want ErrEventNotParked and no call", err, called)
	}
}
