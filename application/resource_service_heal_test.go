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
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	authrepos "github.com/akeemphilbert/pericarp/pkg/auth/domain/repositories"
	esapp "github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"go.uber.org/fx"
)

// These tests cover wm-9sep4a: a resource row whose projection update was lost
// sits behind the event store, so every later Update or Delete loaded the stale
// version from the row and failed forever with a concurrency conflict. The
// service now reprojects that one aggregate. A Delete whose heal replayed
// drift is restarted once from the load; an Update is never restarted — it
// returns the conflict, and the caller's retry builds on the healed row.
//
// The environment is the REAL synchronous projection stack (the narrow
// ReprojectModule assembly) on a file-backed SQLite database, so the heal runs
// through the same handlers, repositories and event store the server uses.

const healResourceID = "urn:note:abc"

type healTestEnv struct {
	store      domain.EventStore
	dispatcher *domain.EventDispatcher
	repo       repositories.ResourceRepository
	typeRepo   repositories.ResourceTypeRepository
	tripleRepo repositories.TripleRepository
	logger     entities.Logger
}

func newHealTestEnv(t *testing.T) *healTestEnv {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "heal_test.db") +
		"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_txlock=immediate"

	var rt ReprojectRuntime
	env := &healTestEnv{}
	app := fx.New(
		fx.NopLogger,
		ReprojectModule(config.Config{DatabaseDSN: dsn}),
		fx.Populate(&rt),
		fx.Populate(&env.repo, &env.typeRepo, &env.tripleRepo),
	)
	startCtx, cancel := context.WithTimeout(context.Background(), fx.DefaultTimeout)
	defer cancel()
	if err := app.Start(startCtx); err != nil {
		t.Fatalf("start projection runtime: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), fx.DefaultTimeout)
		defer stopCancel()
		// A stop failure cannot change what the test proved, so it is logged
		// rather than failed on (Article XI: surface it, do not swallow it).
		if err := app.Stop(stopCtx); err != nil {
			t.Logf("stop projection runtime: %v", err)
		}
	})
	env.store, env.dispatcher, env.logger = rt.EventStore, rt.Dispatcher, rt.Logger

	// One resource type ("note") and one resource (urn:note:abc at version 3),
	// projected through the synchronous handlers.
	seed := &reprojectTestEnv{rt: rt}
	seed.seedImportedHistory(t)
	if _, err := Reproject(context.Background(), rt, ReprojectOptions{}); err != nil {
		t.Fatalf("project the seeded history: %v", err)
	}
	return env
}

// service returns a resource service over the environment. A nil dispatcher
// means a fresh dispatcher with no handlers: its commits reach the event store
// and never the read tables, which is exactly a write whose projection was lost.
func (e *healTestEnv) service(store domain.EventStore, dispatcher *domain.EventDispatcher,
	logger entities.Logger) *resourceService {
	if dispatcher == nil {
		dispatcher = domain.NewEventDispatcher()
	}
	if logger == nil {
		logger = e.logger
	}
	return &resourceService{
		repo:       e.repo,
		typeRepo:   e.typeRepo,
		tripleRepo: e.tripleRepo,
		eventStore: store,
		dispatcher: dispatcher,
		logger:     logger,
	}
}

func (e *healTestEnv) rowVersion(t *testing.T) int {
	t.Helper()
	r, err := e.repo.FindByID(context.Background(), healResourceID)
	if err != nil {
		t.Fatalf("read the resource row: %v", err)
	}
	return r.GetSequenceNo()
}

func (e *healTestEnv) storeVersion(t *testing.T) int {
	t.Helper()
	v, err := e.store.GetCurrentVersion(context.Background(), healResourceID)
	if err != nil {
		t.Fatalf("read the store version: %v", err)
	}
	return v
}

// makeRowStale commits one Update whose projection is lost, so the row stays at
// its version while the store moves ahead.
func (e *healTestEnv) makeRowStale(t *testing.T, title string) {
	t.Helper()
	lost := e.service(e.store, nil, nil)
	if _, err := lost.Update(context.Background(), UpdateResourceCommand{
		ID: healResourceID, Data: json.RawMessage(fmt.Sprintf(`{"title":%q}`, title)),
	}); err != nil {
		t.Fatalf("commit the update whose projection is lost: %v", err)
	}
	if row, store := e.rowVersion(t), e.storeVersion(t); row >= store {
		t.Fatalf("setup: the row is not stale (row %d, store %d)", row, store)
	}
}

// warnLogger records Warn calls. The dispatcher runs handlers on their own
// goroutines, so it locks.
type warnLogger struct {
	noopLogger
	mu    sync.Mutex
	warns []warnRecord
}

type warnRecord struct {
	msg    string
	fields []any
}

func (l *warnLogger) Warn(_ context.Context, msg string, fields ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warns = append(l.warns, warnRecord{msg: msg, fields: fields})
}

func (l *warnLogger) healWarnings() []warnRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []warnRecord
	for _, w := range l.warns {
		if w.msg == healWarningMessage {
			out = append(out, w)
		}
	}
	return out
}

// rowTitle reads the title of the resource node in a stored JSON-LD document,
// which holds its nodes under @graph.
func rowTitle(t *testing.T, data json.RawMessage) string {
	t.Helper()
	var doc struct {
		Graph []map[string]any `json:"@graph"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("decode the row data: %v", err)
	}
	for _, node := range doc.Graph {
		if node["@id"] == healResourceID {
			title, _ := node["title"].(string)
			return title
		}
	}
	return ""
}

func fieldValue(fields []any, key string) any {
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i] == key {
			return fields[i+1]
		}
	}
	return nil
}

// An Update that hits a stale row heals it and returns the conflict, saying the
// row was repaired; it is not restarted, because the caller's payload was built
// from the stale row (wm-9sep4a review). The caller's retry then succeeds.
func TestResourceService_UpdateHealsAStaleRow(t *testing.T) {
	env := newHealTestEnv(t)
	env.makeRowStale(t, "lost write")
	rowBefore, storeBefore := env.rowVersion(t), env.storeVersion(t)

	logger := &warnLogger{}
	svc := env.service(env.store, env.dispatcher, logger)
	_, err := svc.Update(context.Background(), UpdateResourceCommand{
		ID: healResourceID, Data: json.RawMessage(`{"title":"after heal"}`),
	})
	if !errors.Is(err, domain.ErrConcurrencyConflict) {
		t.Fatalf("err %v, want a concurrency conflict", err)
	}
	if !strings.Contains(err.Error(), "repaired") || !strings.Contains(err.Error(), "retry") {
		t.Errorf("err %q does not say the row was repaired and the write can be retried", err)
	}
	if v := env.storeVersion(t); v != storeBefore {
		t.Errorf("store version %d, want %d — the conflicted update was written", v, storeBefore)
	}
	healed, err := env.repo.FindByID(context.Background(), healResourceID)
	if err != nil {
		t.Fatalf("read the healed row: %v", err)
	}
	if healed.GetSequenceNo() != storeBefore {
		t.Errorf("row version %d, want the store version %d", healed.GetSequenceNo(), storeBefore)
	}
	if title := rowTitle(t, healed.Data()); title != "lost write" {
		t.Errorf("row title %q, want the healed %q (row %s)", title, "lost write", healed.Data())
	}

	warns := logger.healWarnings()
	if len(warns) != 1 {
		t.Fatalf("heal warnings %d, want 1", len(warns))
	}
	if v := fieldValue(warns[0].fields, "id"); v != healResourceID {
		t.Errorf("warning id %v, want %s", v, healResourceID)
	}
	if v := fieldValue(warns[0].fields, "rowVersion"); v != rowBefore {
		t.Errorf("warning rowVersion %v, want %d", v, rowBefore)
	}
	if v := fieldValue(warns[0].fields, "storeVersion"); v != storeBefore {
		t.Errorf("warning storeVersion %v, want %d", v, storeBefore)
	}

	// The caller's retry loads the healed row and succeeds.
	updated, err := svc.Update(context.Background(), UpdateResourceCommand{
		ID: healResourceID, Data: json.RawMessage(`{"title":"after heal"}`),
	})
	if err != nil {
		t.Fatalf("retry after the heal: %v", err)
	}
	got, err := env.repo.FindByID(context.Background(), healResourceID)
	if err != nil {
		t.Fatalf("read the row after the retry: %v", err)
	}
	if title := rowTitle(t, got.Data()); title != "after heal" {
		t.Errorf("row title %q, want %q (row %s)", title, "after heal", got.Data())
	}
	if got.GetSequenceNo() != env.storeVersion(t) || updated.GetSequenceNo() != env.storeVersion(t) {
		t.Errorf("row version %d and returned version %d, want the store version %d",
			got.GetSequenceNo(), updated.GetSequenceNo(), env.storeVersion(t))
	}
	if n := len(logger.healWarnings()); n != 1 {
		t.Errorf("heal warnings %d after the retry, want 1 — the retry found nothing stale", n)
	}
}

// An Update is never restarted after a heal: its payload may have been
// computed by a caller from the stale row (mealplanning's pantry depletion
// builds the new quantity from the quantity it read), so committing it over the
// healed row would undo the change the heal applied (wm-9sep4a review). The
// conflict is returned and nothing of the payload is written.
func TestResourceService_UpdateDoesNotReplayItsPayloadOverTheHealedRow(t *testing.T) {
	env := newHealTestEnv(t)
	env.makeRowStale(t, "lost write")
	store := &racingStore{EventStore: env.store, raceOn: map[int]bool{}, race: func() {}}

	_, err := env.service(store, env.dispatcher, nil).Update(context.Background(), UpdateResourceCommand{
		ID: healResourceID, Data: json.RawMessage(`{"title":"computed from the stale row"}`),
	})
	if !errors.Is(err, domain.ErrConcurrencyConflict) {
		t.Fatalf("err %v, want a concurrency conflict", err)
	}
	if store.appends != 1 {
		t.Errorf("appends %d, want 1 (an update is not restarted after a heal)", store.appends)
	}
	got, err := env.repo.FindByID(context.Background(), healResourceID)
	if err != nil {
		t.Fatalf("read the healed row: %v", err)
	}
	if title := rowTitle(t, got.Data()); title != "lost write" {
		t.Errorf("row title %q, want the healed %q — the stale payload was written over it", title, "lost write")
	}
}

func TestResourceService_DeleteHealsAStaleRow(t *testing.T) {
	env := newHealTestEnv(t)
	env.makeRowStale(t, "lost write")

	logger := &warnLogger{}
	svc := env.service(env.store, env.dispatcher, logger)
	if err := svc.Delete(context.Background(), DeleteResourceCommand{ID: healResourceID}); err != nil {
		t.Fatalf("Delete on a stale row: %v", err)
	}

	if _, err := env.repo.FindByID(context.Background(), healResourceID); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("the row is still there after the delete (err %v)", err)
	}
	if n := countEvents(t, env.store, "Resource.Deleted"); n != 1 {
		t.Errorf("Resource.Deleted events %d, want 1", n)
	}
	if n := len(logger.healWarnings()); n != 1 {
		t.Errorf("heal warnings %d, want 1", n)
	}
}

// A delete whose first attempt reached the store but not the read table (the
// gateway timeout in wm-yxthgq) is already done: the retry must report success
// and must not record a second deletion.
func TestResourceService_DeleteOfALostDeleteSucceedsWithoutASecondDeletion(t *testing.T) {
	env := newHealTestEnv(t)
	lost := env.service(env.store, nil, nil)
	if err := lost.Delete(context.Background(), DeleteResourceCommand{ID: healResourceID}); err != nil {
		t.Fatalf("commit the delete whose projection is lost: %v", err)
	}
	if _, err := env.repo.FindByID(context.Background(), healResourceID); err != nil {
		t.Fatalf("setup: the row should still be there, got %v", err)
	}
	storeBefore := env.storeVersion(t)

	counter := &hookCounter{}
	svc := env.service(env.store, env.dispatcher, nil)
	svc.behaviors = ResourceBehaviorRegistry{"note": counter}
	if err := svc.Delete(context.Background(), DeleteResourceCommand{ID: healResourceID}); err != nil {
		t.Fatalf("retry of a delete already in the store: %v", err)
	}
	// BeforeDelete ran on the first attempt; the restart found the resource
	// gone, so it stopped at the load. AfterDelete belongs to the request that
	// recorded the deletion and does not run here.
	if counter.beforeDelete != 1 || counter.afterDelete != 0 {
		t.Errorf("BeforeDelete ran %d times and AfterDelete %d times, want 1 and 0",
			counter.beforeDelete, counter.afterDelete)
	}
	if _, err := env.repo.FindByID(context.Background(), healResourceID); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("the row is still there after the heal (err %v)", err)
	}
	if v := env.storeVersion(t); v != storeBefore {
		t.Errorf("store version %d, want %d — the retry recorded events on a deleted resource", v, storeBefore)
	}
	if n := countEvents(t, env.store, "Resource.Deleted"); n != 1 {
		t.Errorf("Resource.Deleted events %d, want 1", n)
	}
}

// An Update's retry after a heal runs BeforeUpdate on the healed state, so a
// field the lost write changed is not reverted to the value the stale row held
// (wm-kj8gvq). The conflicted attempt ran no AfterUpdate.
func TestResourceService_ARetryAfterAHealRunsBeforeUpdateOnTheHealedState(t *testing.T) {
	env := newHealTestEnv(t)
	env.makeRowStale(t, "lost write")

	merge := &titleKeepingBehavior{}
	svc := env.service(env.store, env.dispatcher, nil)
	svc.behaviors = ResourceBehaviorRegistry{"note": merge}

	// The patch omits the title, so the behavior fills it from the stored row,
	// as mini-me's importer behaviors do for omitted fields.
	patch := UpdateResourceCommand{ID: healResourceID, Data: json.RawMessage(`{"summary":"edited"}`)}
	if _, err := svc.Update(context.Background(), patch); !errors.Is(err, domain.ErrConcurrencyConflict) {
		t.Fatalf("Update on a stale row: err %v, want a concurrency conflict", err)
	}
	if merge.afterUpdate != 0 {
		t.Errorf("AfterUpdate ran %d times on the conflicted attempt, want 0", merge.afterUpdate)
	}
	if _, err := svc.Update(context.Background(), patch); err != nil {
		t.Fatalf("retry after the heal: %v", err)
	}

	if got, want := merge.seen, []string{"hello", "lost write"}; !equalStrings(got, want) {
		t.Errorf("BeforeUpdate saw titles %q, want %q (the stale row, then the healed row on the retry)", got, want)
	}
	if merge.afterUpdate != 1 {
		t.Errorf("AfterUpdate ran %d times, want 1", merge.afterUpdate)
	}
	got, err := env.repo.FindByID(context.Background(), healResourceID)
	if err != nil {
		t.Fatalf("read the healed row: %v", err)
	}
	if title := rowTitle(t, got.Data()); title != "lost write" {
		t.Errorf("row title %q, want %q — the retry reverted the healed value (row %s)",
			title, "lost write", got.Data())
	}
	if got.GetSequenceNo() != env.storeVersion(t) {
		t.Errorf("row version %d, want the store version %d", got.GetSequenceNo(), env.storeVersion(t))
	}
}

// BeforeDelete runs again on the restart too, and AfterDelete runs once.
func TestResourceService_RestartRerunsBeforeDelete(t *testing.T) {
	env := newHealTestEnv(t)
	env.makeRowStale(t, "lost write")

	counter := &hookCounter{}
	svc := env.service(env.store, env.dispatcher, nil)
	svc.behaviors = ResourceBehaviorRegistry{"note": counter}

	if err := svc.Delete(context.Background(), DeleteResourceCommand{ID: healResourceID}); err != nil {
		t.Fatalf("Delete on a stale row: %v", err)
	}
	if counter.beforeDelete != 2 || counter.afterDelete != 1 {
		t.Errorf("BeforeDelete ran %d times and AfterDelete %d times, want 2 and 1",
			counter.beforeDelete, counter.afterDelete)
	}
	if n := countEvents(t, env.store, "Resource.Deleted"); n != 1 {
		t.Errorf("Resource.Deleted events %d, want 1", n)
	}
}

// titleKeepingBehavior fills an omitted title from the stored row and records
// the stored title each BeforeUpdate saw.
type titleKeepingBehavior struct {
	entities.DefaultBehavior
	seen        []string
	afterUpdate int
}

func (b *titleKeepingBehavior) BeforeUpdate(
	_ context.Context, existing *entities.Resource, data json.RawMessage, _ *entities.ResourceType,
) (json.RawMessage, error) {
	stored := storedTitle(existing.Data())
	b.seen = append(b.seen, stored)
	var patch map[string]any
	if err := json.Unmarshal(data, &patch); err != nil {
		return nil, err
	}
	if _, ok := patch["title"]; !ok {
		patch["title"] = stored
	}
	return json.Marshal(patch)
}

func (b *titleKeepingBehavior) AfterUpdate(context.Context, *entities.Resource) error {
	b.afterUpdate++
	return nil
}

// storedTitle reads the resource node's title from a stored JSON-LD document,
// or "" when there is none.
func storedTitle(data json.RawMessage) string {
	var doc struct {
		Graph []map[string]any `json:"@graph"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return ""
	}
	for _, node := range doc.Graph {
		if node["@id"] == healResourceID {
			title, _ := node["title"].(string)
			return title
		}
	}
	return ""
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type hookCounter struct {
	entities.DefaultBehavior
	beforeUpdate, afterUpdate, beforeDelete, afterDelete int
}

func (h *hookCounter) BeforeUpdate(
	_ context.Context, _ *entities.Resource, data json.RawMessage, _ *entities.ResourceType,
) (json.RawMessage, error) {
	h.beforeUpdate++
	return data, nil
}

func (h *hookCounter) AfterUpdate(context.Context, *entities.Resource) error {
	h.afterUpdate++
	return nil
}

func (h *hookCounter) BeforeDelete(context.Context, *entities.Resource) error {
	h.beforeDelete++
	return nil
}

func (h *hookCounter) AfterDelete(context.Context, *entities.Resource) error {
	h.afterDelete++
	return nil
}

// racingStore runs race just before the appends of healResourceID it is told
// to race (by 1-based append number; nil races every append). A race is a
// second writer, or anything else that changes the world between the load and
// the commit.
type racingStore struct {
	domain.EventStore
	race    func()
	raceOn  map[int]bool
	appends int
}

func (s *racingStore) Append(
	ctx context.Context, aggregateID string, expectedVersion int, events ...domain.EventEnvelope[any],
) error {
	if aggregateID == healResourceID {
		s.appends++
		if s.raceOn == nil || s.raceOn[s.appends] {
			s.race()
		}
	}
	return s.EventStore.Append(ctx, aggregateID, expectedVersion, events...)
}

type writeCase struct {
	name string
	call func(svc *resourceService) error
}

func healWriteCases() []writeCase {
	return []writeCase{
		{"update", func(svc *resourceService) error {
			_, err := svc.Update(context.Background(), UpdateResourceCommand{
				ID: healResourceID, Data: json.RawMessage(`{"title":"mine"}`),
			})
			return err
		}},
		{"delete", func(svc *resourceService) error {
			return svc.Delete(context.Background(), DeleteResourceCommand{ID: healResourceID})
		}},
	}
}

// A real concurrent writer that commits (and projects) between our load and
// our FIRST append is not drift: the heal finds nothing to replay, so the
// conflict is returned with no restart, and the other writer's change stands
// (wm-0xw9lx).
func TestResourceService_AConcurrentWriterOnTheFirstAppendGetsTheConflict(t *testing.T) {
	for _, tc := range healWriteCases() {
		t.Run(tc.name, func(t *testing.T) {
			env := newHealTestEnv(t)
			other := env.service(env.store, env.dispatcher, nil)
			store := &racingStore{EventStore: env.store, raceOn: map[int]bool{1: true}, race: func() {
				if _, err := other.Update(context.Background(), UpdateResourceCommand{
					ID: healResourceID, Data: json.RawMessage(`{"title":"theirs"}`),
				}); err != nil {
					t.Errorf("the concurrent writer failed: %v", err)
				}
			}}
			logger := &warnLogger{}

			err := tc.call(env.service(store, env.dispatcher, logger))
			if !errors.Is(err, domain.ErrConcurrencyConflict) {
				t.Fatalf("err %v, want a concurrency conflict", err)
			}
			if store.appends != 1 {
				t.Errorf("appends %d, want 1 (no restart for a real concurrent writer)", store.appends)
			}
			got, err := env.repo.FindByID(context.Background(), healResourceID)
			if err != nil {
				t.Fatalf("the other writer's resource is gone: %v", err)
			}
			if title := rowTitle(t, got.Data()); title != "theirs" {
				t.Errorf("row title %q, want the other writer's %q", title, "theirs")
			}
			if n := countEvents(t, env.store, "Resource.Deleted"); n != 0 {
				t.Errorf("Resource.Deleted events %d, want 0", n)
			}
			if n := len(logger.healWarnings()); n != 0 {
				t.Errorf("heal warnings %d, want 0 — nothing was stale", n)
			}
		})
	}
}

// A concurrent writer whose append has completed but whose projection has not
// run yet looks exactly like drift to the heal: the row is behind and there are
// events to replay. It is not drift — those events were appended after this
// attempt loaded, so restarting would overwrite (or delete) the other writer's
// change instead of returning the conflict. The heal still projects them, so
// the row catches up, but the write is not restarted.
func TestResourceService_AWriterAppendedButNotYetProjectedGetsTheConflict(t *testing.T) {
	for _, tc := range healWriteCases() {
		t.Run(tc.name, func(t *testing.T) {
			env := newHealTestEnv(t)
			// A nil dispatcher commits to the store and never projects: the
			// winning writer paused between its append and its projection.
			paused := env.service(env.store, nil, nil)
			store := &racingStore{EventStore: env.store, raceOn: map[int]bool{1: true}, race: func() {
				if _, err := paused.Update(context.Background(), UpdateResourceCommand{
					ID: healResourceID, Data: json.RawMessage(`{"title":"theirs"}`),
				}); err != nil {
					t.Errorf("the concurrent writer failed: %v", err)
				}
			}}
			logger := &warnLogger{}

			err := tc.call(env.service(store, env.dispatcher, logger))
			if !errors.Is(err, domain.ErrConcurrencyConflict) {
				t.Fatalf("err %v, want a concurrency conflict", err)
			}
			if store.appends != 1 {
				t.Errorf("appends %d, want 1 (no restart over a writer that appended during this attempt)",
					store.appends)
			}
			got, err := env.repo.FindByID(context.Background(), healResourceID)
			if err != nil {
				t.Fatalf("the other writer's resource is gone: %v", err)
			}
			if title := rowTitle(t, got.Data()); title != "theirs" {
				t.Errorf("row title %q, want the other writer's %q", title, "theirs")
			}
			if got.GetSequenceNo() != env.storeVersion(t) {
				t.Errorf("row version %d, want the store version %d (the heal still projects)",
					got.GetSequenceNo(), env.storeVersion(t))
			}
			if n := countEvents(t, env.store, "Resource.Deleted"); n != 0 {
				t.Errorf("Resource.Deleted events %d, want 0", n)
			}
		})
	}
}

// A heal that replayed events restarts a Delete once (an Update is never
// restarted). A writer that lands between that restart's load and its commit is
// a real concurrent writer: the second conflict is returned, there is no third
// attempt, and the other writer's change stands.
func TestResourceService_ASecondConflictIsReturned(t *testing.T) {
	for _, tc := range healWriteCases() {
		if tc.name != "delete" {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			env := newHealTestEnv(t)
			env.makeRowStale(t, "lost write")
			other := env.service(env.store, env.dispatcher, nil)
			store := &racingStore{EventStore: env.store, raceOn: map[int]bool{2: true}, race: func() {
				if _, err := other.Update(context.Background(), UpdateResourceCommand{
					ID: healResourceID, Data: json.RawMessage(`{"title":"theirs"}`),
				}); err != nil {
					t.Errorf("the concurrent writer failed: %v", err)
				}
			}}

			err := tc.call(env.service(store, env.dispatcher, nil))
			if !errors.Is(err, domain.ErrConcurrencyConflict) {
				t.Fatalf("err %v, want a concurrency conflict", err)
			}
			if store.appends != 2 {
				t.Errorf("appends %d, want 2 (the attempt and one restart)", store.appends)
			}
			got, err := env.repo.FindByID(context.Background(), healResourceID)
			if err != nil {
				t.Fatalf("the other writer's resource is gone: %v", err)
			}
			if title := rowTitle(t, got.Data()); title != "theirs" {
				t.Errorf("row title %q, want the other writer's %q", title, "theirs")
			}
		})
	}
}

// failingReadStore fails every read of events after the first append, so the
// heal cannot read what it has to replay.
type failingReadStore struct {
	racingStore
}

func (s *failingReadStore) GetEventsFromVersion(
	ctx context.Context, aggregateID string, fromVersion int,
) ([]domain.EventEnvelope[any], error) {
	if s.appends > 0 {
		return nil, errors.New("the event store is unavailable")
	}
	return s.EventStore.GetEventsFromVersion(ctx, aggregateID, fromVersion)
}

// A heal that fails keeps the conflict visible to errors.Is and does not
// restart the write (wm-l9nt6e).
func TestResourceService_AFailedHealReturnsTheConflictWithoutARestart(t *testing.T) {
	failures := []struct {
		name  string
		setup func(env *healTestEnv) (domain.EventStore, *domain.EventDispatcher, *int)
	}{
		{"a projection handler fails", func(env *healTestEnv) (domain.EventStore, *domain.EventDispatcher, *int) {
			d := domain.NewEventDispatcher()
			if err := domain.Subscribe(d, "Resource.Published",
				func(context.Context, domain.EventEnvelope[entities.ResourcePublished]) error {
					return errors.New("the projection table is locked")
				}); err != nil {
				t.Fatalf("subscribe the failing handler: %v", err)
			}
			store := &racingStore{EventStore: env.store, raceOn: map[int]bool{}, race: func() {}}
			return store, d, &store.appends
		}},
		{"the event store read fails", func(env *healTestEnv) (domain.EventStore, *domain.EventDispatcher, *int) {
			store := &failingReadStore{racingStore{EventStore: env.store, raceOn: map[int]bool{}, race: func() {}}}
			return store, env.dispatcher, &store.appends
		}},
	}
	for _, f := range failures {
		for _, tc := range healWriteCases() {
			t.Run(f.name+"/"+tc.name, func(t *testing.T) {
				env := newHealTestEnv(t)
				env.makeRowStale(t, "lost write")
				rowBefore := env.rowVersion(t)
				store, dispatcher, appends := f.setup(env)

				err := tc.call(env.service(store, dispatcher, nil))
				if !errors.Is(err, domain.ErrConcurrencyConflict) {
					t.Fatalf("err %v, want a concurrency conflict", err)
				}
				if !strings.Contains(err.Error(), "heal the stale row") {
					t.Errorf("err %q does not say the heal failed", err)
				}
				if *appends != 1 {
					t.Errorf("appends %d, want 1 (no restart after a failed heal)", *appends)
				}
				if v := env.rowVersion(t); v != rowBefore {
					t.Errorf("row version %d, want it unchanged at %d", v, rowBefore)
				}
			})
		}
	}
}

// An Update whose heal applies a deletion another request recorded reports
// not found, says why, and records nothing (wm-nlc4dp, wm-l9nt6e).
func TestResourceService_UpdateAfterALostDeleteSaysItWasDeleted(t *testing.T) {
	env := newHealTestEnv(t)
	lost := env.service(env.store, nil, nil)
	if err := lost.Delete(context.Background(), DeleteResourceCommand{ID: healResourceID}); err != nil {
		t.Fatalf("commit the delete whose projection is lost: %v", err)
	}
	storeBefore := env.storeVersion(t)

	counter := &hookCounter{}
	svc := env.service(env.store, env.dispatcher, nil)
	svc.behaviors = ResourceBehaviorRegistry{"note": counter}
	_, err := svc.Update(context.Background(), UpdateResourceCommand{
		ID: healResourceID, Data: json.RawMessage(`{"title":"mine"}`),
	})
	if !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("err %v, want not found", err)
	}
	if !strings.Contains(err.Error(), "deleted by another request") {
		t.Errorf("err %q does not say another request deleted the resource", err)
	}
	if v := env.storeVersion(t); v != storeBefore {
		t.Errorf("store version %d, want %d — the update recorded events on a deleted resource", v, storeBefore)
	}
	if counter.afterUpdate != 0 {
		t.Errorf("AfterUpdate ran %d times, want 0", counter.afterUpdate)
	}
}

// The heal can move the resource to another account (a lost
// Resource.AccountAdopted). A Delete's restart, and an Update's retry, check
// access on the healed owner, so a caller who could write the stale row is
// refused (wm-l9nt6e).
func TestResourceService_ARewriteChecksAccessOnTheHealedOwner(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(ctx context.Context, svc *resourceService) error
	}{
		{"update", func(ctx context.Context, svc *resourceService) error {
			cmd := UpdateResourceCommand{ID: healResourceID, Data: json.RawMessage(`{"title":"mine"}`)}
			// The first attempt heals and returns the conflict; the retry is
			// the write that meets the healed owner.
			if _, err := svc.Update(ctx, cmd); !errors.Is(err, domain.ErrConcurrencyConflict) {
				return fmt.Errorf("first attempt: want a concurrency conflict, got %v", err)
			}
			_, err := svc.Update(ctx, cmd)
			return err
		}},
		{"delete", func(ctx context.Context, svc *resourceService) error {
			return svc.Delete(ctx, DeleteResourceCommand{ID: healResourceID})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newHealTestEnv(t)
			ctx := context.Background()

			// Projected: the resource belongs to acct-a.
			owned, err := env.repo.FindByID(ctx, healResourceID)
			if err != nil {
				t.Fatalf("load the resource: %v", err)
			}
			if err := owned.AssignAccount("acct-a"); err != nil {
				t.Fatalf("assign acct-a: %v", err)
			}
			commitWith(t, env.store, env.dispatcher, owned)

			// Lost: the resource moved to acct-b, and the row never heard.
			moved, err := env.repo.FindByID(ctx, healResourceID)
			if err != nil {
				t.Fatalf("reload the resource: %v", err)
			}
			if err := moved.AdoptAccount("acct-a", "acct-b"); err != nil {
				t.Fatalf("move to acct-b: %v", err)
			}
			commitWith(t, env.store, domain.NewEventDispatcher(), moved)
			storeBefore := env.storeVersion(t)

			svc := env.service(env.store, env.dispatcher, nil)
			svc.accountRepo = memberRoles{roles: map[string]string{"acct-a|urn:agent:admin-a": "admin"}}
			svc.permRepo = noPermissions{}
			callerCtx := auth.ContextWithAgent(ctx, &auth.Identity{
				AgentID: "urn:agent:admin-a", ActiveAccountID: "acct-a",
			})

			err = tc.call(callerCtx, svc)
			if !errors.Is(err, entities.ErrAccessDenied) {
				t.Fatalf("err %v, want access denied on the healed owner", err)
			}
			got, err := env.repo.FindByID(ctx, healResourceID)
			if err != nil {
				t.Fatalf("the resource is gone: %v", err)
			}
			if got.AccountID() != "acct-b" {
				t.Errorf("row owner %q, want the healed owner acct-b", got.AccountID())
			}
			if v := env.storeVersion(t); v != storeBefore {
				t.Errorf("store version %d, want %d — a refused write recorded events", v, storeBefore)
			}
		})
	}
}

func commitWith(t *testing.T, store domain.EventStore, d *domain.EventDispatcher, r *entities.Resource) {
	t.Helper()
	uow := esapp.NewSimpleUnitOfWork(store, d)
	if err := uow.Track(r); err != nil {
		t.Fatalf("track the resource: %v", err)
	}
	if err := uow.Commit(context.Background()); err != nil {
		t.Fatalf("commit the resource: %v", err)
	}
}

// memberRoles answers FindMemberRole from "account|agent" keys. The embedded
// interface is nil: any other method is unused here and panics if called.
type memberRoles struct {
	authrepos.AccountRepository
	roles map[string]string
}

func (m memberRoles) FindMemberRole(_ context.Context, accountID, agentID string) (string, error) {
	return m.roles[accountID+"|"+agentID], nil
}

// noPermissions grants nothing. The embedded interface is nil: any other
// method is unused here and panics if called.
type noPermissions struct {
	repositories.ResourcePermissionRepository
}

func (noPermissions) HasPermission(context.Context, string, string, string) (bool, error) {
	return false, nil
}

// When the row is already gone at heal time (the deletion reached the row and
// its triple events were lost), the heal still replays the deletion's
// Triple.Deleted events, so no triple of a deleted resource is left behind
// (wm-iieo9z).
func TestResourceService_HealOfAGoneRowStillRemovesItsTriples(t *testing.T) {
	env := newHealTestEnv(t)
	ctx := context.Background()
	if triples, err := env.tripleRepo.FindBySubject(ctx, healResourceID); err != nil || len(triples) == 0 {
		t.Fatalf("setup: the seeded resource should have a triple (got %d, err %v)", len(triples), err)
	}
	lost := env.service(env.store, nil, nil)
	if err := lost.Delete(ctx, DeleteResourceCommand{ID: healResourceID}); err != nil {
		t.Fatalf("commit the delete whose projection is lost: %v", err)
	}

	// Between our load and our commit, the deletion reaches the row but not
	// the triples.
	store := &racingStore{EventStore: env.store, raceOn: map[int]bool{1: true}, race: func() {
		if err := env.repo.Delete(ctx, healResourceID); err != nil {
			t.Errorf("remove the row: %v", err)
		}
	}}
	counter := &hookCounter{}
	svc := env.service(store, env.dispatcher, nil)
	svc.behaviors = ResourceBehaviorRegistry{"note": counter}
	if err := svc.Delete(ctx, DeleteResourceCommand{ID: healResourceID}); err != nil {
		t.Fatalf("Delete of a resource already deleted: %v", err)
	}

	triples, err := env.tripleRepo.FindBySubject(ctx, healResourceID)
	if err != nil {
		t.Fatalf("read the triples: %v", err)
	}
	if len(triples) != 0 {
		t.Errorf("triples of the deleted resource %v, want none", triples)
	}
	if _, err := env.repo.FindByID(ctx, healResourceID); !errors.Is(err, repositories.ErrNotFound) {
		t.Errorf("the row came back after the heal (err %v)", err)
	}
	if n := countEvents(t, env.store, "Resource.Deleted"); n != 1 {
		t.Errorf("Resource.Deleted events %d, want 1", n)
	}
	if counter.afterDelete != 0 {
		t.Errorf("AfterDelete ran %d times, want 0 — the deletion was another request's", counter.afterDelete)
	}
}

// cancelAfterAppendStore cancels the request's context as soon as the first
// append of healResourceID returns, as a gateway timeout would.
type cancelAfterAppendStore struct {
	domain.EventStore
	cancel context.CancelFunc
}

func (s *cancelAfterAppendStore) Append(
	ctx context.Context, aggregateID string, expectedVersion int, events ...domain.EventEnvelope[any],
) error {
	err := s.EventStore.Append(ctx, aggregateID, expectedVersion, events...)
	if aggregateID == healResourceID {
		s.cancel()
	}
	return err
}

// A request that ends while the heal runs still heals the row: every read and
// dispatch of the heal runs under context.WithoutCancel (wm-8okxh0).
func TestResourceService_HealFinishesWhenTheRequestEnds(t *testing.T) {
	env := newHealTestEnv(t)
	env.makeRowStale(t, "lost write")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := &warnLogger{}
	svc := env.service(&cancelAfterAppendStore{EventStore: env.store, cancel: cancel}, env.dispatcher, logger)
	_, _ = svc.Update(ctx, UpdateResourceCommand{
		ID: healResourceID, Data: json.RawMessage(`{"title":"mine"}`),
	})

	if row, store := env.rowVersion(t), env.storeVersion(t); row != store {
		t.Errorf("row version %d, store version %d — the ended request left the row stale", row, store)
	}
	if n := len(logger.healWarnings()); n != 1 {
		t.Errorf("heal warnings %d, want 1", n)
	}
}

func countEvents(t *testing.T, store domain.EventStore, eventType string) int {
	t.Helper()
	envs, err := store.GetEventsFromVersion(context.Background(), healResourceID, 1)
	if err != nil {
		t.Fatalf("read the resource's events: %v", err)
	}
	n := 0
	for _, e := range envs {
		if e.EventType == eventType {
			n++
		}
	}
	return n
}

// Two heals of one aggregate can overlap, and a live writer's projection can
// run after a heal already projected past it. Either way an older
// Resource.Published can reach the handler after a newer one, and the row must
// not go back to the older state (wm-9sep4a review). The handler skips an event
// whose transaction ends below the version the row already holds.
func TestResourceService_ALateOlderPublishedDoesNotRegressTheRow(t *testing.T) {
	env := newHealTestEnv(t)
	svc := env.service(env.store, env.dispatcher, nil)
	if _, err := svc.Update(context.Background(), UpdateResourceCommand{
		ID: healResourceID, Data: json.RawMessage(`{"title":"older"}`),
	}); err != nil {
		t.Fatalf("first update: %v", err)
	}
	if _, err := svc.Update(context.Background(), UpdateResourceCommand{
		ID: healResourceID, Data: json.RawMessage(`{"title":"newer"}`),
	}); err != nil {
		t.Fatalf("second update: %v", err)
	}
	rowBefore := env.rowVersion(t)

	envs, err := env.store.GetEventsFromVersion(context.Background(), healResourceID, 1)
	if err != nil {
		t.Fatalf("read the resource's events: %v", err)
	}
	var published []domain.EventEnvelope[any]
	for _, e := range envs {
		if e.EventType == "Resource.Published" {
			published = append(published, e)
		}
	}
	if len(published) < 2 {
		t.Fatalf("Resource.Published events %d, want at least 2", len(published))
	}
	// The "older" update's Published, delivered late.
	late, handled, err := typedForReplay(published[len(published)-2])
	if err != nil || !handled {
		t.Fatalf("convert the late event: handled %v, err %v", handled, err)
	}
	if err := env.dispatcher.Dispatch(context.Background(), late); err != nil {
		t.Fatalf("dispatch the late event: %v", err)
	}

	got, err := env.repo.FindByID(context.Background(), healResourceID)
	if err != nil {
		t.Fatalf("read the row: %v", err)
	}
	if got.GetSequenceNo() != rowBefore {
		t.Errorf("row version %d, want %d (not regressed)", got.GetSequenceNo(), rowBefore)
	}
	if title := rowTitle(t, got.Data()); title != "newer" {
		t.Errorf("row title %q, want %q (not regressed)", title, "newer")
	}
}

// racingLoadRepo runs race once, right after the first load of the healed
// resource returns: a writer that appends between the attempt's row load and
// its read of the store version.
type racingLoadRepo struct {
	repositories.ResourceRepository
	race  func()
	raced bool
}

func (r *racingLoadRepo) FindByID(ctx context.Context, id string) (*entities.Resource, error) {
	entity, err := r.ResourceRepository.FindByID(ctx, id)
	if id == healResourceID && !r.raced {
		r.raced = true
		r.race()
	}
	return entity, err
}

// The restart basis is read before the row is loaded (wm-9sep4a review). A
// writer that appends after the load but before the attempt reads the store
// version — and whose projection has not run — is a racing writer, not drift:
// the conflict is returned and its change stands.
func TestResourceService_AWriterAppendedDuringTheLoadGetsTheConflict(t *testing.T) {
	for _, tc := range healWriteCases() {
		t.Run(tc.name, func(t *testing.T) {
			env := newHealTestEnv(t)
			// A nil dispatcher commits to the store and never projects.
			paused := env.service(env.store, nil, nil)
			svc := env.service(env.store, env.dispatcher, nil)
			svc.repo = &racingLoadRepo{ResourceRepository: env.repo, race: func() {
				if _, err := paused.Update(context.Background(), UpdateResourceCommand{
					ID: healResourceID, Data: json.RawMessage(`{"title":"theirs"}`),
				}); err != nil {
					t.Errorf("the concurrent writer failed: %v", err)
				}
			}}

			err := tc.call(svc)
			if !errors.Is(err, domain.ErrConcurrencyConflict) {
				t.Fatalf("err %v, want a concurrency conflict", err)
			}
			got, err := env.repo.FindByID(context.Background(), healResourceID)
			if err != nil {
				t.Fatalf("the other writer's resource is gone: %v", err)
			}
			if title := rowTitle(t, got.Data()); title != "theirs" {
				t.Errorf("row title %q, want the other writer's %q", title, "theirs")
			}
			if n := countEvents(t, env.store, "Resource.Deleted"); n != 0 {
				t.Errorf("Resource.Deleted events %d, want 0", n)
			}
		})
	}
}

// childConflictBehavior returns a concurrency conflict from the named hook, as
// a hook that writes a child resource would when the CHILD's commit conflicts.
type childConflictBehavior struct {
	entities.DefaultBehavior
	hook  string
	calls int
}

func (b *childConflictBehavior) childConflict(hook string) error {
	if b.hook != hook {
		return nil
	}
	b.calls++
	return fmt.Errorf("write child urn:note:child: %w", domain.ErrConcurrencyConflict)
}

func (b *childConflictBehavior) BeforeUpdate(
	_ context.Context, _ *entities.Resource, data json.RawMessage, _ *entities.ResourceType,
) (json.RawMessage, error) {
	if err := b.childConflict("BeforeUpdate"); err != nil {
		return nil, err
	}
	return data, nil
}

func (b *childConflictBehavior) BeforeUpdateCommit(context.Context, *entities.Resource) error {
	return b.childConflict("BeforeUpdateCommit")
}

func (b *childConflictBehavior) BeforeDelete(context.Context, *entities.Resource) error {
	return b.childConflict("BeforeDelete")
}

// A conflict that a Before hook returns — from a child write, not from this
// write's own commit — is not a conflict on the parent: the parent is neither
// healed nor restarted, and the child's conflict propagates unchanged
// (wm-9sep4a review). The parent row is stale here, so a heal WOULD replay
// something; the row staying behind proves none ran.
func TestResourceService_AHookConflictDoesNotHealTheParent(t *testing.T) {
	for _, tc := range []struct {
		hook string
		call func(svc *resourceService) error
	}{
		{"BeforeUpdate", func(svc *resourceService) error {
			_, err := svc.Update(context.Background(), UpdateResourceCommand{
				ID: healResourceID, Data: json.RawMessage(`{"title":"mine"}`),
			})
			return err
		}},
		{"BeforeUpdateCommit", func(svc *resourceService) error {
			_, err := svc.Update(context.Background(), UpdateResourceCommand{
				ID: healResourceID, Data: json.RawMessage(`{"title":"mine"}`),
			})
			return err
		}},
		{"BeforeDelete", func(svc *resourceService) error {
			return svc.Delete(context.Background(), DeleteResourceCommand{ID: healResourceID})
		}},
	} {
		t.Run(tc.hook, func(t *testing.T) {
			env := newHealTestEnv(t)
			env.makeRowStale(t, "lost write")
			rowBefore, storeBefore := env.rowVersion(t), env.storeVersion(t)

			hook := &childConflictBehavior{hook: tc.hook}
			logger := &warnLogger{}
			svc := env.service(env.store, env.dispatcher, logger)
			svc.behaviors = ResourceBehaviorRegistry{"note": hook}

			err := tc.call(svc)
			if !errors.Is(err, domain.ErrConcurrencyConflict) {
				t.Fatalf("err %v, want the child's concurrency conflict", err)
			}
			if !strings.Contains(err.Error(), "urn:note:child") {
				t.Errorf("err %q is not the child's conflict", err)
			}
			if strings.Contains(err.Error(), "repaired") {
				t.Errorf("err %q says the parent was repaired", err)
			}
			if hook.calls != 1 {
				t.Errorf("%s ran %d times, want 1 (no restart)", tc.hook, hook.calls)
			}
			if v := env.rowVersion(t); v != rowBefore {
				t.Errorf("parent row version %d, want it unhealed at %d", v, rowBefore)
			}
			if v := env.storeVersion(t); v != storeBefore {
				t.Errorf("store version %d, want %d — the parent wrote", v, storeBefore)
			}
			if n := len(logger.healWarnings()); n != 0 {
				t.Errorf("heal warnings %d, want 0", n)
			}
		})
	}
}
