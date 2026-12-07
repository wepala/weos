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
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	gormprov "github.com/wepala/weos/v3/infrastructure/database/gorm"
	"github.com/wepala/weos/v3/internal/config"

	esapp "github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"go.uber.org/fx"
	"gorm.io/gorm"
)

// This file is the measurement harness for wm-l8jtn8: what does a resource
// write cost in CPU, and how much of that does writing in batches remove?
//
// It writes N dependent child resources (each with four references, so each
// write is a Resource.Created, four Triple.Created and a Resource.Published)
// and then deletes them, on a FILE SQLite database opened the way the server
// opens it (core's own pragmas, the write gate), through the real resource
// service and the real synchronous projection handlers. It does so twice:
//
//   - one by one: a ResourceService call per resource, each committing and
//     projecting on its own;
//   - in batches: the same calls inside WriteBatch (resource_batch.go), which
//     puts a chunk's event appends and its projections in one transaction.
//
// and records CPU-seconds per resource (user+sys, from getrusage) beside the
// wall time. CPU is the number that matters on a small shared-core host, where
// a write is CPU-bound; wall time on a fast workstation says little about it.
//
// The two paths must leave the SAME database: the same resource rows, the same
// projection rows, the same triples, the same events in the same feed order
// with the same transaction grouping, and the same behavior hook calls. The
// harness asserts that after the fill and again after the delete, with the
// random identifiers and the timestamps normalized away.
//
// The comparison always runs, at a small size, as an ordinary test (its
// server-assembly variants are skipped under -short). The measurement is
// opt-in:
//
//	WEOS_BATCH_BENCH=1 go test ./application -run TestBatchScopeCPU -v
//
//	WEOS_BATCH_BENCH_N=500          resources per run
//	WEOS_BATCH_BENCH_CHUNK=100      writes per batch
//	WEOS_BATCH_BENCH_RUNS=3         runs per path
//	WEOS_BATCH_BENCH_LOG_LEVEL=info the server's default; info logs every projection
//	WEOS_BATCH_BENCH_SERVER=1       run on the server's assembly (application.Module)
//	WEOS_BATCH_BENCH_SUBSCRIBERS=1  …with its background subscriber groups running,
//	                                and each phase measured until they have caught up
//	WEOS_BATCH_BENCH_PROFILE_DIR=…  write a CPU profile per path and phase
//	WEOS_BATCH_BENCH_JSON=…         write the results as JSON

const (
	benchChildSlug  = "occurrence"
	benchChildTable = "occurrences"
)

// benchBehavior counts the hooks the resource service runs for the child type,
// so the harness can show a batched write still runs every one of them.
type benchBehavior struct {
	entities.DefaultBehavior
	beforeCreate, beforeCreateCommit, afterCreate atomic.Int64
	beforeDelete, afterDelete                     atomic.Int64
}

func (b *benchBehavior) BeforeCreate(
	_ context.Context, data json.RawMessage, _ *entities.ResourceType,
) (json.RawMessage, error) {
	b.beforeCreate.Add(1)
	return data, nil
}

func (b *benchBehavior) BeforeCreateCommit(context.Context, *entities.Resource) error {
	b.beforeCreateCommit.Add(1)
	return nil
}

func (b *benchBehavior) AfterCreate(context.Context, *entities.Resource) error {
	b.afterCreate.Add(1)
	return nil
}

func (b *benchBehavior) BeforeDelete(context.Context, *entities.Resource) error {
	b.beforeDelete.Add(1)
	return nil
}

func (b *benchBehavior) AfterDelete(context.Context, *entities.Resource) error {
	b.afterDelete.Add(1)
	return nil
}

func (b *benchBehavior) counts() [5]int64 {
	return [5]int64{
		b.beforeCreate.Load(), b.beforeCreateCommit.Load(), b.afterCreate.Load(),
		b.beforeDelete.Load(), b.afterDelete.Load(),
	}
}

// batchBenchEnv is the real synchronous projection stack on a file-backed
// SQLite database, plus the reference data the child resources point at.
type batchBenchEnv struct {
	db         *gorm.DB
	store      domain.EventStore
	dispatcher *domain.EventDispatcher
	repo       repositories.ResourceRepository
	typeRepo   repositories.ResourceTypeRepository
	tripleRepo repositories.TripleRepository
	projMgr    repositories.ProjectionManager
	logger     entities.Logger
	hooks      *benchBehavior
	// batches is the server's own transactor for the database.
	batches repositories.WriteTransactor
	// svc is the writer the paths write through: the resource service as the
	// server wires it, which offers batches. In the server assembly
	// (newServerBenchEnv) it is the writer a behavior is handed,
	// BehaviorServices.Writer.
	svc ResourceWriter
	// drain waits until the background subscribers have read the whole event
	// feed. It does nothing in an environment that runs none.
	drain func(tb testing.TB)

	// labels maps every generated identifier to a stable name, so two runs
	// with different random identifiers can be compared.
	labels map[string]string
	plan   string
	lines  []string
	cats   []string
	accts  []string
}

func newBatchBenchEnv(tb testing.TB, logLevel string) *batchBenchEnv {
	tb.Helper()
	// A bare path: core adds its own pragmas (busy_timeout, WAL, immediate
	// transactions) and installs the write gate, as it does for the server.
	return newBatchBenchEnvOn(tb, logLevel, filepath.Join(tb.TempDir(), "batch_bench.db"))
}

// newBatchBenchEnvOn is newBatchBenchEnv on the database dsn names: a SQLite
// file, or a PostgreSQL database.
func newBatchBenchEnvOn(tb testing.TB, logLevel, dsn string) *batchBenchEnv {
	tb.Helper()

	var rt ReprojectRuntime
	env := &batchBenchEnv{hooks: &benchBehavior{}, labels: map[string]string{}, drain: func(testing.TB) {}}
	app := fx.New(
		fx.NopLogger,
		ReprojectModule(config.Config{DatabaseDSN: dsn, LogLevel: logLevel}),
		fx.Populate(&rt),
		fx.Populate(&env.db, &env.repo, &env.typeRepo, &env.tripleRepo, &env.projMgr),
	)
	startCtx, cancel := context.WithTimeout(context.Background(), fx.DefaultTimeout)
	defer cancel()
	if err := app.Start(startCtx); err != nil {
		tb.Fatalf("start projection runtime: %v", err)
	}
	tb.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), fx.DefaultTimeout)
		defer stopCancel()
		if err := app.Stop(stopCtx); err != nil {
			tb.Logf("stop projection runtime: %v", err)
		}
	})
	env.store, env.dispatcher, env.logger = rt.EventStore, rt.Dispatcher, rt.Logger

	if !config.IsPostgresDSN(dsn) {
		var mode string
		if err := env.db.Raw("PRAGMA journal_mode").Scan(&mode).Error; err != nil {
			tb.Fatalf("read journal mode: %v", err)
		}
		if !strings.EqualFold(mode, "wal") {
			tb.Fatalf("journal mode = %q, want wal: the harness must run on the pragmas the server applies", mode)
		}
	}

	env.batches = gormprov.NewWriteTransactor(env.db, dsn, nil)
	if !env.batches.Available() {
		tb.Fatal("the write transactor is not available on this database")
	}
	env.svc = env.serviceWith(env.batches)
	env.seedTypes(tb)
	env.seedParents(tb)
	return env
}

// newServerBenchEnv is the same workload on the SERVER's own assembly
// (application.Module) instead of the narrow projection stack: the resource
// service fx builds, the notifying event store, and — when workers is set —
// the background subscriber groups running in process (display values, event
// references, the lexical index), as `serve` runs them. The paths write
// through BehaviorServices.Writer, captured by a preset's behavior factory,
// which is the writer a preset has.
func newServerBenchEnv(tb testing.TB, logLevel string, workers bool) *batchBenchEnv {
	tb.Helper()
	cfg := config.Default()
	cfg.DatabaseDSN = filepath.Join(tb.TempDir(), "batch_bench_server.db")
	cfg.LogLevel = logLevel
	cfg.Storage.LocalPath = tb.TempDir()
	cfg.Worker.RunInProcess = workers

	env := &batchBenchEnv{hooks: &benchBehavior{}, labels: map[string]string{}, drain: func(testing.TB) {}}
	registry := NewPresetRegistry()
	registry.MustAdd(PresetDefinition{
		Name: "batch-bench",
		Behaviors: map[string]BehaviorFactory{
			benchChildSlug: func(services BehaviorServices) entities.ResourceBehavior {
				env.svc = services.Writer
				return env.hooks
			},
		},
	})
	var manager *Manager
	app := fx.New(
		fx.NopLogger,
		Module(cfg, registry),
		fx.Populate(&env.db, &env.repo, &env.typeRepo, &env.tripleRepo, &env.projMgr, &env.batches),
		fx.Populate(&env.store, &env.dispatcher, &env.logger, &manager),
	)
	startCtx, cancel := context.WithTimeout(context.Background(), fx.DefaultTimeout)
	defer cancel()
	if err := app.Start(startCtx); err != nil {
		tb.Fatalf("start the server assembly: %v", err)
	}
	tb.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), fx.DefaultTimeout)
		defer stopCancel()
		if err := app.Stop(stopCtx); err != nil {
			tb.Logf("stop the server assembly: %v", err)
		}
	})
	if env.svc == nil {
		tb.Fatal("the preset's behavior factory was not handed a writer")
	}
	if workers {
		groups := manager.Names()
		tb.Logf("background subscriber groups running: %v", groups)
		env.drain = func(tb testing.TB) { env.waitForSubscribers(tb, groups) }
	}
	env.seedTypes(tb)
	env.seedParents(tb)
	env.drain(tb)
	return env
}

// waitForSubscribers returns once every named subscriber group's checkpoint
// has reached the head of the event feed.
func (e *batchBenchEnv) waitForSubscribers(tb testing.TB, groups []string) {
	tb.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		var head int64
		if err := e.db.Raw("SELECT COALESCE(MAX(position), 0) FROM events").Scan(&head).Error; err != nil {
			tb.Fatalf("read the feed head: %v", err)
		}
		var caughtUp int64
		if err := e.db.Raw("SELECT COUNT(*) FROM subscriber_checkpoints WHERE subscriber IN ? AND position >= ?",
			groups, head).Scan(&caughtUp).Error; err != nil {
			tb.Fatalf("read the subscriber checkpoints: %v", err)
		}
		if int(caughtUp) == len(groups) {
			return
		}
		if time.Now().After(deadline) {
			tb.Fatalf("background subscribers did not reach the feed head %d: %d of %d caught up", head, caughtUp, len(groups))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// serviceWith returns a resource service over the environment whose batches
// run through batches (nil: no batch capability in the store).
func (e *batchBenchEnv) serviceWith(batches repositories.WriteTransactor) ResourceService {
	return NewResourceServiceForTestWithBatches(e.repo, e.typeRepo, e.tripleRepo, e.store, e.dispatcher,
		e.logger, ResourceBehaviorRegistry{benchChildSlug: e.hooks}, batches)
}

// serviceWithBehavior returns a batch-capable resource service whose child
// type runs behavior instead of the counting hooks.
func (e *batchBenchEnv) serviceWithBehavior(behavior entities.ResourceBehavior) ResourceService {
	return NewResourceServiceForTestWithBatches(e.repo, e.typeRepo, e.tripleRepo, e.store, e.dispatcher,
		e.logger, ResourceBehaviorRegistry{benchChildSlug: behavior}, e.batches)
}

func (e *batchBenchEnv) seedTypes(tb testing.TB) {
	tb.Helper()
	ldCtx := json.RawMessage(`{"@vocab":"https://example.com/ns#"}`)
	named := json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`)
	child := json.RawMessage(`{"type":"object","required":["name","plan"],"properties":{` +
		`"name":{"type":"string"},` +
		`"amount":{"type":"number"},` +
		`"dueDate":{"type":"string"},` +
		`"plan":{"type":"string","x-resource-type":"plan","x-display-property":"name"},` +
		`"line":{"type":"string","x-resource-type":"plan-line","x-display-property":"name"},` +
		`"category":{"type":"string","x-resource-type":"category","x-display-property":"name"},` +
		`"account":{"type":"string","x-resource-type":"ledger-account","x-display-property":"name"}}}`)
	types := []struct {
		name, slug string
		schema     json.RawMessage
	}{
		{"Plan", "plan", named},
		{"Plan line", "plan-line", named},
		{"Category", "category", named},
		{"Ledger account", "ledger-account", named},
		{"Occurrence", benchChildSlug, child},
	}
	for _, def := range types {
		entity, err := new(entities.ResourceType).With(def.name, def.slug, "", ldCtx, def.schema)
		if err != nil {
			tb.Fatalf("build resource type %s: %v", def.slug, err)
		}
		uow := esapp.NewSimpleUnitOfWork(e.store, e.dispatcher)
		if err := uow.Track(entity); err != nil {
			tb.Fatalf("track resource type %s: %v", def.slug, err)
		}
		if err := uow.Commit(context.Background()); err != nil {
			tb.Fatalf("commit resource type %s: %v", def.slug, err)
		}
		if !e.projMgr.HasProjectionTable(def.slug) {
			tb.Fatalf("resource type %s has no projection table after its create", def.slug)
		}
	}
	if got := e.projMgr.TableName(benchChildSlug); got != benchChildTable {
		tb.Fatalf("child projection table = %q, want %q", got, benchChildTable)
	}
}

func (e *batchBenchEnv) seedParents(tb testing.TB) {
	tb.Helper()
	create := func(slug, name string) string {
		res, err := e.svc.Create(context.Background(), CreateResourceCommand{
			TypeSlug: slug, Data: json.RawMessage(fmt.Sprintf(`{"name":%q}`, name)),
		})
		if err != nil {
			tb.Fatalf("create %s %q: %v", slug, name, err)
		}
		e.labels[res.GetID()] = slug + "/" + name
		return res.GetID()
	}
	e.plan = create("plan", "three-year-plan")
	for i := range 4 {
		e.lines = append(e.lines, create("plan-line", "line-"+strconv.Itoa(i)))
	}
	for i := range 3 {
		e.cats = append(e.cats, create("category", "category-"+strconv.Itoa(i)))
	}
	for i := range 2 {
		e.accts = append(e.accts, create("ledger-account", "account-"+strconv.Itoa(i)))
	}
}

// childCommand is the i-th child write. It is the same command on every path.
func (e *batchBenchEnv) childCommand(i int) CreateResourceCommand {
	data := fmt.Sprintf(
		`{"name":"occurrence-%05d","amount":%d.25,"dueDate":"2027-%02d-01","plan":%q,"line":%q,"category":%q,"account":%q}`,
		i, 100+i, 1+i%12, e.plan, e.lines[i%len(e.lines)], e.cats[i%len(e.cats)], e.accts[i%len(e.accts)])
	return CreateResourceCommand{TypeSlug: benchChildSlug, Data: json.RawMessage(data)}
}

// batchBenchWriter is one way of writing the children and deleting them.
type batchBenchWriter interface {
	// fill creates children 0..n-1 and returns their identifiers in order.
	fill(tb testing.TB, e *batchBenchEnv, n int) []string
	// remove deletes the named children.
	remove(tb testing.TB, e *batchBenchEnv, ids []string)
}

// oneByOneWriter is today's path: one resource service call per resource,
// each committing and projecting on its own.
type oneByOneWriter struct{}

func (oneByOneWriter) fill(tb testing.TB, e *batchBenchEnv, n int) []string {
	tb.Helper()
	ids := make([]string, 0, n)
	for i := range n {
		res, err := e.svc.Create(context.Background(), e.childCommand(i))
		if err != nil {
			tb.Fatalf("create child %d: %v", i, err)
		}
		ids = append(ids, res.GetID())
	}
	return ids
}

func (oneByOneWriter) remove(tb testing.TB, e *batchBenchEnv, ids []string) {
	tb.Helper()
	for i, id := range ids {
		if err := e.svc.Delete(context.Background(), DeleteResourceCommand{ID: id}); err != nil {
			tb.Fatalf("delete child %d: %v", i, err)
		}
	}
}

// batchedWriter is the batch scope: the same service calls as oneByOneWriter,
// made inside WriteBatch in chunks of chunk items.
type batchedWriter struct {
	chunk int
}

func newBatchedBenchWriter(chunk int) batchBenchWriter {
	return batchedWriter{chunk: chunk}
}

func (w batchedWriter) fill(tb testing.TB, e *batchBenchEnv, n int) []string {
	tb.Helper()
	ids := make([]string, n)
	res, err := WriteBatch(context.Background(), e.svc, n,
		func(ctx context.Context, writer ResourceWriter, i int) error {
			created, err := writer.Create(ctx, e.childCommand(i))
			if err != nil {
				return err
			}
			ids[i] = created.GetID()
			return nil
		}, WithBatchChunkSize(w.chunk))
	if err != nil {
		tb.Fatalf("batched fill: %v", err)
	}
	w.checkBatched(tb, res, n)
	return ids
}

func (w batchedWriter) remove(tb testing.TB, e *batchBenchEnv, ids []string) {
	tb.Helper()
	res, err := WriteBatch(context.Background(), e.svc, len(ids),
		func(ctx context.Context, writer ResourceWriter, i int) error {
			return writer.Delete(ctx, DeleteResourceCommand{ID: ids[i]})
		}, WithBatchChunkSize(w.chunk))
	if err != nil {
		tb.Fatalf("batched delete: %v", err)
	}
	w.checkBatched(tb, res, len(ids))
}

// checkBatched fails the run if the writes did not go through chunked
// transactions: a measurement of the fallback would say nothing.
func (w batchedWriter) checkBatched(tb testing.TB, res BatchResult, n int) {
	tb.Helper()
	wantChunks := (n + w.chunk - 1) / w.chunk
	if !res.Batched || res.Written != n || res.Chunks != wantChunks {
		tb.Fatalf("batch result = %+v, want %d items in %d chunked transactions", res, n, wantChunks)
	}
}

// --- the database state both paths must agree on ---

// benchState is everything a reader or a subscriber can see of the children,
// with identifiers replaced by stable labels and timestamps dropped.
type benchState struct {
	Resources   []string
	Projections []string
	Triples     []string
	// Events is the global feed in position order: what a background
	// subscriber reads.
	Events []string
	Hooks  [5]int64
}

func (e *batchBenchEnv) label(childIDs []string) func(string) string {
	pairs := make([]string, 0, 2*(len(e.labels)+len(childIDs)))
	for id, name := range e.labels {
		pairs = append(pairs, id, name)
	}
	for i, id := range childIDs {
		pairs = append(pairs, id, fmt.Sprintf("occurrence/%05d", i))
	}
	r := strings.NewReplacer(pairs...)
	return r.Replace
}

// volatileKeys are the fields that differ between two honest runs: clocks.
var volatileKeys = map[string]bool{
	"Timestamp": true, "timestamp": true, "created_at": true, "updated_at": true,
	"createdAt": true, "updatedAt": true, "deleted_at": true,
}

func scrub(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if volatileKeys[k] {
				continue
			}
			out[k] = scrub(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = scrub(val)
		}
		return out
	case []byte:
		return scrubJSONText(string(t))
	case string:
		return scrubJSONText(t)
	case time.Time:
		return nil
	default:
		return v
	}
}

// scrubJSONText scrubs a string that holds a JSON document (the data column,
// an event payload) and leaves any other string alone.
func scrubJSONText(s string) any {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return s
	}
	var doc any
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		return s
	}
	return scrub(doc)
}

func (e *batchBenchEnv) rows(tb testing.TB, label func(string) string, query string, args ...any) []string {
	tb.Helper()
	var rows []map[string]any
	if err := e.db.Raw(query, args...).Scan(&rows).Error; err != nil {
		tb.Fatalf("query %q: %v", query, err)
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		raw, err := json.Marshal(scrub(row))
		if err != nil {
			tb.Fatalf("marshal row of %q: %v", query, err)
		}
		out = append(out, label(string(raw)))
	}
	return out
}

func (e *batchBenchEnv) state(tb testing.TB, childIDs []string) benchState {
	tb.Helper()
	label := e.label(childIDs)
	s := benchState{Hooks: e.hooks.counts()}
	s.Resources = e.rows(tb, label, "SELECT * FROM resources WHERE type_slug = ?", benchChildSlug)
	s.Projections = e.rows(tb, label, "SELECT * FROM "+benchChildTable)
	s.Triples = e.rows(tb, label, "SELECT subject, predicate, object FROM triples WHERE subject LIKE ?",
		"urn:"+benchChildSlug+":%")
	sort.Strings(s.Resources)
	sort.Strings(s.Projections)
	sort.Strings(s.Triples)

	// The feed, in the order a subscriber reads it. Event ids are random and
	// so is each transaction id; what must match is the grouping, so a
	// transaction id is replaced by the order of its first appearance.
	feed, err := e.store.ReadAfter(context.Background(), 0, 0)
	if err != nil {
		tb.Fatalf("read the event feed: %v", err)
	}
	type feedEntry struct {
		seq           int
		kind, payload string
	}
	txIndex := map[string]int{}
	var group []feedEntry
	var groupKey, groupHead string
	flush := func() {
		// The order of a write's triple events follows the iteration order of
		// the schema's properties, a Go map, so it differs between two runs of
		// the same path. Within one write they are compared as a set: sorted,
		// and given the sequence numbers the set holds, in order.
		var triples []int
		for i, entry := range group {
			if strings.HasPrefix(entry.kind, "Triple.") {
				triples = append(triples, i)
			}
		}
		seqs := make([]int, len(triples))
		sorted := make([]feedEntry, len(triples))
		for i, at := range triples {
			seqs[i], sorted[i] = group[at].seq, group[at]
		}
		sort.Ints(seqs)
		sort.Slice(sorted, func(i, j int) bool {
			return sorted[i].kind+sorted[i].payload < sorted[j].kind+sorted[j].payload
		})
		for i, at := range triples {
			sorted[i].seq = seqs[i]
			group[at] = sorted[i]
		}
		for _, entry := range group {
			s.Events = append(s.Events, label(fmt.Sprintf("%s #%d %s %s", groupHead, entry.seq, entry.kind, entry.payload)))
		}
		group = group[:0]
	}
	for _, env := range feed {
		if !strings.HasPrefix(env.AggregateID, "urn:"+benchChildSlug+":") {
			continue
		}
		if _, seen := txIndex[env.TransactionID]; !seen {
			txIndex[env.TransactionID] = len(txIndex)
		}
		payload, err := json.Marshal(scrub(env.Payload))
		if err != nil {
			tb.Fatalf("marshal event payload: %v", err)
		}
		key := env.AggregateID + "|" + env.TransactionID
		if key != groupKey {
			flush()
			groupKey = key
			groupHead = fmt.Sprintf("%s tx%d", env.AggregateID, txIndex[env.TransactionID])
		}
		group = append(group, feedEntry{seq: env.SequenceNo, kind: env.EventType, payload: string(payload)})
	}
	flush()
	return s
}

func diffStates(tb testing.TB, when string, want, got benchState) {
	tb.Helper()
	cmp := func(name string, a, b []string) {
		if len(a) != len(b) {
			tb.Errorf("%s: %s: one by one has %d, batched has %d", when, name, len(a), len(b))
			return
		}
		for i := range a {
			if a[i] != b[i] {
				tb.Errorf("%s: %s[%d] differs\n one by one: %s\n    batched: %s", when, name, i, a[i], b[i])
				return
			}
		}
	}
	cmp("resource rows", want.Resources, got.Resources)
	cmp("projection rows", want.Projections, got.Projections)
	cmp("triples", want.Triples, got.Triples)
	cmp("events in feed order", want.Events, got.Events)
	if want.Hooks != got.Hooks {
		tb.Errorf("%s: behavior hook calls differ: one by one %v, batched %v "+
			"(BeforeCreate, BeforeCreateCommit, AfterCreate, BeforeDelete, AfterDelete)", when, want.Hooks, got.Hooks)
	}
}

// --- one measured run ---

type benchPhase struct {
	CPUSeconds  float64 `json:"cpu_seconds"`
	WallSeconds float64 `json:"wall_seconds"`
	// CPUPerResource is the headline number: user+sys seconds per resource.
	CPUPerResource  float64 `json:"cpu_s_per_resource"`
	WallPerResource float64 `json:"wall_s_per_resource"`
}

type benchRun struct {
	Path   string     `json:"path"`
	N      int        `json:"n"`
	Fill   benchPhase `json:"fill"`
	Delete benchPhase `json:"delete"`

	afterFill, afterDelete benchState
}

func measurePhase(tb testing.TB, n int, profilePath string, work func()) benchPhase {
	tb.Helper()
	runtime.GC() // garbage of the previous phase is not this phase's cost
	if profilePath != "" {
		f, err := os.Create(profilePath) //nolint:gosec // an operator-chosen path in a test
		if err != nil {
			tb.Fatalf("create profile %s: %v", profilePath, err)
		}
		defer f.Close()
		if err := pprof.StartCPUProfile(f); err != nil {
			tb.Fatalf("start CPU profile: %v", err)
		}
		defer pprof.StopCPUProfile()
	}
	cpu0, ok := processCPUSeconds()
	start := time.Now()
	work()
	wall := time.Since(start).Seconds()
	cpu1, _ := processCPUSeconds()
	if !ok {
		tb.Log("process CPU time is not available on this platform; CPU columns read 0")
	}
	return benchPhase{
		CPUSeconds: cpu1 - cpu0, WallSeconds: wall,
		CPUPerResource: (cpu1 - cpu0) / float64(n), WallPerResource: wall / float64(n),
	}
}

// benchSetup says which environment a run uses.
type benchSetup struct {
	logLevel   string
	profileDir string
	// server runs the workload on the server's assembly instead of the narrow
	// projection stack, and subscribers runs its background subscriber groups
	// too. A phase's cost then includes the subscribers' work on its events:
	// it is measured until they have read them all.
	server, subscribers bool
}

func runBatchBench(tb testing.TB, path string, w batchBenchWriter, n int, setup benchSetup) benchRun {
	tb.Helper()
	var e *batchBenchEnv
	if setup.server {
		// The module installs the dispatch defaults itself.
		e = newServerBenchEnv(tb, setup.logLevel, setup.subscribers)
	} else {
		e = newBatchBenchEnv(tb, setup.logLevel)
		// The server installs these for every unit of work: a failed
		// projection goes to the logger, and each event's dispatch is bounded.
		previous := InstallDispatchDefaults(config.Default(), e.logger)
		defer esapp.SetDispatchDefaults(previous)
	}
	profileDir := setup.profileDir

	profile := func(phase string) string {
		if profileDir == "" {
			return ""
		}
		return filepath.Join(profileDir, path+"-"+phase+".pprof")
	}
	run := benchRun{Path: path, N: n}
	var ids []string
	run.Fill = measurePhase(tb, n, profile("fill"), func() { ids = w.fill(tb, e, n); e.drain(tb) })
	if len(ids) != n {
		tb.Fatalf("%s: fill returned %d identifiers, want %d", path, len(ids), n)
	}
	run.afterFill = e.state(tb, ids)
	run.Delete = measurePhase(tb, n, profile("delete"), func() { w.remove(tb, e, ids); e.drain(tb) })
	run.afterDelete = e.state(tb, ids)
	return run
}

// assertFilledAndEmptied checks a run against what the workload must produce,
// independent of the other path: n rows with four triples each after the fill,
// nothing after the delete, and every hook once per write.
func assertFilledAndEmptied(tb testing.TB, run benchRun) {
	tb.Helper()
	n := run.N
	if got := len(run.afterFill.Resources); got != n {
		tb.Errorf("%s: %d resource rows after the fill, want %d", run.Path, got, n)
	}
	if got := len(run.afterFill.Projections); got != n {
		tb.Errorf("%s: %d projection rows after the fill, want %d", run.Path, got, n)
	}
	if got := len(run.afterFill.Triples); got != 4*n {
		tb.Errorf("%s: %d triples after the fill, want %d", run.Path, got, 4*n)
	}
	if got := len(run.afterFill.Events); got != 6*n {
		tb.Errorf("%s: %d events after the fill, want %d", run.Path, got, 6*n)
	}
	if got := len(run.afterDelete.Resources) + len(run.afterDelete.Projections) + len(run.afterDelete.Triples); got != 0 {
		tb.Errorf("%s: %d rows left after the delete, want 0", run.Path, got)
	}
	if got := len(run.afterDelete.Events); got != 12*n {
		tb.Errorf("%s: %d events after the delete, want %d", run.Path, got, 12*n)
	}
	want := [5]int64{int64(n), int64(n), int64(n), int64(n), int64(n)}
	if run.afterDelete.Hooks != want {
		tb.Errorf("%s: behavior hook calls = %v, want %v", run.Path, run.afterDelete.Hooks, want)
	}
}

// TestBatchedWritesLeaveTheStateOneByOneWritesLeave is the honesty check of
// the measurement, and it always runs: a batched fill and delete must leave
// exactly what the one-by-one path leaves. 25 writes in batches of 10 cover
// two full batches and a short one. The two server-assembly variants are
// skipped under -short; the projection-stack variant never is.
func TestBatchedWritesLeaveTheStateOneByOneWritesLeave(t *testing.T) {
	const n, chunk = 25, 10
	for _, tc := range []struct {
		name  string
		setup benchSetup
	}{
		{"the projection stack", benchSetup{logLevel: "error"}},
		// The server's own assembly, written through BehaviorServices.Writer:
		// fx wires the transactor into the resource service, and the writer a
		// preset is handed offers the batch.
		{"the server assembly", benchSetup{logLevel: "error", server: true}},
		{"the server assembly with its background subscribers", benchSetup{logLevel: "error", server: true, subscribers: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setup.server && testing.Short() {
				// Starting the server's whole assembly twice costs seconds
				// under -race. CI and `make test` run without -short, so they
				// still run these.
				t.Skip("the server-assembly comparison is skipped in -short mode")
			}
			single := runBatchBench(t, "one-by-one", oneByOneWriter{}, n, tc.setup)
			batched := runBatchBench(t, "batched", newBatchedBenchWriter(chunk), n, tc.setup)
			assertFilledAndEmptied(t, single)
			assertFilledAndEmptied(t, batched)
			diffStates(t, "after the fill", single.afterFill, batched.afterFill)
			diffStates(t, "after the delete", single.afterDelete, batched.afterDelete)
		})
	}
}

func benchEnvInt(name string, fallback int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return fallback
}

// TestBatchScopeCPU is the measurement. It is skipped unless WEOS_BATCH_BENCH
// is set; see the comment at the top of this file.
func TestBatchScopeCPU(t *testing.T) {
	if os.Getenv("WEOS_BATCH_BENCH") == "" {
		t.Skip("set WEOS_BATCH_BENCH=1 to measure CPU per resource write, one by one and batched")
	}
	n := benchEnvInt("WEOS_BATCH_BENCH_N", 500)
	chunk := benchEnvInt("WEOS_BATCH_BENCH_CHUNK", 100)
	runs := benchEnvInt("WEOS_BATCH_BENCH_RUNS", 3)
	logLevel := os.Getenv("WEOS_BATCH_BENCH_LOG_LEVEL")
	if logLevel == "" {
		logLevel = "info"
	}
	subscribers := os.Getenv("WEOS_BATCH_BENCH_SUBSCRIBERS") != ""
	server := subscribers || os.Getenv("WEOS_BATCH_BENCH_SERVER") != ""
	profileDir := os.Getenv("WEOS_BATCH_BENCH_PROFILE_DIR")
	if profileDir != "" {
		if err := os.MkdirAll(profileDir, 0o750); err != nil {
			t.Fatalf("create profile directory: %v", err)
		}
	}

	var all []benchRun
	var single, batched []benchRun
	for i := range runs {
		// Only the first run of each path is profiled: a profile costs CPU of
		// its own, and one per path is enough to read.
		dir := ""
		if i == 0 {
			dir = profileDir
		}
		setup := benchSetup{logLevel: logLevel, profileDir: dir, server: server, subscribers: subscribers}
		s := runBatchBench(t, "one-by-one", oneByOneWriter{}, n, setup)
		b := runBatchBench(t, "batched", newBatchedBenchWriter(chunk), n, setup)
		assertFilledAndEmptied(t, s)
		assertFilledAndEmptied(t, b)
		diffStates(t, "after the fill", s.afterFill, b.afterFill)
		diffStates(t, "after the delete", s.afterDelete, b.afterDelete)
		single, batched = append(single, s), append(batched, b)
		all = append(all, s, b)
	}

	mean := func(rs []benchRun, pick func(benchRun) float64) float64 {
		var sum float64
		for _, r := range rs {
			sum += pick(r)
		}
		return sum / float64(len(rs))
	}
	fillCPU := func(r benchRun) float64 { return r.Fill.CPUPerResource }
	delCPU := func(r benchRun) float64 { return r.Delete.CPUPerResource }
	reduction := func(before, after float64) float64 {
		if before <= 0 {
			return 0
		}
		return 100 * (before - after) / before
	}
	summary := map[string]any{
		"n": n, "chunk": chunk, "runs": runs, "log_level": logLevel,
		"server_assembly": server, "background_subscribers": subscribers,
		"cpu_s_per_resource_before_fill":   mean(single, fillCPU),
		"cpu_s_per_resource_after_fill":    mean(batched, fillCPU),
		"cpu_s_per_resource_before_delete": mean(single, delCPU),
		"cpu_s_per_resource_after_delete":  mean(batched, delCPU),
		"cpu_reduction_fill_pct":           reduction(mean(single, fillCPU), mean(batched, fillCPU)),
		"cpu_reduction_delete_pct":         reduction(mean(single, delCPU), mean(batched, delCPU)),
		"runs_detail":                      all,
	}

	t.Logf("n=%d chunk=%d runs=%d log_level=%s server_assembly=%v background_subscribers=%v",
		n, chunk, runs, logLevel, server, subscribers)
	t.Logf("%-11s %-6s %14s %14s", "path", "phase", "cpu ms/res", "wall ms/res")
	for _, r := range all {
		t.Logf("%-11s %-6s %14.3f %14.3f", r.Path, "fill", 1000*r.Fill.CPUPerResource, 1000*r.Fill.WallPerResource)
		t.Logf("%-11s %-6s %14.3f %14.3f", r.Path, "delete", 1000*r.Delete.CPUPerResource, 1000*r.Delete.WallPerResource)
	}
	t.Logf("fill:   %.3f -> %.3f CPU ms per resource (%.1f%% less)",
		1000*mean(single, fillCPU), 1000*mean(batched, fillCPU), summary["cpu_reduction_fill_pct"])
	t.Logf("delete: %.3f -> %.3f CPU ms per resource (%.1f%% less)",
		1000*mean(single, delCPU), 1000*mean(batched, delCPU), summary["cpu_reduction_delete_pct"])

	if out := os.Getenv("WEOS_BATCH_BENCH_JSON"); out != "" {
		raw, err := json.MarshalIndent(summary, "", "  ")
		if err != nil {
			t.Fatalf("marshal results: %v", err)
		}
		if err := os.WriteFile(out, raw, 0o600); err != nil {
			t.Fatalf("write results: %v", err)
		}
	}
}
