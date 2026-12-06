package toolapi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A fixed script's PowerShell always starts in one form: System32's
// powershell.exe by its full path, then -NoProfile -NonInteractive. On
// Windows a fixed read runs as the program itself (ForFixedRead is ForEngine
// there), so these are the arguments Windows sees; ForEngine here keeps
// Linux's sandbox wrapper out of the way.
func TestFixedPowerShellForm(t *testing.T) {
	cmd := FixedPowerShell(ForEngine(context.Background()), "Get-Date")
	if !strings.HasSuffix(strings.ReplaceAll(cmd.Args[0], "/", `\`), `\System32\WindowsPowerShell\v1.0\powershell.exe`) {
		t.Fatalf("program = %q, want System32's powershell.exe by its full path", cmd.Args[0])
	}
	want := []string{"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", "Get-Date"}
	if got := cmd.Args[1:]; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("arguments = %q, want %q", got, want)
	}
}

// Every tool's fixed PowerShell script goes through FixedPowerShell. Only the
// bash tool (the model's command) and the clipboard (its text on standard
// input, run at the step's level) start "powershell" by name.
func TestOnlyFixedPowerShellStartsAScript(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "tools", "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("tools not found: %v", err)
	}
	allowed := map[string]bool{
		`cmd = toolapi.Command(ctx, "powershell", "-NoProfile", "-Command", command)`:                       true,
		`cmd = toolapi.Command(ctx, "powershell", "-NoProfile", "-Command", "Get-Clipboard")`:               true,
		`cmd = toolapi.Command(ctx, "powershell", "-NoProfile", "-Command", "Set-Clipboard -Value $input")`: true,
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			l := strings.TrimSpace(line)
			if strings.Contains(l, `"powershell"`) && strings.Contains(l, "Command(") && !allowed[l] {
				t.Errorf("%s:%d starts PowerShell by name: use FixedPowerShell for a fixed script\n\t%s", f, i+1, l)
			}
		}
	}
}
