package mcp

import (
	"context"
	"fmt"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/domain/entities"

	"github.com/google/jsonschema-go/jsonschema"
)

// UpdatedOutput is an update tool's answer to a caller who may change a record
// and not read it: the change was made to the record they named.
type UpdatedOutput struct {
	ID string `json:"id"`
}

// updateOutput is what an update tool answers once the change is made: the
// record as show gives it to a caller who may read it, and UpdatedOutput to
// anybody else. The updated record holds what the call did not send, such as
// when it was created. A read that fails for any reason shows nothing and is
// not reported: the change was made, and the caller's own read gives its error.
func updateOutput[Out any](
	ctx context.Context, svc application.ResourceService, updated *entities.Resource,
	show func(*entities.Resource) Out,
) any {
	if _, err := svc.GetByID(ctx, updated.GetID()); err != nil {
		return UpdatedOutput{ID: updated.GetID()}
	}
	return show(updated)
}

// updateOutputSchema is the schema of updateOutput's two answers: Out's own,
// with nothing but the id required. It panics when Out has no schema, as
// mcp.AddTool does for a type it infers one from.
func updateOutputSchema[Out any]() *jsonschema.Schema {
	schema, err := jsonschema.For[Out](nil)
	if err != nil {
		panic(fmt.Sprintf("the output schema of an update tool: %v", err))
	}
	schema.Required = []string{"id"}
	return schema
}
