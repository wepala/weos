package application

import (
	"context"
	"testing"

	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/graph"
	"github.com/wepala/weos/v3/internal/config"
)

type quietLogger struct{}

func (quietLogger) Debug(context.Context, string, ...any) {}
func (quietLogger) Info(context.Context, string, ...any)  {}
func (quietLogger) Warn(context.Context, string, ...any)  {}
func (quietLogger) Error(context.Context, string, ...any) {}

// TestAsGraphStoreMigration_ReachesTheStoreResolver proves migrations a
// flavor registers with the helpers land in the group the store resolver's
// params collect. A tag that drifted would leave the group empty, and no
// store would ever migrate, with nothing to say so.
func TestAsGraphStoreMigration_ReachesTheStoreResolver(t *testing.T) {
	var got []repositories.StoreMigration
	app := fxtest.New(t,
		fx.Supply(config.Config{}),
		fx.Provide(func() entities.Logger { return quietLogger{} }),
		fx.Provide(AsGraphStoreMigration(func() repositories.StoreMigration {
			return repositories.StoreMigration{To: 1}
		})),
		fx.Provide(AsGraphStoreMigrations(func() []repositories.StoreMigration {
			return []repositories.StoreMigration{{To: 2}, {To: 3}}
		})),
		fx.Invoke(func(p graph.KnowledgeGraphStoresParams) { got = p.Migrations }),
	)
	app.RequireStart().RequireStop()
	if len(got) != 3 {
		t.Fatalf("graph.KnowledgeGraphStoresParams collected %d migrations, want 3", len(got))
	}
}

// TestProvideKnowledgeGraphStoresFx_RefusesInvalidMigrations: a migration with
// no positive version, or two for one version, stops the container.
func TestProvideKnowledgeGraphStoresFx_RefusesInvalidMigrations(t *testing.T) {
	app := fx.New(
		fx.NopLogger,
		fx.Supply(config.Config{}),
		fx.Provide(func() entities.Logger { return quietLogger{} }),
		fx.Provide(AsGraphStoreMigrations(func() []repositories.StoreMigration {
			return []repositories.StoreMigration{{To: 2}, {To: 2}}
		})),
		fx.Provide(graph.ProvideKnowledgeGraphStoresFx),
		fx.Invoke(func(repositories.KnowledgeGraphStores) {}),
	)
	if app.Err() == nil {
		t.Fatal("the container started with two migrations to the same version")
	}
}

// TestProvideKnowledgeGraphStoresFx_NothingConfiguredIsUnchanged: with no
// graph configured and no migrations, the resolver is today's inactive
// single-tenant nop.
func TestProvideKnowledgeGraphStoresFx_NothingConfiguredIsUnchanged(t *testing.T) {
	var stores repositories.KnowledgeGraphStores
	app := fxtest.New(t,
		fx.Supply(config.Config{}),
		fx.Provide(func() entities.Logger { return quietLogger{} }),
		fx.Provide(graph.ProvideKnowledgeGraphStoresFx),
		fx.Populate(&stores),
	)
	app.RequireStart().RequireStop()
	if stores.Active() || stores.PerAccount() {
		t.Errorf("unconfigured resolver: Active=%v PerAccount=%v, want both false", stores.Active(), stores.PerAccount())
	}
}
