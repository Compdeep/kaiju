package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Compdeep/kaiju/agent"
	"github.com/Compdeep/kaiju/tools"
)

// A background service, through whole runs, with the real service tool.
//
// Chat 554d9311 started an email sender as a service. It stopped, and on the
// next turn the run asked why: service logs said nothing was written, status
// said "crashed" with no code, and the run went to Holmes. The error line had
// been on disk the whole time. Each turn here is its own run, as each chat
// message is, in one conversation whose commands run in its own folder.
//
//  1. Start a service that writes an error and exits 1, on a port nothing
//     answers. The health check grafted after the start shows the error log.
//  2. Ask about it: logs show the error and status says how it ended.
//  3. Start a service with auto_restart and no port, then 4. restart it: it
//     keeps auto_restart, and neither gets a health check on a guessed port.
func TestAServiceThroughWholeRuns(t *testing.T) {
	ws := t.TempDir()
	port := freePort(t)

	model := &scriptedModel{plans: [][]map[string]any{
		{svcStep("start", map[string]any{"name": "sender", "command": "echo 'Submission not confirmed' >&2; exit 1", "port": port})},
		{svcStep("logs", map[string]any{"name": "sender", "stream": "err"}), svcStep("status", map[string]any{"name": "sender"})},
		{svcStep("start", map[string]any{"name": "web", "command": "sleep 300", "auto_restart": true})},
		{svcStep("restart", map[string]any{"name": "web"})},
	}}
	srv := httptest.NewServer(http.HandlerFunc(model.handle))
	t.Cleanup(srv.Close)

	a, err := agent.New(agent.Config{
		ModelConfig:    agent.ModelConfig{LLMEndpoint: srv.URL, LLMAPIKey: "k", LLMModel: "stub", MaxTokens: 2048, RateLimit: 1000},
		PathConfig:     agent.PathConfig{Workspace: ws, DataDir: ws, MetadataDir: ws},
		IdentityConfig: agent.IdentityConfig{NodeID: "this-node"},
		DAGConfig:      agent.DAGConfig{DAGEnabled: true, MaxNodes: 20, MaxPerSkill: 10, MaxLLMCalls: 20},
		RoutingConfig:  agent.RoutingConfig{ClassifierEnabled: true},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(a.Stop)
	// service start changes something: the run has to be cleared for it and
	// the trigger has to ask for it, as compute_write_endtoend_test does.
	a.SetClearance(200)
	if _, err := tools.Register(a.Registry(), tools.Deps{Workspace: ws}); err != nil {
		t.Fatalf("register tools: %v", err)
	}
	svc, _ := a.Registry().Get("service")
	t.Cleanup(func() {
		_, _ = svc.Execute(context.Background(), map[string]any{"action": "stop", "name": "web"})
		// The service tool writes how a process ended once it is collected; let
		// that finish before the workspace is removed.
		for i := 0; i < 100; i++ {
			data, _ := os.ReadFile(filepath.Join(ws, ".services.json"))
			if strings.Count(string(data), `"exit"`) >= 2 {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	})

	turn := func(n int, query string) string {
		t.Helper()
		model.next(n)
		rank := 100
		if _, err := a.RunDAGSync(context.Background(), agent.Trigger{
			Type: "chat_query", SessionID: "554d9311-test", MaxIntent: &rank,
			Data: json.RawMessage(fmt.Sprintf(`{"query":%q}`, query)),
		}); err != nil {
			t.Fatalf("turn %d: %v", n+1, err)
		}
		return model.seen(n)
	}

	// 1. The start, and the health check grafted after it.
	seen := turn(0, "run the sender in the background")
	if !strings.Contains(seen, "SERVICE ERROR LOG") {
		t.Fatalf("turn 1: the health check never ran, so the rest says nothing about it")
	}
	if !strings.Contains(seen, "Submission not confirmed") {
		t.Error("turn 1: the health check printed no error log. It runs in the " +
			"conversation's folder, and a relative .services/ path is not there (S4)")
	}

	// 2. The next message, a new run.
	seen = turn(1, "why did it crash?")
	if !strings.Contains(seen, "Submission not confirmed") {
		t.Error("turn 2: service logs did not show the error the service wrote. " +
			"The run start moved the log out of the way (S1)")
	}
	if !strings.Contains(seen, "exit status 1") {
		t.Error("turn 2: status does not say how the service ended (S2)")
	}
	if !strings.Contains(seen, "sender is crashed") {
		t.Error("turn 2: status does not call a service that exited 1 crashed (S3)")
	}

	// 3 and 4. A restart keeps auto_restart.
	for n, query := range []string{"start the web server and keep it up", "restart it"} {
		if strings.Contains(turn(n+2, query), "verify_web_health") {
			t.Errorf("turn %d: a health check was added for a service started "+
				"without a port, on a guessed one (S6)", n+3)
		}
	}
	data, err := os.ReadFile(filepath.Join(ws, ".services.json"))
	if err != nil {
		t.Fatalf("read the registry: %v", err)
	}
	var recs []struct {
		Name        string `json:"name"`
		AutoRestart bool   `json:"auto_restart"`
	}
	_ = json.Unmarshal(data, &recs)
	for _, r := range recs {
		if r.Name == "web" && !r.AutoRestart {
			t.Error("turns 3-4: the restarted service lost auto_restart (S5)")
		}
	}
}

func svcStep(action string, params map[string]any) map[string]any {
	params["action"] = action
	return map[string]any{"tool": "service", "tag": action + "_" + params["name"].(string),
		"params": params, "depends_on": []int{}}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// scriptedModel answers each stage by the function it asks for: the planner
// gets the current turn's plan, the reflector concludes, everything else gets
// an empty call. Every request body is kept per turn, so a test can see what a
// stage was shown, tool results included.
type scriptedModel struct {
	mu     sync.Mutex
	plans  [][]map[string]any
	turn   int
	bodies map[int][]string
}

func (m *scriptedModel) next(n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.turn = n
}

func (m *scriptedModel) seen(n int) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return strings.Join(m.bodies[n], "\n")
}

func (m *scriptedModel) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req struct {
		Stream bool `json:"stream"`
		Tools  []struct {
			Function struct{ Name string } `json:"function"`
		} `json:"tools"`
		ResponseFormat struct {
			JSONSchema struct{ Name string } `json:"json_schema"`
		} `json:"response_format"`
	}
	_ = json.Unmarshal(body, &req)

	m.mu.Lock()
	if m.bodies == nil {
		m.bodies = map[int][]string{}
	}
	m.bodies[m.turn] = append(m.bodies[m.turn], string(body))
	turn := m.turn
	m.mu.Unlock()

	fn, schema := "", false
	if len(req.Tools) > 0 {
		fn = req.Tools[0].Function.Name
	} else if n := req.ResponseFormat.JSONSchema.Name; n != "" {
		fn, schema = n, true
	}

	if req.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"stub answer\"}}]}\n\ndata: [DONE]\n\n")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if fn == "" {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"stub answer"},"finish_reason":"stop"}]}`)
		return
	}

	var args any = map[string]any{}
	switch fn {
	case "route":
		args = map[string]any{"mode": "agent"}
	case "submit_preflight":
		args = map[string]any{"mode": "agent", "intent": "observe", "skills": []string{}}
	case "plan":
		args = map[string]any{"steps": m.plans[turn]}
	case "reflector_decision":
		args = map[string]any{"decision": "conclude", "outcome": "done"}
	}
	b, _ := json.Marshal(args)
	q, _ := json.Marshal(string(b))
	if schema {
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%s},"finish_reason":"stop"}]}`, q)
		return
	}
	name, _ := json.Marshal(fn)
	fmt.Fprintf(w, `{"choices":[{"message":{"tool_calls":[{"id":"c1","type":"function","function":{"name":%s,"arguments":%s}}]},"finish_reason":"tool_calls"}]}`, name, q)
}
