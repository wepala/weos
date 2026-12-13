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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	gormprov "github.com/wepala/weos/v3/infrastructure/database/gorm"
	"github.com/wepala/weos/v3/internal/config"
	"github.com/wepala/weos/v3/internal/testpg"

	esapp "github.com/akeemphilbert/pericarp/pkg/eventsourcing/application"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"go.uber.org/fx"
	"gorm.io/gorm"
)

// Finding wm-uwretl: a record deleted through the resource service's own
// delete is recalled by its creator. The service writes Resource.Deleted,
// then a Triple.Deleted per triple the record held, then Resource.Published,
// all in the deletion's one transaction; the creator recalls all of it.

// adminFence is an AccountFence whose callers read as admins.
type adminFence struct{ *AccountFence }

func (f adminFence) ScopeFromContext(ctx context.Context) *repositories.VisibilityScope {
	s := f.AccountFence.ScopeFromContext(ctx)
	if s != nil {
		s.IsAdmin = true
	}
	return s
}

// deletedThroughTheService builds the projection stack on dsn, writes a plan
// and a note that references it as mara in acct-mara, deletes the note
// through ResourceService.Delete, and returns an event log fenced by fence
// over the result, with the note's id.
func deletedThroughTheService(
	t *testing.T, dsn string, fence func(*AccountFence) repositories.ReadFence,
) (repositories.EventLogRepository, string) {
	t.Helper()
	var rt ReprojectRuntime
	var db *gorm.DB
	var repo repositories.ResourceRepository
	var typeRepo repositories.ResourceTypeRepository
	var tripleRepo repositories.TripleRepository
	app := fx.New(
		fx.NopLogger,
		ReprojectModule(config.Config{DatabaseDSN: dsn}),
		fx.Populate(&rt, &db, &repo, &typeRepo, &tripleRepo),
	)
	startCtx, cancel := context.WithTimeout(context.Background(), fx.DefaultTimeout)
	defer cancel()
	if err := app.Start(startCtx); err != nil {
		t.Fatalf("start projection runtime: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), fx.DefaultTimeout)
		defer stopCancel()
		// A stop failure cannot change what the test proved.
		if err := app.Stop(stopCtx); err != nil {
			t.Logf("stop projection runtime: %v", err)
		}
	})

	ldCtx := json.RawMessage(`{"@vocab":"https://example.com/ns#"}`)
	for _, def := range []struct{ name, slug, schema string }{
		{"Plan", "plan", `{"type":"object","properties":{"name":{"type":"string"}}}`},
		{"Note", "note", `{"type":"object","properties":{"name":{"type":"string"},` +
			`"plan":{"type":"string","x-resource-type":"plan","x-display-property":"name"}}}`},
	} {
		entity, err := new(entities.ResourceType).With(def.name, def.slug, "", ldCtx, json.RawMessage(def.schema))
		if err != nil {
			t.Fatal(err)
		}
		uow := esapp.NewSimpleUnitOfWork(rt.EventStore, rt.Dispatcher)
		if err := uow.Track(entity); err != nil {
			t.Fatal(err)
		}
		if err := uow.Commit(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	svc := NewResourceServiceForTest(repo, typeRepo, tripleRepo, rt.EventStore, rt.Dispatcher, rt.Logger, nil)
	svc.(*resourceService).accountRepo = memberships{of: map[string][]string{"mara": {"acct-mara"}}}
	mara := asAgent("mara", "acct-mara")
	plan, err := svc.Create(mara, CreateResourceCommand{TypeSlug: "plan", Data: json.RawMessage(`{"name":"three-year"}`)})
	if err != nil {
		t.Fatal(err)
	}
	note, err := svc.Create(mara, CreateResourceCommand{
		TypeSlug: "note", Data: json.RawMessage(`{"name":"call the bank","plan":"` + plan.GetID() + `"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if note.CreatedBy() != "mara" || note.AccountID() != "acct-mara" {
		t.Fatalf("the note was written by %q in %q, want mara in acct-mara", note.CreatedBy(), note.AccountID())
	}
	if err := svc.Delete(mara, DeleteResourceCommand{ID: note.GetID()}); err != nil {
		t.Fatal(err)
	}

	for _, stmt := range []string{
		"INSERT INTO account_members (account_id, agent_id, role_id, created_at) VALUES " +
			"('acct-mara', 'mara', 'owner', CURRENT_TIMESTAMP), ('acct-mara', 'jo', 'member', CURRENT_TIMESTAMP), " +
			"('acct-dana', 'dana', 'owner', CURRENT_TIMESTAMP)",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	built, err := gormprov.ProvideEventLogRepository(struct {
		fx.In
		DB         *gorm.DB
		EventStore domain.EventStore
	}{DB: db, EventStore: rt.EventStore})
	if err != nil {
		t.Fatal(err)
	}
	log := built.Repository
	if err := wireEventLogFence(log, repo, armedFence(t, config.AccountModeShared), rt.Logger); err != nil {
		t.Fatal(err)
	}
	fenced, ok := repo.(interface{ SetReadFence(repositories.ReadFence) })
	if !ok {
		t.Fatalf("the resource repository %T takes no read fence", repo)
	}
	fenced.SetReadFence(fence(armedFence(t, config.AccountModeShared)))
	return log, note.GetID()
}

// noteHistory is the event types the caller recalls of aggregate, in order.
func noteHistory(t *testing.T, log repositories.EventLogRepository, ctx context.Context, aggregate string) []string {
	t.Helper()
	page, err := log.Query(ctx, repositories.EventLogFilter{Limit: 100, Anchors: []string{aggregate}})
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, e := range page.Data {
		if e.AggregateID == aggregate {
			types = append(types, e.EventType)
		}
	}
	return types
}

func checkDeletedThroughTheService(t *testing.T, dsn func() string) {
	t.Helper()
	plain := func(f *AccountFence) repositories.ReadFence { return f }
	log, note := deletedThroughTheService(t, dsn(), plain)

	got := noteHistory(t, log, asAgent("mara", "acct-mara"), note)
	// The system reads the whole stored history; the creator must recall all
	// of it, the events the deletion wrote after Resource.Deleted included.
	want := noteHistory(t, log, context.Background(), note)
	if !strings.Contains(strings.Join(want, ","), "Resource.Deleted,Triple.Deleted,Resource.Published") {
		t.Fatalf("the stored deletion = %v, want Resource.Deleted, Triple.Deleted, Resource.Published", want)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("mara recalls %v of her deleted note, want its whole history %v", got, want)
	}
	for _, who := range []struct{ name, agent, account string }{
		{"another member", "jo", "acct-mara"},
		{"another account", "dana", "acct-dana"},
	} {
		if got := noteHistory(t, log, asAgent(who.agent, who.account), note); len(got) != 0 {
			t.Errorf("%s recalls %v of mara's deleted note, want nothing", who.name, got)
		}
	}
	admin, adminNote := deletedThroughTheService(t, dsn(),
		func(f *AccountFence) repositories.ReadFence { return adminFence{f} })
	if got := noteHistory(t, admin, asAgent("jo", "acct-mara"), adminNote); len(got) != 0 {
		t.Errorf("an admin who did not create it recalls %v of mara's deleted note, want nothing", got)
	}
	if got := noteHistory(t, admin, asAgent("mara", "acct-mara"), adminNote); len(got) == 0 {
		t.Error("mara as an admin recalls nothing of her deleted note, want its history")
	}
}

// TestEventLog_ARecordDeletedThroughTheServiceIsRecalledByItsCreator pins
// finding wm-uwretl on SQLite.
func TestEventLog_ARecordDeletedThroughTheServiceIsRecalledByItsCreator(t *testing.T) {
	checkDeletedThroughTheService(t, func() string {
		return filepath.Join(t.TempDir(), "deleted.db") +
			"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_txlock=immediate"
	})
}

// TestEventLog_ARecordDeletedThroughTheServiceIsRecalledByItsCreator_Postgres
// pins finding wm-uwretl on PostgreSQL. Set TEST_POSTGRES_DSN to run it.
func TestEventLog_ARecordDeletedThroughTheServiceIsRecalledByItsCreator_Postgres(t *testing.T) {
	admin := os.Getenv("TEST_POSTGRES_DSN")
	if admin == "" {
		t.Skip("TEST_POSTGRES_DSN not set — the PostgreSQL deleted-record recall is skipped")
	}
	checkDeletedThroughTheService(t, func() string {
		dsn, err := testpg.FreshDatabase(t, admin, "weos_deleted_recall")
		if err != nil {
			t.Fatal(err)
		}
		return dsn
	})
}
