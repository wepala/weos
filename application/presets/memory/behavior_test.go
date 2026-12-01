package memory

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/wepala/weos/v3/application"
	"github.com/wepala/weos/v3/domain/entities"
)

func factResource(t *testing.T, id string, flat map[string]any) *entities.Resource {
	t.Helper()
	raw, err := json.Marshal(flat)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	refProps := application.ExtractReferenceProperties(
		json.RawMessage(factSchema), json.RawMessage(factContext))
	graph, err := application.BuildResourceGraph(raw, refProps, id, "Fact", json.RawMessage(factContext))
	if err != nil {
		t.Fatalf("build graph: %v", err)
	}
	res, err := new(entities.Resource).With(id, "fact", graph, "", "")
	if err != nil {
		t.Fatalf("build resource: %v", err)
	}
	return res
}

func eventTypes(res *entities.Resource) []string {
	var types []string
	for _, e := range res.GetUncommittedEvents() {
		types = append(types, e.EventType)
	}
	return types
}

func TestFactBehavior_RecordsFactRecorded(t *testing.T) {
	t.Parallel()

	res := factResource(t, "urn:fact:new", map[string]any{
		"statement":      "Akeem prefers PRs based on v3",
		"wasDerivedFrom": []string{"urn:event:ev1"},
	})
	b := FactBehavior(application.BehaviorServices{})
	if err := b.BeforeCreateCommit(context.Background(), res); err != nil {
		t.Fatalf("BeforeCreateCommit: %v", err)
	}

	var recorded entities.FactRecorded
	found := false
	for _, e := range res.GetUncommittedEvents() {
		if p, ok := e.Payload.(entities.FactRecorded); ok {
			recorded, found = p, true
		}
		if _, ok := e.Payload.(entities.FactSuperseded); ok {
			t.Errorf("unexpected Fact.Superseded without wasRevisionOf (events: %v)", eventTypes(res))
		}
	}
	if !found {
		t.Fatalf("no Fact.Recorded event recorded (events: %v)", eventTypes(res))
	}
	if recorded.FactID != "urn:fact:new" {
		t.Errorf("FactID = %s", recorded.FactID)
	}
	if recorded.Statement != "Akeem prefers PRs based on v3" {
		t.Errorf("Statement = %s", recorded.Statement)
	}
	if len(recorded.DerivedFrom) != 1 || recorded.DerivedFrom[0] != "urn:event:ev1" {
		t.Errorf("DerivedFrom = %v", recorded.DerivedFrom)
	}
}

func playbookResource(t *testing.T, id string, flat map[string]any) *entities.Resource {
	t.Helper()
	raw, err := json.Marshal(flat)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	graph, err := application.BuildResourceGraph(raw, nil, id, "Playbook", json.RawMessage(playbookContext))
	if err != nil {
		t.Fatalf("build graph: %v", err)
	}
	res, err := new(entities.Resource).With(id, "playbook", graph, "", "")
	if err != nil {
		t.Fatalf("build resource: %v", err)
	}
	return res
}

func TestPlaybookBehavior_RecordsSignalOnlyWithOutcomeMarker(t *testing.T) {
	t.Parallel()

	res := playbookResource(t, "urn:playbook:1", map[string]any{"name": "deploy", "successCount": 1})
	b := PlaybookBehavior(application.BehaviorServices{})

	// Plain edit: no marker, no signal.
	if err := b.BeforeUpdateCommit(context.Background(), res); err != nil {
		t.Fatalf("BeforeUpdateCommit: %v", err)
	}
	if n := len(res.GetUncommittedEvents()); n != 1 { // only the ResourceCreated from With()
		t.Fatalf("events after plain edit = %d, want 1 (no signal without marker)", n)
	}

	ctx := entities.WithPlaybookOutcome(context.Background(), entities.PlaybookOutcomeConfirmed, "worked")
	if err := b.BeforeUpdateCommit(ctx, res); err != nil {
		t.Fatalf("BeforeUpdateCommit with marker: %v", err)
	}
	var confirmed entities.PlaybookConfirmed
	found := false
	for _, e := range res.GetUncommittedEvents() {
		if p, ok := e.Payload.(entities.PlaybookConfirmed); ok {
			confirmed, found = p, true
		}
	}
	if !found {
		t.Fatal("no Playbook.Confirmed event recorded")
	}
	if confirmed.PlaybookID != "urn:playbook:1" || confirmed.Note != "worked" {
		t.Errorf("event = %+v", confirmed)
	}

	ctx = entities.WithPlaybookOutcome(context.Background(), entities.PlaybookOutcomeRejected, "misled")
	if err := b.BeforeUpdateCommit(ctx, res); err != nil {
		t.Fatalf("BeforeUpdateCommit rejected: %v", err)
	}
	foundRejected := false
	for _, e := range res.GetUncommittedEvents() {
		if _, ok := e.Payload.(entities.PlaybookRejected); ok {
			foundRejected = true
		}
	}
	if !foundRejected {
		t.Fatal("no Playbook.Rejected event recorded")
	}
}

func TestFactBehavior_RecordsFactSupersededForRevisions(t *testing.T) {
	t.Parallel()

	res := factResource(t, "urn:fact:new", map[string]any{
		"statement":     "updated belief",
		"wasRevisionOf": "urn:fact:old",
	})
	b := FactBehavior(application.BehaviorServices{})
	if err := b.BeforeCreateCommit(context.Background(), res); err != nil {
		t.Fatalf("BeforeCreateCommit: %v", err)
	}

	var superseded entities.FactSuperseded
	found := false
	for _, e := range res.GetUncommittedEvents() {
		if p, ok := e.Payload.(entities.FactSuperseded); ok {
			superseded, found = p, true
		}
	}
	if !found {
		t.Fatalf("no Fact.Superseded event recorded (events: %v)", eventTypes(res))
	}
	if superseded.FactID != "urn:fact:old" {
		t.Errorf("FactID = %s, want the superseded fact", superseded.FactID)
	}
	if superseded.SupersededBy != "urn:fact:new" {
		t.Errorf("SupersededBy = %s, want the new fact", superseded.SupersededBy)
	}
}

// A write the service restarts after healing a stale row (wm-9sep4a) reruns
// BeforeUpdate on the freshly loaded playbook but reuses the command's data.
// RecordOutcome computed that data from the stale row, so a counter the heal
// moved from 2 to 3 would be written as 3 again and lose an increment. The
// behavior therefore rebuilds an outcome update from the loaded playbook on
// every attempt, and ignores the precomputed payload.
func TestPlaybookBehavior_OutcomeUpdateCountsFromTheLoadedPlaybook(t *testing.T) {
	t.Parallel()

	loaded := playbookResource(t, "urn:playbook:1", map[string]any{
		"name": "deploy", "trigger": "release day", "successCount": 3, "failureCount": 1,
	})
	stale := json.RawMessage(`{"name":"deploy","trigger":"release day","successCount":3,"failureCount":1}`)
	b := PlaybookBehavior(application.BehaviorServices{})

	ctx := entities.WithPlaybookOutcome(context.Background(), entities.PlaybookOutcomeConfirmed, "worked")
	data, err := b.BeforeUpdate(ctx, loaded, stale, nil)
	if err != nil {
		t.Fatalf("BeforeUpdate with marker: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("decode the update: %v", err)
	}
	if n, _ := got["successCount"].(float64); n != 4 {
		t.Errorf("successCount = %v, want 4 (the loaded 3 plus this confirmation)", got["successCount"])
	}
	if n, _ := got["failureCount"].(float64); n != 1 {
		t.Errorf("failureCount = %v, want the loaded 1", got["failureCount"])
	}
	if got["name"] != "deploy" || got["trigger"] != "release day" {
		t.Errorf("update dropped the loaded fields: %v", got)
	}

	// A plain edit carries no marker, so its data passes through untouched.
	plain := json.RawMessage(`{"name":"deploy v2"}`)
	out, err := b.BeforeUpdate(context.Background(), loaded, plain, nil)
	if err != nil {
		t.Fatalf("BeforeUpdate without marker: %v", err)
	}
	if string(out) != string(plain) {
		t.Errorf("plain edit data = %s, want %s", out, plain)
	}
}
