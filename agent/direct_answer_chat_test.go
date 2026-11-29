package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/Compdeep/kaiju/agent/llm"
	"github.com/Compdeep/kaiju/agent/prompt"
)

// A turn the planner answers without running anything. Its line is a draft
// for the stage that writes the reply; it used to be streamed as well, so the
// screen showed the draft and the reply run together and then dropped the
// draft when the run ended.

const plannerDraft = "PLANNER-DRAFT-LINE"

func directAnswerModel(t *testing.T) *stubModel {
	t.Helper()
	model := newStubModel(t, map[string]stubReply{
		"submit_preflight": {Args: map[string]any{"mode": "agent", "intent": "observe", "skills": []string{}}},
		"plan":             {Args: map[string]any{"steps": []any{}, "answer": plannerDraft}},
		"":                 {Content: "the reply, written in full"},
	})
	return model
}

// runCollecting runs one turn and returns its result and every event it sent.
func runCollecting(t *testing.T, a *Agent) (*SyncResult, []DAGEvent) {
	t.Helper()
	ch, _, unsub := a.SubscribeDAG()
	var (
		mu     sync.Mutex
		events []DAGEvent
		stop   = make(chan struct{})
		done   = make(chan struct{})
	)
	// The channel is never closed, so the reader stops on its own signal and
	// then takes what is still buffered.
	go func() {
		defer close(done)
		for {
			select {
			case ev := <-ch:
				mu.Lock()
				events = append(events, ev)
				mu.Unlock()
			case <-stop:
				for {
					select {
					case ev := <-ch:
						mu.Lock()
						events = append(events, ev)
						mu.Unlock()
					default:
						return
					}
				}
			}
		}
	}()
	res, err := a.RunDAGSync(context.Background(), Trigger{
		Type: "chat_query", SessionID: "s1",
		Data: json.RawMessage(`{"query":"write me a short problem statement"}`),
	})
	a.flushStreams("s1")
	close(stop)
	<-done
	unsub()
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	return res, events
}

func streamedText(events []DAGEvent) string {
	var b strings.Builder
	for _, ev := range events {
		if ev.Type == "outcome" {
			b.WriteString(ev.Text)
		}
	}
	return b.String()
}

func TestPlannerDraftIsNotStreamed(t *testing.T) {
	for _, asChat := range []bool{false, true} {
		a := agentOnStub(t, directAnswerModel(t))
		a.cfg.DirectAnswerAsChat = asChat
		_, events := runCollecting(t, a)
		if strings.Contains(streamedText(events), plannerDraft) {
			t.Errorf("as chat %v: the planner's draft was streamed to the screen", asChat)
		}
	}
}

// With the setting on, the reply is written by the chat lane from the request,
// not re-voiced from the planner's line.
func TestDirectAnswerIsWrittenAsChatWhenOn(t *testing.T) {
	model := directAnswerModel(t)
	a := agentOnStub(t, model)
	a.cfg.DirectAnswerAsChat = true
	res, events := runCollecting(t, a)

	if res.Outcome != "the reply, written in full" {
		t.Errorf("outcome = %q", res.Outcome)
	}
	if model.sawUserContaining("What the planner concluded") {
		t.Error("the aggregator re-voiced the planner's line; the chat lane should have written the reply")
	}
	if !model.sawUserContaining("write me a short problem statement") {
		t.Error("the writer was not given the request")
	}
	var row *NodeInfo
	for _, ev := range events {
		if ev.Type == "node" && ev.Node != nil && ev.Node.ID == "aggregator" {
			row = ev.Node
		}
	}
	if row == nil || row.State != "resolved" {
		t.Errorf("the trace has no finished row for writing the reply: %+v", row)
	}
}

// Off — the default, and what an embedding application gets — the aggregator
// re-voices the planner's line exactly as before.
func TestDirectAnswerIsReVoicedWhenOff(t *testing.T) {
	model := directAnswerModel(t)
	a := agentOnStub(t, model)
	res, _ := runCollecting(t, a)
	if !model.sawUserContaining("What the planner concluded") || !model.sawUserContaining(plannerDraft) {
		t.Error("with the setting off, the aggregator no longer re-voices the planner's line")
	}
	if res.Outcome == "" {
		t.Error("no outcome")
	}
}

// The person's message is the last turn the writer sees, once.
func TestWithCurrentTurn(t *testing.T) {
	q := "the question"
	if got := withCurrentTurn(nil, q); len(got) != 1 || got[0].Content != q {
		t.Errorf("empty history: %+v", got)
	}
	stored := []llm.Message{{Role: "user", Content: q}}
	if got := withCurrentTurn(stored, q); len(got) != 1 {
		t.Errorf("a message already last was added again: %+v", got)
	}
	recalled := []llm.Message{{Role: "user", Content: "earlier"}, {Role: "system", Content: "recalled"}}
	if got := withCurrentTurn(recalled, q); len(got) != 3 || got[2].Content != q {
		t.Errorf("the message was not appended after recalled memory: %+v", got)
	}
	if len(recalled) != 2 {
		t.Error("the caller's history was changed")
	}
}

// The writer is told the soul, not the CHAT section. That section is for a
// turn with no tools and is about holding back; a model that follows its
// prompt closely wrote one line for a request for copy.
func TestDirectAnswerWriterGetsTheSoulNotTheChatSection(t *testing.T) {
	model := directAnswerModel(t)
	a := agentOnStub(t, model)
	a.cfg.DirectAnswerAsChat = true
	runCollecting(t, a)

	model.mu.Lock()
	defer model.mu.Unlock()
	var writer *stubCall
	for i := range model.calls {
		if model.calls[i].Function == "" && strings.Contains(model.calls[i].User, "write me a short problem statement") {
			writer = &model.calls[i]
		}
	}
	if writer == nil {
		t.Fatal("the writer was not called")
	}
	if chatFirst := strings.SplitN(strings.TrimSpace(prompt.Chat), "\n", 2)[0]; strings.Contains(writer.System, chatFirst) {
		t.Error("the writer was given the CHAT section")
	}
	if soul := strings.TrimSpace(a.soulPrompt); soul == "" || !strings.Contains(writer.System, soul) {
		t.Error("the writer was not given the soul")
	}
}
