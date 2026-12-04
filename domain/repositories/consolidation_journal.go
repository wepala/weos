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

// ConsolidationJournal records, per episode, the fact writes memory
// consolidation planned from one model answer, from just before the first
// write until the last one lands. The consolidation subscriber checkpoints
// at-least-once and an episode's writes commit one at a time, so a failure or
// a crash between them would otherwise leave a partial episode that a replay
// skips (a fact already derives from it). With the plan on record, a replay
// finishes the remaining writes from the plan instead — without a second model
// call, and without writing any fact twice.
//
// It is subscriber bookkeeping, like the checkpoint and parked-event tables,
// not entity state: a row lives only while an episode's writes are in flight,
// and the facts themselves are written through the resource service.
type ConsolidationJournal interface {
	// Begin records plan for the episode unless one is already recorded, and
	// returns the plan in effect — the one already there, if any, so two
	// writers of one episode follow one plan.
	Begin(ctx context.Context, episodeKey, resourceID string, plan []byte) ([]byte, error)
	// Pending returns the episode's recorded plan, and false when none is.
	Pending(ctx context.Context, episodeKey string) ([]byte, bool, error)
	// Advance replaces the episode's recorded plan with plan, which marks the
	// writes that have landed so far. It does nothing when no plan is recorded.
	Advance(ctx context.Context, episodeKey string, plan []byte) error
	// Finish removes the episode's plan once every write in it has landed.
	Finish(ctx context.Context, episodeKey string) error
}
