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
	"fmt"
	"strings"

	mcpserver "github.com/wepala/weos/v3/internal/mcp"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var mcpViper = viper.New()

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Start the MCP server",
	Long: fmt.Sprintf(`Start the WeOS MCP (Model Context Protocol) server for LLM-driven edits.

By default every tool group is registered except those that must be asked for by
name over this transport — currently "feature", which changes instance-wide state
and is left out because stdio callers are trusted without a permission check. Use --services to expose only a subset.

Available services: %s

Examples:
  weos mcp                                   # every group except the opt-in ones (default)
  weos mcp --services website,page           # only website and page tools
  weos mcp --services website --services page # same, repeated flag syntax
  MCP_SERVICES=organization weos mcp         # env var override
  weos mcp --account <account id>            # every record this session writes belongs to that account

The account. This transport has no signed-in person, so a record it writes
names no account unless one is given. With ACCOUNT_MODE=single the session
writes for the instance's one account. With ACCOUNT_MODE=shared a write is
refused unless --account (or MCP_ACCOUNT) names the account.

On a cell (CELL_ID), the session does not start for an account another cell
holds, or for one the account -> cell record does not hold yet: run it on the
cell that holds the account, and record an unrecorded account first with
"weos account seed-cell" or "weos account move-cell". The check runs again
before every tool call, so once the account moves to another cell, an open
session refuses its tool calls; start a new session on the account's cell.`,
		strings.Join(mcpserver.ValidServiceNames(), ", ")),
	// This command is a long-running stdio server, not an interactive CLI. On a
	// runtime error, printing the full usage/help text would be noise on the
	// client's stderr and misleading, so suppress it and surface only the error.
	SilenceUsage: true,
	RunE:         runMCP,
}

func init() {
	mcpCmd.Flags().StringSlice("services", nil, "comma-separated list of tool groups to enable (default: all)")
	mcpCmd.Flags().String("account", "", "the account every record this session writes belongs to (required to write when ACCOUNT_MODE=shared; refused when ACCOUNT_MODE=off)")
	mcpViper.SetEnvPrefix("MCP")
	mcpViper.AutomaticEnv()
	_ = mcpViper.BindPFlag("services", mcpCmd.Flags().Lookup("services"))
	_ = mcpViper.BindPFlag("account", mcpCmd.Flags().Lookup("account"))
	rootCmd.AddCommand(mcpCmd)
}

func runMCP(cmd *cobra.Command, args []string) error {
	services := mcpViper.GetStringSlice("services")
	if len(services) > 0 {
		if err := mcpserver.ValidateServiceNames(services); err != nil {
			return err
		}
	}
	return mcpserver.Run(services, mcpserver.WithAccount(strings.TrimSpace(mcpViper.GetString("account"))))
}
