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
	"errors"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/internal/config"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
)

// stubbornExtractor ignores its context and answers only when released — the
// shape of a model call that will not honor cancellation.
type stubbornExtractor struct {
	release chan struct{}
}

func (s *stubbornExtractor) ExtractFacts(
	context.Context, entities.EpisodeObservation, []entities.ExistingFact,
) ([]entities.FactCandidate, error) {
	<-s.release
	return []entities.FactCandidate{{Statement: "too late"}}, nil
}

// politeExtractor blocks until its context ends, like an HTTP model client.
type politeExtractor struct{}

func (politeExtractor) ExtractFacts(
	ctx context.Context, _ entities.EpisodeObservation, _ []entities.ExistingFact,
) ([]entities.FactCandidate, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// lateSuccessExtractor answers successfully the moment its context ends, so
// its answer and the limit are ready at the same time.
type lateSuccessExtractor struct{}

func (lateSuccessExtractor) ExtractFacts(
	ctx context.Context, _ entities.EpisodeObservation, _ []entities.ExistingFact,
) ([]entities.FactCandidate, error) {
	<-ctx.Done()
	return []entities.FactCandidate{{Statement: "answered at the limit"}}, nil
}

type panickingExtractor struct{}

func (panickingExtractor) ExtractFacts(
	context.Context, entities.EpisodeObservation, []entities.ExistingFact,
) ([]entities.FactCandidate, error) {
	panic("model client bug")
}

func TestExtractWithinLimit_AbandonsACallThatIgnoresItsContext(t *testing.T) {
	t.Parallel()
	ex := &stubbornExtractor{release: make(chan struct{})}
	defer close(ex.release)
	logger := &capturingLogger{}

	start := time.Now()
	_, err := extractWithinLimit(context.Background(), ex,
		entities.EpisodeObservation{ResourceID: "urn:note:1"}, nil, 50*time.Millisecond, logger)
	if !errors.Is(err, ErrFactExtractionTimeout) {
		t.Fatalf("err = %v; want ErrFactExtractionTimeout", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("the call was waited on for %s instead of abandoned at the limit", elapsed)
	}
	if v, ok := logger.field("consolidation: fact extraction timed out; the episode is retried, then parked",
		"resource"); !ok || v != "urn:note:1" {
		t.Fatalf("timeout not logged against the note (resource=%v, ok=%v)", v, ok)
	}
}

func TestExtractWithinLimit_ContextHonoringCallTimesOut(t *testing.T) {
	t.Parallel()
	_, err := extractWithinLimit(context.Background(), politeExtractor{},
		entities.EpisodeObservation{ResourceID: "urn:note:2"}, nil, 50*time.Millisecond, &capturingLogger{})
	if !errors.Is(err, ErrFactExtractionTimeout) {
		t.Fatalf("err = %v; want ErrFactExtractionTimeout", err)
	}
}

func TestExtractWithinLimit_FastAnswerPassesThrough(t *testing.T) {
	t.Parallel()
	ex := &fakeExtractor{candidates: []entities.FactCandidate{{Statement: "Akeem bases PRs on the v3 branch"}}}
	got, err := extractWithinLimit(context.Background(), ex,
		entities.EpisodeObservation{ResourceID: "urn:note:3"}, nil, time.Second, &capturingLogger{})
	if err != nil || len(got) != 1 || got[0].Statement != "Akeem bases PRs on the v3 branch" {
		t.Fatalf("got %+v, %v", got, err)
	}
	ex.err = errors.New("quota exceeded")
	if _, err := extractWithinLimit(context.Background(), ex,
		entities.EpisodeObservation{}, nil, time.Second, &capturingLogger{}); err == nil ||
		errors.Is(err, ErrFactExtractionTimeout) {
		t.Fatalf("a model error must surface as itself, got %v", err)
	}
}

// TestExtractWithinLimit_SuccessAtTheLimitIsATimeout pins the contract that a
// successful answer landing as the limit expires is discarded. The select race
// behind it (both cases ready, one picked at random) cannot be forced on
// demand, so this guards the contract rather than reproducing the race.
func TestExtractWithinLimit_SuccessAtTheLimitIsATimeout(t *testing.T) {
	t.Parallel()
	for i := range 50 {
		got, err := extractWithinLimit(context.Background(), lateSuccessExtractor{},
			entities.EpisodeObservation{ResourceID: "urn:note:1"}, nil, time.Millisecond, &capturingLogger{})
		if !errors.Is(err, ErrFactExtractionTimeout) || got != nil {
			t.Fatalf("attempt %d: candidates=%v err=%v; want no candidates and ErrFactExtractionTimeout", i, got, err)
		}
	}
}

func TestExtractWithinLimit_PanicBecomesAnError(t *testing.T) {
	t.Parallel()
	_, err := extractWithinLimit(context.Background(), panickingExtractor{},
		entities.EpisodeObservation{}, nil, time.Second, &capturingLogger{})
	if err == nil {
		t.Fatal("a panicking extractor returned no error")
	}
}

// TestConsolidationHandler_TimedOutExtractionRecordsNothing: the handler fails
// the episode with the timeout and writes no fact, so the subscriber retries
// and then parks it.
func TestConsolidationHandler_TimedOutExtractionRecordsNothing(t *testing.T) {
	t.Parallel()
	published, tx := episode("note", "urn:note:7", "tx1", "ev1")
	store := &fakeFactStore{}
	h := consolidationHandler(&fakeEventStore{tx: map[string][]domain.EventEnvelope[any]{"tx1": tx}},
		politeExtractor{}, store, factTypeRepo(t), testEligible(), 50*time.Millisecond, noopLogger{})
	err := h(context.Background(), published)
	if !errors.Is(err, ErrFactExtractionTimeout) {
		t.Fatalf("err = %v; want ErrFactExtractionTimeout", err)
	}
	if len(store.creates) != 0 {
		t.Fatalf("a timed-out extraction recorded %d facts", len(store.creates))
	}
}

func TestProvideConsolidationGroup_CheckpointsAtLeastOnce(t *testing.T) {
	t.Parallel()
	registry := NewPresetRegistry()
	registry.MustAdd(PresetDefinition{Name: "memoryish", Consolidates: []string{"note"}})
	groups := ProvideConsolidationGroup(ConsolidationGroupParams{
		Extractor: &fakeExtractor{},
		Registry:  registry,
		Logger:    noopLogger{},
		Config:    config.Default(),
	})
	if len(groups) != 1 || groups[0].Checkpoint != CheckpointAtLeastOnce {
		t.Fatalf("groups = %+v; the consolidation group must checkpoint at-least-once, "+
			"so its model call does not hold the SQLite writer", groups)
	}
}

func TestLLMConfig_ExtractionTimeoutDefaultsBelowDispatchTimeout(t *testing.T) {
	t.Parallel()
	if got := (config.LLMConfig{}).ExtractionTimeout(); got != config.DefaultFactExtractionTimeout {
		t.Fatalf("zero value = %s; want the default %s", got, config.DefaultFactExtractionTimeout)
	}
	if config.DefaultFactExtractionTimeout >= config.DefaultEventDispatchTimeout {
		t.Fatalf("default extraction limit %s must sit below the dispatch timeout %s",
			config.DefaultFactExtractionTimeout, config.DefaultEventDispatchTimeout)
	}
	if got := (config.LLMConfig{FactExtractionTimeout: 3 * time.Second}).ExtractionTimeout(); got != 3*time.Second {
		t.Fatalf("set value = %s; want 3s", got)
	}
}

// TestProvideConsolidationGroup_WarnsOnAnIgnoredExtractionTimeout: a value the
// config ignored is named once at boot with the limit actually applied.
func TestProvideConsolidationGroup_WarnsOnAnIgnoredExtractionTimeout(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.LLM.FactExtractionTimeoutIgnored = "2m"
	logger := &capturingLogger{}
	ProvideConsolidationGroup(ConsolidationGroupParams{
		Registry: NewPresetRegistry(),
		Logger:   logger,
		Config:   cfg,
	})
	if v, ok := logger.field(extractionTimeoutIgnoredMessage, "value"); !ok || v != "2m" {
		t.Fatalf("ignored value not logged (value=%v, ok=%v)", v, ok)
	}
	if v, _ := logger.field(extractionTimeoutIgnoredMessage, "kept"); v != config.DefaultFactExtractionTimeout.String() {
		t.Fatalf("kept = %v; want %s", v, config.DefaultFactExtractionTimeout)
	}
}
