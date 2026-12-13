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

package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	appagents "github.com/wepala/weos/v3/application/agents"
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	infraagents "github.com/wepala/weos/v3/infrastructure/agents"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
	"go.uber.org/fx"
)

// consolidationAttribution is the prov:wasAttributedTo value consolidation
// stamps on the facts it records.
const consolidationAttribution = "weos:consolidation"

// memoryTypeSlugs are the semantic/procedural memory types themselves. They
// are never consolidation-eligible, even when a preset (incorrectly) declares
// them — facts about facts would loop the subscriber back onto its own output.
var memoryTypeSlugs = map[string]bool{"fact": true, "playbook": true}

// extractionTimeoutIgnoredMessage is the boot warning for a
// CONSOLIDATION_EXTRACTION_TIMEOUT_SECONDS value that is not a positive whole
// number of seconds.
const extractionTimeoutIgnoredMessage = "CONSOLIDATION_EXTRACTION_TIMEOUT_SECONDS ignored: " +
	"not a positive whole number of seconds, or too large; the extraction time limit keeps its value"

// ErrFactExtractionTimeout is the error an episode fails with when its model
// call outruns the extraction time limit (config LLMConfig.ExtractionTimeout).
// The subscriber retries the episode and, when every attempt times out, parks
// it for `worker parked replay`.
var ErrFactExtractionTimeout = errors.New("consolidation: fact extraction timed out")

// ErrFactExtractionBusy is the error an episode fails with when
// maxOutstandingExtractions model calls are already outstanding — calls that
// timed out but whose extractor has not returned yet. It is a retryable
// handler error, never a skip: the subscriber retries the episode with backoff
// and parks it if the calls are still outstanding. It wraps
// ErrFactExtractionTimeout, because only calls that outran the limit can hold
// the capacity, so parked-episode reports count it as a timeout.
var ErrFactExtractionBusy = fmt.Errorf("%w: earlier calls that outran the limit have not returned yet",
	ErrFactExtractionTimeout)

// maxOutstandingExtractions bounds the model calls one consolidation group has
// outstanding, abandoned ones included. The group handles one episode at a
// time, so this is one live call plus up to three abandoned calls whose
// extractor ignored its context. Without the bound, an extractor that never
// returns would leave one goroutine (and its episode's data) behind per
// attempt, with no limit. A slot is freed only when the extractor returns.
const maxOutstandingExtractions = 4

// extractionSlots counts outstanding extractor calls; a nil value is
// unbounded.
type extractionSlots chan struct{}

func newExtractionSlots() extractionSlots { return make(extractionSlots, maxOutstandingExtractions) }

// acquire takes a slot without waiting, reporting false at capacity.
func (s extractionSlots) acquire() bool {
	if s == nil {
		return true
	}
	select {
	case s <- struct{}{}:
		return true
	default:
		return false
	}
}

// release frees a slot taken by acquire.
func (s extractionSlots) release() {
	if s != nil {
		<-s
	}
}

// factStore is the narrow slice of ResourceService the consolidation policy
// uses. Writes go through the full service pipeline (validation, graph
// assembly, triples, behaviors, UnitOfWork) — never direct persistence.
type factStore interface {
	Create(ctx context.Context, cmd CreateResourceCommand) (*entities.Resource, error)
	Update(ctx context.Context, cmd UpdateResourceCommand) (*entities.Resource, error)
	ListByField(ctx context.Context, typeSlug, fieldName, fieldValue string) (
		repositories.PaginatedResponse[*entities.Resource], error)
}

// ProvideFactExtractor supplies the BYOK LLM port for consolidation: the
// ADK/Gemini implementation when an API key is configured, nil otherwise (the
// consolidation subscriber is then not registered — a graceful no-op).
func ProvideFactExtractor(adk *infraagents.ADKConfig, logger entities.Logger) entities.FactExtractor {
	if adk == nil {
		logger.Info(context.Background(),
			"consolidation: no LLM API key configured, fact extraction disabled")
		return nil
	}
	m, err := adk.CreateGeminiModel(context.Background())
	if err != nil {
		logger.Error(context.Background(),
			"consolidation: failed to create Gemini model, fact extraction disabled", "error", err)
		return nil
	}
	return appagents.NewGeminiFactExtractor(m)
}

// ConsolidationGroupParams bundles the consolidation group's dependencies.
type ConsolidationGroupParams struct {
	fx.In
	EventStore domain.EventStore
	Extractor  entities.FactExtractor `optional:"true"`
	Service    ResourceService
	TypeRepo   repositories.ResourceTypeRepository
	Registry   *PresetRegistry
	Logger     entities.Logger
	Config     config.Config
	// Journal records an episode's planned fact writes while they are in
	// flight. Absent, an in-process journal stands in (resumes within one
	// process lifetime only).
	Journal repositories.ConsolidationJournal `optional:"true"`
	// Checkpoints reads the group's durable checkpoint, below which the
	// journal's completion markers are collected. Absent, markers are kept.
	Checkpoints subscriptions.CheckpointStore `optional:"true"`
	// ErasureLocks tells the policy an episode's account is being erased, so
	// it writes nothing for it. Absent, only the episode's events are read.
	ErasureLocks repositories.AccountErasureLocks `optional:"true"`
}

// consolidationGroupName is the consolidation subscriber group's name, and so
// the name its checkpoint is stored under.
const consolidationGroupName = "consolidation"

// ProvideConsolidationGroup contributes the "consolidation" subscriber group
// when a fact extractor is available AND at least one registered preset
// declares a consolidation-eligible resource type, and nothing otherwise.
// Like the oxigraph group it runs off the write path with its own checkpoint,
// so consolidation lag or failure never stalls a user's request, and a
// checkpoint reset replays history through the same handler.
//
// The group starts at the feed head on its first ever run (StartAtHead):
// installing the memory preset on an instance with existing domain history
// must not trigger an LLM pass over the whole event log. Backfill stays an
// explicit operation — `worker checkpoint reset consolidation`.
//
// The group checkpoints at-least-once (CheckpointAtLeastOnce): on SQLite its
// batch holds no write transaction, so the model call never holds the one
// writer while other requests queue for it (wm-56nzax.5). The policy makes a
// replay safe on its own (see consolidationPolicy): a complete episode is
// skipped without a model call; an episode cut between its writes is finished
// from its recorded plan, again without a model call and without writing a
// fact twice. The model is asked twice only when the process dies after the
// model answered and before the plan was recorded. A complete episode keeps a
// marker in the journal until the group's checkpoint is durably past it, so a
// replay in between skips it even when a fact's projection did not land. Each
// model call is bounded by the configured extraction time limit.
func ProvideConsolidationGroup(p ConsolidationGroupParams) []SubscriberGroup {
	if v := p.Config.LLM.FactExtractionTimeoutIgnored; v != "" {
		p.Logger.Warn(context.Background(), extractionTimeoutIgnoredMessage,
			"value", v, "kept", p.Config.LLM.ExtractionTimeout().String())
	}
	if p.Extractor == nil {
		p.Logger.Debug(context.Background(),
			"consolidation: no fact extractor, consolidation subscriber not registered")
		return nil
	}
	eligible := p.Registry.ConsolidationEligible()
	if len(eligible) == 0 {
		p.Logger.Info(context.Background(),
			"consolidation: no preset declares consolidation-eligible resource types, "+
				"consolidation subscriber not registered")
		return nil
	}
	journal := p.Journal
	if journal == nil {
		journal = newMemoryConsolidationJournal()
	}
	policy := &consolidationPolicy{
		eventStore: p.EventStore, extractor: p.Extractor, store: p.Service, typeRepo: p.TypeRepo,
		eligible: eligible, extractionLimit: p.Config.LLM.ExtractionTimeout(),
		slots: newExtractionSlots(), journal: journal, erasures: p.ErasureLocks, logger: p.Logger,
	}
	if p.Checkpoints != nil {
		checkpoints := p.Checkpoints
		policy.durable = func(ctx context.Context) (int64, error) {
			return checkpoints.Position(ctx, consolidationGroupName)
		}
	}
	return []SubscriberGroup{{
		Name:         consolidationGroupName,
		Handler:      policy.handle,
		StartAtHead:  true,
		Checkpoint:   CheckpointAtLeastOnce,
		ReportParked: reportParkedEpisodes(p.Logger),
	}}
}

// parkedEpisodesMessage is the boot warning for consolidation's parked
// episodes: notes that never became facts and will not until replayed.
const parkedEpisodesMessage = "consolidation: notes are parked and have not become facts; " +
	"replay them with `weos worker parked replay consolidation <event-id>` " +
	"(list them with `weos worker parked list --subscriber consolidation`)"

// reportParkedEpisodes warns once per start how many episodes are parked, and
// how many of them because the model call outran the extraction time limit.
// They are not replayed automatically: each one already failed every retry,
// and an unasked replay at every boot would spend a full time limit per note
// to fail the same way while the model is still slow or down.
func reportParkedEpisodes(logger entities.Logger) func(context.Context, []subscriptions.ParkedEvent) {
	return func(ctx context.Context, parked []subscriptions.ParkedEvent) {
		timedOut := 0
		for _, e := range parked {
			if strings.Contains(e.Error, ErrFactExtractionTimeout.Error()) {
				timedOut++
			}
		}
		logger.Warn(ctx, parkedEpisodesMessage, "parked", len(parked), "extraction_timed_out", timedOut)
	}
}

// consolidationHandler builds the consolidation handler with an in-process
// journal: the unit tests' entry point, where no database is wired.
func consolidationHandler(
	eventStore domain.EventStore,
	extractor entities.FactExtractor,
	store factStore,
	typeRepo repositories.ResourceTypeRepository,
	eligible map[string]bool,
	extractionLimit time.Duration,
	logger entities.Logger,
) subscriptions.Handler {
	return (&consolidationPolicy{
		eventStore: eventStore, extractor: extractor, store: store, typeRepo: typeRepo,
		eligible: eligible, extractionLimit: extractionLimit, slots: newExtractionSlots(),
		journal: newMemoryConsolidationJournal(), logger: logger,
	}).handle
}

// consolidationPolicy distills episodic Resource.Published events into fact
// resources, for resource types a preset explicitly declared eligible.
// Structured domain types are already semantic memory (typed data plus graph
// projection), so eligibility is an allowlist: anything undeclared is skipped.
//
// An episode's facts are written one at a time, each in its own short
// transaction — the group's batch holds none (CheckpointAtLeastOnce), and core
// cannot hand the resource service one shared transaction. So the policy makes
// an episode resumable instead of atomic:
//
//   - The model's answer is turned into a plan, and the plan is recorded in the
//     journal before the first write. A retry or a replay that finds a plan
//     finishes it from the journal, without calling the model again.
//   - Each planned fact is written only if no fact with its statement already
//     derives from the episode (prov:wasDerivedFrom), read fresh just before
//     the write; so a resumed plan writes nothing twice.
//   - A superseded fact is read fresh just before it is invalidated, and is
//     left alone when it changed during the model call.
//   - Before the plan is recorded, before each fact write and before the
//     completion marker, the episode is read back from the event store (the
//     read model can lag, the events cannot). When its events are gone
//     (erased with its account) or its account's erasure has begun, the
//     episode is dropped: nothing more is written, its journal row is
//     removed, and the handler succeeds. On SQLite the batch no longer
//     holds the writer through the model call, so an erasure can run during
//     it; this keeps the answer from recreating the erased account's data,
//     or leaving a journal row no later erasure can find.
//   - After its last write the plan is replaced by a completion marker, and a
//     replay that finds the marker skips the episode without a model call or
//     a read of the projection. The marker is collected once the group's
//     checkpoint is durably past the episode; after that, an episode whose
//     facts exist is complete (prov:wasDerivedFrom), and a replay skips it.
//
// On Postgres the group keeps its batch transaction, and the journal joins it
// (TxFromContext), so a failed attempt's rollback undoes its marks with its
// writes.
type consolidationPolicy struct {
	eventStore      domain.EventStore
	extractor       entities.FactExtractor
	store           factStore
	typeRepo        repositories.ResourceTypeRepository
	eligible        map[string]bool
	extractionLimit time.Duration
	// slots bounds the outstanding model calls, abandoned ones included.
	slots   extractionSlots
	journal repositories.ConsolidationJournal
	// durable reads the group's committed checkpoint, for collecting the
	// journal's completion markers. nil keeps them.
	durable func(ctx context.Context) (int64, error)
	// erasures reports an account whose erasure has begun. nil skips the check.
	erasures repositories.AccountErasureLocks
	logger   entities.Logger
}

// plannedFact is one fact write planned from the model's answer: the candidate
// after validation, with its subject resolved and confidence bounded.
type plannedFact struct {
	Statement  string  `json:"statement"`
	About      string  `json:"about"`
	Confidence float64 `json:"confidence,omitempty"`
	// SupersedesID names an existing fact this one replaces, and
	// SupersedesSnapshot holds that fact's properties as the model saw them,
	// so a change made during the call can be detected before it is retired.
	SupersedesID       string          `json:"supersedesId,omitempty"`
	SupersedesSnapshot json.RawMessage `json:"supersedesSnapshot,omitempty"`
	// Written is set, and the plan re-recorded, as soon as this fact's write
	// returns. A resumed plan skips it without reading the projection, which
	// can lag a committed write (a dispatch failure does not fail the commit).
	Written bool `json:"written,omitempty"`
}

func (p *consolidationPolicy) handle(ctx context.Context, event domain.EventEnvelope[any]) error {
	if event.EventType != "Resource.Published" || event.TransactionID == "" {
		return nil
	}
	txEvents, err := p.eventStore.GetEventsByTransactionID(ctx, event.TransactionID)
	if err != nil {
		return err
	}
	state := buildStateFromTransaction(ctx, txEvents, event.AggregateID, event.SequenceNo, p.logger)
	// The transaction state's slug is only populated by Resource.Created;
	// update transactions carry it on the published signal instead. Both
	// guards must hold on BOTH paths: the allowlist keeps structured
	// domain updates out, and the memory-type check stays a hard invariant
	// even if a preset declared fact/playbook eligible — supersession
	// updates would otherwise loop the subscriber back onto its own output.
	typeSlug := publishedTypeSlug(event.Payload, state.TypeSlug)
	if state.IsDelete || state.Data == nil || !p.eligible[typeSlug] || memoryTypeSlugs[typeSlug] {
		return nil
	}
	factCtx, err := factTypeContext(ctx, p.typeRepo)
	if err != nil {
		return err
	}
	if factCtx == nil {
		p.logger.Debug(ctx, "consolidation: fact type not installed, skipping episode",
			"resource", event.AggregateID)
		return nil
	}
	obs := entities.EpisodeObservation{
		EventIDs:   episodeEventURNs(txEvents, event),
		ResourceID: event.AggregateID,
		TypeSlug:   typeSlug,
		Data:       state.Data,
	}
	// The episode key is the published signal's event ID: stable across every
	// replay of this episode, and distinct per episode of one resource.
	key := event.ID
	accountID, err := p.currentAccountOf(ctx, event.AggregateID, txEvents)
	if err != nil {
		return err
	}
	src := episodeSource{
		transactionID: event.TransactionID, resourceID: event.AggregateID, accountID: accountID,
	}

	// A plan on record means an earlier attempt got the model's answer but did
	// not finish writing it. Finish it; the model is not asked again. A
	// completion marker means the episode is done, whatever the projection
	// shows yet.
	if entry, ok, err := p.journal.Lookup(ctx, key); err != nil {
		return err
	} else if ok && entry.Complete {
		p.logger.Debug(ctx, "consolidation: episode already complete", "resource", obs.ResourceID)
		return nil
	} else if ok {
		plan, err := decodePlan(entry.Plan)
		if err != nil {
			return fmt.Errorf("consolidation: resume episode %s for %s: %w", key, obs.ResourceID, err)
		}
		p.logger.Info(ctx, "consolidation: resuming an episode from its recorded plan",
			"resource", obs.ResourceID, "facts", len(plan))
		return p.writePlan(ctx, factCtx, key, plan, obs, src)
	}

	related, err := relatedFacts(ctx, p.store, factCtx, obs.ResourceID)
	if err != nil {
		return err
	}
	if alreadyConsolidated(related, obs.EventIDs) {
		p.logger.Debug(ctx, "consolidation: episode already consolidated", "resource", obs.ResourceID)
		return nil
	}
	candidates, err := extractWithinLimit(ctx, p.extractor, p.slots, obs, activeFacts(related),
		p.extractionLimit, p.logger)
	if err != nil {
		return fmt.Errorf("consolidation: extract facts for %s: %w", obs.ResourceID, err)
	}
	plan, err := p.planFacts(ctx, factCtx, candidates, obs, related)
	if err != nil {
		return err
	}
	if len(plan) == 0 {
		return nil
	}

	// Re-read just before the first write: another writer — a second process
	// on the same database, which the at-least-once batch does not exclude —
	// may have consolidated this episode while the model was answering.
	fresh, err := relatedFacts(ctx, p.store, factCtx, obs.ResourceID)
	if err != nil {
		return err
	}
	if alreadyConsolidated(fresh, obs.EventIDs) {
		p.logger.Info(ctx, "consolidation: episode was consolidated by another writer during the model call; "+
			"discarding this answer", "resource", obs.ResourceID)
		return nil
	}
	if live, err := p.sourceLive(ctx, &src); err != nil || !live {
		return err
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		return fmt.Errorf("consolidation: marshal plan for %s: %w", obs.ResourceID, err)
	}
	// Begin keeps an entry already on record, so two writers of one episode
	// follow one plan, and one that finds the episode complete stops.
	stored, err := p.journal.Begin(ctx, key, obs.ResourceID, event.Position, raw)
	if err != nil {
		return err
	}
	if stored.Complete {
		return nil
	}
	if plan, err = decodePlan(stored.Plan); err != nil {
		return fmt.Errorf("consolidation: read plan for %s: %w", obs.ResourceID, err)
	}
	return p.writePlan(ctx, factCtx, key, plan, obs, src)
}

// planFacts validates the model's candidates into planned writes. It never
// trusts the model blindly: an empty statement is dropped, a supersedesId the
// model was not shown is dropped, confidence is bounded to the schema's [0,1],
// and a candidate about another entity that already records this episode is
// dropped (the episode-level replay check only sees facts about the observed
// resource).
func (p *consolidationPolicy) planFacts(
	ctx context.Context,
	factCtx json.RawMessage,
	candidates []entities.FactCandidate,
	obs entities.EpisodeObservation,
	related []factView,
) ([]plannedFact, error) {
	plan := make([]plannedFact, 0, len(candidates))
	for _, c := range candidates {
		if strings.TrimSpace(c.Statement) == "" {
			continue
		}
		about := c.About
		if about == "" {
			about = obs.ResourceID
		}
		if about != obs.ResourceID {
			other, err := relatedFacts(ctx, p.store, factCtx, about)
			if err != nil {
				return nil, err
			}
			if alreadyConsolidated(other, obs.EventIDs) {
				continue
			}
		}
		pf := plannedFact{Statement: c.Statement, About: about}
		// NaN and negatives fail the > 0 comparison; the ceiling is clamped.
		// An out-of-range value would fail validation on every retry.
		if c.Confidence > 0 {
			pf.Confidence = math.Min(c.Confidence, 1)
		}
		if c.SupersedesID != "" {
			prior := findRelated(related, c.SupersedesID)
			if prior == nil {
				// Never trust a URN the model invented — only facts we showed it.
				p.logger.Warn(ctx, "consolidation: dropping unknown supersedesId",
					"supersedesId", c.SupersedesID)
			} else {
				snapshot, err := json.Marshal(prior.flat)
				if err != nil {
					return nil, fmt.Errorf("consolidation: snapshot %s: %w", prior.ID, err)
				}
				pf.SupersedesID, pf.SupersedesSnapshot = prior.ID, snapshot
			}
		}
		plan = append(plan, pf)
	}
	return plan, nil
}

// writePlan writes every planned fact not yet written, then collects the
// markers the durable checkpoint has passed and replaces the plan with a
// completion marker. Each write is marked on the recorded plan as soon as it returns, so a
// resumed plan never depends on the projection alone to see it. A failure
// leaves the plan on record, so the subscriber's retry — or, after a crash, the
// replay — resumes it.
func (p *consolidationPolicy) writePlan(
	ctx context.Context, factCtx json.RawMessage, key string, plan []plannedFact, obs entities.EpisodeObservation,
	src episodeSource,
) error {
	// A fact belongs to the account whose note it was distilled from. The
	// subscriber has no signed-in person, so the account is named here, for
	// each write: sourceLive reads the note's owner again just before it, so
	// a note adopted or moved during the model call is written for the
	// account it is in now.
	ctx = WithWriteRail(ctx, "the consolidation subscriber")
	for i := range plan {
		if plan[i].Written {
			continue
		}
		if live, err := p.sourceLive(ctx, &src); err != nil {
			return err
		} else if !live {
			return p.journal.Discard(ctx, key)
		}
		writeCtx := ctx
		if src.accountID != "" {
			writeCtx = SystemForAccount(ctx, src.accountID, "")
		}
		if err := p.writePlanned(writeCtx, factCtx, plan[i], obs); err != nil {
			return err
		}
		plan[i].Written = true
		raw, err := json.Marshal(plan)
		if err != nil {
			return fmt.Errorf("consolidation: marshal plan progress for %s: %w", obs.ResourceID, err)
		}
		if err := p.journal.Advance(ctx, key, raw); err != nil {
			return err
		}
	}
	if live, err := p.sourceLive(ctx, &src); err != nil {
		return err
	} else if !live {
		return p.journal.Discard(ctx, key)
	}
	// Collect before Complete: a parked replay's episode is already behind the
	// checkpoint, so collecting after Complete would take this episode's own
	// marker before the parked row is cleared.
	if err := p.collectCompleted(ctx); err != nil {
		return err
	}
	return p.journal.Complete(ctx, key)
}

// episodeSource names where an episode came from: its transaction, its
// resource and the account the resource was written in.
type episodeSource struct {
	transactionID string
	resourceID    string
	accountID     string
}

// currentAccountOf is the account the episode's resource belongs to NOW: the
// one its whole event history ends with, applied as Resource.ApplyEvent
// applies it — Resource.Created names the first owner, Resource.AccountAssigned
// fills an empty one, Resource.AccountAdopted moves it from the account it is
// in. The episode's own transaction is not enough: a note written with no
// account and adopted since, or moved to another account since, would be
// replayed under its first owner — refused in shared mode, or written into
// the account it left, and checked against that account's erasure lock. The
// event store is read rather than the projection, which can lag. A history
// that names no owner at all falls back to the transaction's account.
func (p *consolidationPolicy) currentAccountOf(
	ctx context.Context, resourceID string, txEvents []domain.EventEnvelope[any],
) (string, error) {
	history, err := p.eventStore.GetEvents(ctx, resourceID)
	if err != nil {
		return "", fmt.Errorf("consolidation: read the history of %s for its account: %w", resourceID, err)
	}
	owner := ""
	for _, e := range history {
		switch e.EventType {
		case entities.ResourceCreated{}.EventType():
			owner = payloadText(e.Payload, "AccountID")
		case entities.ResourceAccountAssigned{}.EventType():
			if owner == "" {
				owner = payloadText(e.Payload, "AccountID")
			}
		case entities.ResourceAccountAdopted{}.EventType():
			if from := payloadText(e.Payload, "FromAccountID"); from != "" && owner == from {
				owner = payloadText(e.Payload, "AccountID")
			}
		}
	}
	if owner == "" {
		owner = episodeAccountID(txEvents, resourceID)
	}
	return owner, nil
}

// payloadText reads one string field of an event payload, as the store
// decodes it (a map) or as it was recorded (the typed event).
func payloadText(payload any, field string) string {
	switch pl := payload.(type) {
	case map[string]any:
		v, _ := pl[field].(string)
		return v
	case entities.ResourceCreated:
		if field == "AccountID" {
			return pl.AccountID
		}
	case entities.ResourceAccountAssigned:
		if field == "AccountID" {
			return pl.AccountID
		}
	case entities.ResourceAccountAdopted:
		switch field {
		case "AccountID":
			return pl.AccountID
		case "FromAccountID":
			return pl.FromAccountID
		}
	}
	return ""
}

// episodeAccountID reads the account the episode's resource events were
// written in, from their payload ("" when none names one).
func episodeAccountID(txEvents []domain.EventEnvelope[any], resourceID string) string {
	for _, e := range txEvents {
		if e.AggregateID != resourceID {
			continue
		}
		switch pl := e.Payload.(type) {
		case map[string]any:
			if id, ok := pl["AccountID"].(string); ok && id != "" {
				return id
			}
		case entities.ResourceCreated:
			if pl.AccountID != "" {
				return pl.AccountID
			}
		}
	}
	return ""
}

// sourceLive reads the episode back and reports whether it may still write:
// its resource's events are still in the event store — account erasure
// deletes them — and its account's erasure has not begun. It reads the
// resource's owner again (currentAccountOf) into src first, so the erasure
// lock read, and the account the next write names, are those of the account
// the resource is in now, not the one it was in before the model call. The
// event store, not the read model, is read: a projection can lag the commit
// the episode came from, and would make a live episode look gone. It logs the
// episode it drops.
func (p *consolidationPolicy) sourceLive(ctx context.Context, src *episodeSource) (bool, error) {
	events, err := p.eventStore.GetEventsByTransactionID(ctx, src.transactionID)
	if err != nil {
		return false, fmt.Errorf("consolidation: read back episode of %s before writing: %w", src.resourceID, err)
	}
	if !slices.ContainsFunc(events, func(e domain.EventEnvelope[any]) bool {
		return e.AggregateID == src.resourceID
	}) {
		p.logger.Info(ctx, "consolidation: the note's events are gone (its account was erased); "+
			"dropping its episode", "resource", src.resourceID)
		return false, nil
	}
	owner, err := p.currentAccountOf(ctx, src.resourceID, events)
	if err != nil {
		return false, err
	}
	src.accountID = owner
	if p.erasures != nil && src.accountID != "" {
		locked, err := p.erasures.IsLocked(ctx, src.accountID)
		if err != nil {
			return false, fmt.Errorf("consolidation: read the erasure lock for %s: %w", src.resourceID, err)
		}
		if locked {
			p.logger.Info(ctx, "consolidation: the note's account is being erased; dropping its episode",
				"resource", src.resourceID)
			return false, nil
		}
	}
	return true, nil
}

// collectCompleted removes the completion markers of episodes the group's
// checkpoint is durably past. It runs before the current episode is marked
// complete, so that episode's marker is never among them — not even for a
// parked replay, whose episode the checkpoint has already passed. Without a
// checkpoint reader the markers are kept.
func (p *consolidationPolicy) collectCompleted(ctx context.Context) error {
	if p.durable == nil {
		return nil
	}
	position, err := p.durable(ctx)
	if err != nil {
		return fmt.Errorf("consolidation: read checkpoint to collect completed episodes: %w", err)
	}
	return p.journal.Collect(ctx, position)
}

// writePlanned writes one planned fact through the service pipeline, unless a
// fact with its statement already derives from this episode (the fallback for
// a write that committed but was not yet marked on the plan). A supersession
// invalidates the predecessor FIRST, from a fresh read: if the process dies
// before the new fact commits, the resumed plan finds the predecessor already
// invalidated and only writes the successor. The successor carries
// wasRevisionOf, and the fact behavior records Fact.Recorded / Fact.Superseded
// in the same commit.
func (p *consolidationPolicy) writePlanned(
	ctx context.Context, factCtx json.RawMessage, pf plannedFact, obs entities.EpisodeObservation,
) error {
	existing, err := relatedFacts(ctx, p.store, factCtx, pf.About)
	if err != nil {
		return err
	}
	for _, f := range existing {
		if f.Statement == pf.Statement && alreadyConsolidated([]factView{f}, obs.EventIDs) {
			return nil
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	revisionOf := ""
	if pf.SupersedesID != "" {
		priors := existing
		if pf.About != obs.ResourceID {
			if priors, err = relatedFacts(ctx, p.store, factCtx, obs.ResourceID); err != nil {
				return err
			}
		}
		revisionOf, err = p.retirePredecessor(ctx, findRelated(priors, pf.SupersedesID), pf, now)
		if err != nil {
			return err
		}
	}
	data := map[string]any{
		"statement":       pf.Statement,
		"about":           pf.About,
		"attributedTo":    consolidationAttribution,
		"generatedAtTime": now,
		"wasDerivedFrom":  obs.EventIDs,
	}
	if pf.Confidence > 0 {
		data["confidence"] = pf.Confidence
	}
	if revisionOf != "" {
		data["wasRevisionOf"] = revisionOf
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("consolidation: marshal fact data: %w", err)
	}
	if _, err := p.store.Create(ctx, CreateResourceCommand{TypeSlug: "fact", Data: raw}); err != nil {
		return fmt.Errorf("consolidation: record fact for %s: %w", obs.ResourceID, err)
	}
	return nil
}

// retirePredecessor invalidates the fact a planned fact supersedes, from its
// fresh state, and returns the ID the successor should name as its revision
// (empty when there is none to name).
func (p *consolidationPolicy) retirePredecessor(
	ctx context.Context, prior *factView, pf plannedFact, now string,
) (string, error) {
	switch {
	case prior == nil:
		p.logger.Warn(ctx, "consolidation: superseded fact is no longer listed; "+
			"recording the new fact without a revision link", "supersedesId", pf.SupersedesID)
		return "", nil
	case prior.InvalidatedAt != "":
		// Already retired — by this plan's earlier attempt, or by someone else.
		return prior.ID, nil
	case !sameFactProperties(prior.flat, pf.SupersedesSnapshot):
		// Edited while the model was answering: the model judged a version
		// that no longer exists, so the edit is not overwritten or retired.
		p.logger.Warn(ctx, "consolidation: superseded fact changed during the model call; "+
			"leaving it in place and recording the new fact without a revision link",
			"supersedesId", pf.SupersedesID)
		return "", nil
	default:
		if err := invalidateFact(ctx, p.store, prior, now); err != nil {
			return "", err
		}
		return prior.ID, nil
	}
}

// sameFactProperties reports whether a fact's current properties are the ones
// snapshotted when the model was asked.
func sameFactProperties(current map[string]any, snapshot json.RawMessage) bool {
	var then map[string]any
	if err := json.Unmarshal(snapshot, &then); err != nil {
		return false
	}
	raw, err := json.Marshal(current)
	if err != nil {
		return false
	}
	var now map[string]any
	if err := json.Unmarshal(raw, &now); err != nil {
		return false
	}
	return reflect.DeepEqual(then, now)
}

func decodePlan(raw []byte) ([]plannedFact, error) {
	var plan []plannedFact
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, fmt.Errorf("decode consolidation plan: %w", err)
	}
	return plan, nil
}

// memoryConsolidationJournal is an in-process ConsolidationJournal: the
// fallback when no database journal is wired. It resumes an episode within
// one process lifetime only.
type memoryConsolidationJournal struct {
	mu      sync.Mutex
	entries map[string]memoryJournalEntry
}

type memoryJournalEntry struct {
	position int64
	plan     []byte
	complete bool
}

func newMemoryConsolidationJournal() *memoryConsolidationJournal {
	return &memoryConsolidationJournal{entries: map[string]memoryJournalEntry{}}
}

func (e memoryJournalEntry) episode() repositories.ConsolidationEpisode {
	if e.complete {
		return repositories.ConsolidationEpisode{Complete: true}
	}
	return repositories.ConsolidationEpisode{Plan: e.plan}
}

func (m *memoryConsolidationJournal) Begin(
	_ context.Context, key, _ string, position int64, plan []byte,
) (repositories.ConsolidationEpisode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if stored, ok := m.entries[key]; ok {
		return stored.episode(), nil
	}
	e := memoryJournalEntry{position: position, plan: plan}
	m.entries[key] = e
	return e.episode(), nil
}

func (m *memoryConsolidationJournal) Lookup(
	_ context.Context, key string,
) (repositories.ConsolidationEpisode, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[key]
	if !ok {
		return repositories.ConsolidationEpisode{}, false, nil
	}
	return e.episode(), true, nil
}

func (m *memoryConsolidationJournal) Advance(_ context.Context, key string, plan []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.entries[key]; ok && !e.complete {
		e.plan = plan
		m.entries[key] = e
	}
	return nil
}

func (m *memoryConsolidationJournal) Complete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e, ok := m.entries[key]; ok {
		e.complete, e.plan = true, nil
		m.entries[key] = e
	}
	return nil
}

func (m *memoryConsolidationJournal) Discard(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, key)
	return nil
}

func (m *memoryConsolidationJournal) Collect(_ context.Context, position int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, e := range m.entries {
		if e.complete && e.position <= position {
			delete(m.entries, key)
		}
	}
	return nil
}

// extractWithinLimit calls the model for one episode, bounded by limit (no
// bound when limit is zero or less). The call runs on its own goroutine with a
// context that expires at the limit: a well-behaved extractor returns on that
// expiry, and one that ignores its context is abandoned rather than waited
// for, so a hung model call can never hold the subscriber. The timeout is
// logged against the episode's resource, then returned as
// ErrFactExtractionTimeout for the subscriber's retry-then-park machinery.
//
// Each call holds one of slots until the extractor actually returns, so an
// abandoned call keeps its slot. With every slot held the call is refused at
// once with ErrFactExtractionBusy and the extractor is not called. nil slots
// are unbounded.
func extractWithinLimit(
	ctx context.Context,
	extractor entities.FactExtractor,
	slots extractionSlots,
	obs entities.EpisodeObservation,
	related []entities.ExistingFact,
	limit time.Duration,
	logger entities.Logger,
) ([]entities.FactCandidate, error) {
	if !slots.acquire() {
		logger.Error(ctx, "consolidation: too many fact extractions outstanding; the episode is retried, then parked",
			"resource", obs.ResourceID, "outstanding", cap(slots))
		return nil, ErrFactExtractionBusy
	}
	if limit <= 0 {
		defer slots.release()
		return extractor.ExtractFacts(ctx, obs, related)
	}
	callCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	type result struct {
		candidates []entities.FactCandidate
		err        error
	}
	// Buffered, so an abandoned call's late answer never blocks its goroutine.
	done := make(chan result, 1)
	go func() {
		var r result
		defer func() {
			// The subscriber's panic guard does not reach this goroutine; an
			// unrecovered panic here would take the whole process down.
			if p := recover(); p != nil {
				r = result{err: fmt.Errorf("consolidation: fact extractor panicked: %v", p)}
			}
			// Only now has the extractor returned: free its slot.
			slots.release()
			done <- r
		}()
		r.candidates, r.err = extractor.ExtractFacts(callCtx, obs, related)
	}()
	timedOut := func() error {
		logger.Error(ctx, "consolidation: fact extraction timed out; the episode is retried, then parked",
			"resource", obs.ResourceID, "limit", limit.String())
		return fmt.Errorf("%w after %s", ErrFactExtractionTimeout, limit)
	}
	select {
	case r := <-done:
		// An answer that lands at the limit is discarded whether or not it
		// succeeded: when both cases are ready, select picks one at random,
		// and the limit must not depend on that pick.
		if ctx.Err() == nil && errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			return nil, timedOut()
		}
		return r.candidates, r.err
	case <-callCtx.Done():
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, timedOut()
	}
}

// publishedTypeSlug reads the type slug from a Resource.Published payload —
// present on both create and update transactions, unlike the transaction
// state's slug, which only Resource.Created populates. Background subscribers
// see store-deserialized map payloads; the typed case covers direct dispatch.
func publishedTypeSlug(payload any, fallback string) string {
	switch p := payload.(type) {
	case map[string]any:
		if s, ok := p["TypeSlug"].(string); ok && s != "" {
			return s
		}
	case entities.ResourcePublished:
		if p.TypeSlug != "" {
			return p.TypeSlug
		}
	}
	return fallback
}

// factView is a parsed snapshot of an existing fact resource.
type factView struct {
	ID            string
	Statement     string
	About         string
	DerivedFrom   []string
	InvalidatedAt string
	// flat holds the fact's schema-shaped properties for update round-trips
	// (ResourceService.Update is full-replace, so partial data drops fields).
	flat map[string]any
}

// factTypeContext loads the fact type's JSON-LD context, or nil when the
// memory preset is not installed on this instance.
func factTypeContext(ctx context.Context, typeRepo repositories.ResourceTypeRepository) (json.RawMessage, error) {
	rt, err := typeRepo.FindBySlug(ctx, "fact")
	if err != nil {
		if errors.Is(err, repositories.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if rt == nil {
		return nil, nil
	}
	return rt.Context(), nil
}

// relatedFacts lists the facts already recorded about the resource.
func relatedFacts(
	ctx context.Context, store factStore, factCtx json.RawMessage, resourceID string,
) ([]factView, error) {
	page, err := store.ListByField(ctx, "fact", "about", resourceID)
	if err != nil {
		if errors.Is(err, repositories.ErrNoProjectionTable) {
			return nil, nil
		}
		return nil, fmt.Errorf("consolidation: list facts about %s: %w", resourceID, err)
	}
	views := make([]factView, 0, len(page.Data))
	for _, res := range page.Data {
		views = append(views, parseFact(res, factCtx))
	}
	return views, nil
}

// parseFact extracts the fields the policy needs from a fact resource's
// JSON-LD graph: intrinsic properties live on the entity node, the
// wasRevisionOf reference on the edges node.
func parseFact(res *entities.Resource, factCtx json.RawMessage) factView {
	v := factView{ID: res.GetID(), flat: map[string]any{}}
	var node map[string]any
	if err := json.Unmarshal(ExtractEntityNode(res.Data()), &node); err != nil {
		return v
	}
	for k, val := range node {
		if strings.HasPrefix(k, "@") {
			continue
		}
		v.flat[k] = val
	}
	v.Statement, _ = node["statement"].(string)             //nolint:errcheck // absent → ""
	v.About, _ = node["about"].(string)                     //nolint:errcheck // absent → ""
	v.InvalidatedAt, _ = node["invalidatedAtTime"].(string) //nolint:errcheck // absent → ""
	if arr, ok := node["wasDerivedFrom"].([]any); ok {
		for _, x := range arr {
			if s, ok := x.(string); ok {
				v.DerivedFrom = append(v.DerivedFrom, s)
			}
		}
	}
	if prior := EdgeValue(res.Data(), factCtx, "wasRevisionOf"); prior != "" {
		v.flat["wasRevisionOf"] = prior
	}
	return v
}

// alreadyConsolidated reports whether any existing fact was derived from one
// of the episode's events — the replay-idempotence check.
func alreadyConsolidated(related []factView, eventIDs []string) bool {
	for _, f := range related {
		for _, d := range f.DerivedFrom {
			if slices.Contains(eventIDs, d) {
				return true
			}
		}
	}
	return false
}

// activeFacts converts the non-superseded views into the extractor's input.
func activeFacts(related []factView) []entities.ExistingFact {
	out := make([]entities.ExistingFact, 0, len(related))
	for _, f := range related {
		if f.InvalidatedAt != "" {
			continue
		}
		out = append(out, entities.ExistingFact{ID: f.ID, Statement: f.Statement, About: f.About})
	}
	return out
}

// episodeEventURNs collects urn:event: identifiers for the episodic events in
// the transaction (the Created/Updated events on the published aggregate),
// falling back to the published signal's own event ID.
func episodeEventURNs(txEvents []domain.EventEnvelope[any], published domain.EventEnvelope[any]) []string {
	var ids []string
	for _, e := range txEvents {
		if e.AggregateID != published.AggregateID {
			continue
		}
		if e.EventType == "Resource.Created" || e.EventType == "Resource.Updated" {
			ids = append(ids, "urn:event:"+e.ID)
		}
	}
	if len(ids) == 0 {
		ids = []string{"urn:event:" + published.ID}
	}
	return ids
}

// invalidateFact stamps invalidatedAtTime on a superseded fact via a full-data
// update (never a delete — history must replay intact).
func invalidateFact(ctx context.Context, store factStore, f *factView, now string) error {
	flat := make(map[string]any, len(f.flat)+1)
	maps.Copy(flat, f.flat)
	flat["invalidatedAtTime"] = now
	data, err := json.Marshal(flat)
	if err != nil {
		return fmt.Errorf("consolidation: marshal invalidation for %s: %w", f.ID, err)
	}
	if _, err := store.Update(ctx, UpdateResourceCommand{ID: f.ID, Data: data}); err != nil {
		return fmt.Errorf("consolidation: invalidate %s: %w", f.ID, err)
	}
	return nil
}

func findRelated(related []factView, id string) *factView {
	if id == "" {
		return nil
	}
	for i := range related {
		if related[i].ID == id {
			return &related[i]
		}
	}
	return nil
}
