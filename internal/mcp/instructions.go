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

package mcp

import (
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCP server instructions extension point. The protocol lets a server hand a
// connecting client standing instructions in its answer to initialize. A
// configurer cannot set them: configurers run after the server is built, and
// the SDK copies its options when it builds one. So a downstream binary
// registers its text here, in an init(), and newServerWithGates reads it.
//
// The text is one per process. It is settled when a server is built, so it is
// the same for every caller and never reads the database. A block registered
// after that reaches only the servers built later, as a configurer does.
//
// WeOS sets no limit on the text's length and does not look for duplicates: a
// block registered twice is given twice, as the binary registered it. Every
// connected model may carry the text through a whole conversation, so a
// service should keep it short.

// instructionBlocks holds the blocks registered by downstream binaries, in
// the order they were registered.
var instructionBlocks []string

// RegisterMCPInstructions appends a block of standing instructions that every
// MCP server this process builds gives to a connecting client. Call it from an
// init() in the downstream binary. White space around the text is removed, so
// two blocks are always one blank line apart; blank text is ignored.
func RegisterMCPInstructions(text string) {
	if text = strings.TrimSpace(text); text != "" {
		instructionBlocks = append(instructionBlocks, text)
	}
}

// ClearMCPInstructions empties the registry and returns the function that puts
// back what it held. It is for a test in another package, whose scenarios
// share one process; this package is internal, so no downstream binary can
// reach it.
func ClearMCPInstructions() (restore func()) {
	saved := instructionBlocks
	instructionBlocks = nil
	return func() { instructionBlocks = saved }
}

// serverOptions returns the options every server is built with: the registered
// instructions, or nil when there are none, which leaves the server as it is
// without this extension point.
func serverOptions() *mcp.ServerOptions {
	if len(instructionBlocks) == 0 {
		return nil
	}
	return &mcp.ServerOptions{Instructions: strings.Join(instructionBlocks, "\n\n")}
}
