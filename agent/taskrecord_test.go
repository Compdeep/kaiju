package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// The record is updated by preflight's one call, from the messages it had not
// seen, and the stages that plan and judge the work read it. Before it, each
// turn rebuilt the request from its own message: "make a change with your
// tools" lost which change, and a docstring was judged to meet it (chat
// 554d9311, 2026-12-20).
func TestTheTaskRecordIsUpdatedByPreflightAndReadByTheStages(t *testing.T) {
	const objective = "Each email gets one of the ten subjects at random; the body is unchanged"
	model := newStubModel(t, map[string]stubReply{
		"submit_preflight": {Args: map[string]any{
			"intent": "observe", "skills": []string{}, "compute_mode": "",
			"context": map[string]any{"intent": "make the random-subject edit"},
			"task_record": map[string]any{
				"same_task": true, "objective": objective,
				"constraints": []string{"body unchanged"}, "facts": []string{"file: ces_sender.py"},
				"corrections": []string{}, "pending": []string{"random subject per email"},
			},
		}},
		"plan":               plan(step("process_list", "look", nil)),
		"reflector_decision": {Args: map[string]any{"decision": "conclude", "outcome": "done"}},
	})
	a := agentOnStub(t, model, &countingTool{name: "process_list"})
	a.cfg.ClassifierEnabled = true
	rec := &TaskRecord{Objective: "older objective", Done: []string{"edit_file ces_sender.py: done"}}
	rec.SetSince([]string{"pick one of the 10 subjects at random for each email"})
	if _, err := a.RunDAGSync(context.Background(), Trigger{
		Type: "chat_query", Data: json.RawMessage(`{"query":"make a change with your tools"}`),
		ExecutionMode: "agent", TaskRecord: rec,
	}); err != nil {
		t.Fatalf("run: %v (stages: %v)", err, model.functionsCalled())
	}

	if !model.sawSystemContaining("pick one of the 10 subjects at random for each email") {
		t.Error("preflight was not shown the messages not yet folded in")
	}
	if !model.sawSystemContaining("Objective: older objective") {
		t.Error("preflight was not shown the record it updates")
	}
	if !rec.Folded || rec.Objective != objective || len(rec.Pending) != 1 {
		t.Errorf("record not updated from preflight: %+v", rec)
	}
	if len(rec.Done) != 1 {
		t.Errorf("same task, so done should be kept: %v", rec.Done)
	}
	for _, fn := range []string{"plan", "reflector_decision"} {
		found := false
		for _, c := range model.requestsTo(fn) {
			if strings.Contains(c.User+c.System, "Objective: "+objective) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s was not shown the task record", fn)
		}
	}
}

// A reply without a record leaves the one there was, and says nothing was
// folded in, so the application does not move past messages nobody read.
func TestAPreflightWithoutARecordKeepsTheOldOne(t *testing.T) {
	rec := &TaskRecord{Objective: "keep me"}
	rec.apply(recordUpdate{})
	if rec.Objective != "keep me" || rec.Folded {
		t.Errorf("an empty update changed the record: %+v", rec)
	}
	if _, ok := parseRecordUpdate(json.RawMessage(`{"objective":""}`)); ok {
		t.Error("a record with no objective was read as an update")
	}
}

// A new, unrelated request starts again: the done list belonged to the old one.
// What the model writes is bounded, so the record stays a page.
func TestANewTaskDropsDoneAndTheRecordIsBounded(t *testing.T) {
	rec := &TaskRecord{Objective: "old", Done: []string{"x: done"}}
	many := make([]string, 20)
	for i := range many {
		many[i] = strings.Repeat("y", 1000)
	}
	rec.apply(recordUpdate{SameTask: false, Objective: "new", Facts: many})
	if rec.Done != nil {
		t.Errorf("done kept across tasks: %v", rec.Done)
	}
	if len(rec.Facts) != recordItems || len([]rune(rec.Facts[0])) > recordItemLen+1 {
		t.Errorf("facts not bounded: %d items, first %d chars", len(rec.Facts), len([]rune(rec.Facts[0])))
	}
	for i := 0; i < 12; i++ {
		rec.AddDone("step")
	}
	if len(rec.Done) != recordItems {
		t.Errorf("done not bounded: %d", len(rec.Done))
	}
}

// No record kept, no record asked for: a closed schema makes every property
// required, so a run with none is not made to write one.
func TestPreflightAsksForARecordOnlyWhenOneIsKept(t *testing.T) {
	if strings.Contains(string(preflightSchema(false).Function.Parameters), "task_record") {
		t.Error("task_record asked for with no record kept")
	}
	var v map[string]any
	if err := json.Unmarshal(preflightSchema(true).Function.Parameters, &v); err != nil {
		t.Fatalf("schema with the record is not JSON: %v", err)
	}
	if _, ok := v["properties"].(map[string]any)["task_record"]; !ok {
		t.Error("task_record missing when a record is kept")
	}
	if (*TaskRecord)(nil).classifyBlock() != "" || (*TaskRecord)(nil).section() != "" {
		t.Error("a nil record wrote a section")
	}
}
