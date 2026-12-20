package agent

import (
	"strings"
	"testing"
)

// Where deep mode works, and what it shows the coder about where it is.
//
// The architect was told to choose a root under project/<name>/ and that every
// path MUST use it, so deep mode put work inside kaiju's own state directory even
// when the request named a real repository. Shallow never did: workspace.Resolve
// returns an absolute path unchanged, which is how every edit_file on a real
// project has been working.

func cliAgent() *Agent {
	return &Agent{cfg: Config{PathConfig: PathConfig{Workspace: "/home/me/proj", CLIMode: true}}}
}

// The tree the coders are shown comes from the project, not from kaiju's state
// directory. Scanning the workspace handed every deep coder SOUL.md, cookies.txt,
// de421.bsp and several dozen session UUIDs under the heading "Project Structure".
func TestProjectScanRoot_ComesFromTheWork(t *testing.T) {
	a := webAgent()

	cases := []struct {
		name  string
		root  string
		graph *Graph
		tasks []computeWorkItem
		want  string
	}{
		{
			name: "the architect's own absolute root",
			root: "/srv/app/docs",
			want: "/srv/app/docs",
		},
		{
			name:  "a root already on the graph",
			graph: &Graph{ProjectRoot: "/srv/app"},
			want:  "/srv/app",
		},
		{
			name:  "one task file gives its own directory",
			tasks: []computeWorkItem{{TaskFiles: flexStringArray{"/srv/app/docs/src/backdrop.py"}}},
			want:  "/srv/app/docs/src",
		},
		{
			name: "two task files give what holds both",
			tasks: []computeWorkItem{
				{TaskFiles: flexStringArray{"/srv/app/docs/src/backdrop.py"}},
				{TaskFiles: flexStringArray{"/srv/app/platform/web/index.html"}},
			},
			want: "/srv/app",
		},
		{
			name:  "nothing absolute falls back to the workspace",
			tasks: []computeWorkItem{{TaskFiles: flexStringArray{"project/app/main.go"}}},
			want:  "/ws",
		},
		{
			name: "no tasks at all falls back",
			want: "/ws",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := a.projectScanRoot(c.graph, c.root, c.tasks); got != c.want {
				t.Errorf("scan root = %q, want %q", got, c.want)
			}
		})
	}
}

// Paths sharing nothing above / must not scan the filesystem root.
func TestProjectScanRoot_NothingInCommonDoesNotScanSlash(t *testing.T) {
	a := webAgent()
	got := a.projectScanRoot(nil, "", []computeWorkItem{
		{TaskFiles: flexStringArray{"/home/a/x.go"}},
		{TaskFiles: flexStringArray{"/srv/b/y.go"}},
	})
	if got == "/" {
		t.Fatal("the scan root is /, which would walk the whole filesystem")
	}
	if got != "/ws" {
		t.Errorf("scan root = %q, want the workspace fallback", got)
	}
}

// The architect is told to work where the work is, and only to invent a directory
// when there is nothing to work on.
func TestArchitectIsToldToWorkWhereTheWorkIs(t *testing.T) {
	src := readSource(t, "prompts.go")
	i := strings.Index(src, "## Paths")
	if i < 0 {
		t.Fatal("the Paths section is gone")
	}
	block := src[i : i+1200]

	if !strings.Contains(block, "real absolute path") {
		t.Errorf("the architect is not told to use real paths:\n%s", block[:500])
	}
	if !strings.Contains(block, "nothing to work on yet") {
		t.Error("the project/<name>/ case is not stated as the exception it is")
	}
	if strings.Contains(block, "All files, setup commands, task_files, execute commands, service workdirs, and validators MUST use this root") {
		t.Error("the old instruction mandating project/<name>/ for everything is still there")
	}
}
