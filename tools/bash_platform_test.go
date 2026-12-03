package tools

import (
	"strings"
	"testing"
)

// bash is one tool on every platform; what it tells a planner follows the
// shell of the platform the step runs on.
func TestBashForPlatformDescribesThatShell(t *testing.T) {
	sh := NewBash("sh")
	win := sh.ForPlatform("windows")
	if !strings.Contains(win.Description(), "POWERSHELL") || !strings.Contains(string(win.Parameters()), "PowerShell (NOT bash)") {
		t.Fatalf("windows: %s\n%s", win.Description(), win.Parameters())
	}
	if strings.Contains(sh.Description(), "POWERSHELL") {
		t.Fatal("the copy changed the original")
	}
	ps := NewBash("powershell")
	lin := ps.ForPlatform("linux")
	if !strings.Contains(lin.Description(), "POSIX SHELL") {
		t.Fatalf("linux: %s", lin.Description())
	}
	if sh.ForPlatform("linux") != sh || sh.ForPlatform("") != sh || sh.ForPlatform("plan9") != sh {
		t.Fatal("the same or an unknown platform should give the tool itself")
	}
	if c := NewBash("cmd"); c.ForPlatform("linux") != c {
		t.Fatal("a shell chosen by hand should be kept")
	}
}
