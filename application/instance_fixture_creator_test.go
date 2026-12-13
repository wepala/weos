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
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
)

// Copilot 4898122477: a preset fixture installed over HTTP outside
// ACCOUNT_MODE=off belongs to the instance. It used to keep the installer as
// its creator, so the admins of the installer's account lost the bypass they
// had when the fixture was stored in that account, and only the installer
// could read it. A record of the instance names no personal creator; with the
// mode off nothing changes.
func TestCreate_AnInstanceFixtureNamesNoPersonalCreatorOutsideOff(t *testing.T) {
	t.Parallel()
	installer := auth.ContextWithAgent(context.Background(),
		&auth.Identity{AgentID: "agent-installer", ActiveAccountID: "acct-harbor", AccountIDs: []string{"acct-harbor"}})
	cases := []struct {
		mode, wantCreator, wantAccount string
	}{
		{config.AccountModeOff, "agent-installer", "acct-harbor"},
		{config.AccountModeSingle, "", InstanceAccountID},
		{config.AccountModeShared, "", InstanceAccountID},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			svc := fixtureService(tc.mode)
			created, err := svc.Create(WithInstanceWrite(installer), CreateResourceCommand{
				TypeSlug: "category", Data: json.RawMessage(`{"name":"Groceries"}`),
			})
			if err != nil {
				t.Fatal(err)
			}
			if created.CreatedBy() != tc.wantCreator || created.AccountID() != tc.wantAccount {
				t.Fatalf("fixture stored as creator %q in %q, want %q in %q",
					created.CreatedBy(), created.AccountID(), tc.wantCreator, tc.wantAccount)
			}
		})
	}

	// A person's own write of an instance-scoped type keeps its creator: only
	// a write made FOR the instance drops it. Creating an instance record is
	// the instance owner's or admin's (Copilot review 6318165484), so the
	// installer owns the account she acts in.
	svc := fixtureService(config.AccountModeShared)
	svc.fence = NewAccountFence(config.AccountModeShared, &fenceReader{accounts: []string{"acct-harbor"}},
		noopLogger{}, map[string]bool{"category": true})
	svc.accountRepo = fakeAccounts{roles: map[string]string{"acct-harbor|agent-installer": "owner"}}
	created, err := svc.Create(installer, CreateResourceCommand{
		TypeSlug: "category", Data: json.RawMessage(`{"name":"Groceries"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if created.CreatedBy() != "agent-installer" || created.AccountID() != InstanceAccountID {
		t.Fatalf("an instance-scoped write by a person: creator %q in %q, want agent-installer in the instance",
			created.CreatedBy(), created.AccountID())
	}
}

func fixtureService(mode string) *resourceService {
	rt := makeTestRT("category", json.RawMessage(`{"@vocab":"https://schema.org/"}`))
	return &resourceService{
		repo:       &scratchRoundtripRepo{},
		typeRepo:   &stubTypeRepo{types: map[string]*entities.ResourceType{"category": rt}},
		tripleRepo: &scratchRoundtripTripleRepo{},
		eventStore: &stubEventStore{},
		dispatcher: domain.NewEventDispatcher(),
		logger:     noopLogger{},
		fence:      NewAccountFence(mode, &fenceReader{accounts: []string{"acct-harbor"}}, noopLogger{}, nil),
	}
}
