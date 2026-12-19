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

package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/application/presets"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/spf13/cobra"
	"go.uber.org/fx"
)

var (
	accountDeleteConfirm          bool
	accountDeleteSkipDrain        bool
	accountDeleteSkipParticipants bool
	accountDeleteDrainTimeout     time.Duration
)

var accountDeleteCmd = &cobra.Command{
	Use:   "delete <account-id>",
	Short: "Erase an account and everything of its from this instance",
	Long: `Erases the account named by its id: its events, projection rows, graph
triples, files, sessions, its members' memberships, the connector codes and
tokens that granted access to it, and its feature grants. Members who belonged
to no other account go with it. This is a hard delete and cannot be undone.

It runs the same service the app's delete button runs, so an operator can
finish a deletion the person can no longer reach: a deletion that failed
part-way leaves the account locked, and running this command finishes it.

If this binary registers steps of its own inside a deletion — unlinking the
account from something outside this instance, such as a payment provider or an
identity provider — this command runs them too, and names them before it
starts. A deletion finished here is the same deletion the app runs.

A step that fails leaves the account locked and deactivated, and running the
command again runs that step again. For a step that can never succeed — the
provider account is closed, the link is already gone at the other end and the
step calls that an error — --skip-participants erases without it. Whatever the
account was linked to elsewhere then stays linked, with the rows that named it
gone, so use it only when you know the link is already gone or is being
cleaned up another way.

The command refuses to run without --confirm, and it opens the store directly,
so it needs no running server. A server that is running keeps serving; the
account is locked before anything is removed.

Before it purges, the command waits for the background projections to reach
the head of the event log, so none of them projects the account's events after
the purge. A checkpoint row that no process advances any more — a projection
that was turned off, renamed or retired — is not waited for once it has gone
unwritten for ACCOUNT_ERASURE_DRAIN_STALE_AFTER_SECONDS. If a deletion still
times out on a row that will never move, --skip-drain purges without the wait;
use it only when you know no projection is running.

On a cell (CELL_ID), run it on the cell that holds the account: the account's
graph lives there. The command refuses an account another cell holds, and one
the account -> cell record does not hold yet (record it first with
"weos account move-cell").`,
	Args:         cobra.ExactArgs(1),
	RunE:         runAccountDelete,
	SilenceUsage: true,
}

func init() {
	accountDeleteCmd.Flags().BoolVar(&accountDeleteConfirm, "confirm", false,
		"confirm the erasure; without it the command changes nothing")
	accountDeleteCmd.Flags().DurationVar(&accountDeleteDrainTimeout, "drain-timeout", 0,
		"how long to wait for background projections to catch up before purging (default from config)")
	accountDeleteCmd.Flags().BoolVar(&accountDeleteSkipDrain, "skip-drain", false,
		"purge without waiting for background projections; for a checkpoint row that will never move")
	accountDeleteCmd.Flags().BoolVar(&accountDeleteSkipParticipants, "skip-participants", false,
		"erase without running this binary's registered steps; for a step that can never succeed")
	accountCmd.AddCommand(accountDeleteCmd)
}

func runAccountDelete(cmd *cobra.Command, args []string) error {
	accountID := args[0]
	if accountID == "" {
		return errors.New("no account id supplied")
	}
	// Refused before the store is opened: a missing --confirm must cost
	// nothing and change nothing.
	if !accountDeleteConfirm {
		return fmt.Errorf("refusing to erase account %s without --confirm: this is a hard delete "+
			"of everything the account owns and cannot be undone", accountID)
	}
	if err := requireExplicitDSN("account delete"); err != nil {
		return err
	}

	appCfg := GetConfig().Config
	if accountDeleteDrainTimeout > 0 {
		appCfg.Worker.ErasureDrainTimeout = accountDeleteDrainTimeout
	}

	erasure, partition, app, err := buildErasure(appCfg)
	if err != nil {
		return err
	}
	startCtx, startCancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
	defer startCancel()
	if err := app.Start(startCtx); err != nil {
		return fmt.Errorf("failed to start (check DATABASE_DSN): %s",
			redactDSN(rootCause(err).Error(), appCfg.DatabaseDSN))
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), fx.DefaultTimeout)
		defer stopCancel()
		_ = app.Stop(stopCtx)
	}()

	// On a cell, only the cell that holds the account erases it: its graph
	// lives on that cell, and this cell's projector would hand the erasure a
	// store that keeps nothing, so the triples would stay while the command
	// said they were gone.
	if err := application.RefuseOperatorAccountOffCell(cmd.Context(), partition, accountID); err != nil {
		return fmt.Errorf("account %s was not erased: %w", accountID, err)
	}

	// Said out loud before anything is removed: an instance whose binary
	// registered its steps into a graph this command does not carry reads as
	// "none" here, rather than erasing silently without them.
	if accountDeleteSkipParticipants {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(),
			"Skipping this binary's registered steps on your say-so: whatever the account was linked to elsewhere stays linked\n")
	} else if names := erasure.ParticipantNames(); len(names) > 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Running %d registered step(s) first: %s\n",
			len(names), strings.Join(names, ", "))
	} else {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "No registered steps to run first; erasing what is on this instance only\n")
	}

	result, err := erasure.Erase(cmd.Context(), application.EraseAccountCommand{
		AccountID:        accountID,
		RequestedBy:      "operator",
		SkipDrain:        accountDeleteSkipDrain,
		SkipParticipants: accountDeleteSkipParticipants,
	})
	if err != nil {
		if errors.Is(err, application.ErrAccountNotFound) {
			return fmt.Errorf("no account with id %s exists on this instance", accountID)
		}
		if errors.Is(err, application.ErrErasureInProgress) {
			return fmt.Errorf("a deletion of account %s is already running in this process; wait for it to finish", accountID)
		}
		if errors.Is(err, application.ErrErasureDrainTimeout) {
			return fmt.Errorf("account %s is locked but not erased: %v — run this command again "+
				"once the background projections have caught up, pass --drain-timeout to wait longer, "+
				"or pass --skip-drain if the named checkpoint belongs to a projection nothing runs any more", accountID, err)
		}
		if errors.Is(err, application.ErrErasureParticipantFailed) {
			return fmt.Errorf("account %s is locked but not erased: %v — run this command again to run that step again, "+
				"or, if it can never succeed, pass --skip-participants --confirm to erase without it "+
				"(whatever the account was linked to elsewhere then stays linked)", accountID, err)
		}
		return fmt.Errorf("account %s is locked but not erased: %v — run this command again to finish", accountID, err)
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(),
		"Erased account %s: %d member(s) lost it, %d resource(s) and %d event(s) removed\n",
		result.AccountID, result.MembersLost, result.Resources, result.Events)
	if len(result.UnscopedTables) > 0 {
		return errors.New(incompleteErasureMessage(result.AccountID, result.UnscopedTables))
	}
	return nil
}

// incompleteErasureMessage is what the command fails with when the erasure
// left tables it could not delete from. Everything else of the account is
// gone by then, so the message names what to do, not only what happened.
func incompleteErasureMessage(accountID string, tables []string) string {
	return fmt.Sprintf("the erasure of account %s is INCOMPLETE: %d table(s) have neither an account_id nor an id "+
		"column, so rows of the account may remain in them: %s. Everything else of the account is erased. Next, %s.",
		accountID, len(tables), strings.Join(tables, ", "), repositories.UnaddressedTableRemedy)
}

// buildErasure builds the graph this command erases from: the application
// module, plus the options a downstream binary registered for every graph
// that can erase an account. Those options are what carry the binary's own
// erasure participants here — without them the command would erase with an
// empty participant group, which is indistinguishable from an instance that
// legitimately registered none.
//
// It returns the cell partition too, so the command can refuse an account
// another cell holds before it erases anything.
func buildErasure(appCfg config.Config) (
	*application.AccountErasureService, application.AccountPartition, *fx.App, error,
) {
	var erasure *application.AccountErasureService
	var partition application.AccountPartition
	opts := []fx.Option{
		fx.NopLogger,
		application.Module(appCfg, presets.NewDefaultRegistry()),
	}
	opts = append(opts, customErasureFxOptions...)
	app := fx.New(append(opts, fx.Populate(&erasure, &partition))...)
	if err := app.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("could not build the erasure: %w", err)
	}
	return erasure, partition, app, nil
}
