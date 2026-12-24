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
	"bytes"
	"context"
	"encoding/json"
	"iter"
	"log/slog"
	"strings"
	"sync"
	"testing"

	appagents "github.com/wepala/weos/v3/application/agents"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

func withCleanInstructions(t *testing.T) {
	t.Helper()
	t.Cleanup(ClearMCPInstructions())
}

// initializeResult opens a conversation with server and returns what the
// client was handed.
func initializeResult(t *testing.T, server *mcp.Server) *mcp.InitializeResult {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatalf("connect server: %v", err)
	}
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("connect client: %v", err)
	}
	return client.InitializeResult()
}

func TestServerOptions_JoinsTheRegisteredBlocks(t *testing.T) {
	for name, tc := range map[string]struct {
		blocks []string
		want   string
	}{
		"nothing registered":        {nil, ""},
		"only blank text":           {[]string{"", " \n\t\n"}, ""},
		"in the order registered":   {[]string{"b", "a"}, "b\n\na"},
		"a blank between two":       {[]string{"a", "\n\n", "b"}, "a\n\nb"},
		"white space around text":   {[]string{"\na\n\n", "\n\tb\n"}, "a\n\nb"},
		"a block's own blank lines": {[]string{"a\n\nstill a", "b"}, "a\n\nstill a\n\nb"},
		"the same text twice":       {[]string{"a", "a"}, "a\n\na"},
	} {
		t.Run(name, func(t *testing.T) {
			withCleanInstructions(t)
			for _, b := range tc.blocks {
				RegisterMCPInstructions(b)
			}
			opts := serverOptions()
			if tc.want == "" {
				if opts != nil {
					t.Fatalf("options = %+v, want nil, as for a server without this extension", opts)
				}
				return
			}
			if opts == nil || opts.Instructions != tc.want {
				t.Fatalf("options = %+v, want instructions %q", opts, tc.want)
			}
		})
	}
}

// The text is settled when a server is built: a block registered afterwards
// reaches the servers built later and leaves the first one as it was.
func TestInstructions_ALateBlockReachesOnlyServersBuiltLater(t *testing.T) {
	withCleanInstructions(t)
	RegisterMCPInstructions("first")
	early := fullServer(t)
	RegisterMCPInstructions("late")
	later := fullServer(t)

	if got := initializeResult(t, early).Instructions; got != "first" {
		t.Errorf("the server built before the late block gives %q, want %q", got, "first")
	}
	if got := initializeResult(t, later).Instructions; got != "first\n\nlate" {
		t.Errorf("the server built after it gives %q, want both blocks", got)
	}
}

// A late block reaches nobody who connects to the server that is running, so
// the registration says so. One made in time says nothing.
func TestInstructions_ALateBlockIsWarnedAbout(t *testing.T) {
	withCleanInstructions(t)
	var out bytes.Buffer
	was := instructionsLog
	instructionsLog = slog.New(slog.NewTextHandler(&out, nil))
	t.Cleanup(func() { instructionsLog = was })

	RegisterMCPInstructions("in time")
	fullServer(t)
	RegisterMCPInstructions("  ") // registers nothing, so nothing is late
	if out.Len() != 0 {
		t.Fatalf("a block registered in time was warned about: %s", out.String())
	}
	RegisterMCPInstructions("late")
	if got := out.String(); strings.Count(got, "level=WARN") != 1 || !strings.Contains(got, "RegisterMCPInstructions") {
		t.Fatalf("want one warning naming RegisterMCPInstructions, got: %q", got)
	}
}

// Run with -race: a registration off the init path may meet a server being
// built.
func TestInstructions_RegisteringWhileAServerIsBuiltIsSafe(t *testing.T) {
	withCleanInstructions(t)
	was := instructionsLog
	instructionsLog = slog.New(slog.DiscardHandler)
	t.Cleanup(func() { instructionsLog = was })

	const blocks = 8
	var wg sync.WaitGroup
	for range blocks {
		wg.Add(2)
		go func() { defer wg.Done(); RegisterMCPInstructions("x") }()
		go func() { defer wg.Done(); serverOptions() }()
	}
	wg.Wait()
	if got := strings.Count(serverOptions().Instructions, "x"); got != blocks {
		t.Fatalf("%d blocks are held, want %d", got, blocks)
	}
}

// requestRecorder is a model that keeps every request the agent sends it.
type requestRecorder struct{ requests []string }

func (*requestRecorder) Name() string { return "request-recorder" }

func (r *requestRecorder) GenerateContent(
	_ context.Context, req *model.LLMRequest, _ bool,
) iter.Seq2[*model.LLMResponse, error] {
	raw, err := json.Marshal(struct {
		Contents []*genai.Content
		Config   *genai.GenerateContentConfig
	}{req.Contents, req.Config})
	return func(yield func(*model.LLMResponse, error) bool) {
		if err != nil {
			yield(nil, err)
			return
		}
		r.requests = append(r.requests, string(raw))
		yield(&model.LLMResponse{Content: genai.NewContentFromText("done", genai.RoleModel)}, nil)
	}
}

type quietLogger struct{}

func (quietLogger) Debug(context.Context, string, ...any) {}
func (quietLogger) Info(context.Context, string, ...any)  {}
func (quietLogger) Warn(context.Context, string, ...any)  {}
func (quietLogger) Error(context.Context, string, ...any) {}

// Finding wm-tmzkeb. The in-app assistant consumes the server third-party AIs
// connect to, so its MCP session is handed the instructions too, and they are
// written for a person's own AI: the assistant must not act on them. ADK's MCP
// toolset takes the tools of a session and drops its instructions. This runs a
// real turn and reads everything the model was sent, so an ADK upgrade that
// starts passing them on fails here; the in-memory server must then be built
// without them.
func TestInstructions_DoNotReachTheInAppAssistantsModel(t *testing.T) {
	withCleanInstructions(t)
	const text = "Call alerts_due at the start of every conversation."
	RegisterMCPInstructions(text)
	server, err := NewConfiguredServer(&stubResourceTypeService{}, &stubResourceService{},
		nil, nil, nil, nil, ungated, slog.Default())
	if err != nil {
		t.Fatalf("NewConfiguredServer: %v", err)
	}
	if got := initializeResult(t, server).Instructions; got != text {
		t.Fatalf("an in-memory session is given %q, want the instructions", got)
	}

	llm := &requestRecorder{}
	assistant := appagents.NewOrchestrator(llm, session.InMemoryService(), quietLogger{})
	assistant.SetToolsetFactory(AgentToolsetFactory(server, AgentToolsetConfig{}), []string{"resource_get"})
	if _, err := assistant.Converse(context.Background(), "c1", "u1", "what do we know?"); err != nil {
		t.Fatalf("a turn with the assistant: %v", err)
	}
	if len(llm.requests) == 0 {
		t.Fatal("the model was never asked")
	}
	for _, req := range llm.requests {
		// The tools prove the request was built from this MCP session.
		if !strings.Contains(req, "resource_get") {
			t.Errorf("the model was not offered the server's tools: %s", req)
		}
		if strings.Contains(req, "alerts_due") {
			t.Errorf("the model was sent the server's instructions: %s", req)
		}
	}
}
