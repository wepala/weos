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
	"errors"
	"fmt"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
)

// This file heals a stale resource row (wm-9sep4a).
//
// Update and Delete load a resource from its row in `resources` and append
// after the row's sequence number. When a commit reached the event store but
// its projection write was lost (pericarp's unit of work dispatches with the
// request context and drops dispatch errors), the row stays at version N while
// the store is at M > N, and every later Update or Delete of that resource
// fails with a concurrency conflict — forever, because nothing re-projects it.
//
// On such a conflict — one raised by the write's OWN commit, never one a
// Before hook returns from a child write (writeAttempt.committing) — the
// service reprojects that one aggregate: the events after the row's version,
// through the synchronous projection handlers that `worker reproject` uses.
//
// Update is never restarted (healForRetry). Its payload may have been built by
// the caller from the stale row — mealplanning's pantry depletion computes the
// new quantity from the quantity it read — and committing that payload over the
// healed row would silently undo what the heal applied. So Update heals and
// returns the conflict, saying the row was repaired; errors.Is(err,
// domain.ErrConcurrencyConflict) still holds. The caller's retry loads the
// healed row, rebuilds its payload from it and commits. When the heal applied a
// deletion another request recorded, Update returns a not-found error that says
// so instead, because a retry cannot succeed (wm-nlc4dp).
//
// Delete carries no caller-built payload, so it may restart once
// (healForRestart). What happens depends on what the heal did:
//
//   - It replayed one or more events: the row was stale. The delete is
//     restarted ONCE from the load — FindByID, the access check, BeforeDelete,
//     staging and the commit — so every hook and guard decides on the healed
//     state. BeforeDelete therefore runs twice on a healed delete and must
//     tolerate it. A restart whose load finds the resource gone means the heal
//     applied another request's deletion: Delete returns nil, the intent met.
//   - It replayed an event appended after the attempt began: a concurrent
//     writer whose projection had not run yet. The heal has projected it,
//     but the conflict is returned and the delete is not restarted, so the
//     other writer's change stands. The attempt tells drift from this by the
//     store version it read right before the load (writeAttempt.storeSeq).
//   - It replayed nothing: the row was already current, so the conflict came
//     from a real concurrent writer. The conflict is returned, as it was
//     before the heal existed, and the other writer's change stands
//     (wm-0xw9lx).
//   - It failed: the conflict is returned, joined with the cause, and the
//     delete is not restarted.
//
// The restart never heals, so a second conflict is returned and there is no
// third attempt.
//
// Inside a WriteBatch chunk (resource_batch.go) neither write heals in line. A
// heal made there would write through the chunk's transaction, and the
// conflict fails the chunk, so the heal would be rolled back with it and every
// retry would meet the same stale row. Update and Delete return the conflict
// and the chunk records the resource (writeBatch.conflicted). Once the chunk's
// transaction has ended, the chunk heals each recorded resource outside it
// (healChunkConflicts), and the *BatchError lists the ones whose row was behind
// the store and is now repaired (BatchError.Repaired). So in a batch a Delete
// of a stale row does not restart by itself: like an Update, it succeeds on the
// caller's retry of the batch. When the repair applied a deletion another
// request recorded, the error also wraps repositories.ErrNotFound for that
// resource — for an Update and for a Delete alike, since nothing restarts.

// healWarningMessage is the one warning a heal logs, with the aggregate id, the
// row's version, the store's version and what the write did next ("then"), so
// drift stays visible and countable.
const healWarningMessage = "resource row was behind the event store; reprojected the aggregate"

// healResult is what healAggregate found and did.
type healResult struct {
	// rowSeq is the version the row held when the heal read it, or the
	// loaded version when the row was gone.
	rowSeq int
	// storeSeq is the highest version among the events the heal read.
	storeSeq int
	// dispatched counts the events handed to the projection handlers.
	dispatched int
	// rowGone reports that the row was already deleted when the heal read it.
	rowGone bool
	// deleted reports that an event the heal read deleted the resource.
	deleted bool
}

// healAggregate brings id's read tables up to the event store. It dispatches
// every event after the version the row holds NOW through the service's
// dispatcher.
//
// The row's version is read again here, not taken from the load: a writer that
// committed and projected between the load and the conflict has already moved
// the row, and its events need no second pass — the heal then dispatches
// nothing, which is how the caller tells a real concurrent writer from drift.
//
// A row that is gone was reached by a deletion. The heal still replays the
// events after loadedSeq, so a lost deletion's Triple.Deleted events leave no
// triple behind (wm-iieo9z). It skips Resource.Published there: that handler
// projects onto the row, and with the row gone it would fail on an update's
// transaction or bring the row back on a create's.
//
// The dispatcher is the one the write path commits through. Its handlers are
// the synchronous projections (resource types, resources, triples) and the
// skill registry's dirty flag, which are all replay-idempotent, as the
// reprojection rail already relies on. Every read and dispatch here runs under
// context.WithoutCancel (wm-8okxh0): a request that ends mid-heal must neither
// leave the row half healed — which is how it went stale in the first place —
// nor report a heal that landed as a failure.
func (s *resourceService) healAggregate(ctx context.Context, id string, loadedSeq int) (healResult, error) {
	healCtx := context.WithoutCancel(ctx)
	res := healResult{rowSeq: loadedSeq}
	current, err := s.repo.FindByID(healCtx, id)
	switch {
	case errors.Is(err, repositories.ErrNotFound):
		res.rowGone = true
	case err != nil:
		res.storeSeq = res.rowSeq
		return res, fmt.Errorf("read the resource row: %w", err)
	case current.GetSequenceNo() > res.rowSeq:
		res.rowSeq = current.GetSequenceNo()
	}
	res.storeSeq = res.rowSeq

	envs, err := s.eventStore.GetEventsFromVersion(healCtx, id, res.rowSeq+1)
	if err != nil {
		return res, fmt.Errorf("read events after version %d: %w", res.rowSeq, err)
	}
	for i := range envs {
		env := envs[i]
		if env.SequenceNo > res.storeSeq {
			res.storeSeq = env.SequenceNo
		}
		if env.EventType == (entities.ResourceDeleted{}).EventType() {
			res.deleted = true
		}
		if res.rowGone && env.EventType == "Resource.Published" {
			continue // projects onto the row, which a deletion removed
		}
		typed, handled, convErr := typedForReplay(env)
		if convErr != nil {
			return res, fmt.Errorf("convert %s at version %d: %w", env.EventType, env.SequenceNo, convErr)
		}
		if !handled {
			continue // no synchronous projection reads this event type
		}
		if err := s.dispatcher.Dispatch(healCtx, typed); err != nil {
			return res, fmt.Errorf("project %s at version %d: %w", env.EventType, env.SequenceNo, err)
		}
		res.dispatched++
	}
	return res, nil
}

// healForRetry heals id after the conflict an Update's own commit returned,
// and returns the error the Update ends with; the Update is never restarted
// (see the top of this file). It returns:
//
//   - the conflict joined with the cause, when the heal failed;
//   - the conflict unchanged, when the heal replayed nothing (a real
//     concurrent writer, already projected);
//   - a not-found error saying another request deleted the resource, when the
//     heal applied a deletion, since a retry cannot succeed;
//   - otherwise the conflict wrapped with a message that the row was repaired
//     and the write can be retried.
//
// In every case but the deletion, errors.Is(err, domain.ErrConcurrencyConflict)
// holds, so callers and the HTTP layer treat it as the conflict it is.
func (s *resourceService) healForRetry(ctx context.Context, id string, attempt writeAttempt, conflict error) error {
	res, err := s.healAggregate(ctx, id, attempt.loadedSeq)
	if err != nil {
		return errors.Join(conflict, fmt.Errorf("heal the stale row of %s: %w", id, err))
	}
	if res.dispatched == 0 {
		return conflict
	}
	s.logger.Warn(ctx, healWarningMessage, "id", id, "rowVersion", res.rowSeq, "storeVersion", res.storeSeq,
		"then", "returned the update's conflict for the caller to retry")
	if res.deleted {
		return deletedByAnotherRequest(id, repositories.ErrNotFound)
	}
	return fmt.Errorf("resource %q: its read row was behind the event store and has been repaired; "+
		"retry the write: %w", id, conflict)
}

// healForRestart heals id after the conflict a Delete's own commit returned,
// and answers whether the delete may be restarted. It returns nil only when the heal
// dispatched events AND every event it read was in the store before the
// attempt began (attempt.storeSeq), so the restart sees drift the first
// attempt missed and nothing a racing writer appended. It returns the conflict
// itself when the heal dispatched nothing or read an event appended during the
// attempt (a real concurrent writer, projected or not), and the conflict
// joined with the cause when the heal failed — in every case
// errors.Is(err, domain.ErrConcurrencyConflict) holds.
func (s *resourceService) healForRestart(ctx context.Context, id string, attempt writeAttempt, conflict error) error {
	res, err := s.healAggregate(ctx, id, attempt.loadedSeq)
	if err != nil {
		return errors.Join(conflict, fmt.Errorf("heal the stale row of %s: %w", id, err))
	}
	if res.dispatched == 0 {
		return conflict
	}
	if attempt.storeSeq < 0 || res.storeSeq > attempt.storeSeq {
		// Some of what the heal projected was appended after this attempt
		// began: a concurrent writer whose projection had not run yet, not
		// drift. Its change stands and the conflict is returned; the heal
		// only brought the row up to it (wm-9sep4a review).
		return conflict
	}
	// Logged before the restart, so a heal that landed is counted even when
	// the request ends before the restart does.
	s.logger.Warn(ctx, healWarningMessage, "id", id, "rowVersion", res.rowSeq, "storeVersion", res.storeSeq,
		"then", "restarted the delete")
	return nil
}

// deletedByAnotherRequest is the error an Update returns when its heal applied
// a deletion: the resource the caller loaded was deleted by a request whose
// projection had been lost. It is still a not-found error.
func deletedByAnotherRequest(id string, notFound error) error {
	return fmt.Errorf("resource %q was deleted by another request: %w", id, notFound)
}

// healChunkConflicts heals the resources whose write conflicted on its own
// commit inside the chunk b, after the chunk's transaction has ended. ctx is
// the context WriteBatch was called with: it carries no transaction, so the
// repair commits on its own and stays whatever became of the chunk.
//
// It returns the resources whose row was behind the event store and is now
// repaired, and an error joining what else the caller must know: a heal that
// failed, and a repair that applied a deletion another request recorded. A
// resource whose row was already current — a real concurrent writer, or a
// second write to one resource inside the chunk — is neither.
func (s *resourceService) healChunkConflicts(ctx context.Context, b *writeBatch) ([]string, error) {
	var repaired []string
	var errs []error
	seen := make(map[string]bool, len(b.conflicts))
	for _, c := range b.conflicts {
		if seen[c.id] {
			continue
		}
		seen[c.id] = true
		res, err := s.healAggregate(ctx, c.id, c.loadedSeq)
		if err != nil {
			errs = append(errs, fmt.Errorf("heal the stale row of %s after the chunk ended: %w", c.id, err))
			continue
		}
		if res.dispatched == 0 {
			continue
		}
		s.logger.Warn(ctx, healWarningMessage, "id", c.id, "rowVersion", res.rowSeq, "storeVersion", res.storeSeq,
			"then", "reported the repair in the batch's error for the caller to retry")
		repaired = append(repaired, c.id)
		if res.deleted {
			errs = append(errs, deletedByAnotherRequest(c.id, repositories.ErrNotFound))
		}
	}
	return repaired, errors.Join(errs...)
}
