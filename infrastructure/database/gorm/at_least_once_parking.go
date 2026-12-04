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
	"fmt"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
	"gorm.io/gorm"
)

// AtLeastOnceParkingLot is the parking lot for an at-least-once subscriber
// group (see AtLeastOnceCheckpointStore). Park and List are pericarp's. Replay
// is not: pericarp's GormParkingLot.Replay runs the handler inside one write
// transaction with the row delete, and on SQLite that transaction holds the
// write gate for the whole handler — for consolidation, a model call of up to
// the extraction time limit, which is exactly what the at-least-once mode
// exists to avoid.
//
// Here Replay runs the handler with no transaction around it (its writes take
// their own short transactions), then deletes the parked row in one short
// statement. A handler that fails leaves the row parked, and whatever it wrote
// before failing stays — the same at-least-once contract as the live path, so
// only a handler that is idempotent on its own may use it. Two concurrent
// replays may both run the handler; only one clears the row, and the other
// reports ErrEventNotParked.
type AtLeastOnceParkingLot struct {
	db    *gorm.DB
	inner subscriptions.ParkingLot
}

var _ subscriptions.ParkingLot = (*AtLeastOnceParkingLot)(nil)

// NewAtLeastOnceParkingLot wraps pericarp's parking lot over the same
// database, replacing only its Replay.
func NewAtLeastOnceParkingLot(db *gorm.DB, inner subscriptions.ParkingLot) (*AtLeastOnceParkingLot, error) {
	if db == nil || inner == nil {
		return nil, fmt.Errorf("at-least-once parking lot: nil database or parking lot")
	}
	return &AtLeastOnceParkingLot{db: db, inner: inner}, nil
}

// Park records a poison event through pericarp's parking lot.
func (p *AtLeastOnceParkingLot) Park(ctx context.Context, parked subscriptions.ParkedEvent) error {
	return p.inner.Park(ctx, parked)
}

// List returns the subscriber's parked events through pericarp's parking lot.
func (p *AtLeastOnceParkingLot) List(ctx context.Context, subscriber string) ([]subscriptions.ParkedEvent, error) {
	return p.inner.List(ctx, subscriber)
}

// Replay re-runs the handler for a parked event outside any transaction and
// clears the row when it succeeds.
func (p *AtLeastOnceParkingLot) Replay(
	ctx context.Context, subscriber, eventID string, event domain.EventEnvelope[any], handler subscriptions.Handler,
) error {
	var n int64
	if err := p.db.WithContext(ctx).Model(&subscriptions.GormParkedEventModel{}).
		Where("subscriber = ? AND event_id = ?", subscriber, eventID).Count(&n).Error; err != nil {
		return fmt.Errorf("failed to look up parked event: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: event %s for subscriber %q", subscriptions.ErrEventNotParked, eventID, subscriber)
	}
	if err := handler(ctx, event); err != nil {
		return fmt.Errorf("handler failed during replay of event %s: %w", eventID, err)
	}
	res := p.db.WithContext(ctx).
		Delete(&subscriptions.GormParkedEventModel{}, "subscriber = ? AND event_id = ?", subscriber, eventID)
	if res.Error != nil {
		return fmt.Errorf("failed to clear parked event %s: %w", eventID, res.Error)
	}
	if res.RowsAffected != 1 {
		return fmt.Errorf("%w: event %s for subscriber %q was cleared by a concurrent replay",
			subscriptions.ErrEventNotParked, eventID, subscriber)
	}
	return nil
}
