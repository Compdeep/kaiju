package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Compdeep/kaiju/agent/toolapi"
)

// changingTool is countingTool for a step that changes something.
type changingTool struct{ countingTool }

func (c *changingTool) Impact(map[string]any) int { return toolapi.ImpactAffect }

// An auto run takes the rank its re-plan needs. A first plan that only read
// fixed the run at observe, and the edit planned after it was refused (chat
// 554d9311, 2026-12-20).
func TestARePlanRaisesAnAutoRunsRank(t *testing.T) {
	reader := &countingTool{name: "process_list"}
	writer := &changingTool{countingTool{name: "service"}}
	model := newStubModel(t, map[string]stubReply{
		"submit_preflight": {Args: map[string]any{"mode": "agent", "intent": "auto", "skills": []string{}}},
	})
	model.answerNth("plan",
		plan(step("process_list", "look", nil)),
		plan(step("service", "change", nil)),
	)
	model.answerNth("reflector_decision",
		stubReply{Args: map[string]any{"decision": "replan", "summary": "read; now change it", "next": "make the change"}},
		stubReply{Args: map[string]any{"decision": "conclude", "outcome": "changed"}},
	)
	a := agentWithCompute(t, model, reader, writer)
	if err := a.intentRegistry.Load(staticIntents{}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.RunDAGSync(context.Background(), Trigger{
		Type: "chat_query", Data: json.RawMessage(`{"query":"look, then change it"}`),
	}); err != nil {
		t.Fatalf("run: %v (stages: %v)", err, model.functionsCalled())
	}
	if reader.calls == 0 {
		t.Fatalf("the first plan did not run: %v", model.functionsCalled())
	}
	if writer.calls == 0 {
		t.Error("the re-planned change was refused at the first plan's rank")
	}
}
