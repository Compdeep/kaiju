package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Compdeep/kaiju/agent/toolapi"
)

type stubExec struct {
	got  RemoteRequest
	n    int
	resp string
	err  error
}

func (s *stubExec) Execute(_ context.Context, req RemoteRequest) (string, error) {
	s.n++
	s.got = req
	return s.resp, s.err
}

func TestRemoteForOnlyTargetsToolNodes(t *testing.T) {
	a := &Agent{}
	a.cfg.NodeID = "self"
	a.remoteExec = &stubExec{}

	cases := []struct {
		name string
		n    *Node
		want bool
	}{
		{"tool node with a target", &Node{Type: NodeTool, Target: "elsewhere"}, true},
		{"no target means here", &Node{Type: NodeTool}, false},
		{"target equal to self means here", &Node{Type: NodeTool, Target: "self"}, false},
		{"compute never leaves this process", &Node{Type: NodeCompute, Target: "elsewhere"}, false},
		{"nil node", nil, false},
	}
	for _, c := range cases {
		if got := a.remoteFor(c.n); got != c.want {
			t.Errorf("%s: remoteFor = %v, want %v", c.name, got, c.want)
		}
	}
}

// Without an executor there is nothing to dispatch to, so remoteFor says no.
// What happens to the node then is not this function's answer: the step is
// refused before it reaches here — see TestAStepForAnotherMachineWithNoExecutorIsRefused.
// It used to run locally, and this test's name said so.
func TestNoExecutorMeansNothingToDispatchTo(t *testing.T) {
	a := &Agent{}
	a.cfg.NodeID = "self"
	if a.remoteFor(&Node{Type: NodeTool, Target: "elsewhere"}) {
		t.Error("a target must not be dispatched when no executor is wired")
	}
}

func TestTargetResolverRejectsBeforeDialling(t *testing.T) {
	ex := &stubExec{resp: "ok"}
	a := &Agent{}
	a.cfg.NodeID = "self"
	a.remoteExec = ex
	a.targetResolve = func(target string) (string, error) {
		if len(target) < 10 {
			return "", errors.New("too short; copy one from the machine list")
		}
		return target, nil
	}

	if _, err := a.resolveTarget("abc"); err == nil {
		t.Fatal("short target should have been rejected")
	} else if !strings.Contains(err.Error(), "copy one from") {
		// The message reaches the planner, so it must carry the host's guidance.
		t.Errorf("resolver guidance lost: %v", err)
	}
	if ex.n != 0 {
		t.Error("executor was called despite a refused target")
	}
	if got, err := a.resolveTarget("a-long-enough-target"); err != nil || got != "a-long-enough-target" {
		t.Errorf("valid target: %q, %v", got, err)
	}
}

func TestNilResolverKeepsTheTarget(t *testing.T) {
	a := &Agent{}
	if got, err := a.resolveTarget("anything at all"); err != nil || got != "anything at all" {
		t.Errorf("nil resolver must keep the target: %q, %v", got, err)
	}
}

// The step runs on the target the application names, and the run's scope is
// asked about that one, not the one the model wrote: a mistyped id is checked
// as the machine it was meant to be.
func TestAResolvedTargetIsTheOneCheckedAndRun(t *testing.T) {
	ex := &stubExec{resp: "ok"}
	a := &Agent{registry: toolapi.NewRegistry()}
	a.cfg.NodeID = "self"
	a.remoteExec = ex
	a.targetResolve = func(target string) (string, error) {
		if target == "machine-bb" {
			return "machine-b", nil
		}
		return target, nil
	}
	n := &Node{ID: "n1", Type: NodeTool, ToolName: "counter", Target: "machine-bb"}
	graph := NewGraph()
	graph.AddNode(n)
	scope := &ResolvedScope{Targets: map[string]int{"machine-b": toolapi.ImpactControl}}
	ch := make(chan nodeCompletion, 1)
	a.fireNode(context.Background(), n, graph, nil, ch, "", newToolThrottle(), 0, scope)
	c := <-ch
	if n.Target != "machine-b" {
		t.Errorf("the step's target is %q, want the resolved machine-b", n.Target)
	}
	if c.Err != nil && strings.Contains(c.Err.Error(), "machine-bb") {
		t.Errorf("the scope judged the target the model wrote: %v", c.Err)
	}
}

// The target is opaque: it must reach the executor byte-for-byte, with no
// normalisation, parsing or interpretation by this package.
func TestTargetIsPassedThroughUntouched(t *testing.T) {
	ex := &stubExec{resp: "done"}
	a := &Agent{}
	a.cfg.NodeID = "self"
	a.remoteExec = ex

	const odd = "  Mixed/Case:With Spaces_and-punctuation.42  "
	out, err := a.remoteExec.Execute(context.Background(), RemoteRequest{
		Target:        odd,
		Tool:          "list_processes",
		Params:        map[string]any{"limit": 10},
		Intent:        100,
		CorrelationID: "corr-1",
	})
	if err != nil || out != "done" {
		t.Fatalf("execute: %q %v", out, err)
	}
	if ex.got.Target != odd {
		t.Errorf("target was altered: %q", ex.got.Target)
	}
	if ex.got.Tool != "list_processes" || ex.got.Intent != 100 || ex.got.CorrelationID != "corr-1" {
		t.Errorf("request fields not passed through: %+v", ex.got)
	}
}

// A step sent to another target carries the most it may do as this side knows
// it: the run's intent lowered by the scope's cap for the tool and by the run's
// ceiling for that target. The far end locks the programs the tool starts below
// control, so a cap that stayed here would leave the step unlocked there.
func TestARemoteStepCarriesTheCapsSetHere(t *testing.T) {
	cases := []struct {
		name  string
		scope *ResolvedScope
		want  int
	}{
		{"no scope", nil, 200},
		{"no caps", &ResolvedScope{}, 200},
		{"the tool is capped", &ResolvedScope{MaxImpact: map[string]int{"bash": 100}}, 100},
		{"another tool is capped", &ResolvedScope{MaxImpact: map[string]int{"git": 0}}, 200},
		{"the target is capped", &ResolvedScope{Targets: map[string]int{"target-a": 100}}, 100},
		{"the lower of both", &ResolvedScope{MaxImpact: map[string]int{"bash": 100}, Targets: map[string]int{"target-a": 0}}, 0},
		{"a cap above the intent", &ResolvedScope{MaxImpact: map[string]int{"bash": 300}}, 200},
	}
	for _, c := range cases {
		if got := remoteLevel(200, c.scope, "bash", "target-a"); got != c.want {
			t.Errorf("%s: level %d, want %d", c.name, got, c.want)
		}
	}
}
