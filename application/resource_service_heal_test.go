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
	"sync"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"go.uber.org/fx"
)

// These tests cover wm-9sep4a: a resource row whose projection update was lost
// sits behind the event store, so every later Update or Delete loaded the stale
// version from the row and failed forever with a concurrency conflict. The
// service now reprojects that one aggregate and retries once.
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

func TestResourceService_UpdateHealsAStaleRow(t *testing.T) {
	env := newHealTestEnv(t)
	env.makeRowStale(t, "lost write")
	rowBefore, storeBefore := env.rowVersion(t), env.storeVersion(t)

	logger := &warnLogger{}
	svc := env.service(env.store, env.dispatcher, logger)
	updated, err := svc.Update(context.Background(), UpdateResourceCommand{
		ID: healResourceID, Data: json.RawMessage(`{"title":"after heal"}`),
	})
	if err != nil {
		t.Fatalf("Update on a stale row: %v", err)
	}

	got, err := env.repo.FindByID(context.Background(), healResourceID)
	if err != nil {
		t.Fatalf("read the healed row: %v", err)
	}
	if got.GetSequenceNo() != env.storeVersion(t) {
		t.Errorf("row version %d, want the store version %d", got.GetSequenceNo(), env.storeVersion(t))
	}
	if title := rowTitle(t, got.Data()); title != "after heal" {
		t.Errorf("row title %q, want %q (row %s)", title, "after heal", got.Data())
	}
	if updated.GetSequenceNo() != env.storeVersion(t) {
		t.Errorf("returned entity version %d, want %d", updated.GetSequenceNo(), env.storeVersion(t))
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

	svc := env.service(env.store, env.dispatcher, nil)
	if err := svc.Delete(context.Background(), DeleteResourceCommand{ID: healResourceID}); err != nil {
		t.Fatalf("retry of a delete already in the store: %v", err)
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

// The heal must not run the Before hooks twice: they already ran, and some of
// them reach other resources (the projection cascade deletes children).
func TestResourceService_HealDoesNotRerunBeforeHooks(t *testing.T) {
	env := newHealTestEnv(t)
	env.makeRowStale(t, "lost write")

	counter := &hookCounter{}
	svc := env.service(env.store, env.dispatcher, nil)
	svc.behaviors = ResourceBehaviorRegistry{"note": counter}

	if _, err := svc.Update(context.Background(), UpdateResourceCommand{
		ID: healResourceID, Data: json.RawMessage(`{"title":"after heal"}`),
	}); err != nil {
		t.Fatalf("Update on a stale row: %v", err)
	}
	if counter.beforeUpdate != 1 || counter.afterUpdate != 1 {
		t.Errorf("BeforeUpdate ran %d times and AfterUpdate %d times, want 1 and 1",
			counter.beforeUpdate, counter.afterUpdate)
	}

	env.makeRowStale(t, "lost again")
	if err := svc.Delete(context.Background(), DeleteResourceCommand{ID: healResourceID}); err != nil {
		t.Fatalf("Delete on a stale row: %v", err)
	}
	if counter.beforeDelete != 1 || counter.afterDelete != 1 {
		t.Errorf("BeforeDelete ran %d times and AfterDelete %d times, want 1 and 1",
			counter.beforeDelete, counter.afterDelete)
	}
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

// racingStore lets a second, well-behaved writer commit an update of the same
// resource just before each of our appends — a real concurrent writer, not a
// stale row. Every attempt therefore conflicts, and the service must give up
// after its one retry and return the conflict.
type racingStore struct {
	domain.EventStore
	race    func()
	appends int
}

func (s *racingStore) Append(
	ctx context.Context, aggregateID string, expectedVersion int, events ...domain.EventEnvelope[any],
) error {
	if aggregateID == healResourceID {
		s.appends++
		s.race()
	}
	return s.EventStore.Append(ctx, aggregateID, expectedVersion, events...)
}

func TestResourceService_ASecondConflictIsReturned(t *testing.T) {
	cases := []struct {
		name string
		call func(svc *resourceService) error
	}{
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
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newHealTestEnv(t)
			other := env.service(env.store, env.dispatcher, nil)
			n := 0
			store := &racingStore{EventStore: env.store, race: func() {
				n++
				if _, err := other.Update(context.Background(), UpdateResourceCommand{
					ID: healResourceID, Data: json.RawMessage(fmt.Sprintf(`{"title":"theirs %d"}`, n)),
				}); err != nil {
					t.Errorf("the concurrent writer failed: %v", err)
				}
			}}

			err := tc.call(env.service(store, env.dispatcher, nil))
			if !errors.Is(err, domain.ErrConcurrencyConflict) {
				t.Fatalf("err %v, want a concurrency conflict", err)
			}
			if store.appends != 2 {
				t.Errorf("appends %d, want 2 (the attempt and one retry)", store.appends)
			}
		})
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
