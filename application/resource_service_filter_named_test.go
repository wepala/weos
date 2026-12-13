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
	"slices"
	"testing"

	"github.com/wepala/weos/v3/domain/repositories"
)

// accessibleIDsRepo answers FindAccessibleIDs with allowed and records each
// call's scope.
type accessibleIDsRepo struct {
	repositories.ResourceRepository
	allowed []string
	calls   int
	scope   *repositories.VisibilityScope
}

func (r *accessibleIDsRepo) FindAccessibleIDs(
	_ context.Context, ids []string, scope *repositories.VisibilityScope,
) ([]string, error) {
	r.calls++
	r.scope = scope
	var out []string
	for _, id := range ids {
		if slices.Contains(r.allowed, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

// TestFilterAccessibleResourceIDs_AsksTheRepositoryForWorkNamedForAnAccount
// pins finding wm-x15ai8: work named for an account with no person behind it
// (SystemForAccount — the stdio server started with --account, consolidation)
// is filtered by the repository, which fences it to that account once the
// fence is armed. A true system caller, which names no account, still reads
// every id without a query.
func TestFilterAccessibleResourceIDs_AsksTheRepositoryForWorkNamedForAnAccount(t *testing.T) {
	ids := []string{"urn:task:mara-1", "urn:task:dana-1", "https://schema.org/Thing"}

	repo := &accessibleIDsRepo{allowed: []string{"urn:task:mara-1"}}
	svc := &resourceService{repo: repo}
	got, err := svc.FilterAccessibleResourceIDs(SystemForAccount(context.Background(), "acct-mara", ""), ids)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []string{"https://schema.org/Thing", "urn:task:mara-1"}; !slices.Equal(got, want) {
		t.Errorf("work named for acct-mara = %v, want %v (the repository's answer and the ungated ids)", got, want)
	}
	if repo.calls != 1 || repo.scope != nil {
		t.Errorf("repository asked %d times with scope %+v, want once with a nil scope", repo.calls, repo.scope)
	}

	system := &accessibleIDsRepo{}
	svc = &resourceService{repo: system}
	got, err = svc.FilterAccessibleResourceIDs(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, ids) || system.calls != 0 {
		t.Errorf("the system = %v after %d queries, want every id and no query", got, system.calls)
	}
}
