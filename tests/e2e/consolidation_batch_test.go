package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/application/presets"
	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/domain/repositories"
	"github.com/wepala/weos/v3/infrastructure/logging"
	"github.com/wepala/weos/v3/internal/config"

	pericarpdomain "github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/subscriptions"
	"github.com/cucumber/godog"
	"go.uber.org/fx"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestConsolidationModelCallOutsideBatch runs story wm-56nzax.5's contract:
// memory consolidation calls the model outside the batch that holds SQLite's
// one writer, so a request's projection queued behind it is never cut off at
// the dispatch timeout; the model call has a time limit; and the group's
// at-least-once checkpoint neither loses nor duplicates a fact.
//
//	go test -race ./tests/e2e/ -run TestConsolidationModelCallOutsideBatch -v
func TestConsolidationModelCallOutsideBatch(t *testing.T) {
	tags := "~@wip"
	if override := os.Getenv("GODOG_TAGS"); override != "" {
		tags = override
	}
	suite := godog.TestSuite{
		Name:                "consolidation-model-call-outside-batch",
		ScenarioInitializer: initConsolidationBatchScenario,
		Options: &godog.Options{
			Format:   "pretty",
			Paths:    []string{"features/consolidation_model_call_outside_batch.feature"},
			Tags:     tags,
			Strict:   true,
			TestingT: t,
		},
	}
	if suite.Run() != 0 {
		t.Fatal("consolidation model-call acceptance scenarios failed")
	}
}

// consolidationSubscriber is the consolidation group's checkpoint name.
const consolidationSubscriber = "consolidation"

// scriptedNote is what the scripted extractor does for one note, matched by
// the note's name appearing in the observed episode data.
type scriptedNote struct {
	never  bool
	answer string
}

// scriptedExtractor stands in for the model. It answers per a script, records
// every call per resource, and exposes which calls are still unanswered.
type scriptedExtractor struct {
	mu       sync.Mutex
	answer   string // the default fact, when no per-note script matches
	delay    time.Duration
	never    bool
	perNote  map[string]scriptedNote
	calls    map[string]int
	inFlight map[string]int

	// closing is closed at teardown so a delayed or never-answering call
	// returns and the app can drain.
	closing chan struct{}
}

func newScriptedExtractor() *scriptedExtractor {
	return &scriptedExtractor{
		perNote:  map[string]scriptedNote{},
		calls:    map[string]int{},
		inFlight: map[string]int{},
		closing:  make(chan struct{}),
	}
}

func (s *scriptedExtractor) ExtractFacts(
	ctx context.Context, obs entities.EpisodeObservation, _ []entities.ExistingFact,
) ([]entities.FactCandidate, error) {
	s.mu.Lock()
	s.calls[obs.ResourceID]++
	s.inFlight[obs.ResourceID]++
	never, answer, delay := s.never, s.answer, s.delay
	for name, script := range s.perNote {
		if strings.Contains(string(obs.Data), fmt.Sprintf("%q", name)) {
			never, answer = script.never, script.answer
		}
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inFlight[obs.ResourceID]--
		s.mu.Unlock()
	}()

	if never {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.closing:
			return nil, errors.New("scripted model shut down")
		}
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.closing:
		}
	}
	if answer == "" {
		return nil, nil
	}
	return []entities.FactCandidate{{Statement: answer}}, nil
}

func (s *scriptedExtractor) callsFor(resourceID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[resourceID]
}

func (s *scriptedExtractor) unanswered(resourceID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inFlight[resourceID] > 0
}

func (s *scriptedExtractor) set(fn func(*scriptedExtractor)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

// failingFactWrites fails the first fact create it sees, then passes every
// write through. Only fact creates are touched, and the scenarios create no
// fact themselves, so the one it fails is consolidation's. fired counts the
// failures it injected, so a scenario can prove its retry was exercised.
type failingFactWrites struct {
	application.ResourceService
	armed *atomic.Bool
	fired *atomic.Int32
}

func (f failingFactWrites) Create(
	ctx context.Context, cmd application.CreateResourceCommand,
) (*entities.Resource, error) {
	if cmd.TypeSlug == "fact" && f.armed.CompareAndSwap(true, false) {
		f.fired.Add(1)
		return nil, errors.New("injected failure: the first fact write for this note fails")
	}
	return f.ResourceService.Create(ctx, cmd)
}

// consolidationWorld boots the application against a file-backed SQLite
// database with the scripted extractor, and reboots it whenever a scenario
// changes configuration or needs consolidation paused (workers off) so a note
// is still awaiting it.
type consolidationWorld struct {
	tmpDir string
	dsn    string

	cfg       config.Config
	extractor *scriptedExtractor
	failWrite atomic.Bool
	failFired atomic.Int32 // fact-write failures the decorator actually injected
	decorate  bool         // install the failing fact-write decorator at the next boot
	// populate names extra Fx values a test outside the feature needs from
	// each boot (the erasure service, the account repository).
	populate []any

	app         *fx.App
	workersOn   bool
	rs          application.ResourceService
	rts         application.ResourceTypeService
	eventStore  pericarpdomain.EventStore
	checkpoints subscriptions.CheckpointStore
	manager     *application.Manager

	logs       *observer.ObservedLogs
	loggerCore zapcore.Core // shared across reboots, so every boot's logs are observed

	notes          map[string]string // note name (or content) -> URN
	noteID         string            // the scenario's note
	headBeforeNote int64
	noteHead       int64
	whenAt         time.Time
	// callsBeforeReplay is the note's model-call count when the crash is
	// simulated, so the replay's own calls can be told apart.
	callsBeforeReplay int
	createErr         error
}

func initConsolidationBatchScenario(sc *godog.ScenarioContext) {
	w := &consolidationWorld{extractor: newScriptedExtractor(), notes: map[string]string{}}

	sc.After(func(ctx context.Context, _ *godog.Scenario, _ error) (context.Context, error) {
		w.teardown()
		return ctx, nil
	})

	sc.Step(`^a clean WeOS instance backed by a file-based SQLite database$`, w.aCleanInstance)
	sc.Step(`^the "([^"]*)" preset is installed$`, w.presetInstalled)
	sc.Step(`^consolidation is running with a scripted fact extractor$`, w.consolidationRunning)

	sc.Step(`^projection dispatch is abandoned after (\d+) seconds$`, w.dispatchAbandonedAfter)
	sc.Step(`^the fact extractor takes (\d+) seconds to answer$`, w.extractorTakes)
	sc.Step(`^consolidation is inside the model call for a note$`, w.insideModelCall)
	sc.Step(`^the fact extractor answers with the fact "([^"]*)"$`, w.extractorAnswers)
	sc.Step(`^a note recording "([^"]*)" is awaiting consolidation$`, w.noteAwaiting)
	sc.Step(`^a note recording "([^"]*)" has been consolidated$`, w.noteConsolidated)
	sc.Step(`^the "([^"]*)" checkpoint was never advanced past that note$`, w.checkpointNeverAdvanced)
	sc.Step(`^fact extraction is limited to (\d+) seconds$`, w.extractionLimitedTo)
	sc.Step(`^the fact extractor never answers$`, w.extractorNeverAnswers)
	sc.Step(`^the fact extractor never answers for the note "([^"]*)"$`, w.extractorNeverAnswersFor)
	sc.Step(`^the fact extractor answers for the note "([^"]*)" with "([^"]*)"$`, w.extractorAnswersFor)
	sc.Step(`^the first fact write for that note fails$`, w.firstFactWriteFails)

	sc.Step(`^I create a "([^"]*)" named "([^"]*)"$`, w.iCreateNamed)
	sc.Step(`^consolidation finishes that episode$`, w.consolidationProcessesNote)
	sc.Step(`^consolidation runs again from its recorded checkpoint$`, w.consolidationRunsAgain)
	sc.Step(`^consolidation processes that episode$`, w.consolidationProcessesNote)
	sc.Step(`^consolidation processes both episodes$`, w.consolidationProcessesBoth)

	sc.Step(`^the create succeeds$`, w.theCreateSucceeds)
	sc.Step(`^the project "([^"]*)" is listed while the model call is unanswered$`, w.projectListedWhileUnanswered)
	sc.Step(`^no dispatch-timeout error is logged for that create$`, w.noDispatchTimeoutLogged)
	sc.Step(`^exactly one fact states "([^"]*)"$`, w.exactlyOneFact)
	sc.Step(`^that fact records the note's event as its source$`, w.factRecordsNoteEvent)
	sc.Step(`^the "([^"]*)" checkpoint has advanced past the note's events$`, w.checkpointAdvancedPastNote)
	sc.Step(`^the fact extractor is not called again for that note$`, w.extractorNotCalledAgain)
	sc.Step(`^an extraction-timeout failure is logged for that note within (\d+) seconds$`, w.timeoutLoggedWithin)
	sc.Step(`^no fact is recorded from that note$`, w.noFactFromNote)
	sc.Step(`^the note "([^"]*)" is parked for replay$`, w.noteParked)
}

// --- Background ---

func (w *consolidationWorld) aCleanInstance() error {
	dir, err := os.MkdirTemp("", "weos-consolidation-e2e-")
	if err != nil {
		return err
	}
	w.tmpDir = dir
	w.dsn = filepath.Join(dir, "test.db")

	cfg := config.Default()
	cfg.DatabaseDSN = w.dsn
	cfg.LogLevel = "error"
	cfg.Worker.PollInterval = 100 * time.Millisecond
	cfg.Worker.LagLogInterval = 0
	// One retry before parking keeps the abandoned-call scenarios to a few
	// time limits long; the production default (5) changes nothing they assert.
	cfg.Worker.MaxRetries = 1
	w.cfg = cfg
	return w.boot(false)
}

func (w *consolidationWorld) presetInstalled(ctx context.Context, name string) error {
	if _, err := w.rts.InstallPreset(ctx, name, true); err != nil {
		return fmt.Errorf("install %q preset: %w", name, err)
	}
	// The "project" a scenario creates is a tasks-preset type; installing it
	// alongside is fixture, not behavior under test.
	if name != "tasks" {
		if _, err := w.rts.InstallPreset(ctx, "tasks", true); err != nil {
			return fmt.Errorf("install tasks preset: %w", err)
		}
	}
	return nil
}

func (w *consolidationWorld) consolidationRunning() error {
	if err := w.boot(true); err != nil {
		return err
	}
	if !slices.Contains(w.manager.Names(), consolidationSubscriber) {
		return fmt.Errorf("the consolidation subscriber is not registered (have %v)", w.manager.Names())
	}
	return nil
}

// --- Givens ---

func (w *consolidationWorld) dispatchAbandonedAfter(seconds int) error {
	w.cfg.EventDispatchTimeout = time.Duration(seconds) * time.Second
	return w.boot(true)
}

func (w *consolidationWorld) extractionLimitedTo(seconds int) error {
	w.cfg.LLM.FactExtractionTimeout = time.Duration(seconds) * time.Second
	return w.boot(true)
}

func (w *consolidationWorld) extractorTakes(seconds int) error {
	w.extractor.set(func(s *scriptedExtractor) { s.delay = time.Duration(seconds) * time.Second })
	return nil
}

func (w *consolidationWorld) extractorAnswers(statement string) error {
	w.extractor.set(func(s *scriptedExtractor) { s.answer = statement })
	return nil
}

func (w *consolidationWorld) extractorNeverAnswers() error {
	w.extractor.set(func(s *scriptedExtractor) { s.never = true })
	return nil
}

func (w *consolidationWorld) extractorNeverAnswersFor(name string) error {
	w.extractor.set(func(s *scriptedExtractor) { s.perNote[name] = scriptedNote{never: true} })
	return nil
}

func (w *consolidationWorld) extractorAnswersFor(name, statement string) error {
	w.extractor.set(func(s *scriptedExtractor) { s.perNote[name] = scriptedNote{answer: statement} })
	return nil
}

func (w *consolidationWorld) insideModelCall() error {
	if err := w.createNote(context.Background(), "", "Akeem opened three PRs against v3 today"); err != nil {
		return err
	}
	deadline := time.Now().Add(15 * time.Second)
	for !w.extractor.unanswered(w.noteID) {
		if time.Now().After(deadline) {
			return fmt.Errorf("consolidation never entered the model call for the note")
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

// noteAwaiting pauses consolidation (workers off) and records the note, so it
// is in the store and behind the consolidation checkpoint until the When step.
func (w *consolidationWorld) noteAwaiting(content string) error {
	if err := w.boot(false); err != nil {
		return err
	}
	return w.createNote(context.Background(), "", content)
}

func (w *consolidationWorld) noteConsolidated(content string) error {
	if !w.workersOn {
		if err := w.boot(true); err != nil {
			return err
		}
	}
	if err := w.createNote(context.Background(), "", content); err != nil {
		return err
	}
	if err := w.waitCheckpoint(w.noteHead, 30*time.Second); err != nil {
		return err
	}
	if n, err := w.countFacts(context.Background(), ""); err != nil || n == 0 {
		return fmt.Errorf("the note was not consolidated into a fact (facts=%d, err=%v)", n, err)
	}
	return nil
}

// checkpointNeverAdvanced simulates a crash after the episode's writes and
// before its checkpoint advance: the process stops, and the consolidation
// checkpoint is put back to where it stood before the note.
func (w *consolidationWorld) checkpointNeverAdvanced(subscriber string) error {
	if err := w.boot(false); err != nil {
		return err
	}
	w.callsBeforeReplay = w.extractor.callsFor(w.noteID)
	return w.checkpoints.Reset(context.Background(), subscriber, w.headBeforeNote)
}

func (w *consolidationWorld) firstFactWriteFails() error {
	w.failWrite.Store(true)
	w.decorate = true
	return nil
}

// --- Whens ---

func (w *consolidationWorld) iCreateNamed(typeSlug, name string) error {
	data := json.RawMessage(fmt.Sprintf(`{"name":%q}`, name))
	_, w.createErr = w.rs.Create(context.Background(), application.CreateResourceCommand{TypeSlug: typeSlug, Data: data})
	return nil
}

func (w *consolidationWorld) consolidationProcessesNote() error {
	w.whenAt = time.Now()
	if !w.workersOn {
		if err := w.boot(true); err != nil {
			return err
		}
	}
	return nil
}

func (w *consolidationWorld) consolidationRunsAgain() error {
	if err := w.boot(true); err != nil {
		return err
	}
	head, err := w.eventStore.HeadPosition(context.Background())
	if err != nil {
		return err
	}
	return w.waitCheckpoint(head, 30*time.Second)
}

func (w *consolidationWorld) consolidationProcessesBoth() error {
	w.whenAt = time.Now()
	if !w.workersOn {
		if err := w.boot(true); err != nil {
			return err
		}
	}
	ctx := context.Background()
	if err := w.createNote(ctx, "Ledger review", "Reviewed the March ledger with the bookkeeper"); err != nil {
		return err
	}
	return w.createNote(ctx, "Branch policy", "Agreed in standup that every PR targets the v3 branch")
}

// --- Thens ---

func (w *consolidationWorld) theCreateSucceeds() error {
	if w.createErr != nil {
		return fmt.Errorf("expected the create to succeed, got: %w", w.createErr)
	}
	return nil
}

func (w *consolidationWorld) projectListedWhileUnanswered(name string) error {
	if !w.extractor.unanswered(w.noteID) {
		return fmt.Errorf("the model call was already answered — the create waited for it")
	}
	page, err := w.rs.List(context.Background(), "project", "", 100, repositories.SortOptions{})
	if err != nil {
		return fmt.Errorf("list projects: %w", err)
	}
	found := false
	for _, res := range page.Data {
		if strings.Contains(string(res.Data()), fmt.Sprintf("%q", name)) {
			found = true
		}
	}
	if !found {
		return fmt.Errorf("project %q is not in the read model", name)
	}
	if !w.extractor.unanswered(w.noteID) {
		return fmt.Errorf("the model call was answered before the project was listed")
	}
	return nil
}

func (w *consolidationWorld) noDispatchTimeoutLogged() error {
	for _, e := range w.logs.All() {
		hay := strings.ToLower(e.Message)
		for k, v := range e.ContextMap() {
			hay += " " + strings.ToLower(k) + " " + strings.ToLower(fmt.Sprint(v))
		}
		if strings.Contains(hay, "projection failed") || strings.Contains(hay, "deadline exceeded") {
			return fmt.Errorf("a dispatch-timeout error was logged: %q %v", e.Message, e.ContextMap())
		}
	}
	return nil
}

func (w *consolidationWorld) exactlyOneFact(statement string) error {
	ctx := context.Background()
	// The fact is written by the background subscriber; give it time to land,
	// then hold the count steady for a moment so a second write would show.
	deadline := time.Now().Add(60 * time.Second)
	for {
		n, err := w.countFacts(ctx, statement)
		if err != nil {
			return err
		}
		if n > 1 {
			return fmt.Errorf("%d facts state %q; want exactly one", n, statement)
		}
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no fact states %q", statement)
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	if n, err := w.countFacts(ctx, statement); err != nil || n != 1 {
		return fmt.Errorf("%d facts state %q (err=%v); want exactly one", n, statement, err)
	}
	return w.injectedFailureFired()
}

// injectedFailureFired: when the scenario armed a failing first fact write,
// the one fact must have landed on the retry, not on a first write that was
// never failed. Without this, a decorator moved off the write path would
// leave the retry scenario green while testing no retry.
func (w *consolidationWorld) injectedFailureFired() error {
	if !w.decorate {
		return nil
	}
	if n := w.failFired.Load(); n != 1 {
		return fmt.Errorf("the injected first fact write failure fired %d times; want exactly 1, "+
			"so the fact did not land on a retry", n)
	}
	return nil
}

func (w *consolidationWorld) factRecordsNoteEvent() error {
	ctx := context.Background()
	events, err := w.eventStore.GetEvents(ctx, w.noteID)
	if err != nil {
		return fmt.Errorf("read the note's events: %w", err)
	}
	var created string
	for _, e := range events {
		if e.EventType == "Resource.Created" {
			created = "urn:event:" + e.ID
		}
	}
	if created == "" {
		return fmt.Errorf("the note has no Resource.Created event")
	}
	facts, err := w.facts(ctx)
	if err != nil {
		return err
	}
	for _, f := range facts {
		if slices.Contains(f.derivedFrom, created) {
			return nil
		}
	}
	return fmt.Errorf("no fact records %s as its source (facts: %+v)", created, facts)
}

func (w *consolidationWorld) checkpointAdvancedPastNote(subscriber string) error {
	return w.waitCheckpointOf(subscriber, w.noteHead, 60*time.Second)
}

// extractorNotCalledAgain: the replay found the note's fact already derived
// from its event and skipped the episode without a model call.
func (w *consolidationWorld) extractorNotCalledAgain() error {
	if w.callsBeforeReplay == 0 {
		return fmt.Errorf("the note was never sent to the model before the replay")
	}
	if n := w.extractor.callsFor(w.noteID); n != w.callsBeforeReplay {
		return fmt.Errorf("the fact extractor was called %d times for the note on replay; want 0",
			n-w.callsBeforeReplay)
	}
	return nil
}

func (w *consolidationWorld) timeoutLoggedWithin(seconds int) error {
	deadline := w.whenAt.Add(time.Duration(seconds) * time.Second)
	for {
		for _, e := range w.logs.All() {
			if strings.Contains(e.Message, "fact extraction timed out") &&
				fmt.Sprint(e.ContextMap()["resource"]) == w.noteID {
				if e.Time.After(deadline) {
					return fmt.Errorf("the extraction timeout was logged %s after the episode began",
						e.Time.Sub(w.whenAt))
				}
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no extraction-timeout failure was logged for the note within %ds", seconds)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (w *consolidationWorld) noFactFromNote() error {
	facts, err := w.facts(context.Background())
	if err != nil {
		return err
	}
	for _, f := range facts {
		if f.about == w.noteID {
			return fmt.Errorf("a fact was recorded from the note: %q", f.statement)
		}
	}
	return nil
}

func (w *consolidationWorld) noteParked(name string) error {
	ctx := context.Background()
	noteID, ok := w.notes[name]
	if !ok {
		return fmt.Errorf("no note named %q", name)
	}
	events, err := w.eventStore.GetEvents(ctx, noteID)
	if err != nil {
		return fmt.Errorf("read the note's events: %w", err)
	}
	ids := map[string]bool{}
	for _, e := range events {
		ids[e.ID] = true
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		parked, err := w.manager.ParkedEvents(ctx, consolidationSubscriber)
		if err != nil {
			return err
		}
		for _, p := range parked {
			if ids[p.EventID] || strings.Contains(p.Error, noteID) {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the note %q was not parked (parked: %+v)", name, parked)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// --- helpers ---

type factRow struct {
	statement   string
	about       string
	derivedFrom []string
}

func (w *consolidationWorld) facts(ctx context.Context) ([]factRow, error) {
	page, err := w.rs.List(ctx, "fact", "", 500, repositories.SortOptions{})
	if err != nil {
		if errors.Is(err, repositories.ErrNoProjectionTable) {
			return nil, nil
		}
		return nil, fmt.Errorf("list facts: %w", err)
	}
	out := make([]factRow, 0, len(page.Data))
	for _, res := range page.Data {
		var node map[string]any
		if err := json.Unmarshal(application.ExtractEntityNode(res.Data()), &node); err != nil {
			return nil, fmt.Errorf("parse fact %s: %w", res.GetID(), err)
		}
		row := factRow{}
		row.statement, _ = node["statement"].(string)
		row.about, _ = node["about"].(string)
		if arr, ok := node["wasDerivedFrom"].([]any); ok {
			for _, x := range arr {
				if s, ok := x.(string); ok {
					row.derivedFrom = append(row.derivedFrom, s)
				}
			}
		}
		out = append(out, row)
	}
	return out, nil
}

// countFacts counts facts with the statement, or every fact when it is empty.
func (w *consolidationWorld) countFacts(ctx context.Context, statement string) (int, error) {
	facts, err := w.facts(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, f := range facts {
		if statement == "" || f.statement == statement {
			n++
		}
	}
	return n, nil
}

func (w *consolidationWorld) createNote(ctx context.Context, name, content string) error {
	head, err := w.eventStore.HeadPosition(ctx)
	if err != nil {
		return err
	}
	w.headBeforeNote = head
	data := map[string]any{"content": content}
	if name != "" {
		data["name"] = name
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	res, err := w.rs.Create(ctx, application.CreateResourceCommand{TypeSlug: "note", Data: raw})
	if err != nil {
		return fmt.Errorf("create note: %w", err)
	}
	w.noteID = res.GetID()
	key := name
	if key == "" {
		key = content
	}
	w.notes[key] = res.GetID()
	if w.noteHead, err = w.eventStore.HeadPosition(ctx); err != nil {
		return err
	}
	return nil
}

func (w *consolidationWorld) waitCheckpoint(head int64, timeout time.Duration) error {
	return w.waitCheckpointOf(consolidationSubscriber, head, timeout)
}

func (w *consolidationWorld) waitCheckpointOf(subscriber string, head int64, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		pos, err := w.checkpoints.Position(context.Background(), subscriber)
		if err != nil {
			return fmt.Errorf("read %q checkpoint: %w", subscriber, err)
		}
		if pos >= head {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the %q checkpoint is at %d, not past the note's events (%d), after %s",
				subscriber, pos, head, timeout)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// boot (re)starts the app on the world's database file and config. The file
// persists across reboots, so presets, notes and checkpoints survive.
func (w *consolidationWorld) boot(workers bool) error {
	if err := w.stopApp(); err != nil {
		return fmt.Errorf("stop previous app: %w", err)
	}
	if w.logs == nil {
		core, logs := observer.New(zapcore.InfoLevel)
		w.logs = logs
		w.loggerCore = core
	}
	logger := logging.NewZapLogger(zap.New(w.loggerCore))
	cfg := w.cfg
	cfg.Worker.RunInProcess = workers

	var (
		rs  application.ResourceService
		rts application.ResourceTypeService
		es  pericarpdomain.EventStore
		cp  subscriptions.CheckpointStore
		mgr *application.Manager
	)
	opts := []fx.Option{
		fx.NopLogger,
		application.Module(cfg, presets.NewDefaultRegistry()),
		fx.Decorate(func(entities.Logger) entities.Logger { return logger }),
		fx.Decorate(func(entities.FactExtractor) entities.FactExtractor { return w.extractor }),
	}
	if w.decorate {
		opts = append(opts, fx.Decorate(func(inner application.ResourceService) application.ResourceService {
			return failingFactWrites{ResourceService: inner, armed: &w.failWrite, fired: &w.failFired}
		}))
	}
	opts = append(opts, fx.Populate(append([]any{&rs, &rts, &es, &cp, &mgr}, w.populate...)...))
	app := fx.New(opts...)
	startCtx, cancel := context.WithTimeout(context.Background(), fx.DefaultTimeout)
	defer cancel()
	if err := app.Start(startCtx); err != nil {
		return fmt.Errorf("start app: %w", err)
	}
	w.app, w.workersOn = app, workers
	w.rs, w.rts, w.eventStore, w.checkpoints, w.manager = rs, rts, es, cp, mgr
	return nil
}

func (w *consolidationWorld) stopApp() error {
	if w.app == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), fx.DefaultTimeout)
	defer cancel()
	err := w.app.Stop(ctx)
	w.app, w.workersOn = nil, false
	return err
}

func (w *consolidationWorld) teardown() {
	select {
	case <-w.extractor.closing:
	default:
		close(w.extractor.closing)
	}
	_ = w.stopApp() // teardown: the temp directory goes next either way
	if w.tmpDir != "" {
		_ = os.RemoveAll(w.tmpDir) // best-effort cleanup of a temp directory
		w.tmpDir = ""
	}
}
