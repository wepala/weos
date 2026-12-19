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
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"go.uber.org/fx/fxtest"
)

// memCells is an in-memory account -> cell record.
type memCells struct {
	mu    sync.Mutex
	cells map[string]string
	reads int
}

func newMemCells(rows map[string]string) *memCells {
	m := &memCells{cells: map[string]string{}}
	for k, v := range rows {
		m.cells[k] = v
	}
	return m
}

func (m *memCells) CellOf(_ context.Context, account string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	c, ok := m.cells[account]
	return c, ok, nil
}

func (m *memCells) Record(_ context.Context, account, cell string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.cells[account]; ok {
		return false, nil
	}
	m.cells[account] = cell
	return true, nil
}

func (m *memCells) Move(_ context.Context, account, cell string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	from := m.cells[account]
	m.cells[account] = cell
	return from, nil
}

func (m *memCells) RecordUnrecorded(ctx context.Context, ids []string, cell string) (int, error) {
	n := 0
	for _, id := range ids {
		if ok, _ := m.Record(ctx, id, cell); ok {
			n++
		}
	}
	return n, nil
}

func (m *memCells) Accounts(context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.cells))
	for a := range m.cells {
		out = append(out, a)
	}
	sort.Strings(out)
	return out, nil
}

func (m *memCells) AccountsOn(_ context.Context, cell string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for a, c := range m.cells {
		if c == cell {
			out = append(out, a)
		}
	}
	sort.Strings(out)
	return out, nil
}

func TestAnInstanceWithNoCellHoldsEveryAccount(t *testing.T) {
	p := allAccounts{}
	if p.Cell() != "" {
		t.Fatalf("cell = %q, want none", p.Cell())
	}
	if ok, _ := p.Holds(context.Background(), "acct-anything"); !ok {
		t.Fatal("an unpartitioned instance must hold every account")
	}
}

// A cell with a single-store graph is refused where the partition is built,
// so a worker that runs as the cell fails to start as serve does. Per-account
// stores start, and so does a single store with no CELL_ID.
func TestACellWithASingleStoreGraphIsRefused(t *testing.T) {
	cells := newMemCells(nil)
	for name, configure := range map[string]func(*config.Config){
		"embedded path": func(c *config.Config) { c.Oxigraph.Path = "/var/lib/weos/graph" },
		"remote URL":    func(c *config.Config) { c.Oxigraph.URL, c.Oxigraph.Enabled = "http://graph:7878", true },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := config.Default()
			cfg.CellID = "n4h7k2qd"
			cfg.AccountMode = config.AccountModeShared
			fence := cellFence(t, config.AccountModeShared, 0)
			configure(&cfg)
			if p, err := ProvideAccountPartition(cfg, cells, fence, nil); !errors.Is(err, config.ErrCellNeedsPerAccountGraph) || p != nil {
				t.Fatalf("partition = %v, err = %v; want the cell refused with ErrCellNeedsPerAccountGraph", p, err)
			}
			cfg.Oxigraph.AccountStorePath = "/var/lib/weos/accounts"
			if p, err := ProvideAccountPartition(cfg, cells, fence, nil); err != nil || p.Cell() != "n4h7k2qd" {
				t.Fatalf("per-account stores: partition = %v, err = %v; want the cell", p, err)
			}
			cfg.CellID, cfg.Oxigraph.AccountStorePath = "", ""
			if p, err := ProvideAccountPartition(cfg, cells, fence, nil); err != nil || p.Cell() != "" {
				t.Fatalf("no cell: partition = %v, err = %v; want every account", p, err)
			}
		})
	}
}

// cellFence is a fence in mode that has counted ownerless records with no
// account: armed when there are none and the mode is not off.
func cellFence(t *testing.T, mode string, ownerless int) *AccountFence {
	t.Helper()
	fence := NewAccountFence(mode, &fenceReader{ownerless: ownerless}, &errorLog{}, nil)
	if _, err := fence.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	return fence
}

// A cell needs ACCOUNT_MODE=shared and an armed account fence, or a read
// inside it is not fenced by account, or a write goes to an instance's one
// account with no check of the cell. The partition provider refuses a cell
// whose fence is off or single, and one whose fence is not armed when the
// application starts. With no CELL_ID the fence is not asked about.
func TestACellNeedsAnArmedAccountFence(t *testing.T) {
	cells := newMemCells(nil)
	cell := config.Default()
	cell.CellID = "n4h7k2qd"
	cell.Oxigraph.AccountStorePath = "/var/lib/weos/accounts"

	for _, mode := range []string{config.AccountModeOff, config.AccountModeSingle} {
		t.Run("fence "+mode, func(t *testing.T) {
			cfg := cell
			cfg.AccountMode = mode
			p, err := ProvideAccountPartition(cfg, cells, cellFence(t, mode, 0), nil)
			if !errors.Is(err, config.ErrCellNeedsSharedAccountMode) || p != nil {
				t.Fatalf("partition = %v, err = %v; want ErrCellNeedsSharedAccountMode", p, err)
			}
			for _, words := range []string{"CELL_ID", "ACCOUNT_MODE=" + mode, "a cell must run ACCOUNT_MODE=shared"} {
				if !strings.Contains(err.Error(), words) {
					t.Errorf("the refusal %q does not say %q", err, words)
				}
			}
		})
	}
	// The config says shared but the fence built for it says single: the
	// fence's own mode is what the cell runs, so it is refused too.
	t.Run("config shared, fence single", func(t *testing.T) {
		cfg := cell
		cfg.AccountMode = config.AccountModeShared
		p, err := ProvideAccountPartition(cfg, cells, cellFence(t, config.AccountModeSingle, 0), nil)
		if !errors.Is(err, config.ErrCellNeedsSharedAccountMode) || p != nil {
			t.Fatalf("partition = %v, err = %v; want ErrCellNeedsSharedAccountMode", p, err)
		}
	})
	t.Run("no fence", func(t *testing.T) {
		cfg := cell
		cfg.AccountMode = config.AccountModeShared
		p, err := ProvideAccountPartition(cfg, cells, nil, nil)
		if !errors.Is(err, config.ErrCellNeedsSharedAccountMode) || p != nil {
			t.Fatalf("partition = %v, err = %v; want ErrCellNeedsSharedAccountMode", p, err)
		}
	})
	t.Run("fence on but not armed, at start", func(t *testing.T) {
		cfg := cell
		cfg.AccountMode = config.AccountModeShared
		lc := fxtest.NewLifecycle(t)
		p, err := ProvideAccountPartition(cfg, cells, cellFence(t, config.AccountModeShared, 3), lc)
		if err != nil || p == nil {
			t.Fatalf("partition = %v, err = %v; want it built, refused at start", p, err)
		}
		err = lc.Start(context.Background())
		if !errors.Is(err, config.ErrCellFenceNotArmed) {
			t.Fatalf("start err = %v, want ErrCellFenceNotArmed", err)
		}
		for _, name := range []string{"CELL_ID", "ACCOUNT_MODE", "n4h7k2qd"} {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("the refusal %q does not name %s", err, name)
			}
		}
	})
	t.Run("fence on and armed", func(t *testing.T) {
		cfg := cell
		cfg.AccountMode = config.AccountModeShared
		lc := fxtest.NewLifecycle(t)
		p, err := ProvideAccountPartition(cfg, cells, cellFence(t, config.AccountModeShared, 0), lc)
		if err != nil || p.Cell() != "n4h7k2qd" {
			t.Fatalf("partition = %v, err = %v; want the cell", p, err)
		}
		if err := lc.Start(context.Background()); err != nil {
			t.Fatalf("start err = %v, want nil", err)
		}
		_ = lc.Stop(context.Background())
	})
	t.Run("no cell, fence off and unarmed", func(t *testing.T) {
		lc := fxtest.NewLifecycle(t)
		p, err := ProvideAccountPartition(config.Default(), cells, cellFence(t, config.AccountModeOff, 3), lc)
		if err != nil || p.Cell() != "" {
			t.Fatalf("partition = %v, err = %v; want every account", p, err)
		}
		if err := lc.Start(context.Background()); err != nil {
			t.Fatalf("start err = %v, want nil", err)
		}
		_ = lc.Stop(context.Background())
	})
}

func TestACellHoldsOnlyTheAccountsTheRecordNamesOnIt(t *testing.T) {
	cells := newMemCells(map[string]string{"acct-maya": "n4h7k2qd", "acct-tomas": "q8z3m5vw"})
	p := NewRecordedCellPartition("n4h7k2qd", cells, 0)
	cases := map[string]bool{
		"acct-maya":       true,
		"acct-tomas":      false, // on the other cell
		"acct-nobody":     false, // on no cell: refused, never served
		"":                true,  // a request with no account is left to authentication
		LocalAccountID:    true,
		InstanceAccountID: true, // the instance's records are on every cell
	}
	for account, want := range cases {
		got, err := p.Holds(context.Background(), account)
		if err != nil || got != want {
			t.Errorf("Holds(%q) = %v, %v; want %v", account, got, err, want)
		}
	}
}

// The records that belong to the instance carry InstanceAccountID, which no
// cell record names. Every cell projects them into its graph; none treats
// them as another cell's and skips them.
func TestEveryCellProjectsTheInstancesRecords(t *testing.T) {
	ctx := context.Background()
	for _, cell := range []string{"n4h7k2qd", "q8z3m5vw"} {
		cells := newMemCells(map[string]string{"acct-maya": "n4h7k2qd"})
		store := &fakeKGStore{active: true}
		stores := partitionStores(&fakeStores{perAccount: true, active: true, store: store},
			NewRecordedCellPartition(cell, cells, time.Minute))
		const urn = "urn:product:catalog"
		es := &fakeEventStore{tx: map[string][]domain.EventEnvelope[any]{"tx-" + urn: {{
			AggregateID: urn, EventType: "Resource.Created", SequenceNo: 1,
			Payload: map[string]any{"TypeSlug": "product", "AccountID": InstanceAccountID,
				"Data": map[string]any{"@id": urn, "name": "Catalog"}},
		}}}}
		proj := newOxigraphProjector(es, stores, &kgTypeRepo{rt: makeRT("product", `{"@vocab":"https://schema.org/"}`)}, noopLogger{})
		env := domain.EventEnvelope[any]{AggregateID: urn, EventType: "Resource.Published",
			TransactionID: "tx-" + urn, SequenceNo: 1, Payload: map[string]any{"AccountID": InstanceAccountID}}
		if err := proj.handle(ctx, env); err != nil {
			t.Fatalf("cell %s: project the instance's record: %v", cell, err)
		}
		if len(store.addCalls) == 0 && len(store.loadedFormats) == 0 {
			t.Errorf("cell %s skipped the instance's record: nothing was written to the graph", cell)
		}
	}
}

func TestACellSeesAMoveOnceItsCacheLapses(t *testing.T) {
	cells := newMemCells(map[string]string{"acct-maya": "n4h7k2qd"})
	p := NewRecordedCellPartition("n4h7k2qd", cells, time.Minute).(*recordedCell)
	at := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return at }
	if ok, _ := p.Holds(context.Background(), "acct-maya"); !ok {
		t.Fatal("the cell must hold the account before the move")
	}
	_, _ = cells.Move(context.Background(), "acct-maya", "q8z3m5vw")
	at = at.Add(2 * time.Minute)
	if ok, _ := p.Holds(context.Background(), "acct-maya"); ok {
		t.Fatal("the old cell still holds the account after its cache lapsed")
	}
}

// The request path may still have "not on this cell" cached for an account
// that moved here a moment ago. The graph projector reads the record itself,
// so an event that arrives inside that window is projected on the new cell,
// and is not skipped and lost behind the subscriber's checkpoint.
func TestAnEventJustAfterAMoveHereIsProjected(t *testing.T) {
	ctx := context.Background()
	cells := newMemCells(map[string]string{"acct-tomas": "q8z3m5vw"})
	partition := NewRecordedCellPartition("n4h7k2qd", cells, time.Minute).(*recordedCell)
	at := time.Date(2026, 12, 18, 9, 0, 0, 0, time.UTC)
	partition.now = func() time.Time { return at }
	if held, _ := partition.Holds(ctx, "acct-tomas"); held {
		t.Fatal("the cell holds the other cell's account before the move")
	}
	if _, err := cells.Move(ctx, "acct-tomas", "n4h7k2qd"); err != nil {
		t.Fatal(err)
	}
	at = at.Add(time.Second) // inside the cache's minute
	if held, _ := partition.Holds(ctx, "acct-tomas"); held {
		t.Fatal("the request path's cache was not in effect; the test does not cover the window")
	}

	const urn = "urn:product:lamp"
	store := &fakeKGStore{active: true}
	stores := partitionStores(&fakeStores{perAccount: true, active: true, store: store}, partition)
	es := &fakeEventStore{tx: map[string][]domain.EventEnvelope[any]{"tx-" + urn: {{
		AggregateID: urn, EventType: "Resource.Created", SequenceNo: 1,
		Payload: map[string]any{"TypeSlug": "product", "AccountID": "acct-tomas",
			"Data": map[string]any{"@id": urn, "name": "Lamp"}},
	}}}}
	proj := newOxigraphProjector(es, stores, &kgTypeRepo{rt: makeRT("product", `{"@vocab":"https://schema.org/"}`)}, noopLogger{})
	env := domain.EventEnvelope[any]{AggregateID: urn, EventType: "Resource.Published",
		TransactionID: "tx-" + urn, SequenceNo: 1, Payload: map[string]any{"AccountID": "acct-tomas"}}
	if err := proj.handle(ctx, env); err != nil {
		t.Fatalf("project the moved account's event: %v", err)
	}
	if len(store.addCalls) == 0 && len(store.loadedFormats) == 0 {
		t.Fatal("the new cell skipped the moved account's event: nothing was written to its graph")
	}
}

func TestTheGraphSubscriberIsNamedForItsCell(t *testing.T) {
	if got := OxigraphGroupName(""); got != "oxigraph" {
		t.Errorf("unpartitioned group = %q, want oxigraph", got)
	}
	if got := OxigraphGroupName("q8z3m5vw"); got != "oxigraph@q8z3m5vw" {
		t.Errorf("cell group = %q, want oxigraph@q8z3m5vw", got)
	}
}

func TestBackgroundWorkOnACellRunsOnlyForItsOwnAccounts(t *testing.T) {
	cells := newMemCells(map[string]string{"acct-a": "n4h7k2qd", "acct-b": "q8z3m5vw", "acct-c": "n4h7k2qd"})
	for _, tc := range []struct {
		cell string
		want []string
	}{{"n4h7k2qd", []string{"acct-a", "acct-c"}}, {"q8z3m5vw", []string{"acct-b"}}} {
		runner := NewJobRunner(newMemLeases(), &fenceReader{accounts: []string{"acct-a", "acct-b", "acct-c"}},
			&errorLog{}, "p-"+tc.cell, tc.cell, time.Minute).
			WithPartition(NewRecordedCellPartition(tc.cell, cells, 0))
		var seen []string
		if _, err := runner.ForEachAccount(context.Background(), "pull", JobOptions{},
			func(_ context.Context, account string) error {
				seen = append(seen, account)
				return nil
			}); err != nil {
			t.Fatal(err)
		}
		sort.Strings(seen)
		if len(seen) != len(tc.want) || (len(seen) > 0 && seen[0] != tc.want[0]) || seen[len(seen)-1] != tc.want[len(tc.want)-1] {
			t.Errorf("cell %s ran for %v, want %v", tc.cell, seen, tc.want)
		}
	}
}

func TestAnUnpartitionedRunnerRunsForEveryAccount(t *testing.T) {
	runner := NewJobRunner(newMemLeases(), &fenceReader{accounts: []string{"acct-a", "acct-b"}},
		&errorLog{}, "p1", "host:8080", time.Minute).WithPartition(allAccounts{})
	n := 0
	if _, err := runner.ForEachAccount(context.Background(), "pull", JobOptions{},
		func(context.Context, string) error { n++; return nil }); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("ran for %d accounts, want 2", n)
	}
}

// An account that moves to another cell while an earlier account's job runs
// is not run here: the cell asks again just before each claim, and reports
// the account as skipped.
func TestAnAccountThatMovesAwayDuringARunIsSkipped(t *testing.T) {
	cells := newMemCells(map[string]string{"acct-a": "n4h7k2qd", "acct-b": "n4h7k2qd", "acct-c": "n4h7k2qd"})
	runner := NewJobRunner(newMemLeases(), &fenceReader{accounts: []string{"acct-a", "acct-b", "acct-c"}},
		&errorLog{}, "p1", "n4h7k2qd", time.Minute).
		WithPartition(NewRecordedCellPartition("n4h7k2qd", cells, 0))
	var seen []string
	run, err := runner.ForEachAccount(context.Background(), "pull", JobOptions{},
		func(ctx context.Context, account string) error {
			seen = append(seen, account)
			if account == "acct-a" {
				if _, err := cells.Move(ctx, "acct-b", "q8z3m5vw"); err != nil {
					return err
				}
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] != "acct-a" || seen[1] != "acct-c" {
		t.Fatalf("ran for %v, want [acct-a acct-c]: acct-b moved away before its turn", seen)
	}
	if len(run.Skipped) != 1 || run.Skipped[0] != "acct-b" {
		t.Fatalf("skipped = %v, want [acct-b]", run.Skipped)
	}
	if len(run.Failed) != 0 {
		t.Fatalf("failed = %v, want none", run.Failed)
	}
}

// A cell's projector writes nothing for an account another cell holds. When
// that account moves here, its next instance of a type still gets the type's
// class triples: the foreign event's nop store did not mark the ontology as
// projected.
func TestAForeignAccountThatMovesHereGetsItsOntologyTriples(t *testing.T) {
	ctx := context.Background()
	cells := newMemCells(map[string]string{"acct-tomas": "q8z3m5vw"})
	partition := NewRecordedCellPartition("n4h7k2qd", cells, 0)
	store := &fakeKGStore{active: true}
	stores := partitionStores(&fakeStores{perAccount: true, active: true, store: store}, partition)
	es := &fakeEventStore{tx: map[string][]domain.EventEnvelope[any]{}}
	for _, urn := range []string{"urn:product:1", "urn:product:2"} {
		es.tx["tx-"+urn] = []domain.EventEnvelope[any]{{
			AggregateID: urn, EventType: "Resource.Created", SequenceNo: 1,
			Payload: map[string]any{"TypeSlug": "product", "AccountID": "acct-tomas",
				"Data": map[string]any{"@id": urn, "name": "Widget"}},
		}}
	}
	rt := makeRT("product", `{"@vocab":"https://schema.org/"}`)
	proj := newOxigraphProjector(es, stores, &kgTypeRepo{rt: rt}, noopLogger{})
	publish := func(urn string) {
		t.Helper()
		env := domain.EventEnvelope[any]{AggregateID: urn, EventType: "Resource.Published",
			TransactionID: "tx-" + urn, SequenceNo: 1, Payload: map[string]any{"AccountID": "acct-tomas"}}
		if err := proj.handle(ctx, env); err != nil {
			t.Fatalf("publish %s: %v", urn, err)
		}
	}

	publish("urn:product:1")
	if len(store.addCalls) != 0 || len(store.loadedFormats) != 0 {
		t.Fatalf("the cell wrote a foreign account's graph: adds %v, loads %v", store.addCalls, store.loadedFormats)
	}
	if _, err := cells.Move(ctx, "acct-tomas", "n4h7k2qd"); err != nil {
		t.Fatal(err)
	}
	publish("urn:product:2")
	if !hasClassTriple(store, "https://schema.org/product") {
		t.Fatalf("the moved account's store has no class triple for product: %+v", store.addCalls)
	}
}

func hasClassTriple(store *fakeKGStore, class string) bool {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, call := range store.addCalls {
		for _, tr := range call {
			if tr.Subject == class && tr.Predicate == "http://www.w3.org/1999/02/22-rdf-syntax-ns#type" &&
				tr.Object == "http://www.w3.org/2000/01/rdf-schema#Class" {
				return true
			}
		}
	}
	return false
}

// The recheck before each claim reads the record, not the partition's cache.
// With a cache that outlives the run, the list read before the first account
// caches "held" for acct-b; acct-b then moves away while acct-a's job runs,
// and the cell must still skip it.
func TestAnAccountThatMovesAwayWithinTheCacheTTLIsSkipped(t *testing.T) {
	cells := newMemCells(map[string]string{"acct-a": "n4h7k2qd", "acct-b": "n4h7k2qd"})
	partition := NewRecordedCellPartition("n4h7k2qd", cells, time.Hour)
	if held, err := partition.Holds(context.Background(), "acct-b"); err != nil || !held {
		t.Fatalf("Holds(acct-b) = %v, %v before the move, want true", held, err)
	}
	runner := NewJobRunner(newMemLeases(), &fenceReader{accounts: []string{"acct-a", "acct-b"}},
		&errorLog{}, "p1", "n4h7k2qd", time.Minute).
		WithPartition(partition)
	var seen []string
	run, err := runner.ForEachAccount(context.Background(), "pull", JobOptions{},
		func(ctx context.Context, account string) error {
			seen = append(seen, account)
			if account == "acct-a" {
				if _, err := cells.Move(ctx, "acct-b", "q8z3m5vw"); err != nil {
					return err
				}
			}
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if held, err := partition.Holds(context.Background(), "acct-b"); err != nil || !held {
		t.Fatalf("Holds(acct-b) = %v, %v after the move, want the cached true: the test needs a live cache", held, err)
	}
	if len(seen) != 1 || seen[0] != "acct-a" {
		t.Fatalf("ran for %v, want [acct-a]: acct-b moved away within the cache's life", seen)
	}
	if len(run.Skipped) != 1 || run.Skipped[0] != "acct-b" {
		t.Fatalf("skipped = %v, want [acct-b]", run.Skipped)
	}
}

// An operator command on a cell acts for the accounts on every cell (the
// instance's records, the local account) with no record read, and refuses
// nothing when the instance is not partitioned.
func TestAnOperatorCommandActsForTheInstancesRecordsOnEveryCell(t *testing.T) {
	cells := newMemCells(nil)
	partition := NewRecordedCellPartition("n4h7k2qd", cells, 0)
	for _, account := range []string{"", LocalAccountID, InstanceAccountID} {
		if err := RefuseOperatorAccountOffCell(context.Background(), partition, account); err != nil {
			t.Errorf("RefuseOperatorAccountOffCell(%q) = %v, want nil", account, err)
		}
	}
	if cells.reads != 0 {
		t.Errorf("read the record %d time(s), want none", cells.reads)
	}
	if err := RefuseOperatorAccountOffCell(context.Background(), allAccounts{}, "acct-a"); err != nil {
		t.Errorf("with no cell: %v, want nil", err)
	}
	if err := RefuseOperatorAccountOffCell(context.Background(), nil, "acct-a"); err != nil {
		t.Errorf("with no partition: %v, want nil", err)
	}
}

// truncatingStores is per-account stores that can clear only some accounts.
// It answers the accounts it has, and records the ones it was told to clear.
type truncatingStores struct {
	fakeStores
	accounts  []string
	cleared   []string
	truncated bool
}

func (s *truncatingStores) Truncate(context.Context) error { s.truncated = true; return nil }

func (s *truncatingStores) TruncateAccounts(ctx context.Context,
	shouldClear func(ctx context.Context, accountID string) (bool, error)) error {
	var chosen []string
	for _, id := range s.accounts {
		yes, err := shouldClear(ctx, id)
		if err != nil {
			return err
		}
		if yes {
			chosen = append(chosen, id)
		}
	}
	s.cleared = chosen
	return nil
}

// A rebuild of a cell's graph (checkpoint reset oxigraph@<cell> --truncate)
// clears only the accounts the cell holds now, and the stores on every cell.
// The graph of an account another cell holds, such as a copy made ahead of a
// move, stays. An account moved here a moment ago is cleared, even while the
// request path's cache still says it is elsewhere.
func TestACellsGraphRebuildClearsOnlyTheAccountsItHolds(t *testing.T) {
	ctx := context.Background()
	cells := newMemCells(map[string]string{"acct-maya": "n4h7k2qd", "acct-tomas": "q8z3m5vw", "acct-ines": "q8z3m5vw"})
	partition := NewRecordedCellPartition("n4h7k2qd", cells, time.Hour)
	if held, _ := partition.Holds(ctx, "acct-ines"); held {
		t.Fatal("the cell holds the other cell's account before the move")
	}
	if _, err := cells.Move(ctx, "acct-ines", "n4h7k2qd"); err != nil {
		t.Fatal(err)
	}
	stores := &truncatingStores{fakeStores: fakeStores{perAccount: true, active: true},
		accounts: []string{"acct-ines", "acct-maya", "acct-tomas", LocalAccountID, InstanceAccountID}}
	groups := ProvideOxigraphGroup(OxigraphGroupParams{Stores: stores, Logger: noopLogger{}, Partition: partition})
	if len(groups) != 1 || groups[0].Name != "oxigraph@n4h7k2qd" {
		t.Fatalf("groups = %+v, want the cell's graph subscriber", groups)
	}
	if err := groups[0].Truncate(ctx); err != nil {
		t.Fatalf("truncate the cell's graph: %v", err)
	}
	if stores.truncated {
		t.Fatal("the cell cleared every account's graph, the other cell's included")
	}
	want := []string{"acct-ines", "acct-maya", LocalAccountID, InstanceAccountID}
	if strings.Join(stores.cleared, ",") != strings.Join(want, ",") {
		t.Fatalf("cleared %v, want %v: the other cell's account must stay", stores.cleared, want)
	}
}

// Per-account stores that cannot clear only some accounts are not truncated on
// a cell at all: the rebuild is refused rather than remove another cell's
// graphs. With no partition, Truncate clears every store as before.
func TestACellRefusesToTruncateStoresThatClearEverything(t *testing.T) {
	ctx := context.Background()
	partition := NewRecordedCellPartition("n4h7k2qd", newMemCells(nil), 0)
	err := partitionStores(&fakeStores{perAccount: true, active: true}, partition).Truncate(ctx)
	if !errors.Is(err, ErrCellTruncateUnsupported) {
		t.Fatalf("Truncate = %v, want ErrCellTruncateUnsupported", err)
	}
	stores := &truncatingStores{fakeStores: fakeStores{perAccount: true, active: true}, accounts: []string{"acct-maya"}}
	if err := partitionStores(stores, allAccounts{}).Truncate(ctx); err != nil || !stores.truncated {
		t.Fatalf("with no cell Truncate = %v, truncated %v; want every store cleared", err, stores.truncated)
	}
}

// movingBusyLeases answers ErrLeaseBusy to the first claim and runs whileBusy
// then, as if another process moved an account while the claim waited out a
// busy database.
type movingBusyLeases struct {
	*memLeases
	mu        sync.Mutex
	busy      bool
	whileBusy func()
}

func (m *movingBusyLeases) Claim(ctx context.Context, c repositories.LeaseClaim) (bool, error) {
	m.mu.Lock()
	if !m.busy {
		m.busy = true
		m.mu.Unlock()
		m.whileBusy()
		return false, fmt.Errorf("claim: %w", repositories.ErrLeaseBusy)
	}
	m.mu.Unlock()
	return m.memLeases.Claim(ctx, c)
}

// The claim waits out a busy database for up to the lease TTL. An account
// that moves to another cell during that wait is not run here: the cell asks
// once more with the lease held, ends the lease as not succeeded (so the
// window's work is still to do for the cell that holds the account now), and
// reports the account as skipped, not failed.
func TestAnAccountThatMovesAwayWhileItsClaimWaitsIsSkipped(t *testing.T) {
	cells := newMemCells(map[string]string{"acct-a": "n4h7k2qd"})
	leases := &movingBusyLeases{memLeases: newMemLeases(), whileBusy: func() {
		if _, err := cells.Move(context.Background(), "acct-a", "q8z3m5vw"); err != nil {
			t.Error(err)
		}
	}}
	runner := NewJobRunner(leases, &fenceReader{accounts: []string{"acct-a"}},
		&errorLog{}, "p1", "n4h7k2qd", time.Minute).
		WithPartition(NewRecordedCellPartition("n4h7k2qd", cells, time.Hour))
	ran := false
	window := JobOptions{Since: time.Now().Add(-time.Hour)}
	run, err := runner.ForEachAccount(context.Background(), "pull", window,
		func(context.Context, string) error { ran = true; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if ran {
		t.Fatal("the work ran for an account that moved to another cell while its claim waited")
	}
	if len(run.Skipped) != 1 || run.Skipped[0] != "acct-a" || len(run.Failed) != 0 || len(run.Ran) != 0 {
		t.Fatalf("run = %+v, want acct-a skipped, and nothing failed or run", run)
	}
	row := leases.rows["pull/acct-a"]
	if row == nil || row.Outcome != repositories.LeaseFailed || row.FinishedAt == nil {
		t.Fatalf("lease = %+v, want it ended as not succeeded", row)
	}
	// The window's work is still to do: the cell that holds the account now
	// can claim it.
	other := NewJobRunner(leases, &fenceReader{accounts: []string{"acct-a"}},
		&errorLog{}, "p2", "q8z3m5vw", time.Minute).
		WithPartition(NewRecordedCellPartition("q8z3m5vw", cells, 0))
	run, err = other.ForEachAccount(context.Background(), "pull", window,
		func(context.Context, string) error { return nil })
	if err != nil || len(run.Ran) != 1 {
		t.Fatalf("the cell that holds the account now: run = %+v, %v; want it run there", run, err)
	}
}
