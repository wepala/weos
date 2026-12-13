package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/pkg/jsonld"

	"github.com/akeemphilbert/pericarp/pkg/auth"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"go.uber.org/fx"
)

// subscribeEventHandlers registers all projection event handlers with the dispatcher.
func subscribeEventHandlers(params struct {
	fx.In
	Dispatcher   *domain.EventDispatcher
	EventStore   domain.EventStore
	RTRepo       repositories.ResourceTypeRepository
	ResourceRepo repositories.ResourceRepository
	TripleRepo   repositories.TripleRepository
	ProjMgr      repositories.ProjectionManager
	Logger       entities.Logger
}) error {
	if err := subscribeResourceTypeHandlers(
		params.Dispatcher, params.RTRepo, params.ProjMgr, params.Logger,
	); err != nil {
		return fmt.Errorf("resource type handlers: %w", err)
	}
	if err := subscribeResourceHandlers(
		params.Dispatcher, params.EventStore, params.ResourceRepo, params.Logger,
	); err != nil {
		return fmt.Errorf("resource handlers: %w", err)
	}
	if err := subscribeTripleHandlers(
		params.Dispatcher, params.TripleRepo, params.Logger,
	); err != nil {
		return fmt.Errorf("triple handlers: %w", err)
	}
	return nil
}

// --- ResourceType projection handlers ---

func subscribeResourceTypeHandlers(
	d *domain.EventDispatcher,
	repo repositories.ResourceTypeRepository,
	projMgr repositories.ProjectionManager,
	logger entities.Logger,
) error {
	if err := domain.Subscribe(d, "ResourceType.Created",
		func(ctx context.Context, env domain.EventEnvelope[entities.ResourceTypeCreated]) error {
			p := env.Payload
			entity := &entities.ResourceType{}
			if err := entity.Restore(
				env.AggregateID, p.Name, p.Slug, p.Description, "active",
				p.Context, p.Schema, p.Timestamp, env.SequenceNo,
			); err != nil {
				return err
			}
			// Replay-idempotent (a handler constraint, and `worker reproject`
			// re-runs this handler over history): a row that already exists
			// for this aggregate converges via Update instead of failing
			// Save's unique constraints. The probe must see soft-deleted rows
			// too — a history holding ResourceType.Deleted leaves one behind,
			// and Save would hit those constraints. Update resurrects it
			// (full-field save clears deleted_at); replaying the Deleted
			// event re-deletes, so the run still converges. A genuinely
			// conflicting row (same slug, different aggregate) still fails
			// Save loudly.
			_, findErr := repo.FindByIDIncludingDeleted(ctx, env.AggregateID)
			switch {
			case findErr == nil:
				if err := repo.Update(ctx, entity); err != nil {
					return err
				}
			case errors.Is(findErr, repositories.ErrNotFound):
				if err := repo.Save(ctx, entity); err != nil {
					return err
				}
			default:
				return fmt.Errorf("projection read failed: %w", findErr)
			}
			// ensureProjection is idempotent (CREATE TABLE IF NOT EXISTS).
			if err := ensureProjection(ctx, repo, projMgr, p.Slug, p.Schema, p.Context); err != nil {
				logger.Error(ctx, "failed to ensure projection for type",
					"slug", p.Slug, "error", err)
				return err
			}
			logger.Info(ctx, "projecting ResourceType.Created", "id", env.AggregateID)
			return nil
		},
	); err != nil {
		return err
	}

	if err := domain.Subscribe(d, "ResourceType.Updated",
		func(ctx context.Context, env domain.EventEnvelope[entities.ResourceTypeUpdated]) error {
			existing, err := repo.FindByID(ctx, env.AggregateID)
			if err != nil {
				return fmt.Errorf("projection read failed: %w", err)
			}
			p := env.Payload
			if err := existing.Restore(
				env.AggregateID, p.Name, p.Slug, p.Description, p.Status,
				p.Context, p.Schema, existing.CreatedAt(), env.SequenceNo,
			); err != nil {
				return err
			}
			if err := repo.Update(ctx, existing); err != nil {
				return err
			}
			if err := ensureProjection(ctx, repo, projMgr, p.Slug, p.Schema, p.Context); err != nil {
				logger.Error(ctx, "failed to ensure projection for type",
					"slug", p.Slug, "error", err)
				return err
			}
			logger.Info(ctx, "projecting ResourceType.Updated", "id", env.AggregateID)
			return nil
		},
	); err != nil {
		return err
	}

	return domain.Subscribe(d, "ResourceType.Deleted",
		func(ctx context.Context, env domain.EventEnvelope[entities.ResourceTypeDeleted]) error {
			logger.Info(ctx, "projecting ResourceType.Deleted", "id", env.AggregateID)
			return repo.Delete(ctx, env.AggregateID)
		},
	)
}

// ensureProjection creates a projection table for the given type and, if the
// type declares rdfs:subClassOf, also ensures the parent's table exists.
// Every type (abstract or concrete) gets its own table. Ancestor tables are
// populated at resource-event time via dual-projection in the repository.
func ensureProjection(
	ctx context.Context,
	rtRepo repositories.ResourceTypeRepository,
	projMgr repositories.ProjectionManager,
	slug string,
	schema, ldContext json.RawMessage,
) error {
	if err := projMgr.EnsureTable(ctx, slug, schema, ldContext); err != nil {
		return err
	}
	// Also ensure ancestor tables exist for dual-projection.
	parentSlug := jsonld.SubClassOf(ldContext)
	if parentSlug == "" {
		return nil
	}
	parent, err := rtRepo.FindBySlug(ctx, parentSlug)
	if err != nil {
		if errors.Is(err, repositories.ErrNotFound) {
			return nil // parent not yet created; will be ensured when parent type arrives
		}
		return fmt.Errorf("failed to look up parent type %q: %w", parentSlug, err)
	}
	return projMgr.EnsureTable(ctx, parentSlug, parent.Schema(), parent.Context())
}

// --- Resource projection handlers ---

// projectionReadContext is ctx for a projection handler's read of the record
// it maintains: the system's read, with no identity and no account named, so
// the account fence does not judge it as the writer's. The handler runs under
// the writer's context, and the record it reads back is the one the write
// path has already accepted and stamped with its account. An accountless
// signed-in create that ACCOUNT_MODE=single stored under the instance's one
// account was otherwise refused here with ErrNoActiveAccount once the fence
// was armed, and its projection never written (Copilot review 6318509329).
// Only the handler's own lookup uses it: the writer's reads are still fenced,
// and the write that follows keeps the writer's context.
func projectionReadContext(ctx context.Context) context.Context {
	return withoutWriteAccount(auth.ContextWithAgent(ctx, nil))
}

func subscribeResourceHandlers(
	d *domain.EventDispatcher,
	eventStore domain.EventStore,
	repo repositories.ResourceRepository,
	logger entities.Logger,
) error {
	// Resource.Published handles the final projection write for resource creation, updates,
	// and deletes. It replays the transaction events to build the full resource state
	// including graph edges, then writes a single projection row.
	if err := domain.Subscribe(d, "Resource.Published",
		func(ctx context.Context, env domain.EventEnvelope[entities.ResourcePublished]) error {
			return handleResourcePublished(ctx, env, eventStore, repo, logger)
		},
	); err != nil {
		return err
	}

	if err := domain.Subscribe(d, "Resource.AccountAssigned",
		func(ctx context.Context, env domain.EventEnvelope[entities.ResourceAccountAssigned]) error {
			return handleResourceAccountAssigned(ctx, env, repo, logger)
		},
	); err != nil {
		return err
	}

	if err := domain.Subscribe(d, "Resource.AccountAdopted",
		func(ctx context.Context, env domain.EventEnvelope[entities.ResourceAccountAdopted]) error {
			return handleResourceAccountAdopted(ctx, env, repo, logger)
		},
	); err != nil {
		return err
	}

	return domain.Subscribe(d, "Resource.Deleted",
		func(ctx context.Context, env domain.EventEnvelope[entities.ResourceDeleted]) error {
			logger.Info(ctx, "projecting Resource.Deleted", "id", env.AggregateID)
			return repo.Delete(ctx, env.AggregateID)
		},
	)
}

// handleResourceAccountAssigned writes an assigned owner into the canonical
// record and every projection row of the resource. It fills an empty owner
// only, as the event does on the aggregate, so a replay over rows that already
// carry the owner changes nothing but the version.
//
// The version is written in every case: the next write through the normal
// path loads the resource from this record and appends after its sequence
// number, so a record left one version behind would fail that append.
//
// A resource whose record is gone (deleted later in the stream, during a
// replay) has nothing to project, so that is not an error.
func handleResourceAccountAssigned(
	ctx context.Context,
	env domain.EventEnvelope[entities.ResourceAccountAssigned],
	repo repositories.ResourceRepository,
	logger entities.Logger,
) error {
	existing, err := repo.FindByID(projectionReadContext(ctx), env.AggregateID)
	if err != nil {
		if errors.Is(err, repositories.ErrNotFound) {
			logger.Info(ctx, "Resource.AccountAssigned for a resource with no record, skipping",
				"id", env.AggregateID)
			return nil
		}
		return fmt.Errorf("projection read failed: %w", err)
	}
	account := existing.AccountID()
	if account == "" {
		account = env.Payload.AccountID
	} else if account != env.Payload.AccountID {
		logger.Warn(ctx, "Resource.AccountAssigned names a different account than the record's owner; "+
			"keeping the owner", "id", env.AggregateID, "owner", account, "assigned", env.Payload.AccountID)
	}
	sequenceNo := existing.GetSequenceNo()
	if env.SequenceNo > sequenceNo {
		sequenceNo = env.SequenceNo
	}
	if err := existing.Restore(
		env.AggregateID, existing.TypeSlug(), existing.Status(),
		existing.Data(), existing.CreatedBy(), account,
		existing.CreatedAt(), sequenceNo,
	); err != nil {
		return err
	}
	logger.Info(ctx, "projecting Resource.AccountAssigned",
		"id", env.AggregateID, "account", account, "sequenceNo", sequenceNo)
	return repo.Update(ctx, existing)
}

// handleResourceAccountAdopted moves a resource's canonical record and every
// projection row from the event's FromAccountID to its AccountID (wm-c7xehr).
//
// It is compare-and-set on FromAccountID, as the event is on the aggregate.
// A record still in the source account takes the target. A record already in
// the target (a move that reached the record and not a row) is finished. A
// record of any other account keeps its owner, and its rows are not touched.
// A rebuild over existing rows replays Resource.Created first, which writes
// the source account back over the record while the fill-only upsert keeps
// the rows' target; the replayed move then puts the record back in the
// target, so the rebuild ends where the live write ended.
//
// The move is written with narrow statements (wm-xuskm9): the owner, the
// sequence number and the update time, and nothing else. A full Update would
// rebuild each projection row, reference labels included, in the target
// account, and a reference to a resource the run has not moved yet would
// lose its label.
//
// The version is written in every case, as in handleResourceAccountAssigned:
// the next write loads the resource from this record and appends after its
// sequence number.
func handleResourceAccountAdopted(
	ctx context.Context,
	env domain.EventEnvelope[entities.ResourceAccountAdopted],
	repo repositories.ResourceRepository,
	logger entities.Logger,
) error {
	from, to := env.Payload.FromAccountID, env.Payload.AccountID
	writer, ok := repo.(repositories.AccountAdoptionWriter)
	if !ok {
		return fmt.Errorf("projecting Resource.AccountAdopted for %s: the resource repository %T cannot write "+
			"an account adoption", env.AggregateID, repo)
	}
	existing, err := repo.FindByID(projectionReadContext(ctx), env.AggregateID)
	if err != nil {
		if errors.Is(err, repositories.ErrNotFound) {
			logger.Info(ctx, "Resource.AccountAdopted for a resource with no record, skipping",
				"id", env.AggregateID)
			return nil
		}
		return fmt.Errorf("projection read failed: %w", err)
	}
	account := existing.AccountID()
	moves := from != "" && to != "" && (account == from || account == to)
	if moves {
		account = to
	} else {
		logger.Warn(ctx, "Resource.AccountAdopted for a resource in another account than the move's source; "+
			"keeping the owner", "id", env.AggregateID, "owner", account, "from", from, "to", to)
	}
	sequenceNo := existing.GetSequenceNo()
	if env.SequenceNo > sequenceNo {
		sequenceNo = env.SequenceNo
	}
	if err := existing.Restore(
		env.AggregateID, existing.TypeSlug(), existing.Status(),
		existing.Data(), existing.CreatedBy(), account,
		existing.CreatedAt(), sequenceNo,
	); err != nil {
		return err
	}
	logger.Info(ctx, "projecting Resource.AccountAdopted",
		"id", env.AggregateID, "account", account, "sequenceNo", sequenceNo)
	if err := writer.WriteAccountAdoption(ctx, existing, from, moves); err != nil {
		return fmt.Errorf("projecting Resource.AccountAdopted for %s: %w", env.AggregateID, err)
	}
	return nil
}

// txResourceState holds the resource state built from transaction events.
type txResourceState struct {
	Data      json.RawMessage
	TypeSlug  string
	CreatedBy string
	AccountID string
	CreatedAt time.Time
	MaxSeq    int
	IsCreate  bool
	IsDelete  bool
}

// buildStateFromTransaction walks transaction events and builds the resource state.
func buildStateFromTransaction(
	ctx context.Context,
	txEvents []domain.EventEnvelope[any],
	aggregateID string,
	baseSeq int,
	logger entities.Logger,
) txResourceState {
	state := txResourceState{MaxSeq: baseSeq}
	for _, e := range txEvents {
		if e.AggregateID != aggregateID {
			continue
		}
		if e.SequenceNo > state.MaxSeq {
			state.MaxSeq = e.SequenceNo
		}
		// Payloads from the event store are deserialized as map[string]any.
		// Map keys use Go field names (PascalCase) for untagged fields,
		// or json tag names (lowercase) for tagged fields like BasicTripleEvent.
		m, ok := e.Payload.(map[string]any)
		if !ok {
			logger.Error(ctx, "unexpected event payload type",
				"eventType", e.EventType, "payloadType", fmt.Sprintf("%T", e.Payload))
			continue
		}
		switch e.EventType {
		case "Resource.Created":
			state.IsCreate = true
			state.TypeSlug, _ = m["TypeSlug"].(string)
			state.Data = marshalField(m["Data"])
			state.CreatedBy, _ = m["CreatedBy"].(string)
			state.AccountID, _ = m["AccountID"].(string)
			if ts, ok := m["Timestamp"].(string); ok {
				state.CreatedAt, _ = time.Parse(time.RFC3339Nano, ts)
			}
		case "Resource.Updated":
			state.Data = marshalField(m["Data"])
		case "Resource.Deleted":
			state.IsDelete = true
		case "Triple.Created":
			predicate, _ := m["predicate"].(string)
			object, _ := m["object"].(string)
			if predicate != "" && state.Data != nil {
				updated, err := AddEdgeToGraph(state.Data, predicate, object, aggregateID)
				if err != nil {
					logger.Error(ctx, "failed to add edge to graph",
						"subject", aggregateID, "predicate", predicate, "error", err)
					continue
				}
				state.Data = updated
			}
		case "Triple.Deleted":
			predicate, _ := m["predicate"].(string)
			object, _ := m["object"].(string)
			if predicate != "" && state.Data != nil {
				updated, err := RemoveEdgeFromGraph(state.Data, predicate, object)
				if err != nil {
					logger.Error(ctx, "failed to remove edge from graph",
						"subject", aggregateID, "predicate", predicate, "error", err)
					continue
				}
				state.Data = updated
			}
		}
	}
	return state
}

func handleResourcePublished(
	ctx context.Context,
	env domain.EventEnvelope[entities.ResourcePublished],
	eventStore domain.EventStore,
	repo repositories.ResourceRepository,
	logger entities.Logger,
) error {
	txID := env.TransactionID
	if txID == "" {
		logger.Error(ctx, "Resource.Published event has empty TransactionID",
			"aggregateID", env.AggregateID, "sequenceNo", env.SequenceNo)
		return fmt.Errorf("Resource.Published event has empty TransactionID for aggregate %s", env.AggregateID)
	}

	// Inside a WriteBatch chunk the transaction's events are not committed
	// yet, and a store read does not see them: the chunk supplies its own, in
	// the shape the store returns (resource_batch.go).
	txEvents, inBatch := batchTransactionEvents(ctx, txID)
	if !inBatch {
		var err error
		txEvents, err = eventStore.GetEventsByTransactionID(ctx, txID)
		if err != nil {
			return fmt.Errorf("failed to load transaction events: %w", err)
		}
	}

	state := buildStateFromTransaction(ctx, txEvents, env.AggregateID, env.SequenceNo, logger)

	// Delete flow: the Resource.Deleted handler already removes the projection row.
	if state.IsDelete {
		logger.Info(ctx, "projecting Resource.Published (delete)",
			"id", env.AggregateID, "transactionID", txID, "sequenceNo", state.MaxSeq)
		return nil
	}

	if state.Data == nil {
		return fmt.Errorf("no resource data found in transaction %s for aggregate %s", txID, env.AggregateID)
	}

	entity := &entities.Resource{}
	if state.IsCreate {
		if err := entity.Restore(
			env.AggregateID, state.TypeSlug, "active",
			state.Data, state.CreatedBy, state.AccountID,
			state.CreatedAt, state.MaxSeq,
		); err != nil {
			return err
		}
		logger.Info(ctx, "projecting Resource.Published (create)",
			"id", env.AggregateID, "transactionID", txID, "sequenceNo", state.MaxSeq)
		// Reverse-reference display-value propagation runs asynchronously in the
		// "display-values" subscriber group (see peripheral_groups.go), so it no
		// longer adds latency to — or can fail — the user's write.
		//
		// Replay-idempotent (a handler constraint, and `worker reproject`
		// re-runs this handler over history): if the canonical row already
		// exists, converge through the Update path — its projection writes
		// upsert — instead of failing Save's plain inserts.
		current, findErr := repo.FindByID(projectionReadContext(ctx), env.AggregateID)
		switch {
		case findErr == nil:
			if rowIsAhead(ctx, logger, current, state.MaxSeq) {
				return nil
			}
			return repo.Update(ctx, entity)
		case errors.Is(findErr, repositories.ErrNotFound):
			return repo.Save(ctx, entity)
		default:
			return fmt.Errorf("projection read failed: %w", findErr)
		}
	}

	// Update: read existing resource for fields not in the transaction events.
	existing, err := repo.FindByID(projectionReadContext(ctx), env.AggregateID)
	if err != nil {
		return fmt.Errorf("projection read failed: %w", err)
	}
	if rowIsAhead(ctx, logger, existing, state.MaxSeq) {
		return nil
	}
	if err := existing.Restore(
		env.AggregateID, existing.TypeSlug(), existing.Status(),
		state.Data, existing.CreatedBy(), existing.AccountID(),
		existing.CreatedAt(), state.MaxSeq,
	); err != nil {
		return err
	}
	logger.Info(ctx, "projecting Resource.Published (update)",
		"id", env.AggregateID, "transactionID", txID, "sequenceNo", state.MaxSeq)
	// Reverse-reference display-value propagation runs asynchronously in the
	// "display-values" subscriber group (see peripheral_groups.go).
	return repo.Update(ctx, existing)
}

// rowIsAhead reports that the row already holds a version past maxSeq, the
// last version of the transaction a Resource.Published event projects, and
// logs the skip. Projecting it would put the row back to an older state.
//
// Events for one aggregate can reach this handler out of order once a stale
// row is healed (wm-9sep4a): two heals of one aggregate can overlap, and a live
// writer's projection can run after a heal already projected past it. The
// check keeps the row forward-only against those late events. It is a read
// before the write, not a conditional write, so it narrows the race rather
// than closing it.
//
// It is a guard for the LIVE path only. A rebuild (withProjectionRebuild, set
// by Reproject) replays the whole history in order over rows that may already
// be at their final version, and must re-derive every column from it: a row
// whose last event is not a Published (a Resource.AccountAdopted, say) is past
// every Published, so the guard would skip them all and leave a column a
// schema change added empty (wm-9sep4a review).
func rowIsAhead(ctx context.Context, logger entities.Logger, row *entities.Resource, maxSeq int) bool {
	if isProjectionRebuild(ctx) || row.GetSequenceNo() <= maxSeq {
		return false
	}
	logger.Info(ctx, "skipping Resource.Published: the row is already at a later version",
		"id", row.GetID(), "rowVersion", row.GetSequenceNo(), "eventVersion", maxSeq)
	return true
}

// projectionRebuildKey marks a context whose dispatches are an offline,
// in-order rebuild of the read models rather than live projections.
type projectionRebuildKey struct{}

// withProjectionRebuild marks ctx as an offline rebuild, which turns off the
// live late-event guard (rowIsAhead).
func withProjectionRebuild(ctx context.Context) context.Context {
	return context.WithValue(ctx, projectionRebuildKey{}, true)
}

// isProjectionRebuild reports whether ctx was marked by withProjectionRebuild.
func isProjectionRebuild(ctx context.Context) bool {
	v, _ := ctx.Value(projectionRebuildKey{}).(bool)
	return v
}

// marshalField re-marshals a deserialized JSON value back to json.RawMessage.
// Event store payloads are deserialized as map[string]any; fields that were
// originally json.RawMessage (e.g., ResourceCreated.Data) need re-serialization.
// Returns nil if the value is nil or marshaling fails.
func marshalField(v any) json.RawMessage {
	if v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}
