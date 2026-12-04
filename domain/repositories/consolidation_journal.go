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

package repositories

import "context"

// ConsolidationEpisode is an episode's entry in the consolidation journal:
// its plan while the writes are in flight, then only a completion marker.
type ConsolidationEpisode struct {
	// Plan is the recorded plan, with the writes that landed marked. It is
	// empty once the episode is complete.
	Plan []byte
	// Complete is set when every write in the plan has landed. The marker
	// stays until the subscriber's checkpoint is durably past the episode, so
	// a replay before that skips the episode without asking the model again.
	Complete bool
}

// ConsolidationJournal records, per episode, the fact writes memory
// consolidation planned from one model answer, from just before the first
// write until the subscriber's checkpoint is durably past the episode. The
// consolidation subscriber checkpoints at-least-once and an episode's writes
// commit one at a time, so a failure or a crash between them would otherwise
// leave a partial episode that a replay skips (a fact already derives from
// it). With the plan on record, a replay finishes the remaining writes from
// the plan instead — without a second model call, and without writing any
// fact twice. Once the plan is done its text is dropped and only a completion
// marker stays, so a replay before the checkpoint lands skips the episode
// even when a fact's projection did not land.
//
// It is subscriber bookkeeping, like the checkpoint and parked-event tables,
// not entity state: the facts themselves are written through the resource
// service. When the context carries a subscriber batch transaction, every
// operation joins it, so the journal commits and rolls back with the fact
// writes made in the same transaction.
type ConsolidationJournal interface {
	// Begin records plan for the episode at the given feed position unless
	// the episode is already on record, and returns the entry in effect — the
	// one already there, if any, so two writers of one episode follow one
	// plan, and a writer that lost the race to a completed episode sees it.
	Begin(ctx context.Context, episodeKey, resourceID string, position int64, plan []byte) (ConsolidationEpisode, error)
	// Lookup returns the episode's entry, and false when none is recorded.
	Lookup(ctx context.Context, episodeKey string) (ConsolidationEpisode, bool, error)
	// Advance replaces the episode's recorded plan with plan, which marks the
	// writes that have landed so far. It does nothing when no plan is in
	// flight (none recorded, or the episode is complete).
	Advance(ctx context.Context, episodeKey string, plan []byte) error
	// Complete marks the episode complete and drops its plan. Completing an
	// episode that is not recorded, or already complete, is not an error.
	Complete(ctx context.Context, episodeKey string) error
	// Discard removes the episode's entry, plan or marker, when the episode
	// is dropped because its resource is gone or its account is being erased.
	// Discarding an episode that is not recorded is not an error.
	Discard(ctx context.Context, episodeKey string) error
	// Collect removes the completion markers of episodes at or before
	// position: the subscriber's durable checkpoint, past which no replay
	// reaches them. Plans still in flight are never removed.
	Collect(ctx context.Context, position int64) error
}
