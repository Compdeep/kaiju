package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Compdeep/kaiju/agent/toolapi"
)

// shellStub describes itself by the shell it is built with, as bash does.
type shellStub struct{ shell string }

func (s *shellStub) Name() string        { return "bash" }
func (s *shellStub) Description() string { return "Commands run through " + s.shell + "." }
func (s *shellStub) Parameters() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (s *shellStub) Impact(map[string]any) int                               { return 0 }
func (s *shellStub) Execute(context.Context, map[string]any) (string, error) { return "", nil }
func (s *shellStub) ForPlatform(p string) toolapi.Tool {
	if p == "windows" {
		return &shellStub{shell: "POWERSHELL"}
	}
	return s
}

func platformRegistry() *toolapi.Registry {
	reg := toolapi.NewRegistry()
	if err := reg.Register(&shellStub{shell: "SH"}); err != nil {
		panic(err)
	}
	reg.Register(&countingTool{name: "file_read"})
	return reg
}

// A plan for a Windows target is written on this machine, so the planner must
// be shown the shell the step will run through there, not this machine's.
func TestToolIndexDescribesTheTargetsPlatform(t *testing.T) {
	reg := platformRegistry()
	names := []string{"bash", "file_read"}

	here := compileToolIndex(reg, names, nil)
	if !strings.Contains(here, "through SH") {
		t.Fatalf("with no platform the tool is described as built here:\n%s", here)
	}
	if got := compileToolIndexFor(reg, names, nil, ""); got != here {
		t.Fatalf("an empty platform changed the index:\n%s\nwant:\n%s", got, here)
	}
	win := compileToolIndexFor(reg, names, nil, "windows")
	if !strings.Contains(win, "through POWERSHELL") || strings.Contains(win, "through SH") {
		t.Fatalf("a Windows target is not described with its shell:\n%s", win)
	}
	if a, b := toolIndexEntry(reg, "file_read", nil), toolIndexEntryFor(reg, "file_read", nil, "windows"); a != b {
		t.Fatalf("a tool with nothing per platform changed:\n%s\nwant:\n%s", b, a)
	}
}

// The platform comes from the application, and only for another target.
func TestTargetPlatformAsksOnlyForAnotherTarget(t *testing.T) {
	asked := 0
	a := &Agent{platformOf: func(string) string { asked++; return "windows" }}
	a.cfg.NodeID = "self"
	if p := a.targetPlatform("self"); p != "" {
		t.Errorf("this node's own target gave %q, want \"\"", p)
	}
	if p := a.targetPlatform(""); p != "" {
		t.Errorf("no target gave %q, want \"\"", p)
	}
	if p := a.targetPlatform("other"); p != "windows" {
		t.Errorf("another target gave %q, want windows", p)
	}
	if asked != 1 {
		t.Errorf("asked %d times, want 1", asked)
	}
	if p := (&Agent{}).targetPlatform("other"); p != "" {
		t.Errorf("no TargetPlatform gave %q, want \"\"", p)
	}
	panicky := &Agent{platformOf: func(string) string { panic("x") }}
	if p := panicky.targetPlatform("other"); p != "" {
		t.Errorf("a panicking lookup gave %q, want \"\"", p)
	}
}
