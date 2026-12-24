package application

import (
	"encoding/json"
	"fmt"

	"github.com/wepala/weos/v3/domain/entities"
)

// ExtractResourceFields parses intrinsic properties from a Resource's JSON-LD data.
func ExtractResourceFields(r *entities.Resource) (map[string]any, error) {
	simplified, err := entities.SimplifyJSONLD(r.Data(), nil)
	if err != nil {
		simplified = r.Data()
	}
	var fields map[string]any
	if err := json.Unmarshal(simplified, &fields); err != nil {
		return nil, err
	}
	return fields, nil
}

// withStoredStatus returns data with entity's status when data names none: the
// status in the stored document, or the record's own for a document that holds
// none. It returns data unchanged when the record has neither.
func withStoredStatus(entity *entities.Resource, data json.RawMessage) (json.RawMessage, error) {
	var sent map[string]json.RawMessage
	if err := json.Unmarshal(data, &sent); err != nil {
		return nil, fmt.Errorf("failed to parse resource data: %w", err)
	}
	if _, named := sent["status"]; named {
		return data, nil
	}
	// A stored document that cannot be parsed holds no status to carry, so the
	// record's own answers, as it does for a document without one.
	stored, _ := ExtractResourceFields(entity)
	status := StringField(stored, "status")
	if status == "" {
		status = entity.Status()
	}
	if status == "" {
		return data, nil
	}
	raw, err := json.Marshal(status)
	if err != nil {
		return nil, err
	}
	if sent == nil { // data was the JSON null
		sent = map[string]json.RawMessage{}
	}
	sent["status"] = raw
	return json.Marshal(sent)
}

// StringField extracts a string value from a map, returning "" if missing.
func StringField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}
