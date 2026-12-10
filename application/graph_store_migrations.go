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
	"go.uber.org/fx"
)

// graphStoreMigrationsTag names the Fx value group the per-account store
// resolver collects its migrations from. The collector,
// graph.KnowledgeGraphStoresParams, has to spell the name in a struct tag
// literal; TestAsGraphStoreMigration_ReachesTheStoreResolver proves the two
// agree.
const graphStoreMigrationsTag = `group:"graph_store_migrations"`

// AsGraphStoreMigration tags a constructor returning a
// repositories.StoreMigration so it joins the migrations the per-account
// knowledge-graph stores run when they open an older store (wm-6h6rj9):
//
//	cli.RegisterFxOptions(
//		fx.Provide(application.AsGraphStoreMigration(func() repositories.StoreMigration {
//			return repositories.StoreMigration{To: 2, Apply: addSegmentIndex}
//		})),
//	)
//
// The highest To registered is the version every store is brought to. A
// migration with no Apply only stamps that version. Migrations do nothing
// unless per-account stores are on (OXIGRAPH_ACCOUNT_STORE_PATH).
func AsGraphStoreMigration(constructor any) any {
	return fx.Annotate(constructor, fx.ResultTags(graphStoreMigrationsTag))
}

// AsGraphStoreMigrations tags a constructor returning
// []repositories.StoreMigration so its elements are flattened into the same
// group. Use it to register a flavor's whole ordered list at once.
func AsGraphStoreMigrations(constructor any) any {
	return fx.Annotate(constructor, fx.ResultTags(`group:"graph_store_migrations,flatten"`))
}
