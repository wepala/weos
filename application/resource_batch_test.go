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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	gormprov "github.com/wepala/weos/v3/infrastructure/database/gorm"
	"github.com/wepala/weos/v3/internal/testpg"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
)

// These tests cover the batch scope on the resource service (wm-l8jtn8):
// WriteBatch runs N writes in chunks, each chunk in one store transaction
// that also holds the synchronous projections of the chunk's events.
//
// The environment is batchBenchEnv: the real synchronous projection stack on
// a file-backed SQLite database opened the way the server opens it. The
// identical-end-state proof for a fill and a delete is
// TestBatchedWritesLeaveTheStateOneByOneWritesLeave in batch_scope_bench_test.go.

// fillBatched creates children 0..n-1 through WriteBatch and returns their
// identifiers, the result and the error.
func fillBatched(e *batchBenchEnv, w ResourceWriter, n, chunk int) ([]string, BatchResult, error) {
	ids := make([]string, n)
	res, err := WriteBatch(context.Background(), w, n,
		func(ctx context.Context, w ResourceWriter, i int) error {
			created, err := w.Create(ctx, e.childCommand(i))
			if err != nil {
				return err
			}
			ids[i] = created.GetID()
			return nil
		}, WithBatchChunkSize(chunk))
	return ids, res, err
}

// TestWriteBatch_ChunkBoundaries: no item, one item, exactly one chunk and one
// more than a chunk each commit the expected number of transactions and leave
// what the same writes leave one by one.
func TestWriteBatch_ChunkBoundaries(t *testing.T) {
	const chunk = 4
	cases := []struct {
		n, wantChunks int
	}{
		{n: 0, wantChunks: 0},
		{n: 1, wantChunks: 1},
		{n: chunk, wantChunks: 1},
		{n: chunk + 1, wantChunks: 2},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("n=%d", tc.n), func(t *testing.T) {
			single := newBatchBenchEnv(t, "error")
			singleIDs := oneByOneWriter{}.fill(t, single, tc.n)
			want := single.state(t, singleIDs)

			batched := newBatchBenchEnv(t, "error")
			transactions := &countingTransactor{WriteTransactor: batched.batches}
			svc := batched.serviceWith(transactions)
			ids, res, err := fillBatched(batched, svc, tc.n, chunk)
			if err != nil {
				t.Fatalf("WriteBatch: %v", err)
			}
			if !res.Batched || res.Written != tc.n || res.Chunks != tc.wantChunks {
				t.Errorf("result = %+v, want Batched with %d written in %d chunks", res, tc.n, tc.wantChunks)
			}
			if got := int(transactions.begun.Load()); got != tc.wantChunks {
				t.Errorf("store transactions begun = %d, want %d: one per chunk", got, tc.wantChunks)
			}
			diffStates(t, "after the fill", want, batched.state(t, ids))
		})
	}
}

// countingTransactor counts the store transactions a batch opens.
type countingTransactor struct {
	repositories.WriteTransactor
	begun atomic.Int64
}

func (c *countingTransactor) InTransaction(ctx context.Context, fn func(context.Context) error) error {
	c.begun.Add(1)
	return c.WriteTransactor.InTransaction(ctx, fn)
}

// rejectingBehavior rejects the create of one named child, as a preset's own
// rule would.
type rejectingBehavior struct {
	*benchBehavior
	reject string
}

var errRejectedByBehavior = errors.New("this occurrence is not allowed")

func (b rejectingBehavior) BeforeCreate(
	ctx context.Context, data json.RawMessage, rt *entities.ResourceType,
) (json.RawMessage, error) {
	if b.reject != "" && strings.Contains(string(data), b.reject) {
		return nil, errRejectedByBehavior
	}
	return b.benchBehavior.BeforeCreate(ctx, data, rt)
}

// TestWriteBatch_MidChunkFailureRollsBackTheWholeChunk: whatever fails inside
// a chunk — a behavior, schema validation, or a projection handler — the
// chunk leaves nothing: no event, no resource row, no projection row, no
// triple, and no After hook. Earlier chunks stay committed, and the error
// names the chunk and the item.
func TestWriteBatch_MidChunkFailureRollsBackTheWholeChunk(t *testing.T) {
	const n, chunk, failing = 10, 4, 5 // chunk 1 holds items 4..7
	errProjection := errors.New("the projection refused this resource")

	cases := []struct {
		name string
		// arrange returns the service to write through and the item function.
		arrange func(t *testing.T, e *batchBenchEnv, ids []string) (ResourceWriter, BatchItemFunc)
		wantErr error
	}{
		{
			name: "a behavior rejects a write",
			arrange: func(_ *testing.T, e *batchBenchEnv, ids []string) (ResourceWriter, BatchItemFunc) {
				svc := e.serviceWithBehavior(rejectingBehavior{benchBehavior: e.hooks, reject: "occurrence-00005"})
				return svc, func(ctx context.Context, w ResourceWriter, i int) error {
					created, err := w.Create(ctx, e.childCommand(i))
					if err != nil {
						return err
					}
					ids[i] = created.GetID()
					return nil
				}
			},
			wantErr: errRejectedByBehavior,
		},
		{
			name: "schema validation fails a write",
			arrange: func(_ *testing.T, e *batchBenchEnv, ids []string) (ResourceWriter, BatchItemFunc) {
				return e.svc, func(ctx context.Context, w ResourceWriter, i int) error {
					cmd := e.childCommand(i)
					if i == failing {
						cmd.Data = json.RawMessage(`{"name":"occurrence-00005","amount":"not a number","plan":"` + e.plan + `"}`)
					}
					created, err := w.Create(ctx, cmd)
					if err != nil {
						return err
					}
					ids[i] = created.GetID()
					return nil
				}
			},
			wantErr: ErrValidation,
		},
		{
			name: "a projection handler fails on one write's event",
			arrange: func(t *testing.T, e *batchBenchEnv, ids []string) (ResourceWriter, BatchItemFunc) {
				var failFor atomic.Value
				failFor.Store("")
				if err := domain.Subscribe(e.dispatcher, "Resource.Published",
					func(_ context.Context, env domain.EventEnvelope[entities.ResourcePublished]) error {
						if env.AggregateID == failFor.Load().(string) {
							return errProjection
						}
						return nil
					}); err != nil {
					t.Fatalf("subscribe failing handler: %v", err)
				}
				return e.svc, func(ctx context.Context, w ResourceWriter, i int) error {
					created, err := w.Create(ctx, e.childCommand(i))
					if err != nil {
						return err
					}
					ids[i] = created.GetID()
					if i == failing {
						failFor.Store(created.GetID())
					}
					return nil
				}
			},
			wantErr: errProjection,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// What the first chunk alone leaves, written one by one.
			single := newBatchBenchEnv(t, "error")
			want := single.state(t, oneByOneWriter{}.fill(t, single, chunk))

			e := newBatchBenchEnv(t, "error")
			ids := make([]string, n)
			w, write := tc.arrange(t, e, ids)
			res, err := WriteBatch(context.Background(), w, n, write, WithBatchChunkSize(chunk))

			var batchErr *BatchError
			if !errors.As(err, &batchErr) {
				t.Fatalf("WriteBatch error = %v, want a *BatchError", err)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("WriteBatch error = %v, want it to wrap %v", err, tc.wantErr)
			}
			if batchErr.Chunk != 1 || batchErr.Item != failing || batchErr.First != 4 || batchErr.Last != 7 ||
				batchErr.Committed != chunk || !batchErr.Batched {
				t.Errorf("BatchError = %+v, want chunk 1 (items 4..7) at item %d with %d committed", *batchErr, failing, chunk)
			}
			if !res.Batched || res.Written != chunk || res.Chunks != 1 {
				t.Errorf("result = %+v, want the first chunk only: %d written in 1 chunk", res, chunk)
			}

			got := e.state(t, ids[:chunk])
			// The Before hooks of the failed chunk did run; hook calls are
			// checked on their own below.
			got.Hooks = want.Hooks
			diffStates(t, "after the failed batch", want, got)
			// Nothing of the failed chunk under any identifier: the feed a
			// subscriber reads holds the first chunk's events and no more.
			for _, line := range got.Events {
				if !strings.HasPrefix(line, "occurrence/") {
					t.Errorf("the feed holds an event of a rolled-back write: %s", line)
				}
			}
			if after := e.hooks.afterCreate.Load(); after != chunk {
				t.Errorf("AfterCreate ran %d times, want %d: once per committed write and never for a rolled-back one",
					after, chunk)
			}
		})
	}
}

// TestWriteBatch_SubscribersSeeNothingUntilTheChunkCommits reads the event
// feed — what a background subscriber reads — from inside a chunk and after
// it. An open chunk's events are not in the feed; they all appear at once
// when it commits.
func TestWriteBatch_SubscribersSeeNothingUntilTheChunkCommits(t *testing.T) {
	const n, chunk = 6, 3
	e := newBatchBenchEnv(t, "error")
	feedSize := func() int {
		feed, err := e.store.ReadAfter(context.Background(), 0, 0)
		if err != nil {
			t.Fatalf("read the feed: %v", err)
		}
		count := 0
		for _, env := range feed {
			if strings.HasPrefix(env.AggregateID, "urn:"+benchChildSlug+":") {
				count++
			}
		}
		return count
	}

	var seen []int
	_, err := WriteBatch(context.Background(), e.svc, n,
		func(ctx context.Context, w ResourceWriter, i int) error {
			if _, err := w.Create(ctx, e.childCommand(i)); err != nil {
				return err
			}
			seen = append(seen, feedSize())
			return nil
		}, WithBatchChunkSize(chunk))
	if err != nil {
		t.Fatalf("WriteBatch: %v", err)
	}
	// Six events per write. Inside chunk 0 the feed is empty; inside chunk 1
	// it holds chunk 0 whole.
	want := []int{0, 0, 0, 18, 18, 18}
	if fmt.Sprint(seen) != fmt.Sprint(want) {
		t.Errorf("feed sizes seen from inside the chunks = %v, want %v", seen, want)
	}
	if got := feedSize(); got != 36 {
		t.Errorf("feed size after the batch = %d, want 36", got)
	}
}

// hookProbe records what each hook could see when it ran.
type hookProbe struct {
	entities.DefaultBehavior
	repo repositories.ResourceRepository

	mu                    sync.Mutex
	beforeCreateSeen      int
	afterCreateRowVisible []bool
	afterCreateInTx       []bool
	afterCreateOrder      []string
}

func (p *hookProbe) BeforeCreate(
	_ context.Context, data json.RawMessage, _ *entities.ResourceType,
) (json.RawMessage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.beforeCreateSeen++
	return data, nil
}

func (p *hookProbe) AfterCreate(ctx context.Context, res *entities.Resource) error {
	_, err := p.repo.FindByID(ctx, res.GetID())
	p.mu.Lock()
	defer p.mu.Unlock()
	p.afterCreateRowVisible = append(p.afterCreateRowVisible, err == nil)
	p.afterCreateInTx = append(p.afterCreateInTx, subscriptions.TxFromContext(ctx) != nil)
	p.afterCreateOrder = append(p.afterCreateOrder, res.GetID())
	return nil
}

// TestWriteBatch_BehaviorsRunPerWrite: every write in a batch runs its Before
// hooks when it is made, and its After hook once its chunk has committed — in
// write order, able to read the row it follows, and outside the transaction.
func TestWriteBatch_BehaviorsRunPerWrite(t *testing.T) {
	const n, chunk = 5, 2
	e := newBatchBenchEnv(t, "error")
	probe := &hookProbe{repo: e.repo}
	svc := e.serviceWithBehavior(probe)

	var beforeSeenAtWrite []int
	ids := make([]string, n)
	_, err := WriteBatch(context.Background(), svc, n,
		func(ctx context.Context, w ResourceWriter, i int) error {
			created, err := w.Create(ctx, e.childCommand(i))
			if err != nil {
				return err
			}
			ids[i] = created.GetID()
			probe.mu.Lock()
			beforeSeenAtWrite = append(beforeSeenAtWrite, probe.beforeCreateSeen)
			afterSoFar := len(probe.afterCreateOrder)
			probe.mu.Unlock()
			// An After hook never runs before its chunk commits: at item i,
			// only the hooks of the chunks before it have run.
			if want := (i / chunk) * chunk; afterSoFar != want {
				t.Errorf("at item %d, AfterCreate had run %d times, want %d", i, afterSoFar, want)
			}
			return nil
		}, WithBatchChunkSize(chunk))
	if err != nil {
		t.Fatalf("WriteBatch: %v", err)
	}
	if fmt.Sprint(beforeSeenAtWrite) != "[1 2 3 4 5]" {
		t.Errorf("BeforeCreate calls seen right after each write = %v, want one more per write", beforeSeenAtWrite)
	}
	if fmt.Sprint(probe.afterCreateOrder) != fmt.Sprint(ids) {
		t.Errorf("AfterCreate order = %v, want the write order %v", probe.afterCreateOrder, ids)
	}
	for i := range n {
		if !probe.afterCreateRowVisible[i] {
			t.Errorf("AfterCreate of item %d could not read the row its write projected", i)
		}
		if probe.afterCreateInTx[i] {
			t.Errorf("AfterCreate of item %d ran with the chunk's transaction still on its context", i)
		}
	}
}

// plainWriter is a ResourceWriter with no batch capability: what a preset is
// handed by a writer that does not offer one.
type plainWriter struct{ inner ResourceWriter }

func (p plainWriter) Create(ctx context.Context, cmd CreateResourceCommand) (*entities.Resource, error) {
	return p.inner.Create(ctx, cmd)
}

func (p plainWriter) Update(ctx context.Context, cmd UpdateResourceCommand) (*entities.Resource, error) {
	return p.inner.Update(ctx, cmd)
}

func (p plainWriter) Delete(ctx context.Context, cmd DeleteResourceCommand) error {
	return p.inner.Delete(ctx, cmd)
}

// unavailableTransactor is a store that cannot run a group of writes in one
// transaction (an in-memory SQLite database, say).
type unavailableTransactor struct{ called atomic.Int64 }

func (*unavailableTransactor) Available() bool { return false }

func (u *unavailableTransactor) InTransaction(context.Context, func(context.Context) error) error {
	u.called.Add(1)
	return errors.New("this store has no transaction to offer")
}

// TestWriteBatch_FallsBackToOneByOneWhenNotOffered: with no batch capability
// — a writer that does not implement it, a service wired without a
// transactor, or a store that cannot batch — the same call writes one by one,
// leaves the same state, and says so in its result. A failure then leaves the
// items before it written, and the error says how many.
func TestWriteBatch_FallsBackToOneByOneWhenNotOffered(t *testing.T) {
	const n, chunk = 6, 4
	unavailable := &unavailableTransactor{}
	writers := []struct {
		name   string
		writer func(e *batchBenchEnv) ResourceWriter
	}{
		{"a writer without the capability", func(e *batchBenchEnv) ResourceWriter { return plainWriter{e.svc} }},
		{"a service wired without a transactor", func(e *batchBenchEnv) ResourceWriter { return e.serviceWith(nil) }},
		{"a store that cannot batch", func(e *batchBenchEnv) ResourceWriter { return e.serviceWith(unavailable) }},
	}
	for _, tc := range writers {
		t.Run(tc.name, func(t *testing.T) {
			single := newBatchBenchEnv(t, "error")
			want := single.state(t, oneByOneWriter{}.fill(t, single, n))

			e := newBatchBenchEnv(t, "error")
			ids, res, err := fillBatched(e, tc.writer(e), n, chunk)
			if err != nil {
				t.Fatalf("WriteBatch: %v", err)
			}
			if res.Batched || res.Written != n || res.Chunks != 0 {
				t.Errorf("result = %+v, want %d written one by one (not batched, no chunk)", res, n)
			}
			diffStates(t, "after the fill", want, e.state(t, ids))
			if unavailable.called.Load() != 0 {
				t.Error("a store that reports it cannot batch was asked for a transaction")
			}
		})
	}

	t.Run("a failure leaves the earlier items written", func(t *testing.T) {
		e := newBatchBenchEnv(t, "error")
		boom := errors.New("item 3 cannot be written")
		ids := make([]string, n)
		res, err := WriteBatch(context.Background(), plainWriter{e.svc}, n,
			func(ctx context.Context, w ResourceWriter, i int) error {
				if i == 3 {
					return boom
				}
				created, err := w.Create(ctx, e.childCommand(i))
				if err != nil {
					return err
				}
				ids[i] = created.GetID()
				return nil
			}, WithBatchChunkSize(chunk))
		var batchErr *BatchError
		if !errors.As(err, &batchErr) || !errors.Is(err, boom) {
			t.Fatalf("WriteBatch error = %v, want a *BatchError wrapping the item's error", err)
		}
		if batchErr.Batched || batchErr.Item != 3 || batchErr.Committed != 3 {
			t.Errorf("BatchError = %+v, want item 3 with 3 committed, not batched", *batchErr)
		}
		if res.Written != 3 || res.Batched {
			t.Errorf("result = %+v, want 3 written one by one", res)
		}
		if got := len(e.state(t, ids[:3]).Resources); got != 3 {
			t.Errorf("%d resource rows after the failure, want the 3 written before it", got)
		}
	})
}

// TestWriteBatch_APoolOfOneConnectionWritesOneByOne: on a handle whose pool
// allows one connection, a chunk would hold that connection, and the first
// write's type lookup — a read through the pool — would wait for it until its
// ctx ends. The transactor reports such a pool as one that cannot batch, so
// the batch is written one by one and leaves what one-by-one writes leave. The
// pool is read on every batch: one narrowed after the transactor was built is
// seen too, and one widened again gets its chunks back.
func TestWriteBatch_APoolOfOneConnectionWritesOneByOne(t *testing.T) {
	const n, chunk = 3, 2
	// A healthy batch of three items ends in milliseconds. The ctx is what
	// ends a write that waits for its own chunk's connection, and the wait
	// below is for a read that would ignore it: a deadlock fails this test
	// instead of hanging the suite.
	const itemsDeadline, hung = 20 * time.Second, time.Minute
	fill := func(t *testing.T, e *batchBenchEnv, w ResourceWriter) ([]string, BatchResult) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), itemsDeadline)
		defer cancel()
		type outcome struct {
			res BatchResult
			err error
		}
		ids := make([]string, n)
		done := make(chan outcome, 1)
		go func() {
			res, err := WriteBatch(ctx, w, n,
				func(ctx context.Context, w ResourceWriter, i int) error {
					created, err := w.Create(ctx, e.childCommand(i))
					if err != nil {
						return err
					}
					ids[i] = created.GetID()
					return nil
				}, WithBatchChunkSize(chunk))
			done <- outcome{res, err}
		}()
		select {
		case got := <-done:
			if got.err != nil {
				t.Fatalf("WriteBatch: %v (result %+v)", got.err, got.res)
			}
			return ids, got.res
		case <-time.After(hung):
			t.Fatalf("WriteBatch did not return within %s", hung)
			return nil, BatchResult{}
		}
	}
	cases := []struct {
		name string
		// narrowFirst sets the pool's limit before the transactor is built,
		// as a handle that was opened that way; otherwise after it.
		narrowFirst bool
	}{
		{"the pool allows one connection when the transactor is built", true},
		{"the pool is narrowed to one connection after the transactor is built", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			single := newBatchBenchEnv(t, "error")
			want := single.state(t, oneByOneWriter{}.fill(t, single, n))

			dsn := filepath.Join(t.TempDir(), "one_connection.db")
			e := newBatchBenchEnvOn(t, "error", dsn)
			pool, err := e.db.DB()
			if err != nil {
				t.Fatalf("get the pool: %v", err)
			}
			if tc.narrowFirst {
				pool.SetMaxOpenConns(1)
			}
			transactor := gormprov.NewWriteTransactor(e.db, dsn, nil)
			pool.SetMaxOpenConns(1)

			ids, res := fill(t, e, e.serviceWith(transactor))
			if res.Batched || res.Written != n || res.Chunks != 0 {
				t.Errorf("result = %+v, want %d written one by one (not batched, no chunk)", res, n)
			}
			diffStates(t, "after the fill", want, e.state(t, ids))
			if transactor.Available() {
				t.Error("the transactor reports a pool of one connection as able to batch")
			}
			if !strings.Contains(transactor.Reason(), "one connection") {
				t.Errorf("Reason() = %q, want it to name the pool of one connection", transactor.Reason())
			}
		})
	}

	t.Run("a pool widened again batches", func(t *testing.T) {
		dsn := filepath.Join(t.TempDir(), "widened.db")
		e := newBatchBenchEnvOn(t, "error", dsn)
		pool, err := e.db.DB()
		if err != nil {
			t.Fatalf("get the pool: %v", err)
		}
		pool.SetMaxOpenConns(1)
		transactor := gormprov.NewWriteTransactor(e.db, dsn, nil)
		pool.SetMaxOpenConns(10)

		_, res := fill(t, e, e.serviceWith(transactor))
		if !res.Batched || res.Written != n || res.Chunks != 2 {
			t.Errorf("result = %+v, want %d written in 2 batched chunks", res, n)
		}
	})
}

// TestWriteBatch_ThroughTheBehaviorWriter: the writer a behavior is handed
// (BehaviorServices.Writer) offers the batch when the service behind it does,
// and writes one by one when it does not.
func TestWriteBatch_ThroughTheBehaviorWriter(t *testing.T) {
	const n, chunk = 5, 2
	t.Run("the service offers batches", func(t *testing.T) {
		e := newBatchBenchEnv(t, "error")
		lazy := newLazyResourceWriter()
		if err := lazy.SetTarget(e.svc); err != nil {
			t.Fatalf("wire the writer: %v", err)
		}
		if _, ok := ResourceWriter(lazy).(ResourceBatchWriter); !ok {
			t.Fatal("the behavior writer does not offer ResourceBatchWriter")
		}
		_, res, err := fillBatched(e, lazy, n, chunk)
		if err != nil {
			t.Fatalf("WriteBatch: %v", err)
		}
		if !res.Batched || res.Chunks != 3 || res.Written != n {
			t.Errorf("result = %+v, want %d written in 3 chunks", res, n)
		}
	})
	t.Run("the target offers none", func(t *testing.T) {
		e := newBatchBenchEnv(t, "error")
		lazy := newLazyResourceWriter()
		if err := lazy.SetTarget(plainWriter{e.svc}); err != nil {
			t.Fatalf("wire the writer: %v", err)
		}
		_, res, err := fillBatched(e, lazy, n, chunk)
		if err != nil {
			t.Fatalf("WriteBatch: %v", err)
		}
		if res.Batched || res.Written != n {
			t.Errorf("result = %+v, want %d written one by one", res, n)
		}
	})
	t.Run("before wiring", func(t *testing.T) {
		lazy := newLazyResourceWriter()
		_, err := lazy.WriteBatch(context.Background(), 1,
			func(context.Context, ResourceWriter, int) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "before wiring") {
			t.Errorf("WriteBatch before wiring = %v, want the wiring error", err)
		}
	})
}

// TestWriteBatch_UpdatesAndDeletesJoinTheChunk: an update and a delete of
// resources that existed before the batch run in the chunk like a create
// does, and leave what the same writes leave one by one.
func TestWriteBatch_UpdatesAndDeletesJoinTheChunk(t *testing.T) {
	const n = 4
	run := func(t *testing.T, batched bool) (benchState, BatchResult) {
		e := newBatchBenchEnv(t, "error")
		ids := oneByOneWriter{}.fill(t, e, n)
		write := func(ctx context.Context, w ResourceWriter, i int) error {
			if i == n-1 {
				return w.Delete(ctx, DeleteResourceCommand{ID: ids[i]})
			}
			// Move the line reference and change the amount: a triple is
			// deleted, another created, and the row rewritten.
			data := fmt.Sprintf(`{"name":"occurrence-%05d","amount":7,"plan":%q,"line":%q}`,
				i, e.plan, e.lines[(i+1)%len(e.lines)])
			_, err := w.Update(ctx, UpdateResourceCommand{ID: ids[i], Data: json.RawMessage(data)})
			return err
		}
		w := e.svc
		if !batched {
			w = plainWriter{e.svc}
		}
		res, err := WriteBatch(context.Background(), w, n, write)
		if err != nil {
			t.Fatalf("WriteBatch: %v", err)
		}
		return e.state(t, ids), res
	}
	want, _ := run(t, false)
	got, res := run(t, true)
	if !res.Batched || res.Chunks != 1 {
		t.Errorf("result = %+v, want one batched chunk", res)
	}
	if len(got.Resources) != n-1 {
		t.Errorf("%d resource rows after the batch, want %d", len(got.Resources), n-1)
	}
	diffStates(t, "after the updates and the delete", want, got)
}

// TestWriteBatch_ABatchInsideABatchJoinsIt: a batch started from inside
// another one opens no transaction of its own. Its writes join the open chunk
// and are rolled back with it.
func TestWriteBatch_ABatchInsideABatchJoinsIt(t *testing.T) {
	e := newBatchBenchEnv(t, "error")
	transactions := &countingTransactor{WriteTransactor: e.batches}
	svc := e.serviceWith(transactions)
	boom := errors.New("the outer item fails after its inner batch")

	_, err := svc.(ResourceBatchWriter).WriteBatch(context.Background(), 1,
		func(ctx context.Context, w ResourceWriter, _ int) error {
			inner, err := WriteBatch(ctx, w, 3, func(ctx context.Context, w ResourceWriter, i int) error {
				_, err := w.Create(ctx, e.childCommand(i))
				return err
			})
			if err != nil {
				return err
			}
			if inner.Batched || inner.Written != 3 {
				t.Errorf("inner result = %+v, want 3 written into the enclosing chunk, not a batch of its own", inner)
			}
			return boom
		})
	if !errors.Is(err, boom) {
		t.Fatalf("WriteBatch error = %v, want the outer item's error", err)
	}
	if got := transactions.begun.Load(); got != 1 {
		t.Errorf("store transactions begun = %d, want 1: the inner batch joins the outer chunk", got)
	}
	state := e.state(t, nil)
	if len(state.Resources)+len(state.Triples)+len(state.Events) != 0 {
		t.Errorf("the rolled-back chunk left %d rows, %d triples, %d events; want none",
			len(state.Resources), len(state.Triples), len(state.Events))
	}
}

// TestWriteBatch_RefusesATransactionItDidNotOpen: a context that carries a
// store transaction which is not a chunk's — a subscriber's batch, or one the
// caller attached — gets no batch, through any writer. A write made under it
// would join the transaction while its projection, which reads the write's
// events on another connection, could not see them: the event would commit
// with no resource row, and its After hook would run before the commit. So
// the call is refused before the item function runs, and leaves nothing.
func TestWriteBatch_RefusesATransactionItDidNotOpen(t *testing.T) {
	const n = 3
	writers := []struct {
		name   string
		writer func(t *testing.T, svc ResourceService) ResourceWriter
	}{
		{"the service", func(_ *testing.T, svc ResourceService) ResourceWriter { return svc }},
		{"the behavior writer", func(t *testing.T, svc ResourceService) ResourceWriter {
			lazy := newLazyResourceWriter()
			if err := lazy.SetTarget(svc); err != nil {
				t.Fatalf("wire the writer: %v", err)
			}
			return lazy
		}},
		{"a writer without the capability", func(_ *testing.T, svc ResourceService) ResourceWriter {
			return plainWriter{svc}
		}},
	}
	for _, tc := range writers {
		t.Run(tc.name, func(t *testing.T) {
			e := newBatchBenchEnv(t, "error")
			probe := &hookProbe{repo: e.repo}
			w := tc.writer(t, e.serviceWithBehavior(probe))

			var res BatchResult
			var batchErr error
			called := 0
			// The caller's own transaction on the context, as a subscriber's
			// batch hands one to its handlers. It commits whatever WriteBatch
			// answered.
			txErr := e.batches.InTransaction(context.Background(), func(txCtx context.Context) error {
				res, batchErr = WriteBatch(txCtx, w, n, func(ctx context.Context, w ResourceWriter, i int) error {
					called++
					_, err := w.Create(ctx, e.childCommand(i))
					return err
				})
				return nil
			})
			if txErr != nil {
				t.Fatalf("the caller's transaction: %v", txErr)
			}
			if !errors.Is(batchErr, ErrWriteBatchInTransaction) {
				t.Errorf("WriteBatch under a transaction it did not open returned %v (result %+v), want ErrWriteBatchInTransaction",
					batchErr, res)
			}
			if called != 0 || res != (BatchResult{}) {
				t.Errorf("the item function ran %d times and the result is %+v; want a refusal before any write", called, res)
			}
			state := e.state(t, nil)
			if len(state.Events)+len(state.Resources)+len(state.Projections)+len(state.Triples) != 0 {
				t.Errorf("after the caller's commit: %d events, %d resource rows, %d projection rows, %d triples; want none",
					len(state.Events), len(state.Resources), len(state.Projections), len(state.Triples))
			}
			inTx := 0
			for _, in := range probe.afterCreateInTx {
				if in {
					inTx++
				}
			}
			if len(probe.afterCreateOrder) != 0 {
				t.Errorf("%d After hooks ran, %d of them inside the caller's transaction, before its commit; want none",
					len(probe.afterCreateOrder), inTx)
			}
			e.assertGateFree(t)
		})
	}
}

// TestWriteBatch_SQLiteGatedWriterAndReaderRunBesideIt: while a batch holds
// the SQLite writer chunk by chunk, another request-path writer queues at the
// write gate between chunks and a reader keeps reading. Nobody sees "database
// is locked", and everything lands.
func TestWriteBatch_SQLiteGatedWriterAndReaderRunBesideIt(t *testing.T) {
	const n, chunk, others = 60, 10, 20
	e := newBatchBenchEnv(t, "error")
	ctx := context.Background()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 3)

	// A request-path writer: ordinary one-by-one creates of another type.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range others {
			_, err := e.svc.Create(ctx, CreateResourceCommand{
				TypeSlug: "category", Data: json.RawMessage(fmt.Sprintf(`{"name":"concurrent-%d"}`, i)),
			})
			if err != nil {
				errs <- fmt.Errorf("concurrent writer, create %d: %w", i, err)
				return
			}
		}
	}()
	// A reader: lists the children the batch is writing, until told to stop.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := e.repo.FindAllByType(ctx, benchChildSlug, "", 50, repositories.SortOptions{}, nil); err != nil {
				errs <- fmt.Errorf("concurrent reader: %w", err)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	ids, res, err := fillBatched(e, e.svc, n, chunk)
	close(stop)
	wg.Wait()
	close(errs)
	for other := range errs {
		t.Error(other)
	}
	if err != nil {
		t.Fatalf("WriteBatch beside a writer and a reader: %v", err)
	}
	if !res.Batched || res.Written != n || res.Chunks != n/chunk {
		t.Errorf("result = %+v, want %d written in %d chunks", res, n, n/chunk)
	}
	if got := len(e.state(t, ids).Resources); got != n {
		t.Errorf("%d children after the batch, want %d", got, n)
	}
	var categories int64
	if err := e.db.Raw("SELECT COUNT(*) FROM resources WHERE type_slug = 'category' AND data LIKE '%concurrent-%'").
		Scan(&categories).Error; err != nil {
		t.Fatalf("count the concurrent writer's rows: %v", err)
	}
	if categories != others {
		t.Errorf("the concurrent writer left %d rows, want %d", categories, others)
	}
}

// TestWriteBatch_RejectsABadCall: a nil item function and a negative count
// are refused before anything is written.
func TestWriteBatch_RejectsABadCall(t *testing.T) {
	e := newBatchBenchEnv(t, "error")
	if _, err := WriteBatch(context.Background(), e.svc, 1, nil); err == nil {
		t.Error("a nil item function was accepted")
	}
	if _, err := WriteBatch(context.Background(), e.svc, -1,
		func(context.Context, ResourceWriter, int) error { return nil }); err == nil {
		t.Error("a negative item count was accepted")
	}
	if _, err := WriteBatch(context.Background(), nil, 1,
		func(context.Context, ResourceWriter, int) error { return nil }); err == nil {
		t.Error("a nil writer was accepted")
	}
}

// TestWriteBatch_Postgres runs the batch on PostgreSQL: a fill and a delete in
// chunks leave what the same writes leave one by one, and a chunk that fails
// half-way leaves nothing. It needs a server named by TEST_POSTGRES_DSN and
// skips without one; each environment gets a database of its own.
func TestWriteBatch_Postgres(t *testing.T) {
	admin := os.Getenv("TEST_POSTGRES_DSN")
	if admin == "" {
		t.Skip("TEST_POSTGRES_DSN not set — the PostgreSQL batch test is skipped")
	}
	fresh := func(t *testing.T) *batchBenchEnv {
		t.Helper()
		dsn, err := testpg.FreshDatabase(t, admin, "weos_write_batch")
		if err != nil {
			t.Fatalf("create a PostgreSQL database: %v", err)
		}
		return newBatchBenchEnvOn(t, "error", dsn)
	}
	const n, chunk = 9, 4

	t.Run("a fill and a delete match one by one", func(t *testing.T) {
		single, batched := fresh(t), fresh(t)
		singleIDs := oneByOneWriter{}.fill(t, single, n)
		ids, res, err := fillBatched(batched, batched.svc, n, chunk)
		if err != nil {
			t.Fatalf("WriteBatch: %v", err)
		}
		if !res.Batched || res.Chunks != 3 {
			t.Errorf("result = %+v, want 3 batched chunks", res)
		}
		diffStates(t, "after the fill", single.state(t, singleIDs), batched.state(t, ids))
		oneByOneWriter{}.remove(t, single, singleIDs)
		batchedWriter{chunk: chunk}.remove(t, batched, ids)
		diffStates(t, "after the delete", single.state(t, singleIDs), batched.state(t, ids))
	})

	t.Run("a failed chunk leaves nothing", func(t *testing.T) {
		e := fresh(t)
		boom := errors.New("item 6 cannot be written")
		ids := make([]string, n)
		res, err := WriteBatch(context.Background(), e.svc, n,
			func(ctx context.Context, w ResourceWriter, i int) error {
				if i == 6 {
					return boom
				}
				created, err := w.Create(ctx, e.childCommand(i))
				if err != nil {
					return err
				}
				ids[i] = created.GetID()
				return nil
			}, WithBatchChunkSize(chunk))
		if !errors.Is(err, boom) || res.Written != chunk {
			t.Fatalf("WriteBatch = %+v, %v; want the first chunk written and the item's error", res, err)
		}
		state := e.state(t, ids[:chunk])
		if len(state.Resources) != chunk || len(state.Triples) != 4*chunk || len(state.Events) != 6*chunk {
			t.Errorf("after the failed chunk: %d rows, %d triples, %d events; want %d, %d, %d",
				len(state.Resources), len(state.Triples), len(state.Events), chunk, 4*chunk, 6*chunk)
		}
	})
}
