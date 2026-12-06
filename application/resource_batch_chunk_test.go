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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	esapp "github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
)

// These tests cover the ways a chunk ends other than by a clean commit or an
// item's ordinary error (wm-h429nd): a panic, a canceled context, a failed
// commit, a projection that is slow or hung, a handler with an effect outside
// the database, and a handler that writes during the projection pass.

// assertChunkLeftNothing checks the three things every failed chunk owes: no
// child row, triple or event is left, the write gate is free, and no After
// hook ran.
func assertChunkLeftNothing(t *testing.T, e *batchBenchEnv, hooks *afterCounter) {
	t.Helper()
	state := e.state(t, nil)
	if len(state.Resources)+len(state.Projections)+len(state.Triples)+len(state.Events) != 0 {
		t.Errorf("the failed chunk left %d rows, %d projection rows, %d triples, %d events; want none",
			len(state.Resources), len(state.Projections), len(state.Triples), len(state.Events))
	}
	if n := hooks.total(); n != 0 {
		t.Errorf("%d After hooks ran for a rolled-back chunk, want none", n)
	}
	e.assertGateFree(t)
}

// createItem is an item function that creates child i.
func createItem(e *batchBenchEnv) BatchItemFunc {
	return func(ctx context.Context, w ResourceWriter, i int) error {
		_, err := w.Create(ctx, e.childCommand(i))
		return err
	}
}

// TestWriteBatch_APanicInAnItemRollsBackTheChunk: a panic in the item function
// is re-raised to the caller, and the chunk leaves nothing behind it.
func TestWriteBatch_APanicInAnItemRollsBackTheChunk(t *testing.T) {
	e := newBatchBenchEnv(t, "error")
	hooks := &afterCounter{}
	svc := e.serviceWithBehavior(hooks)

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, err := WriteBatch(context.Background(), svc, 4,
			func(ctx context.Context, w ResourceWriter, i int) error {
				if i == 2 {
					panic("item 2 cannot go on")
				}
				return createItem(e)(ctx, w, i)
			})
		t.Errorf("WriteBatch returned (err %v) instead of re-raising the item's panic", err)
	}()
	if recovered != "item 2 cannot go on" {
		t.Fatalf("recovered %v, want the item's panic", recovered)
	}
	assertChunkLeftNothing(t, e, hooks)
}

// TestWriteBatch_ACanceledContextRollsBackTheChunk: the caller goes away in
// the middle of a chunk. The chunk fails with the cancellation and leaves
// nothing; chunks committed before it stay.
func TestWriteBatch_ACanceledContextRollsBackTheChunk(t *testing.T) {
	e := newBatchBenchEnv(t, "error")
	hooks := &afterCounter{}
	svc := e.serviceWithBehavior(hooks)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res, err := WriteBatch(ctx, svc, 4,
		func(ctx context.Context, w ResourceWriter, i int) error {
			if i == 2 {
				cancel()
			}
			return createItem(e)(ctx, w, i)
		})
	var batchErr *BatchError
	if !errors.As(err, &batchErr) || !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want a *BatchError wrapping context.Canceled", err)
	}
	if !batchErr.Batched || batchErr.Chunk != 0 || batchErr.Committed != 0 || res.Written != 0 {
		t.Errorf("BatchError %+v, result %+v; want chunk 0 rolled back with nothing written", *batchErr, res)
	}
	assertChunkLeftNothing(t, e, hooks)
}

// commitFailingTransactor lets the group run to its end and then makes its
// COMMIT fail, by canceling the context the transaction was begun under once
// the group's function has returned.
type commitFailingTransactor struct {
	repositories.WriteTransactor
}

func (c commitFailingTransactor) InTransaction(ctx context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	return c.WriteTransactor.InTransaction(ctx, func(txCtx context.Context) error {
		err := fn(txCtx)
		cancel()
		return err
	})
}

// TestWriteBatch_AFailedCommitLeavesNothing: every item is written and
// projected, and then the chunk's commit fails. No item failed, so the error
// names none; nothing is left and no After hook runs.
func TestWriteBatch_AFailedCommitLeavesNothing(t *testing.T) {
	e := newBatchBenchEnv(t, "error")
	hooks := &afterCounter{}
	svc := NewResourceServiceForTestWithBatches(e.repo, e.typeRepo, e.tripleRepo, e.store, e.dispatcher,
		e.logger, ResourceBehaviorRegistry{benchChildSlug: hooks}, commitFailingTransactor{e.batches})

	res, err := WriteBatch(context.Background(), svc, 3, createItem(e))
	var batchErr *BatchError
	if !errors.As(err, &batchErr) {
		t.Fatalf("err %v, want a *BatchError for the failed commit", err)
	}
	if batchErr.Item != -1 || !batchErr.Batched || batchErr.Committed != 0 || res.Written != 0 {
		t.Errorf("BatchError %+v, result %+v; want no item named (-1) and nothing written", *batchErr, res)
	}
	if !strings.Contains(err.Error(), "beginning or committing its transaction") {
		t.Errorf("err %q, want it to say the transaction could not commit", err)
	}
	assertChunkLeftNothing(t, e, hooks)
}

// withDispatchTimeout sets the bound on one event's dispatch for the test.
func withDispatchTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	defaults := esapp.CurrentDispatchDefaults()
	defaults.Timeout = timeout
	previous := esapp.SetDispatchDefaults(defaults)
	t.Cleanup(func() { esapp.SetDispatchDefaults(previous) })
}

// TestWriteBatch_TheDispatchTimeoutBoundsEachEventOfAChunk: the dispatch
// timeout is one event's bound (EVENT_DISPATCH_TIMEOUT_SECONDS). A chunk whose
// events each project well inside it is not cut off because the chunk as a
// whole outlasts it; a handler that hangs on one event is.
func TestWriteBatch_TheDispatchTimeoutBoundsEachEventOfAChunk(t *testing.T) {
	// Wide margins, so a loaded machine under -race does not decide the test:
	// one event may take three times its usual share before it is cut off.
	const timeout = time.Second

	t.Run("a chunk longer than the timeout commits", func(t *testing.T) {
		e := newBatchBenchEnv(t, "error")
		withDispatchTimeout(t, timeout)
		// A quarter of the timeout per published child: six children outlast
		// the timeout by half as much again, and no single event comes near it.
		if err := domain.Subscribe(e.dispatcher, "Resource.Published",
			func(_ context.Context, env domain.EventEnvelope[entities.ResourcePublished]) error {
				if strings.HasPrefix(env.AggregateID, "urn:"+benchChildSlug+":") {
					time.Sleep(timeout / 4)
				}
				return nil
			}); err != nil {
			t.Fatalf("subscribe the slow handler: %v", err)
		}
		started := time.Now()
		res, err := WriteBatch(context.Background(), e.svc, 6, createItem(e))
		if err != nil {
			t.Fatalf("WriteBatch: %v; a chunk must not be cut off by one event's bound", err)
		}
		if took := time.Since(started); took <= timeout {
			t.Fatalf("the chunk took %s, want longer than the %s timeout: the test proves nothing", took, timeout)
		}
		if !res.Batched || res.Written != 6 || res.Chunks != 1 {
			t.Errorf("result %+v, want 6 written in one chunk", res)
		}
	})

	t.Run("a handler that hangs on one event fails the chunk", func(t *testing.T) {
		e := newBatchBenchEnv(t, "error")
		hooks := &afterCounter{}
		svc := e.serviceWithBehavior(hooks)
		withDispatchTimeout(t, timeout)
		var hangFor atomic.Value
		hangFor.Store("")
		if err := domain.Subscribe(e.dispatcher, "Resource.Published",
			func(ctx context.Context, env domain.EventEnvelope[entities.ResourcePublished]) error {
				if env.AggregateID == hangFor.Load().(string) {
					<-ctx.Done()
					return ctx.Err()
				}
				return nil
			}); err != nil {
			t.Fatalf("subscribe the hanging handler: %v", err)
		}
		_, err := WriteBatch(context.Background(), svc, 4,
			func(ctx context.Context, w ResourceWriter, i int) error {
				created, err := w.Create(ctx, e.childCommand(i))
				if err == nil && i == 2 {
					hangFor.Store(created.GetID())
				}
				return err
			})
		var batchErr *BatchError
		if !errors.As(err, &batchErr) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err %v, want a *BatchError wrapping context.DeadlineExceeded", err)
		}
		if batchErr.Item != 2 {
			t.Errorf("BatchError.Item = %d, want 2: the item whose event hung", batchErr.Item)
		}
		assertChunkLeftNothing(t, e, hooks)
	})

	// The dispatcher waits for every handler, so a handler that does not stop
	// at its context's end still returns — and may return nil. Its event has
	// outlasted the bound all the same, and the chunk must not commit on it.
	// The handler here returns only once its context has ended, so no sleep
	// decides the test.
	t.Run("a handler that outlasts the bound and returns nil fails the chunk", func(t *testing.T) {
		e := newBatchBenchEnv(t, "error")
		hooks := &afterCounter{}
		svc := e.serviceWithBehavior(hooks)
		withDispatchTimeout(t, timeout)
		var slowOn atomic.Value
		slowOn.Store("")
		var outlasted atomic.Int64
		if err := domain.Subscribe(e.dispatcher, "Resource.Published",
			func(ctx context.Context, env domain.EventEnvelope[entities.ResourcePublished]) error {
				if env.AggregateID == slowOn.Load().(string) {
					<-ctx.Done()
					outlasted.Add(1)
				}
				return nil
			}); err != nil {
			t.Fatalf("subscribe the slow handler: %v", err)
		}
		res, err := WriteBatch(context.Background(), svc, 4,
			func(ctx context.Context, w ResourceWriter, i int) error {
				created, err := w.Create(ctx, e.childCommand(i))
				if err == nil && i == 2 {
					slowOn.Store(created.GetID())
				}
				return err
			})
		if outlasted.Load() != 1 {
			t.Fatalf("the slow handler outlasted its bound %d times, want 1: the test proves nothing", outlasted.Load())
		}
		var batchErr *BatchError
		if !errors.As(err, &batchErr) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err %v (result %+v), want a *BatchError wrapping context.DeadlineExceeded", err, res)
		}
		if batchErr.Item != 2 || res.Written != 0 {
			t.Errorf("BatchError.Item = %d, result %+v; want item 2, whose event outlasted the bound, and nothing written",
				batchErr.Item, res)
		}
		assertChunkLeftNothing(t, e, hooks)
	})
}

// skillReadingTransactor reads the skill registry inside the chunk's
// transaction, after the chunk's events have been dispatched and before the
// commit: the moment a request on another goroutine could ask for the skills.
type skillReadingTransactor struct {
	repositories.WriteTransactor
	registry *SkillRegistry
	// seen is the number of skills the registry returned inside the chunk.
	seen    int
	readErr error
}

func (s *skillReadingTransactor) InTransaction(ctx context.Context, fn func(context.Context) error) error {
	return s.WriteTransactor.InTransaction(ctx, func(txCtx context.Context) error {
		if err := fn(txCtx); err != nil {
			return err
		}
		skills, err := s.registry.Skills(context.Background())
		s.seen, s.readErr = len(skills), err
		return nil
	})
}

// seedSkillType adds the agent-skill resource type to the environment.
func (e *batchBenchEnv) seedSkillType(t *testing.T) {
	t.Helper()
	schema := json.RawMessage(`{"type":"object","required":["name"],"properties":{` +
		`"name":{"type":"string"},"description":{"type":"string"},"instructions":{"type":"string"},` +
		`"mode":{"type":"string"}}}`)
	entity, err := new(entities.ResourceType).With("Agent Skill", AgentSkillTypeSlug, "",
		json.RawMessage(`{"@vocab":"https://example.com/ns#"}`), schema)
	if err != nil {
		t.Fatalf("build the agent-skill type: %v", err)
	}
	uow := esapp.NewSimpleUnitOfWork(e.store, e.dispatcher)
	if err := uow.Track(entity); err != nil {
		t.Fatalf("track the agent-skill type: %v", err)
	}
	if err := uow.Commit(context.Background()); err != nil {
		t.Fatalf("commit the agent-skill type: %v", err)
	}
}

func skillCommand(i int) CreateResourceCommand {
	return CreateResourceCommand{TypeSlug: AgentSkillTypeSlug, Data: json.RawMessage(fmt.Sprintf(
		`{"name":"skill_%d","description":"Skill %d","instructions":"Do the work.","mode":"task"}`, i, i))}
}

// TestWriteBatch_AHandlersInMemoryEffectWaitsForTheCommit: the skill registry
// is marked dirty by a synchronous handler. Inside a chunk that handler runs
// before the commit; were the registry marked dirty then, a reader arriving
// before the commit would reload the skills from before it and keep them. The
// effect is made after the commit instead, so the skills a batch wrote are
// there on the next read — and a chunk that rolls back marks nothing.
func TestWriteBatch_AHandlersInMemoryEffectWaitsForTheCommit(t *testing.T) {
	// arrange wires a skill registry to a service whose chunks read the
	// registry before they commit; wrap decorates the chunk's transaction.
	arrange := func(
		t *testing.T, wrap func(repositories.WriteTransactor) repositories.WriteTransactor,
	) (*SkillRegistry, *skillReadingTransactor, ResourceService) {
		e := newBatchBenchEnv(t, "error")
		e.seedSkillType(t)
		reader := &skillReadingTransactor{WriteTransactor: wrap(e.batches)}
		svc := e.serviceWith(reader)
		registry := NewSkillRegistry(svc, e.logger)
		reader.registry = registry
		if err := subscribeSkillRegistry(e.dispatcher, registry); err != nil {
			t.Fatalf("subscribe the skill registry: %v", err)
		}
		// Load once, so the registry holds a cache the batch must invalidate.
		if skills, err := registry.Skills(context.Background()); err != nil || len(skills) != 0 {
			t.Fatalf("skills before the batch: %d, %v; want none", len(skills), err)
		}
		return registry, reader, svc
	}
	plain := func(tr repositories.WriteTransactor) repositories.WriteTransactor { return tr }
	writeSkills := func(ctx context.Context, w ResourceWriter, i int) error {
		_, err := w.Create(ctx, skillCommand(i))
		return err
	}

	t.Run("a committed chunk", func(t *testing.T) {
		registry, reader, svc := arrange(t, plain)
		if _, err := WriteBatch(context.Background(), svc, 2, writeSkills); err != nil {
			t.Fatalf("WriteBatch: %v", err)
		}
		if reader.readErr != nil || reader.seen != 0 {
			t.Fatalf("inside the chunk the registry returned %d skills (err %v); want the 0 committed ones",
				reader.seen, reader.readErr)
		}
		skills, err := registry.Skills(context.Background())
		if err != nil {
			t.Fatalf("skills after the batch: %v", err)
		}
		if len(skills) != 2 {
			t.Errorf("the registry holds %d skills after the batch committed 2: "+
				"it cached the state from before the commit", len(skills))
		}
	})

	t.Run("a rolled-back chunk", func(t *testing.T) {
		// The chunk's events are dispatched, so the handler runs, and then
		// the commit fails.
		registry, _, svc := arrange(t, func(tr repositories.WriteTransactor) repositories.WriteTransactor {
			return commitFailingTransactor{tr}
		})
		if _, err := WriteBatch(context.Background(), svc, 2, writeSkills); err == nil {
			t.Fatal("WriteBatch succeeded, want the failed commit")
		}
		registry.mu.Lock()
		loaded := registry.loaded
		registry.mu.Unlock()
		if !loaded {
			t.Error("the registry was marked dirty by a chunk that rolled back")
		}
		if skills, err := registry.Skills(context.Background()); err != nil || len(skills) != 0 {
			t.Errorf("skills after the rolled-back chunk: %d, %v; want none", len(skills), err)
		}
	})
}

// TestAfterWriteCommit_RunsAtOnceOutsideAChunk: with no chunk on the context
// the event is already committed when its handler runs, so the effect is made
// immediately.
func TestAfterWriteCommit_RunsAtOnceOutsideAChunk(t *testing.T) {
	ran := false
	AfterWriteCommit(context.Background(), func() { ran = true })
	if !ran {
		t.Error("the effect did not run at once outside a chunk")
	}
}

// TestWriteBatch_AHandlerThatWritesAResourceDuringTheProjectionFailsTheChunk:
// a synchronous handler that writes through the resource service under the
// chunk's context appends events the dispatch pass will never reach. The chunk
// is failed rather than committed with a stored, unprojected write.
func TestWriteBatch_AHandlerThatWritesAResourceDuringTheProjectionFailsTheChunk(t *testing.T) {
	e := newBatchBenchEnv(t, "error")
	hooks := &afterCounter{}
	svc := e.serviceWithBehavior(hooks)
	var wrote atomic.Bool
	if err := domain.Subscribe(e.dispatcher, "Resource.Published",
		func(ctx context.Context, env domain.EventEnvelope[entities.ResourcePublished]) error {
			if !strings.HasPrefix(env.AggregateID, "urn:"+benchChildSlug+":") || !wrote.CompareAndSwap(false, true) {
				return nil
			}
			_, err := svc.Create(ctx, e.childCommand(99))
			return err
		}); err != nil {
		t.Fatalf("subscribe the writing handler: %v", err)
	}

	_, err := WriteBatch(context.Background(), svc, 3, createItem(e))
	var batchErr *BatchError
	if !errors.As(err, &batchErr) || !errors.Is(err, errWriteDuringProjection) {
		t.Fatalf("err %v, want a *BatchError wrapping the write-during-projection error", err)
	}
	if batchErr.Item != 0 {
		t.Errorf("BatchError.Item = %d, want 0: the item whose event's handler wrote", batchErr.Item)
	}
	assertChunkLeftNothing(t, e, hooks)
}

// TestProjectChunk_AnEncodingFailureNamesItsItem: an event payload that cannot
// be encoded fails the chunk at the item whose event it is, not as a failure
// to begin or commit the transaction.
func TestProjectChunk_AnEncodingFailureNamesItsItem(t *testing.T) {
	svc := &resourceService{dispatcher: domain.NewEventDispatcher()}
	b := &writeBatch{
		events: []domain.EventEnvelope[any]{
			{AggregateID: "urn:occurrence:a", EventType: "Resource.Created", TransactionID: "t1", Payload: map[string]any{"ok": true}},
			{AggregateID: "urn:occurrence:b", EventType: "Resource.Created", TransactionID: "t2", Payload: make(chan int)},
		},
		eventItem: []int{4, 5},
	}
	item, err := svc.projectChunk(context.Background(), b)
	if err == nil || item != 5 {
		t.Fatalf("projectChunk = item %d, err %v; want item 5 and the encoding error", item, err)
	}
	msg := (&BatchError{Chunk: 0, First: 4, Last: 5, Item: item, Batched: true, Err: err}).Error()
	if !strings.Contains(msg, "at item 5") || strings.Contains(msg, "beginning or committing") {
		t.Errorf("BatchError = %q, want it to name item 5", msg)
	}
}

// limitedTransactor is a store that caps how many writes one group may hold,
// as the PostgreSQL transactor does.
type limitedTransactor struct {
	repositories.WriteTransactor
	limit int
}

func (l limitedTransactor) MaxGroupWrites() int { return l.limit }

// TestWriteBatch_AStoresOwnLimitCapsTheChunk: a store that limits its write
// groups (repositories.WriteGroupLimiter — PostgreSQL, at 64) gets chunks no
// larger than its limit, for the default chunk size and for a larger one the
// caller asked for; a smaller one is kept.
func TestWriteBatch_AStoresOwnLimitCapsTheChunk(t *testing.T) {
	const n, limit = 7, 3
	cases := []struct {
		name       string
		opts       []BatchOption
		wantChunks int
	}{
		{"the default chunk size", nil, 3},
		{"a larger chunk size", []BatchOption{WithBatchChunkSize(50)}, 3},
		{"a smaller chunk size", []BatchOption{WithBatchChunkSize(2)}, 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newBatchBenchEnv(t, "error")
			svc := e.serviceWith(limitedTransactor{WriteTransactor: e.batches, limit: limit})
			res, err := WriteBatch(context.Background(), svc, n, createItem(e), tc.opts...)
			if err != nil {
				t.Fatalf("WriteBatch: %v", err)
			}
			if !res.Batched || res.Written != n || res.Chunks != tc.wantChunks {
				t.Errorf("result %+v, want %d written in %d chunks", res, n, tc.wantChunks)
			}
		})
	}
	t.Run("a store with no limit", func(t *testing.T) {
		e := newBatchBenchEnv(t, "error")
		res, err := WriteBatch(context.Background(), e.svc, n, createItem(e))
		if err != nil || res.Chunks != 1 {
			t.Errorf("result %+v, err %v; want one chunk of the default size", res, err)
		}
	})
}

// chunkLogger records the chunk lines the resource service logs.
type chunkLogger struct {
	entities.Logger
	mu    sync.Mutex
	lines []chunkLine
}

type chunkLine struct {
	level, msg string
	fields     map[string]any
}

func (l *chunkLogger) record(level, msg string, kv []any) {
	if !strings.HasPrefix(msg, "write batch chunk") {
		return
	}
	fields := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		fields[fmt.Sprint(kv[i])] = kv[i+1]
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, chunkLine{level: level, msg: msg, fields: fields})
}

func (l *chunkLogger) Info(ctx context.Context, msg string, kv ...any) {
	l.record("info", msg, kv)
	l.Logger.Info(ctx, msg, kv...)
}

func (l *chunkLogger) Warn(ctx context.Context, msg string, kv ...any) {
	l.record("warn", msg, kv)
	l.Logger.Warn(ctx, msg, kv...)
}

// TestWriteBatch_LogsEachChunk: every chunk leaves one line with its size,
// its event count and how long it held the store's writer — info for a
// commit, warn for a rollback.
func TestWriteBatch_LogsEachChunk(t *testing.T) {
	e := newBatchBenchEnv(t, "error")
	logger := &chunkLogger{Logger: e.logger}
	svc := NewResourceServiceForTestWithBatches(e.repo, e.typeRepo, e.tripleRepo, e.store, e.dispatcher,
		logger, ResourceBehaviorRegistry{benchChildSlug: e.hooks}, e.batches)
	boom := errors.New("item 5 cannot be written")

	_, err := WriteBatch(context.Background(), svc, 6,
		func(ctx context.Context, w ResourceWriter, i int) error {
			if i == 5 {
				return boom
			}
			return createItem(e)(ctx, w, i)
		}, WithBatchChunkSize(4))
	if !errors.Is(err, boom) {
		t.Fatalf("err %v, want the item's error", err)
	}
	if len(logger.lines) != 2 {
		t.Fatalf("%d chunk lines, want 2: %+v", len(logger.lines), logger.lines)
	}
	committed, rolledBack := logger.lines[0], logger.lines[1]
	if committed.level != "info" || committed.msg != "write batch chunk committed" ||
		committed.fields["chunk"] != 0 || committed.fields["items"] != 4 || committed.fields["events"] != 24 {
		t.Errorf("first chunk line = %+v, want info: chunk 0 committed with 4 items and 24 events", committed)
	}
	if _, ok := committed.fields["durationMs"].(int64); !ok {
		t.Errorf("first chunk line has no durationMs: %+v", committed.fields)
	}
	if rolledBack.level != "warn" || rolledBack.msg != "write batch chunk rolled back" ||
		rolledBack.fields["chunk"] != 1 || rolledBack.fields["items"] != 2 || rolledBack.fields["item"] != 5 {
		t.Errorf("second chunk line = %+v, want warn: chunk 1 of 2 items rolled back at item 5", rolledBack)
	}
}
