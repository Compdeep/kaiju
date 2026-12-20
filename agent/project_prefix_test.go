package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Compdeep/kaiju/agent/toolapi"
)

// The run's folders (workspace-plan.md): one meaning for a relative path, for
// every tool, every coder and every command.
func TestFolders_WhereARunWorks(t *testing.T) {
	web := webAgent()
	if got := web.folders(&Graph{SessionID: "s-1"}).Work; got != "/ws/project/s-1" {
		t.Errorf("server, with a conversation: %q, want its own folder", got)
	}
	for _, g := range []*Graph{nil, {SessionID: "../x"}} {
		if got := web.folders(g).Work; got != "/ws" {
			t.Errorf("server, no usable conversation (%+v): %q, want the workspace", g, got)
		}
	}
	if got := cliAgent().folders(&Graph{SessionID: "s-1"}).Work; got != "/home/me/proj" {
		t.Errorf("command line: %q, want the folder kaiju was started in", got)
	}
	if got := (&Agent{}).folders(&Graph{SessionID: "s-1"}).Work; got != "" {
		t.Errorf("no workspace (an embedding application): %q, want none", got)
	}
}

// A path the planner read from the tree, an upload path as the web client sends
// it, and a path written before working directories each name one file, the
// same one for compute as for every other tool. compute used to prefix all of
// them a second time: project/api/server.js became
// project/<session>/project/api/server.js (chat 554d9311, 2026-12-20).
func TestWorkPath_OneMeaningForARelativePath(t *testing.T) {
	a, g := webAgent(), &Graph{SessionID: "s-1"}
	for in, want := range map[string]string{
		"api/server.js":           "/ws/project/s-1/api/server.js",
		"uploads/s-1/logo.png":    "/ws/uploads/s-1/logo.png",
		"canvas/chart.html":       "/ws/canvas/chart.html",
		"project/s-1/app/main.go": "/ws/project/s-1/app/main.go",
		"/srv/app/main.go":        "/srv/app/main.go",
	} {
		if got := a.workPath(g, in); got != want {
			t.Errorf("workPath(%q) = %q, want %q", in, got, want)
		}
		ctx := toolapi.WithFolders(context.Background(), a.folders(g))
		if got := toolapi.At(ctx, in, ""); got != want {
			t.Errorf("toolapi.At(%q) = %q, want %q: a tool and compute disagree", in, got, want)
		}
	}
}

// A session id is not a path, so anything that could act like one keeps the
// workspace rather than being spliced into a path.
func TestThreadDir_RejectsAnythingThatIsNotAPlainName(t *testing.T) {
	for _, bad := range []string{"", "   ", "../escape", "a/b", "with space", "semi;colon", ".."} {
		if got := threadDir(bad); got != "" {
			t.Fatalf("threadDir(%q) = %q, want empty", bad, got)
		}
	}
	for _, ok := range []string{"089ce07b-c601-4a1b-8d23-f7d125f47ba5", "s_1", "ABC123"} {
		if got := threadDir(ok); got != ok {
			t.Fatalf("threadDir(%q) = %q, want it unchanged", ok, got)
		}
	}
}

func webAgent() *Agent {
	return &Agent{cfg: Config{PathConfig: PathConfig{Workspace: "/ws"}}}
}

// Every stage that writes paths is told the same folders the tools use, and
// this conversation's uploads by full path, read from their folder: the
// "[attached files]" lines are on the upload turn only.
func TestEnvironmentBlockNamesTheFoldersAndUploads(t *testing.T) {
	ws := t.TempDir()
	up := filepath.Join(ws, "uploads", "s-1")
	if err := os.MkdirAll(up, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"logo.png", "logo.png.meta.json", "logo.png.summary.md"} {
		if err := os.WriteFile(filepath.Join(up, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	a := &Agent{cfg: Config{PathConfig: PathConfig{Workspace: ws}}}
	block := a.environmentBlock(&Graph{SessionID: "s-1"})
	for _, want := range []string{filepath.Join(ws, "project", "s-1"), up + ": logo.png\n", "sessions"} {
		if !strings.Contains(block, want) {
			t.Errorf("block does not say %q:\n%s", want, block)
		}
	}
	if strings.Contains(block, ".meta.json") {
		t.Errorf("the upload handler's own files are listed:\n%s", block)
	}
	if (&Agent{}).environmentBlock(&Graph{SessionID: "s-1"}) != "" {
		t.Error("an application with no workspace is given a block")
	}
}
