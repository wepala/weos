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
// On such a conflict the service reprojects that one aggregate — the events
// after the row's version, through the synchronous projection handlers that
// `worker reproject` uses — reloads it, and retries the write ONCE. A second
// conflict is a real concurrent writer and is returned.
//
// The retry repeats only the load, the staging of events and the commit. The
// Before hooks that run before staging (BeforeUpdate, BeforeDelete) already ran
// and are not run again: they may reach other resources (the projection
// cascade deletes its children in BeforeDelete), and the request asked for
// their effect once. The update's data is the data BeforeUpdate returned on the
// first attempt.

// healWarningMessage is the one warning a heal logs, with the aggregate id, the
// row's version and the store's version, so drift stays visible and countable.
const healWarningMessage = "resource row was behind the event store; reprojected the aggregate and retried"

// healAggregate brings id's read tables up to the event store. It dispatches
// every event after the version the row holds NOW through the service's
// dispatcher, and returns the row's version and the store's version.
//
// The row's version is read again here, not taken from the load: a writer that
// committed and projected between the load and the conflict has already moved
// the row, and its events need no second pass. loadedSeq is the fallback when
// the row cannot be read. A row that is gone has nothing to heal — a deletion
// reached it — and the reload reports that.
//
// The dispatcher is the one the write path commits through. Its handlers are
// the synchronous projections (resource types, resources, triples) and the
// skill registry's dirty flag, which are all replay-idempotent, as the
// reprojection rail already relies on. The dispatch runs under
// context.WithoutCancel so a request that ends mid-heal cannot leave the row
// half healed, which is how it went stale in the first place.
func (s *resourceService) healAggregate(ctx context.Context, id string, loadedSeq int) (int, int, error) {
	rowSeq := loadedSeq
	current, err := s.repo.FindByID(ctx, id)
	switch {
	case errors.Is(err, repositories.ErrNotFound):
		return rowSeq, rowSeq, nil
	case err != nil:
		return rowSeq, rowSeq, fmt.Errorf("read the resource row: %w", err)
	case current.GetSequenceNo() > rowSeq:
		rowSeq = current.GetSequenceNo()
	}

	envs, err := s.eventStore.GetEventsFromVersion(ctx, id, rowSeq+1)
	if err != nil {
		return rowSeq, rowSeq, fmt.Errorf("read events after version %d: %w", rowSeq, err)
	}
	storeSeq := rowSeq
	healCtx := context.WithoutCancel(ctx)
	for i := range envs {
		env := envs[i]
		if env.SequenceNo > storeSeq {
			storeSeq = env.SequenceNo
		}
		typed, handled, convErr := typedForReplay(env)
		if convErr != nil {
			return rowSeq, storeSeq, fmt.Errorf("convert %s at version %d: %w", env.EventType, env.SequenceNo, convErr)
		}
		if !handled {
			continue // no synchronous projection reads this event type
		}
		if err := s.dispatcher.Dispatch(healCtx, typed); err != nil {
			return rowSeq, storeSeq, fmt.Errorf("project %s at version %d: %w", env.EventType, env.SequenceNo, err)
		}
	}
	return rowSeq, storeSeq, nil
}

// healAndReload heals id after the conflict a commit returned and loads the
// resource again. It returns a nil resource and no error when the resource is
// gone. A heal that fails returns the conflict joined with the cause, so the
// caller still sees a concurrency conflict.
func (s *resourceService) healAndReload(
	ctx context.Context, id string, loadedSeq int, conflict error, action string,
) (*entities.Resource, error) {
	rowSeq, storeSeq, err := s.healAggregate(ctx, id, loadedSeq)
	if err != nil {
		return nil, errors.Join(conflict, fmt.Errorf("heal the stale row of %s: %w", id, err))
	}
	if storeSeq > rowSeq {
		s.logger.Warn(ctx, healWarningMessage, "id", id, "rowVersion", rowSeq, "storeVersion", storeSeq)
	}

	fresh, err := s.repo.FindByID(ctx, id)
	if errors.Is(err, repositories.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if fresh.Status() == "archived" {
		return nil, nil
	}
	// The heal can change the owner (Resource.AccountAssigned/AccountAdopted),
	// so access is checked again on what the retry will write.
	if err := s.checkInstanceAccess(ctx, fresh, action); err != nil {
		return nil, err
	}
	return fresh, nil
}

// retryUpdateAfterHeal heals the row and stages and commits the update once
// more. A resource the heal found deleted cannot take the update, so it is
// reported as not found.
func (s *resourceService) retryUpdateAfterHeal(
	ctx context.Context, id string, loadedSeq int, conflict error,
	stage func(*entities.Resource) error,
) (*entities.Resource, error) {
	fresh, err := s.healAndReload(ctx, id, loadedSeq, conflict, "modify")
	if err != nil {
		return nil, err
	}
	if fresh == nil {
		return nil, fmt.Errorf("resource %q: %w", id, repositories.ErrNotFound)
	}
	if err := stage(fresh); err != nil {
		return nil, err
	}
	if err := s.commitResource(ctx, fresh, "resource update"); err != nil {
		return nil, err
	}
	return fresh, nil
}

// retryDeleteAfterHeal heals the row and stages and commits the deletion once
// more. It returns a nil resource and no error when the heal found the
// resource already deleted: the intent is met.
func (s *resourceService) retryDeleteAfterHeal(
	ctx context.Context, id string, loadedSeq int, conflict error,
) (*entities.Resource, error) {
	fresh, err := s.healAndReload(ctx, id, loadedSeq, conflict, "delete")
	if err != nil || fresh == nil {
		return nil, err
	}
	if err := s.stageDelete(ctx, fresh); err != nil {
		return nil, err
	}
	if err := s.commitResource(ctx, fresh, "resource deletion"); err != nil {
		return nil, err
	}
	return fresh, nil
}
