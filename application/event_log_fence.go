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
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	weosgorm "github.com/wepala/weos/v3/infrastructure/database/gorm"

	pericarpdomain "github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"go.uber.org/fx"
	"gorm.io/gorm"
)

// fencedEventLogParams are what provideFencedEventLog builds the log from.
type fencedEventLogParams struct {
	fx.In
	DB         *gorm.DB
	EventStore pericarpdomain.EventStore
	Resources  repositories.ResourceRepository
	Fence      *AccountFence
	Logger     entities.Logger
}

// provideFencedEventLog builds the read-only event log and gives it the
// account fence its reads apply (wireEventLogFence) in the same step. It used
// to be wired by an fx.Invoke, which built the log — and ran its index DDL on
// the events table — in every command, episodic recall or not (finding
// wm-8p9qjt). As a provider it is built only when something recalls.
func provideFencedEventLog(p fencedEventLogParams) (repositories.EventLogRepository, error) {
	built, err := weosgorm.ProvideEventLogRepository(struct {
		fx.In
		DB         *gorm.DB
		EventStore pericarpdomain.EventStore
	}{DB: p.DB, EventStore: p.EventStore})
	if err != nil {
		return nil, err
	}
	if err := wireEventLogFence(built.Repository, p.Resources, p.Fence, p.Logger); err != nil {
		return nil, err
	}
	return built.Repository, nil
}
