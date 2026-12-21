package agent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Compdeep/kaiju/agent/toolapi"
)

// A run that cannot repair still ends when Holmes concludes.
//
// On a run below compute's rank, dispatchMicroplannerWithRCA declines the
// repair and returns no node. The scheduler counted a microplanner in flight
// whenever the dispatch did not error, so it waited for a completion from a
// node that was never made: no reflection, no answer, and no timeout to end
// the wait. A chat on an observe run that planned debug hung there.
func TestARunThatCannotRepairEndsWhenHolmesConcludes(t *testing.T) {
	model := newStubModel(t, map[string]stubReply{
		"submit_preflight": {Args: map[string]any{
			"mode": "agent", "intent": "observe", "skills": []string{},
		}},
		"plan": plan(step("debug", "investigate", map[string]any{
			"problem": "the sender stopped and its log is empty",
		})),
		"submit_investigation": {Args: map[string]any{
			"reasoning":  "the error is replaced before it is printed",
			"hypothesis": "the script hides the SMTP error",
			"conclude":   true,
			"rca": map[string]any{
				"root_cause": "the script hides the SMTP error",
				"evidence":   []string{"ces_sender.py:307"},
				"confidence": "medium",
			},
		}},
		"reflector_decision": {Args: map[string]any{
			"decision": "conclude", "outcome": "the script hides the SMTP error",
		}},
	})
	a := agentOnStub(t, model, &mockTool{name: computeToolName, impact: toolapi.ImpactAffect})
	if err := a.registry.Register(NewDebugTool(a)); err != nil {
		t.Fatalf("register debug: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := a.RunDAGSync(ctx, Trigger{
			Type: "chat_query", Data: json.RawMessage(`{"query":"why did it crash?"}`),
		})
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the run failed: %v (stages called: %v)", err, model.functionsCalled())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("the run did not end after Holmes concluded. Stages called: %v",
			model.functionsCalled())
	}
	if model.callsTo("submit_investigation") == 0 {
		t.Fatalf("Holmes never ran, so this test reached nothing. Stages called: %v",
			model.functionsCalled())
	}
}
