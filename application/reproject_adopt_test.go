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
	"fmt"
	"testing"
	"time"

	"github.com/wepala/weos/v3/domain/entities"
	"github.com/wepala/weos/v3/infrastructure/models"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
)

// Copilot 4580547776: after an account adoption, a reproject replays each
// resource's creation in the source account and its move to the target.
// When two people created the resources — one wrote the course, the other
// wrote a course instance naming it and reads the course through a read
// grant — the instance's course label must survive the reproject. On the
// second pass the course's projection row is already in the target while its
// replayed canonical record is back in the source, so the label resolves
// only through the canonical fallback, and that fallback must honor the
// read grant the projection lookup honors.
func TestReproject_AfterAnAdoptionKeepsTheLabelOfAReferenceReadThroughAGrant(t *testing.T) {
	env := newReprojectTestEnv(t)
	ctx := context.Background()
	if err := env.db.AutoMigrate(&models.ResourcePermission{}); err != nil {
		t.Fatal(err)
	}

	pos := map[string]int{}
	appendEvt := func(aggregateID, eventType string, payload any, txID string) {
		t.Helper()
		pos[aggregateID]++
		seq := pos[aggregateID]
		e := domain.EventEnvelope[any]{
			ID: fmt.Sprintf("evt-%s-%d", aggregateID, seq), AggregateID: aggregateID, EventType: eventType,
			Payload: payload, Created: time.Now().UTC(), SequenceNo: seq, TransactionID: txID,
		}
		if err := env.rt.EventStore.Append(ctx, aggregateID, seq-1, e); err != nil {
			t.Fatalf("append %s for %s: %v", eventType, aggregateID, err)
		}
	}
	ldCtx := json.RawMessage(`{"@vocab":"https://schema.org/"}`)
	appendEvt("urn:type:course", "ResourceType.Created", entities.ResourceTypeCreated{
		Name: "Course", Slug: "course", Context: ldCtx, Timestamp: time.Now().UTC(),
		Schema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}}}`),
	}, "")
	appendEvt("urn:type:course-instance", "ResourceType.Created", entities.ResourceTypeCreated{
		Name: "Course Instance", Slug: "course-instance", Context: ldCtx, Timestamp: time.Now().UTC(),
		Schema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"},` +
			`"courseId":{"type":"string","x-resource-type":"course"}}}`),
	}, "")
	create := func(id, slug, agent, data string) {
		t.Helper()
		tx := "tx-" + id
		appendEvt(id, "Resource.Created", map[string]any{
			"TypeSlug": slug, "Data": json.RawMessage(data), "CreatedBy": agent, "AccountID": orphanAcct,
			"Timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		}, tx)
		appendEvt(id, "Resource.Published", entities.ResourcePublished{}.With(slug, orphanAcct), tx)
	}
	create("urn:course:1", "course", "agent-teacher", `{"@id":"urn:course:1","@type":"Course","name":"Coding"}`)
	create("urn:course-instance:1", "course-instance", "agent-planner",
		`{"@id":"urn:course-instance:1","@type":"CourseInstance","name":"Easter Camp","courseId":"urn:course:1"}`)
	for _, id := range []string{"urn:course:1", "urn:course-instance:1"} {
		appendEvt(id, "Resource.AccountAdopted", entities.ResourceAccountAdopted{
			FromAccountID: orphanAcct, AccountID: targetAcct, Timestamp: time.Now().UTC(),
		}, "tx-adopt-"+id)
	}
	// The planner reads the teacher's course through a grant.
	if err := env.db.Create(&models.ResourcePermission{
		ID: "perm-1", ResourceID: "urn:course:1", AgentID: "agent-planner",
		Actions: `["read"]`, GrantedBy: "agent-teacher", GrantedAt: time.Now().UTC(),
	}).Error; err != nil {
		t.Fatal(err)
	}

	label := func(pass string) {
		t.Helper()
		var row struct {
			AccountID       string
			CourseIDDisplay *string
		}
		if err := env.db.Table("course_instances").Select("account_id, course_id_display").
			Where("id = ?", "urn:course-instance:1").Take(&row).Error; err != nil {
			t.Fatalf("%s: read the instance row: %v", pass, err)
		}
		if row.AccountID != targetAcct {
			t.Errorf("%s: instance row owner = %q, want %s", pass, row.AccountID, targetAcct)
		}
		if row.CourseIDDisplay == nil || *row.CourseIDDisplay != "Coding" {
			t.Errorf("%s: instance course label = %v, want Coding", pass, row.CourseIDDisplay)
		}
	}
	if _, err := Reproject(ctx, env.rt, ReprojectOptions{}); err != nil {
		t.Fatalf("first reproject: %v", err)
	}
	label("after the first reproject")
	if _, err := Reproject(ctx, env.rt, ReprojectOptions{}); err != nil {
		t.Fatalf("second reproject: %v", err)
	}
	label("after a second reproject over the moved rows")
}

// Copilot 4759444774 (wm-9sep4a review): the live late-event guard skips a
// Resource.Published whose transaction ends below the row's version. A
// reproject over existing rows must not be held back by it: an adopted
// resource's row is at the adoption's version, past every Published, and a
// rebuild that skipped them would leave a backfilled column empty.
func TestReproject_OverAnAdoptedRowStillRederivesItsColumns(t *testing.T) {
	env := newReprojectTestEnv(t)
	ctx := context.Background()

	seq := 0
	appendEvt := func(aggregateID, eventType string, payload any, txID string) {
		t.Helper()
		seq++
		e := domain.EventEnvelope[any]{
			ID: fmt.Sprintf("evt-%s-%d", aggregateID, seq), AggregateID: aggregateID, EventType: eventType,
			Payload: payload, Created: time.Now().UTC(), SequenceNo: seq, TransactionID: txID,
		}
		if err := env.rt.EventStore.Append(ctx, aggregateID, seq-1, e); err != nil {
			t.Fatalf("append %s for %s: %v", eventType, aggregateID, err)
		}
	}
	if err := env.rt.EventStore.Append(ctx, "urn:type:note", 0, domain.EventEnvelope[any]{
		ID: "evt-rt-note", AggregateID: "urn:type:note", EventType: "ResourceType.Created",
		Payload: entities.ResourceTypeCreated{
			Name: "Note", Slug: "note", Timestamp: time.Now().UTC(),
			Context: json.RawMessage(`{"@vocab":"https://example.com/ns#"}`),
			Schema:  json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"}}}`),
		},
		Created: time.Now().UTC(), SequenceNo: 1,
	}); err != nil {
		t.Fatal(err)
	}
	const id = "urn:note:adopted"
	appendEvt(id, "Resource.Created", map[string]any{
		"TypeSlug": "note", "Data": json.RawMessage(`{"@id":"urn:note:adopted","@type":"note","title":"hello"}`),
		"CreatedBy": "agent-a", "AccountID": orphanAcct, "Timestamp": time.Now().UTC().Format(time.RFC3339Nano),
	}, "tx-create")
	appendEvt(id, "Resource.Published", entities.ResourcePublished{}.With("note", orphanAcct), "tx-create")
	appendEvt(id, "Resource.AccountAdopted", entities.ResourceAccountAdopted{
		FromAccountID: orphanAcct, AccountID: targetAcct, Timestamp: time.Now().UTC(),
	}, "tx-adopt")

	if _, err := Reproject(ctx, env.rt, ReprojectOptions{}); err != nil {
		t.Fatalf("first reproject: %v", err)
	}
	// A column a schema change added after the row was written: empty until
	// a reproject backfills it.
	if err := env.db.Exec(`UPDATE notes SET title = NULL WHERE id = ?`, id).Error; err != nil {
		t.Fatalf("empty the column: %v", err)
	}
	if _, err := Reproject(ctx, env.rt, ReprojectOptions{}); err != nil {
		t.Fatalf("second reproject: %v", err)
	}

	var row struct {
		AccountID string
		Title     *string
	}
	if err := env.db.Table("notes").Select("account_id, title").Where("id = ?", id).Take(&row).Error; err != nil {
		t.Fatalf("read the projection row: %v", err)
	}
	if row.Title == nil || *row.Title != "hello" {
		t.Errorf("title = %v, want hello (the reproject backfills the column)", row.Title)
	}
	if row.AccountID != targetAcct {
		t.Errorf("owner = %q, want %s", row.AccountID, targetAcct)
	}
}
