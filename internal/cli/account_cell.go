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
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.uber.org/fx"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/application/presets"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/internal/config"
)

var accountSeedCellCmd = &cobra.Command{
	Use:   "seed-cell <cell-id>",
	Short: "Record every account that has no cell yet on one cell (run it again freely)",
	Long: `Records, on the cell named, every account of the instance (every row of the
accounts table, with or without members) that the account -> cell record
(account_cells) does not hold yet. It is the one-time seed that puts the
accounts placed before cells existed onto the first cell, and it is safe to run
again: an account already recorded keeps its cell, so a second run, or a run
after a roll, records nothing new.

It prints how many accounts it recorded and how many it left alone. Run it once,
with the same DATABASE_DSN the cells use, before the second cell takes traffic.
An account this seed misses is recorded on the first cell it signs in on, with
a warning in that cell's log. The seed is the way to record every account at
once, up front.`,
	Args:         cobra.ExactArgs(1),
	RunE:         runAccountSeedCell,
	SilenceUsage: true,
}

var accountMoveCellCmd = &cobra.Command{
	Use:   "move-cell <account-id> <cell-id>",
	Short: "Record an account on another cell",
	Long: `Changes the cell the account -> cell record (account_cells) names for one account.

This is core's half of a move. The operator does the rest, in order: hold the
account, copy its graph directory to the new cell, run this command, point the
router in front of the cells at the new cell, then release the account. The
cell the account left refuses its next request with 421, and the router sends
the request on to the new cell.

The new cell's knowledge-graph subscriber skipped the account's events while it
was on another cell. Copy the graph directory, or rebuild the new cell's graph
(weos worker checkpoint reset oxigraph@<cell>), before the account is released.`,
	Args:         cobra.ExactArgs(2),
	RunE:         runAccountMoveCell,
	SilenceUsage: true,
}

func init() {
	accountCmd.AddCommand(accountSeedCellCmd)
	accountCmd.AddCommand(accountMoveCellCmd)
}

// cellStore builds the account -> cell record the cell commands write,
// through the application module so a fresh database is migrated first.
func cellStore(appCfg config.Config) (repositories.AccountCells, *fx.App, error) {
	var cells repositories.AccountCells
	app := fx.New(fx.NopLogger,
		application.Module(appCfg, presets.NewDefaultRegistry()),
		fx.Populate(&cells))
	if err := app.Err(); err != nil {
		return nil, nil, fmt.Errorf("could not open the account -> cell record: %w", err)
	}
	return cells, app, nil
}

func runAccountSeedCell(cmd *cobra.Command, args []string) error {
	if err := requireExplicitDSN("account seed-cell"); err != nil {
		return err
	}
	cells, app, err := cellStore(GetConfig().Config)
	if err != nil {
		return err
	}
	defer stopQuietly(app)
	return seedCell(cmd.Context(), cmd.OutOrStdout(), cells, strings.TrimSpace(args[0]))
}

// seedCell records every account of the instance (the accounts table, so an
// account with no members is recorded too) that has no cell yet on cell.
func seedCell(ctx context.Context, out io.Writer, cells repositories.AccountCells, cell string) error {
	if cell == "" {
		return fmt.Errorf("seed-cell: name the cell")
	}
	ids, err := cells.Accounts(ctx)
	if err != nil {
		return fmt.Errorf("seed-cell: list the accounts: %w", err)
	}
	recorded, err := cells.RecordUnrecorded(ctx, ids, cell)
	if err != nil {
		return fmt.Errorf("seed-cell: %w", err)
	}
	_, err = fmt.Fprintf(out, "recorded %d account(s) on cell %s; left %d already on a cell\n",
		recorded, cell, len(ids)-recorded)
	return err
}

func runAccountMoveCell(cmd *cobra.Command, args []string) error {
	if err := requireExplicitDSN("account move-cell"); err != nil {
		return err
	}
	cells, app, err := cellStore(GetConfig().Config)
	if err != nil {
		return err
	}
	defer stopQuietly(app)
	return moveCell(cmd.Context(), cmd.OutOrStdout(), cells, strings.TrimSpace(args[0]), strings.TrimSpace(args[1]))
}

func moveCell(ctx context.Context, out io.Writer, cells repositories.AccountCells, account, cell string) error {
	if account == "" || cell == "" {
		return fmt.Errorf("move-cell: name the account and the cell")
	}
	from, err := cells.Move(ctx, account, cell)
	if err != nil {
		return fmt.Errorf("move-cell: %w", err)
	}
	if from == "" {
		from = "(none recorded)"
	}
	_, err = fmt.Fprintf(out, "moved account %s from cell %s to cell %s\n", account, from, cell)
	return err
}

func stopQuietly(app *fx.App) {
	_ = app.Stop(context.Background())
}
