package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// changeableResources makes every change, and answers the read of what it
// changed with readErr.
type changeableResources struct {
	stubResourceService
	record  *entities.Resource
	readErr error
}

func (s *changeableResources) Update(
	context.Context, application.UpdateResourceCommand,
) (*entities.Resource, error) {
	return s.record, nil
}

func (s *changeableResources) GetByID(context.Context, string) (*entities.Resource, error) {
	if s.readErr != nil {
		return nil, s.readErr
	}
	return s.record, nil
}

// Copilot review 6490808923. Who may change a record may not be who may read
// it. Each update tool gives a reader the record, and tells anybody else only
// that the record they named was changed.
func TestUpdateTools_OnlyAReaderIsShownTheRecord(t *testing.T) {
	t.Parallel()
	const id = "urn:diary:1"
	record := &entities.Resource{}
	if err := record.Restore(id, "diary", "active", json.RawMessage(`{"name":"Kept"}`),
		"", "", time.Unix(0, 0).UTC(), 1); err != nil {
		t.Fatal(err)
	}
	for tool, args := range map[string]string{
		"resource_update":     `{"id":"urn:diary:1","data":{"name":"Kept"}}`,
		"person_update":       `{"id":"urn:diary:1","given_name":"Mara","family_name":"Quinn"}`,
		"organization_update": `{"id":"urn:diary:1","name":"Kept"}`,
	} {
		for name, readErr := range map[string]error{
			"may read":                  nil,
			"told there is no such one": repositories.ErrNotFound,
			"may not read":              entities.ErrAccessDenied,
			"the read cannot be judged": entities.ErrAccessUnchecked,
		} {
			t.Run(tool+", "+name, func(t *testing.T) {
				t.Parallel()
				res := callUpdateTool(t, &changeableResources{record: record, readErr: readErr}, tool, args)
				if res.IsError {
					t.Fatalf("a change that was made answers as an error: %s", resultText(res))
				}
				raw, err := json.Marshal(res.StructuredContent)
				if err != nil {
					t.Fatal(err)
				}
				if readErr != nil {
					want := `{"id":"` + id + `"}`
					if string(raw) != want || resultText(res) != want {
						t.Errorf("the answer is %s with the text %s, want only %s", raw, resultText(res), want)
					}
					return
				}
				for _, part := range []string{`"id":"` + id + `"`, `"status":"active"`, `"created_at":"1970-01-01T00:00:00Z"`} {
					if !strings.Contains(string(raw), part) {
						t.Errorf("the reader's answer %s leaves out %s", raw, part)
					}
				}
			})
		}
	}
}

func callUpdateTool(t *testing.T, svc application.ResourceService, tool, args string) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil)
	registerResourceTools(server, svc, &stubResourceTypeService{})
	registerPersonTools(server, svc)
	registerOrganizationTools(server, svc)
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0.0.1"}, nil).Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: json.RawMessage(args)})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return res
}
