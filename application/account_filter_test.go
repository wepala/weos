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
	"strings"
	"testing"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/auth"
)

// listingRepo records whether a listing reached the repository.
type listingRepo struct {
	repositories.ResourceRepository
	listed int
}

func (r *listingRepo) FindAllByTypeWithFilters(
	context.Context, string, []repositories.FilterCondition, string, int,
	repositories.SortOptions, *repositories.VisibilityScope,
) (repositories.PaginatedResponse[*entities.Resource], error) {
	r.listed++
	return repositories.PaginatedResponse[*entities.Resource]{}, nil
}

func (r *listingRepo) FindAllByTypeFlatWithFilters(
	context.Context, string, []repositories.FilterCondition, string, int,
	repositories.SortOptions, *repositories.VisibilityScope,
) (repositories.PaginatedResponse[map[string]any], error) {
	r.listed++
	return repositories.PaginatedResponse[map[string]any]{}, nil
}

// accountFilterService is a resource service over an instance whose fence
// is armed: every record names its account.
func accountFilterService(mode string) (*resourceService, *listingRepo) {
	svc, repo := unarmedAccountFilterService(mode)
	svc.fence.armed.Store(mode != config.AccountModeOff)
	return svc, repo
}

// unarmedAccountFilterService is a resource service over an instance whose
// old history is not adopted yet, so the read fence does not apply.
func unarmedAccountFilterService(mode string) (*resourceService, *listingRepo) {
	repo := &listingRepo{}
	return &resourceService{
		repo:        repo,
		accountRepo: exactMembers{roles: permissionMembers},
		fence:       NewAccountFence(mode, nil, &errorLog{}, nil),
		logger:      &errorLog{},
	}, repo
}

func asMember(agent, account string) context.Context {
	return auth.ContextWithAgent(context.Background(),
		&auth.Identity{AgentID: agent, AccountIDs: []string{account}, ActiveAccountID: account})
}

func accountIs(account string) []repositories.FilterCondition {
	return []repositories.FilterCondition{{Field: "accountId", Operator: "eq", Value: account}}
}

func TestListWithFilters_ANamedAccountTheCallerIsNotAMemberOfIsRefused(t *testing.T) {
	svc, repo := accountFilterService(config.AccountModeShared)
	_, err := svc.ListWithFilters(asMember("mara", "acct-mara"), "transaction", accountIs("acct-dana"),
		"", 20, repositories.SortOptions{})
	if !errors.Is(err, entities.ErrNotAccountMember) {
		t.Fatalf("want ErrNotAccountMember, got %v", err)
	}
	if !strings.Contains(err.Error(), "not a member of account acct-dana") {
		t.Errorf("the refusal does not name the account: %v", err)
	}
	if repo.listed != 0 {
		t.Errorf("a refused listing reached the repository")
	}
	_, err = svc.ListFlatWithFilters(asMember("mara", "acct-mara"), "transaction", accountIs("acct-dana"),
		"", 20, repositories.SortOptions{})
	if !errors.Is(err, entities.ErrNotAccountMember) {
		t.Fatalf("the flat listing: want ErrNotAccountMember, got %v", err)
	}
}

func TestListWithFilters_AMemberWorkingInAnotherAccountIsToldSo(t *testing.T) {
	svc, _ := accountFilterService(config.AccountModeShared)
	// jo is a member of acct-mara and works in an account of her own.
	_, err := svc.ListWithFilters(asMember("jo", "acct-jo"), "transaction", accountIs("acct-mara"),
		"", 20, repositories.SortOptions{})
	if !errors.Is(err, entities.ErrAccountNotWorkedIn) {
		t.Fatalf("want ErrAccountNotWorkedIn, got %v", err)
	}
	// No signed-in route changes the account a person works in (bead
	// wm-5dkrq3), so the refusal must not tell her to work in the other one
	// (finding wm-qhlyz3). It says what she can do: leave the account out.
	if strings.Contains(err.Error(), "work in acct-mara to read") {
		t.Errorf("the refusal tells her to do what the app cannot do: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "leave the account out") {
		t.Errorf("the refusal does not say what she can do: %q", err.Error())
	}
}

func TestListWithFilters_AStdioSessionNamingAnotherAccountIsRefused(t *testing.T) {
	svc, _ := accountFilterService(config.AccountModeShared)
	ctx := SystemForAccount(context.Background(), "acct-mara", "")
	_, err := svc.ListWithFilters(ctx, "transaction", accountIs("acct-dana"), "", 20, repositories.SortOptions{})
	if !errors.Is(err, entities.ErrAccountNotWorkedIn) {
		t.Fatalf("want ErrAccountNotWorkedIn, got %v", err)
	}
}

func TestListWithFilters_TheCallersOwnAccountTheInstanceAndTheSystemPass(t *testing.T) {
	svc, repo := accountFilterService(config.AccountModeShared)
	cases := []struct {
		name    string
		ctx     context.Context
		filters []repositories.FilterCondition
	}{
		{"her own account", asMember("mara", "acct-mara"), accountIs("acct-mara")},
		{"the instance's account", asMember("mara", "acct-mara"), accountIs(InstanceAccountID)},
		{"the system", context.Background(), accountIs("acct-dana")},
		{"another operator", asMember("mara", "acct-mara"),
			[]repositories.FilterCondition{{Field: "accountId", Operator: "ne", Value: "acct-dana"}}},
	}
	for _, c := range cases {
		if _, err := svc.ListWithFilters(c.ctx, "transaction", c.filters, "", 20, repositories.SortOptions{}); err != nil {
			t.Errorf("%s: refused: %v", c.name, err)
		}
	}
	if repo.listed != len(cases) {
		t.Errorf("listed %d times, want %d", repo.listed, len(cases))
	}
}

func TestListWithFilters_OffNeverRefusesANamedAccount(t *testing.T) {
	svc, repo := accountFilterService(config.AccountModeOff)
	if _, err := svc.ListWithFilters(asMember("mara", "acct-mara"), "transaction", accountIs("acct-dana"),
		"", 20, repositories.SortOptions{}); err != nil {
		t.Fatalf("off refused a listing: %v", err)
	}
	if repo.listed != 1 {
		t.Errorf("the listing never reached the repository")
	}
}

// Until the fence is armed the repository reads by the per-member rule, which
// has no account predicate: a person who names an account she is a member of
// but does not work in gets her own records there, as she did before the
// refusal existed. So nothing is refused (finding wm-dnui5h).
// The refusal covers every way a REST filter names the account column
// (finding wm-5ls9n3): the repository maps a field through CamelToSnake, so
// account_id is the same column as accountId; and an "in" condition names
// every account in its comma-separated list.
func TestListWithFilters_EverySpellingAndTheInOperatorAreRefused(t *testing.T) {
	cases := []struct {
		name   string
		filter repositories.FilterCondition
		want   error
	}{
		{"account_id eq, not a member", repositories.FilterCondition{Field: "account_id", Operator: "eq", Value: "acct-dana"},
			entities.ErrNotAccountMember},
		{"in, one value not hers", repositories.FilterCondition{Field: "accountId", Operator: "in", Value: "acct-dana"},
			entities.ErrNotAccountMember},
		{"in, her own then another", repositories.FilterCondition{Field: "accountId", Operator: "in",
			Value: "acct-mara, acct-dana"}, entities.ErrNotAccountMember},
		{"account_id in, a member's other account", repositories.FilterCondition{Field: "account_id", Operator: "in",
			Value: "acct-jo,acct-mara"}, entities.ErrAccountNotWorkedIn},
	}
	for _, c := range cases {
		svc, repo := accountFilterService(config.AccountModeShared)
		caller := asMember("mara", "acct-mara")
		if c.want == entities.ErrAccountNotWorkedIn {
			caller = asMember("jo", "acct-jo")
		}
		_, err := svc.ListWithFilters(caller, "transaction", []repositories.FilterCondition{c.filter},
			"", 20, repositories.SortOptions{})
		if !errors.Is(err, c.want) {
			t.Errorf("%s: want %v, got %v", c.name, c.want, err)
		}
		if repo.listed != 0 {
			t.Errorf("%s: a refused listing reached the repository", c.name)
		}
	}
	// An "in" list that names only her own account and the instance's passes.
	svc, repo := accountFilterService(config.AccountModeShared)
	own := repositories.FilterCondition{Field: "account_id", Operator: "in", Value: "acct-mara," + InstanceAccountID}
	if _, err := svc.ListWithFilters(asMember("mara", "acct-mara"), "transaction",
		[]repositories.FilterCondition{own}, "", 20, repositories.SortOptions{}); err != nil {
		t.Errorf("her own account and the instance's: refused: %v", err)
	}
	if repo.listed != 1 {
		t.Errorf("the listing of her own account never reached the repository")
	}
}

func TestListWithFilters_AnUnarmedInstanceNeverRefusesANamedAccount(t *testing.T) {
	for _, mode := range []string{config.AccountModeShared, config.AccountModeSingle} {
		svc, repo := unarmedAccountFilterService(mode)
		for _, named := range []string{"acct-mara", "acct-dana"} {
			if _, err := svc.ListWithFilters(asMember("jo", "acct-jo"), "transaction", accountIs(named),
				"", 20, repositories.SortOptions{}); err != nil {
				t.Errorf("%s, unarmed, naming %s: refused: %v", mode, named, err)
			}
			if _, err := svc.ListFlatWithFilters(asMember("jo", "acct-jo"), "transaction", accountIs(named),
				"", 20, repositories.SortOptions{}); err != nil {
				t.Errorf("%s, unarmed, naming %s, flat: refused: %v", mode, named, err)
			}
		}
		if repo.listed != 4 {
			t.Errorf("%s: listed %d times, want 4", mode, repo.listed)
		}
		// The same service refuses once the instance is armed: the check
		// reads Armed on every listing, not once.
		svc.fence.armed.Store(true)
		if _, err := svc.ListWithFilters(asMember("jo", "acct-jo"), "transaction", accountIs("acct-mara"),
			"", 20, repositories.SortOptions{}); !errors.Is(err, entities.ErrAccountNotWorkedIn) {
			t.Errorf("%s, armed: want ErrAccountNotWorkedIn, got %v", mode, err)
		}
	}
}

// A membership that cannot be read is an error, never a refusal or a pass;
// and the caller is not handed the agent id or the driver's text: the raw
// error is logged, and the error returned says only that the account could
// not be checked (finding wm-8j3m93).
func TestListWithFilters_AMembershipThatCannotBeReadIsAnError(t *testing.T) {
	svc, repo := accountFilterService(config.AccountModeShared)
	svc.accountRepo = exactMembers{err: errors.New("database is closed")}
	log := &errorLog{}
	svc.logger = log
	_, err := svc.ListWithFilters(asMember("mara", "acct-mara"), "transaction", accountIs("acct-dana"),
		"", 20, repositories.SortOptions{})
	if !errors.Is(err, entities.ErrAccountFilterUnchecked) {
		t.Fatalf("want ErrAccountFilterUnchecked, got %v", err)
	}
	if errors.Is(err, entities.ErrNotAccountMember) || strings.Contains(err.Error(), "database is closed") ||
		strings.Contains(err.Error(), "mara") {
		t.Errorf("the error handed to the caller carries the read's detail: %v", err)
	}
	if len(log.lines) != 1 || !strings.Contains(log.lines[0], "database is closed") {
		t.Errorf("the read's error was not logged: %q", log.lines)
	}
	if repo.listed != 0 {
		t.Errorf("the listing reached the repository")
	}
}

// The refusal carries the account the listing named and the account its
// caller works in as fields, so a client can act on it without parsing the
// sentence (finding wm-8j3m93).
func TestListWithFilters_TheRefusalCarriesBothAccounts(t *testing.T) {
	svc, _ := accountFilterService(config.AccountModeShared)
	cases := []struct {
		ctx       context.Context
		named     string
		kind      error
		phrase    string
		workingIn string
	}{
		{asMember("mara", "acct-mara"), "acct-dana", entities.ErrNotAccountMember,
			"you are not a member of account acct-dana", "acct-mara"},
		{asMember("jo", "acct-jo"), "acct-mara", entities.ErrAccountNotWorkedIn,
			"you are working in account acct-jo, not acct-mara", "acct-jo"},
		{SystemForAccount(context.Background(), "acct-mara", ""), "acct-dana", entities.ErrAccountNotWorkedIn,
			"this connection answers for account acct-mara, not acct-dana", "acct-mara"},
	}
	for _, c := range cases {
		_, err := svc.ListWithFilters(c.ctx, "transaction", accountIs(c.named), "", 20, repositories.SortOptions{})
		var refusal *entities.AccountFilterRefusal
		if !errors.As(err, &refusal) {
			t.Fatalf("%s: want an *entities.AccountFilterRefusal, got %T %v", c.phrase, err, err)
		}
		if !errors.Is(err, c.kind) {
			t.Errorf("%s: want %v, got %v", c.phrase, c.kind, err)
		}
		if refusal.Named != c.named || refusal.WorkingIn != c.workingIn {
			t.Errorf("%s: named %q working in %q, want %q and %q",
				c.phrase, refusal.Named, refusal.WorkingIn, c.named, c.workingIn)
		}
		if !strings.Contains(err.Error(), c.phrase) {
			t.Errorf("the sentence changed: %q does not hold %q", err.Error(), c.phrase)
		}
	}
}
