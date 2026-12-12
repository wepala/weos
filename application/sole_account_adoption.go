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
	"time"

	"github.com/wepala/weos/v3/domain/entities"
)

// The sole-account adoption (`weos maintenance assign-owner --sole-account`).
//
// An instance that ran before accounts were fenced holds history that names no
// account: what the stdio server, the CLI and every background pass wrote.
// AssignOwner cannot reach it — it selects by creator, and a system write has
// none. This selects every live resource with no account, whoever created it,
// and gives each the instance's ONE account, by the same
// Resource.AccountAssigned event and the same read-back as AssignOwner. It
// fills empty owners only, so a second run finds nothing and stores nothing.
//
// It refuses on an instance that holds more than one account, because it then
// cannot tell whose records they are; an operator names the account the old
// history joins (AdoptSoleAccountCommand.AccountID). A record of an
// instance-scoped type is the instance's own, on any instance, and is given to
// InstanceAccountID rather than to a person's account.

var (
	// ErrSoleAccountAmbiguous refuses an adoption on an instance that holds
	// more than one account when the command names none.
	ErrSoleAccountAmbiguous = errors.New("adopt into the sole account: the instance holds more than one account, " +
		"so it cannot tell whose records these are")
	// ErrAdoptionStopped ends an adoption after adoptionMaxConsecutiveFailures
	// assignments in a row failed: the store is failing, not one record.
	ErrAdoptionStopped = errors.New("adopt into the sole account: stopped after too many assignments in a row failed")
	// ErrSoleAccountUnknown refuses an account the command names that does not
	// exist or has no member.
	ErrSoleAccountUnknown = errors.New("adopt into the sole account: no account with that id has a member on this instance")
)

const (
	// adoptionMaxConsecutiveFailures is how many assignments in a row may fail
	// before the run stops. One unreadable resource is skipped and reported; a
	// store that fails every write must not be tried once per resource through
	// years of history.
	adoptionMaxConsecutiveFailures = 10
	// adoptionProgressInterval is how many assignments a run makes between two
	// progress lines in the log.
	adoptionProgressInterval = 500
)

// AdoptSoleAccountCommand selects every live resource with no account.
type AdoptSoleAccountCommand struct {
	// AccountID names the account the history joins. Empty means the
	// instance's one account; it is required when the instance holds more.
	AccountID string
	// DryRun counts and writes nothing.
	DryRun bool
	// Limit bounds how many resources one run assigns; zero means all. A run
	// cut short, by this or by a power-off, is finished by the next one.
	Limit int
}

// AdoptSoleAccountReport says what an adoption found and did.
type AdoptSoleAccountReport struct {
	// AccountID is the account the history was given to; empty when the run
	// refused or the instance holds no account yet.
	AccountID string
	// Accounts is how many accounts with members the instance holds.
	Accounts int
	// Ownerless is how many resources named no account when the run started.
	Ownerless int
	// Assigned is how many this run gave an account, one event each.
	Assigned int
	// AssignedToInstance is how many of those were records of an
	// instance-scoped type, given to the instance rather than to a person.
	AssignedToInstance int
	// Skipped is how many gained an account while the run was under way.
	Skipped int
	// Left is how many resources still name no account after the run.
	Left int
	// Refused says the run assigned no person's record, and Reason why.
	Refused bool
	Reason  string
	DryRun  bool
	// NeedsReproject and ForeignRows are as in AssignOwnerReport.
	NeedsReproject []AssignOwnerSkip
	ForeignRows    []AssignOwnerForeignRow
	// Failed lists the resources whose assignment returned an error, each
	// with the error. The run went on past them; the next run tries them again.
	Failed []AssignOwnerSkip
	// Elapsed is how long the run took.
	Elapsed time.Duration
}

// AdoptSoleAccount gives every live resource that names no account the
// instance's one account. See the top of this file.
func (s *OwnerBackfillService) AdoptSoleAccount(
	ctx context.Context, cmd AdoptSoleAccountCommand,
) (AdoptSoleAccountReport, error) {
	started := time.Now()
	report := AdoptSoleAccountReport{DryRun: cmd.DryRun}
	if s.fenceReader == nil {
		return report, errors.New("adopt into the sole account: this service was built without a reader of the instance's accounts")
	}
	accounts, err := s.fenceReader.AccountsWithMembers(ctx)
	if err != nil {
		return report, fmt.Errorf("adopt into the sole account: list the accounts that have members: %w", err)
	}
	report.Accounts = len(accounts)
	if report.Ownerless, err = s.fenceReader.CountOwnerless(ctx); err != nil {
		return report, fmt.Errorf("adopt into the sole account: %w", err)
	}
	report.Left = report.Ownerless

	var refusal error
	switch {
	case report.Ownerless == 0 && cmd.AccountID == "":
		// Nothing names no account, so there is nothing to refuse: a shared
		// instance with many accounts starts clean on every boot.
	case cmd.AccountID != "":
		if !containsString(accounts, cmd.AccountID) {
			return report, fmt.Errorf("%w: %s", ErrSoleAccountUnknown, cmd.AccountID)
		}
		report.AccountID = cmd.AccountID
	case len(accounts) == 1:
		report.AccountID = accounts[0]
	case len(accounts) == 0:
		report.Refused = true
		report.Reason = "the instance holds no account yet, so there is no account to give its records to"
	default:
		report.Refused = true
		report.Reason = fmt.Sprintf("the instance holds %d accounts, so it cannot tell whose records these are; "+
			"name the account the old history joins with --account", len(accounts))
		refusal = ErrSoleAccountAmbiguous
	}
	if report.Ownerless == 0 || cmd.DryRun {
		return s.finishAdoption(ctx, report, started, refusal)
	}
	if s.eventStore == nil || s.dispatcher == nil {
		return report, ErrOwnerBackfillReadOnly
	}
	if s.projOwners == nil {
		return report, fmt.Errorf("adopt into the sole account: the resource repository %T cannot read the owner "+
			"of its projection rows, so an assignment could not be checked", s.repo)
	}
	ownerless, err := s.fenceReader.FindOwnerless(ctx, 0)
	if err != nil {
		return report, fmt.Errorf("adopt into the sole account: %w", err)
	}
	everyone := func(*entities.Resource) bool { return true }
	every := s.adoptionProgressEvery
	if every <= 0 {
		every = adoptionProgressInterval
	}
	failuresInARow := 0
	for _, r := range ownerless {
		if err := ctx.Err(); err != nil {
			return s.finishAdoption(ctx, report, started, err)
		}
		target := report.AccountID
		instance := s.fence.InstanceScoped(r.TypeSlug)
		if instance {
			target = InstanceAccountID
		}
		if target == "" {
			continue // a person's record, and the run was refused
		}
		if cmd.Limit > 0 && report.Assigned >= cmd.Limit {
			break
		}
		outcome, note, err := s.assignWhere(ctx, r.ID, target, everyone)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return s.finishAdoption(ctx, report, started, ctxErr)
			}
			// One resource that cannot be assigned does not stop the rest: it
			// is reported, and the next run tries it again.
			report.Failed = append(report.Failed, AssignOwnerSkip{ID: r.ID, TypeSlug: r.TypeSlug, Reason: err.Error()})
			s.logger.Error(ctx, "the sole-account adoption could not assign a resource and went on to the next",
				"id", r.ID, "type", r.TypeSlug, "error", err)
			failuresInARow++
			if failuresInARow >= adoptionMaxConsecutiveFailures {
				s.logger.Error(ctx, "the sole-account adoption stopped: too many assignments in a row failed",
					"failures", failuresInARow, "last", r.ID)
				return s.finishAdoption(ctx, report, started, fmt.Errorf(
					"%w (%d, the last on %s): %w", ErrAdoptionStopped, failuresInARow, r.ID, err))
			}
			continue
		}
		failuresInARow = 0
		switch outcome {
		case assignedOwner:
			report.Assigned++
			if instance {
				report.AssignedToInstance++
			}
			if report.Assigned%every == 0 {
				s.logger.Info(ctx, "sole-account adoption progress",
					"assigned", report.Assigned, "ownerless", report.Ownerless,
					"elapsed", time.Since(started).Round(time.Millisecond).String())
			}
		case gainedOwner:
			report.Skipped++
		case readModelBehind:
			report.NeedsReproject = append(report.NeedsReproject,
				AssignOwnerSkip{ID: r.ID, TypeSlug: r.TypeSlug, Reason: note.reason})
		case rowOwnedElsewhere:
			report.ForeignRows = append(report.ForeignRows, AssignOwnerForeignRow{
				ID: r.ID, TypeSlug: r.TypeSlug, Table: note.row.Table, RowAccountID: note.row.AccountID,
				RecordAccountID: target, Reason: note.reason,
			})
		}
	}
	return s.finishAdoption(ctx, report, started, refusal)
}

// finishAdoption counts what is left, arms the fence when nothing is, and
// logs the run's one summary line.
func (s *OwnerBackfillService) finishAdoption(
	ctx context.Context, report AdoptSoleAccountReport, started time.Time, runErr error,
) (AdoptSoleAccountReport, error) {
	// A canceled run still reports what it left, on a context of its own.
	countCtx := context.WithoutCancel(ctx)
	if left, err := s.fenceReader.CountOwnerless(countCtx); err == nil {
		report.Left = left
	}
	if s.fence != nil && !report.DryRun {
		if _, err := s.fence.Refresh(countCtx); err != nil && s.logger != nil {
			s.logger.Warn(ctx, "the sole-account adoption could not refresh the account fence", "error", err)
		}
	}
	report.Elapsed = time.Since(started)
	if s.logger != nil {
		s.logger.Info(ctx, "sole-account adoption finished",
			"account", report.AccountID, "accounts", report.Accounts, "ownerless", report.Ownerless,
			"assigned", report.Assigned, "assignedToInstance", report.AssignedToInstance,
			"left", report.Left, "failed", len(report.Failed), "needsReproject", len(report.NeedsReproject),
			"refused", report.Refused, "dryRun", report.DryRun,
			"elapsed", report.Elapsed.String())
	}
	return report, runErr
}

func containsString(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
