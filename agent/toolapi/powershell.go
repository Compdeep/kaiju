package toolapi

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
)

/*
 * FixedPowerShell is Command for Windows PowerShell running a fixed script:
 * one the tool wrote, with nothing of the model's in its text (a value from
 * the model goes in as an environment variable or a checked number). It is
 * started by its full path in System32, so a powershell.exe earlier in PATH
 * is never run, and always in one form: the path, then -NoProfile
 * -NonInteractive, so whoever watches the machine's program starts can tell a
 * tool's fixed script from a command the model wrote (the bash tool starts
 * "powershell -NoProfile -Command").
 * desc: Rights as Command: ctx's level, or ForFixedRead(ctx) for a read made
 *       as the program itself. The script goes after -Command.
 */
func FixedPowerShell(ctx context.Context, script string) *exec.Cmd {
	return Command(ctx, powerShellPath(), "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-Command", script)
}

// powerShellPath is Windows PowerShell in System32 (SystemRoot, C:\Windows
// when it is not set).
func powerShellPath() string {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	return filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
}
