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

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpserver "github.com/wepala/weos/v3/internal/mcp"
	"github.com/wepala/weos/v3/pkg/cli"

	"github.com/cucumber/godog"
	"github.com/labstack/echo/v4"
	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestMCPServerInstructions runs the acceptance contract for the instructions
// half of story wm-pv20o7.1. Both transports are the real ones: Streamable
// HTTP behind a session, and `weos mcp` in a process of its own.
//
//	GODOG_TAGS=@story-pv20o7-1 go test ./tests/e2e/ -run TestMCPServerInstructions
func TestMCPServerInstructions(t *testing.T) {
	tags := "~@wip"
	if override := os.Getenv("GODOG_TAGS"); override != "" {
		tags = override
	}
	suite := godog.TestSuite{
		Name:                "mcp-server-instructions",
		ScenarioInitializer: initMCPInstructionsScenario,
		Options: &godog.Options{
			Format:   "pretty",
			Paths:    []string{"features/mcp_server_instructions.feature"},
			Tags:     tags,
			Strict:   true,
			TestingT: t,
		},
	}
	if suite.Run() != 0 {
		t.Fatal("MCP server instructions acceptance scenarios failed")
	}
}

// --- a downstream binary ----------------------------------------------------

// downstreamInstructionsEnv, when set, makes this test binary act as a binary
// built on WeOS: it registers the instruction blocks the variable holds (a
// JSON array) and then runs `weos mcp`.
const downstreamInstructionsEnv = "WEOS_E2E_DOWNSTREAM_INSTRUCTIONS"

// runAsDownstreamMCPServer is called by TestMain. It does what a downstream
// main() does, through the public package only, so the stdio scenario runs the
// command that ships rather than a server built in the test.
func runAsDownstreamMCPServer() (handled bool, code int) {
	raw, ok := os.LookupEnv(downstreamInstructionsEnv)
	if !ok {
		return false, 0
	}
	var blocks []string
	if err := json.Unmarshal([]byte(raw), &blocks); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", downstreamInstructionsEnv, err)
		return true, 2
	}
	for _, b := range blocks {
		cli.RegisterMCPInstructions(b)
	}
	os.Args = []string{"weos", "mcp"}
	if err := cli.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return true, 1
	}
	return true, 0
}

// --- the world --------------------------------------------------------------

type instructionsWorld struct {
	*mcpOverHTTPWorld

	// blocks is the text as the scenario registered it, blank text included.
	blocks []string
	// stdio is the conversation with the child process, and stdioErr what
	// that process wrote to stderr.
	stdio    *gomcp.ClientSession
	stdioErr *bytes.Buffer
	account  string
	// connected is who opened a conversation, in order.
	connected []string
	tools     []string
}

func initMCPInstructionsScenario(sc *godog.ScenarioContext) {
	w := &instructionsWorld{mcpOverHTTPWorld: newMCPOverHTTPWorld()}
	restore := func() {}

	sc.Before(func(ctx context.Context, _ *godog.Scenario) (context.Context, error) {
		restore = mcpserver.ClearMCPInstructions()
		return ctx, nil
	})
	sc.After(func(ctx context.Context, _ *godog.Scenario, _ error) (context.Context, error) {
		if w.stdio != nil {
			_ = w.stdio.Close() // ends the child process; the scenario is judged by now, so an error changes no result
		}
		w.close()
		restore()
		return ctx, nil
	})

	// The instance starts when the account is staged, after the service has
	// registered its text: the text is read when the server is built.
	sc.Given(`^a WeOS instance where password sign-in is enabled and requests are authenticated by their session$`,
		func() error { return nil })
	sc.Given(`^the service registers these standing instructions at start-up:$`, w.registers)
	sc.Given(`^the service then registers these standing instructions:$`, w.registers)
	sc.Given(`^the service registers no standing instructions$`, func() error { return nil })
	sc.Given(`^the service (?:then )?registers standing instructions that are blank$`, w.registersBlank)
	sc.Given(`^the account "([^"]*)", whose owner "([^"]*)" signs in with password "([^"]*)"$`, w.accountOwnedBy)
	sc.Given(`^"([^"]*)" also belongs to "([^"]*)"$`, func(email, account string) error {
		return w.addMember(email, account, "member")
	})
	sc.Given(`^an MCP client attached to the store over the local stdio transport$`, func() error { return nil })

	sc.When(`^"([^"]*)" opens an MCP conversation with the instance$`, w.opens)
	sc.When(`^each of them opens an MCP conversation with the instance$`, w.eachOpens)
	sc.When(`^it opens a conversation with the server$`, w.stdioOpens)
	sc.When(`^they list the server's tools$`, w.listTools)

	sc.Then(`^(?:they are|it is) given these standing instructions:$`, func(doc *godog.DocString) error {
		return w.givenExactly(w.lastConversation(), doc.Content)
	})
	sc.Then(`^they are given no standing instructions$`, w.givenNone)
	sc.Then(`^the listing includes "([^"]*)"$`, w.listingIncludes)
	sc.Then(`^the standing instructions they are given hold both blocks$`, w.holdBothBlocks)
	sc.Then(`^the block registered first comes before the block registered second$`, w.firstBeforeSecond)
	sc.Then(`^the two blocks are separated by one blank line$`, w.oneBlankLineBetween)
	sc.Then(`^the standing instructions they are given end with no blank line$`, w.endWithNoBlankLine)
	sc.Then(`^"([^"]*)" is given the (?:same standing instructions|standing instructions the service registered)$`,
		func(email string) error { return w.givenExactly(w.clients[email], strings.Join(w.blocks, "\n\n")) })
}

// --- staging ----------------------------------------------------------------

func (w *instructionsWorld) registers(doc *godog.DocString) error {
	w.blocks = append(w.blocks, doc.Content)
	cli.RegisterMCPInstructions(doc.Content)
	return nil
}

func (w *instructionsWorld) registersBlank() error {
	return w.registers(&godog.DocString{Content: " \n\t\n"})
}

func (w *instructionsWorld) accountOwnedBy(name, email, password string) error {
	if w.app == nil {
		var mountErr error
		w.mountExtraRoutes = func(api *echo.Group, guards []echo.MiddlewareFunc) {
			mountErr = w.mountMCP(api, guards)
		}
		if err := w.boot(false); err != nil {
			return err
		}
		if mountErr != nil {
			return mountErr
		}
	}
	w.account = name
	return w.accountWithOwner(name, email, password)
}

// --- connecting -------------------------------------------------------------

func (w *instructionsWorld) opens(email string) error {
	if _, err := w.mcpClient(email, w.account); err != nil {
		return err
	}
	w.connected = append(w.connected, email)
	return nil
}

func (w *instructionsWorld) eachOpens() error {
	for _, email := range w.order {
		if err := w.opens(email); err != nil {
			return err
		}
	}
	return nil
}

// stdioOpens starts the downstream binary as a process and speaks MCP to it
// over its standard input and output, which is all a local client has.
func (w *instructionsWorld) stdioOpens() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "weos-mcp-stdio-e2e-")
	if err != nil {
		return err
	}
	w.tmpDir = dir
	blocks, err := json.Marshal(w.blocks)
	if err != nil {
		return err
	}
	cmd := exec.Command(self)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		downstreamInstructionsEnv+"="+string(blocks),
		"DATABASE_DSN="+filepath.Join(dir, "stdio.db"),
		"LOG_LEVEL=error",
	)
	w.stdioErr = &bytes.Buffer{}
	cmd.Stderr = w.stdioErr
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	client := gomcp.NewClient(&gomcp.Implementation{Name: "acceptance", Version: "0.1.0"}, nil)
	w.stdio, err = client.Connect(ctx, &gomcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return fmt.Errorf("could not open a conversation over stdio: %w\n%s", err, w.stdioErr)
	}
	return nil
}

func (w *instructionsWorld) listTools() error {
	res, err := w.lastConversation().ListTools(context.Background(), nil)
	if err != nil {
		return err
	}
	for _, tool := range res.Tools {
		w.tools = append(w.tools, tool.Name)
	}
	return nil
}

func (w *instructionsWorld) lastConversation() *gomcp.ClientSession {
	if w.stdio != nil {
		return w.stdio
	}
	if len(w.connected) == 0 {
		return nil
	}
	return w.clients[w.connected[len(w.connected)-1]]
}

// --- outcomes ---------------------------------------------------------------

func instructionsGiven(session *gomcp.ClientSession) (string, error) {
	if session == nil || session.InitializeResult() == nil {
		return "", fmt.Errorf("no MCP conversation was opened")
	}
	return session.InitializeResult().Instructions, nil
}

func (w *instructionsWorld) givenExactly(session *gomcp.ClientSession, want string) error {
	got, err := instructionsGiven(session)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("the client was given %q, want %q", got, want)
	}
	return nil
}

// givenNone reads the answer to initialize as it crosses the wire. A client
// library reads an absent field and an empty one alike, and the contract is
// that the field is absent.
func (w *instructionsWorld) givenNone() error {
	if err := w.givenExactly(w.lastConversation(), ""); err != nil {
		return err
	}
	p := w.people[w.connected[len(w.connected)-1]]
	req, err := http.NewRequest(http.MethodPost, w.server.URL+"/api/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",`+
			`"capabilities":{},"clientInfo":{"name":"acceptance","version":"0.1.0"}}}`))
	if err != nil {
		return err
	}
	req.Header.Set("Cookie", p.cookie)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }() // the body is read in full below; closing only frees the connection
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if !strings.Contains(string(raw), `"serverInfo"`) {
		return fmt.Errorf("the instance did not answer initialize: status %d body %s", res.StatusCode, raw)
	}
	if strings.Contains(string(raw), `"instructions"`) {
		return fmt.Errorf("the opening answer carries an instructions field: %s", raw)
	}
	return nil
}

func (w *instructionsWorld) listingIncludes(tool string) error {
	if !contains(w.tools, tool) {
		return fmt.Errorf("the listing does not offer %q; it offers %v", tool, w.tools)
	}
	return nil
}

// bothBlocks returns what the client was given and where each of the two
// registered blocks starts in it.
func (w *instructionsWorld) bothBlocks() (given string, first, second int, err error) {
	if len(w.blocks) != 2 {
		return "", 0, 0, fmt.Errorf("the service registered %d blocks, not two", len(w.blocks))
	}
	if given, err = instructionsGiven(w.lastConversation()); err != nil {
		return "", 0, 0, err
	}
	first, second = strings.Index(given, w.blocks[0]), strings.Index(given, w.blocks[1])
	if first < 0 || second < 0 {
		return "", 0, 0, fmt.Errorf("the client was given %q, which does not hold both of %q", given, w.blocks)
	}
	return given, first, second, nil
}

func (w *instructionsWorld) holdBothBlocks() error {
	_, _, _, err := w.bothBlocks()
	return err
}

func (w *instructionsWorld) firstBeforeSecond() error {
	given, first, second, err := w.bothBlocks()
	if err != nil {
		return err
	}
	if first >= second {
		return fmt.Errorf("the blocks are out of order in %q", given)
	}
	return nil
}

func (w *instructionsWorld) oneBlankLineBetween() error {
	given, first, second, err := w.bothBlocks()
	if err != nil {
		return err
	}
	if between := given[first+len(w.blocks[0]) : second]; between != "\n\n" {
		return fmt.Errorf("%q stands between the blocks, want one blank line", between)
	}
	return nil
}

func (w *instructionsWorld) endWithNoBlankLine() error {
	given, err := instructionsGiven(w.lastConversation())
	if err != nil {
		return err
	}
	if given == "" || strings.TrimRight(given, " \t\r\n") != given {
		return fmt.Errorf("the client was given %q, which is empty or ends in white space", given)
	}
	return nil
}
