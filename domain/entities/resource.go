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

package entities

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/wepala/weos/v3/pkg/jsonld"

	"github.com/akeemphilbert/pericarp/pkg/ddd"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
)

// InstanceAccountID is the owner of a record that belongs to the instance and
// to no person: instance configuration, and the reference data a preset seeds.
// It is not a KSUID, so it can never collide with a real account id. Such a
// record is the reference data of every account: a reader in any account may
// resolve a reference to it.
const InstanceAccountID = "instance"

// Resource represents a JSON-LD resource instance of a ResourceType.
// Ontology source: rdfs:Resource
type Resource struct {
	*ddd.BaseEntity
	typeSlug  string
	data      json.RawMessage
	status    string
	createdBy string
	accountID string
	createdAt time.Time
}

func (e *Resource) With(
	id, typeSlug string, graphData json.RawMessage, createdBy, accountID string,
) (*Resource, error) {
	if id == "" {
		return nil, fmt.Errorf("id cannot be empty")
	}
	if typeSlug == "" {
		return nil, fmt.Errorf("type slug cannot be empty")
	}
	if len(graphData) == 0 {
		return nil, fmt.Errorf("data cannot be empty")
	}
	if !json.Valid(graphData) {
		return nil, fmt.Errorf("data must be valid JSON")
	}

	e.BaseEntity = ddd.NewBaseEntity(id)
	e.typeSlug = typeSlug
	e.status = "active"
	e.createdBy = createdBy
	e.accountID = accountID
	e.createdAt = time.Now()
	e.data = graphData

	event := new(ResourceCreated).With(typeSlug, e.data, createdBy, accountID)
	if err := e.RecordEvent(event, event.EventType()); err != nil {
		return nil, fmt.Errorf("failed to record ResourceCreated event: %w", err)
	}

	return e, nil
}

func (e *Resource) Update(data json.RawMessage) error {
	e.data = data
	event := ResourceUpdated{}.With(data, e.accountID)
	return e.RecordEvent(event, event.EventType())
}

func (e *Resource) MarkDeleted() error {
	e.status = "archived"
	event := ResourceDeleted{}.With(e.accountID)
	return e.RecordEvent(event, event.EventType())
}

// ErrResourceAlreadyOwned refuses an owner assignment on a resource that
// already has an owner. An owner is never transferred between accounts.
var ErrResourceAlreadyOwned = errors.New("resource already has an owner")

// AssignAccount gives an ownerless resource its owning account and records
// ResourceAccountAssigned. It refuses a resource that already has an owner,
// even the same one, so a run can never move a resource between accounts.
func (e *Resource) AssignAccount(accountID string) error {
	if accountID == "" {
		return fmt.Errorf("account id cannot be empty")
	}
	if e.accountID != "" {
		return fmt.Errorf("assign account %s to %s: %w (owner %s)",
			accountID, e.GetID(), ErrResourceAlreadyOwned, e.accountID)
	}
	event := ResourceAccountAssigned{}.With(accountID)
	if err := e.RecordEvent(event, event.EventType()); err != nil {
		return fmt.Errorf("failed to record ResourceAccountAssigned event: %w", err)
	}
	e.accountID = accountID
	return nil
}

// ErrResourceNotInAccount refuses a move of a resource that is not in the
// account the move names as its source.
var ErrResourceNotInAccount = errors.New("resource is not in the account to move it from")

// AdoptAccount moves the resource from the account fromAccountID into
// accountID and records ResourceAccountAdopted. It refuses unless the
// resource is in fromAccountID now, so it never takes a resource out of any
// other account, and a second move of the same resource is refused rather
// than recorded twice. Whether fromAccountID may be emptied (it has no
// members) is the caller's check: the aggregate cannot see memberships.
func (e *Resource) AdoptAccount(fromAccountID, accountID string) error {
	if fromAccountID == "" || accountID == "" {
		return fmt.Errorf("move %s: the source and the target account must both be given", e.GetID())
	}
	if fromAccountID == accountID {
		return fmt.Errorf("move %s: the source and the target account are the same (%s)", e.GetID(), accountID)
	}
	if e.accountID != fromAccountID {
		return fmt.Errorf("move %s from %s to %s: %w (owner %q)",
			e.GetID(), fromAccountID, accountID, ErrResourceNotInAccount, e.accountID)
	}
	event := ResourceAccountAdopted{}.With(fromAccountID, accountID)
	if err := e.RecordEvent(event, event.EventType()); err != nil {
		return fmt.Errorf("failed to record ResourceAccountAdopted event: %w", err)
	}
	e.accountID = accountID
	return nil
}

func (e *Resource) TypeSlug() string      { return e.typeSlug }
func (e *Resource) Data() json.RawMessage { return e.data }
func (e *Resource) Status() string        { return e.status }
func (e *Resource) CreatedBy() string     { return e.createdBy }
func (e *Resource) AccountID() string     { return e.accountID }
func (e *Resource) CreatedAt() time.Time  { return e.createdAt }

func (e *Resource) Restore(
	id, typeSlug, status string,
	data json.RawMessage,
	createdBy, accountID string,
	createdAt time.Time, sequenceNo int,
) error {
	if id == "" {
		return fmt.Errorf("id cannot be empty")
	}
	e.BaseEntity = ddd.RestoreBaseEntity(id, sequenceNo)
	e.typeSlug = typeSlug
	e.data = data
	e.status = status
	e.createdBy = createdBy
	e.accountID = accountID
	e.createdAt = createdAt
	return nil
}

func (e *Resource) ApplyEvent(
	ctx context.Context, envelope domain.EventEnvelope[any],
) error {
	if err := e.BaseEntity.ApplyEvent(ctx, envelope); err != nil {
		return fmt.Errorf("base entity apply event failed: %w", err)
	}

	switch payload := envelope.Payload.(type) {
	case ResourceCreated:
		e.typeSlug = payload.TypeSlug
		e.data = payload.Data
		e.status = "active"
		e.createdBy = payload.CreatedBy
		e.accountID = payload.AccountID
		e.createdAt = payload.Timestamp
		return nil
	case ResourceUpdated:
		e.data = payload.Data
		return nil
	case ResourceDeleted:
		e.status = "archived"
		return nil
	case ResourceAccountAssigned:
		// Fills an empty owner only; the first owner always stands.
		if e.accountID == "" {
			e.accountID = payload.AccountID
		}
		return nil
	case ResourceAccountAdopted:
		// Compare-and-set: moves only a resource still in the source account,
		// so a replay over a moved resource changes nothing.
		if payload.FromAccountID != "" && e.accountID == payload.FromAccountID {
			e.accountID = payload.AccountID
		}
		return nil
	case TripleCreated, TripleDeleted:
		// Triple events are recorded on the resource entity for UoW atomicity.
		return nil
	case ResourcePublished:
		// Signal event — triggers consolidated projection write. No entity state change.
		return nil
	case FactRecorded, FactSuperseded, PlaybookConfirmed, PlaybookRejected:
		// Memory signal events — carry provenance for subscribers. No entity state change.
		return nil
	default:
		return fmt.Errorf("unknown event type: %T", envelope.Payload)
	}
}

// injectJSONLD parses data, injects @id, @type, and @context, then re-marshals.
func injectJSONLD(
	data json.RawMessage, id, typeName string, ldContext json.RawMessage,
) (json.RawMessage, error) {
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("data must be a JSON object: %w", err)
	}
	m["@id"] = id
	m["@type"] = typeName
	if len(ldContext) > 0 {
		var ctxVal interface{}
		if err := json.Unmarshal(ldContext, &ctxVal); err == nil {
			m["@context"] = ctxVal
		}
	}
	return json.Marshal(m)
}

// InjectJSONLDForUpdate is the exported version of injectJSONLD for use in service updates.
func InjectJSONLDForUpdate(
	data json.RawMessage, id, typeName string, ldContext json.RawMessage,
) (json.RawMessage, error) {
	return injectJSONLD(data, id, typeName, ldContext)
}

// SimplifyJSONLD converts JSON-LD data to plain JSON by mapping @id→id, @type→type,
// and removing @context. Supports both @graph format and legacy flat format.
// For @graph: merges entity node and edge values into a single flat object.
func SimplifyJSONLD(data, ldContext json.RawMessage) (json.RawMessage, error) {
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return data, err
	}

	// Handle @graph format.
	if graphArr, ok := doc["@graph"].([]any); ok && len(graphArr) > 0 {
		result := make(map[string]any)

		// Extract intrinsic properties from entity node.
		if entityNode, ok := graphArr[0].(map[string]any); ok {
			for k, v := range entityNode {
				switch k {
				case "@id":
					result["id"] = v
				case "@type":
					result["type"] = v
				case "@context":
					// skip
				default:
					result[k] = v
				}
			}
		}

		// Merge edge values from edges node.
		if len(graphArr) > 1 {
			if edgesNode, ok := graphArr[1].(map[string]any); ok {
				for key, val := range edgesNode {
					if key == "@id" {
						continue
					}
					// Records written before issue #515 key their edges by
					// predicate IRI; newer ones key them by property name.
					// Both forms are stored, so both must read.
					propName, known := jsonld.EdgeProperty(key, ldContext)
					if !known {
						continue
					}
					// A declared list keeps its shape, so a property the schema
					// says is a list never reads back as a bare string.
					ids, isList := jsonld.EdgeIDs(val)
					if len(ids) == 0 {
						continue
					}
					if isList {
						result[propName] = ids
						continue
					}
					result[propName] = ids[0]
				}
			}
		}

		return json.Marshal(result)
	}

	// Legacy flat format.
	if v, ok := doc["@id"]; ok {
		doc["id"] = v
		delete(doc, "@id")
	}
	if v, ok := doc["@type"]; ok {
		doc["type"] = v
		delete(doc, "@type")
	}
	delete(doc, "@context")
	return json.Marshal(doc)
}
