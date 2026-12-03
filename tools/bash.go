package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Compdeep/kaiju/agent/toolapi"
)

/*
 * destructivePattern matches commands that are likely destructive.
 * desc: Regex pattern for dangerous shell commands like rm -rf, mkfs, kill, shutdown, etc.
 *       It also names the firewall commands, because cutting a host off the
 *       network is a control action and the shell rated it observe — an agent
 *       could do through bash what a firewall tool is gated for. ip6?tables
 *       rather than iptables: the IPv6 command is a separate binary and the
 *       hole is the same one.
 */
var destructivePattern = regexp.MustCompile(`(?i)\b(rm\s+-rf|rm\s+-r|rmdir|del\s+/|rd\s+/s|format\s+|mkfs|dd\s+if=|kill\s+-9|killall|pkill|shutdown|reboot|halt|init\s+[06]|systemctl\s+(stop|disable|mask)|ip6?tables|netsh|chmod\s+-R|chown\s+-R)\b`)

/*
 * writePattern matches commands that write to disk but aren't destructive.
 * desc: Regex pattern for commands that modify files or install packages without being destructive.
 */
var writePattern = regexp.MustCompile(`(?i)(>\s*\S|>>|tee\s|cp\s|mv\s|mkdir|touch|wget\s|curl\s.*-o|apt\s+install|yum\s+install|pip\s+install|npm\s+install|go\s+install)`)

/*
 * Bash executes shell commands with dynamic impact based on command content.
 * desc: Tool that runs arbitrary shell commands via sh, powershell, or cmd with configurable timeout.
 */
type Bash struct {
	shell   string
	timeout time.Duration
	workDir string

	// keepBytes is the most of one command's output that is written beside the
	// working directory. Zero means DefaultMaxOutputBytes; a tool with no
	// working directory writes nothing whatever this says.
	keepBytes int
}

// DefaultMaxOutputBytes is what one command's kept output may reach when a
// deployment has not said. Generous on purpose: the failure it exists to
// prevent is a run that saw the first few kilobytes of a long output and
// concluded from it.
const DefaultMaxOutputBytes = 8 << 20

/*
 * NewBash creates a new Bash tool configured with the given shell.
 * desc: Initializes Bash with shell auto-detection for the current OS if shell is empty or "auto".
 * param: shell - shell interpreter to use ("sh", "powershell", "cmd", or "auto" for OS default)
 * return: configured Bash tool instance
 */
func NewBash(shell string, workDir ...string) *Bash {
	if shell == "" || shell == "auto" {
		if runtime.GOOS == "windows" {
			shell = "powershell"
		} else {
			shell = "sh"
		}
	}
	wd := ""
	if len(workDir) > 0 && workDir[0] != "" {
		wd = workDir[0]
	}
	return &Bash{shell: shell, timeout: 60 * time.Second, workDir: wd}
}

/*
 * Name returns the tool identifier.
 * desc: Returns "bash" as the tool name.
 * return: the string "bash"
 */
func (b *Bash) Name() string { return "bash" }

/*
 * Description returns a human-readable description of the tool.
 * desc: Names the shell this deployment actually runs, and gives it a sentence
 *       of its own vocabulary.
 *
 *       The tool is called "bash" on every platform — the name is an identity a
 *       plan writes, not an executable — and on Windows NewBash runs PowerShell
 *       behind it. A description that says only "execute any command" therefore
 *       tells a planner nothing about which language to write in, and the name
 *       tells it something false: it writes grep and sed, and PowerShell
 *       receives them.
 *
 *       This is the only place that knows. The shell is chosen per deployment,
 *       and a prompt cannot be right about it for every host at once, so the
 *       vocabulary belongs to the tool and travels with it into the tool index.
 * return: description string
 */
func (b *Bash) Description() string {
	return "Execute any command, script, or program available on the system. This is the " +
		"default tool for operating a machine: networking, files, processes, software packages, " +
		"services, disks, logs, and anything else the OS can already do. Reach for it first — " +
		"where a command already answers the question, running it is the whole step, and reading " +
		"what a host is doing (listening sockets, open connections and who holds them, running " +
		"processes, disk and memory) is exactly that. " +
		b.shellSentence() + " " +
		"To kill or signal a process, prefer process_kill: it records which process and why, " +
		"which a bare kill does not."
}

// ForPlatform is bash as built on platform, for a planner writing a step that
// runs there: PowerShell on "windows", sh on "linux". A deployment whose shell
// was chosen by hand (cmd), or an unknown platform, is returned as it is.
func (b *Bash) ForPlatform(platform string) toolapi.Tool {
	shell := ""
	switch platform {
	case "windows":
		shell = "powershell"
	case "linux":
		shell = "sh"
	}
	if shell == "" || shell == b.shell || b.shell == "cmd" {
		return b
	}
	c := *b
	c.shell = shell
	return &c
}

/*
 * shellSentence says which shell runs here and names a few of its verbs.
 * desc: Enough vocabulary to settle the language, not a manual. A planner that
 *       knows it is writing PowerShell writes PowerShell; the examples are there
 *       so it does not have to infer the dialect from the word "shell".
 * return: one sentence, always non-empty.
 */
func (b *Bash) shellSentence() string {
	switch b.shell {
	case "powershell":
		return "Commands run through POWERSHELL on this host, so write PowerShell, not bash: " +
			"Get-Content, Select-String, Where-Object, Measure-Object, Get-ChildItem, Invoke-WebRequest. " +
			"POSIX tools (grep, sed, awk, ls, cat) are not present."
	case "cmd":
		return "Commands run through the WINDOWS COMMAND PROMPT (cmd.exe) on this host, so write cmd " +
			"syntax: dir, type, findstr, for /f. POSIX tools (grep, sed, awk, ls, cat) are not present."
	default:
		return "Commands run through a POSIX SHELL (sh) on this host: grep, sed, awk, jq, " +
			"ls, cat, curl and a python3 one-liner are all available."
	}
}

/*
 * OutputSchema returns the JSON schema for the tool's output.
 * desc: Defines the output structure containing stdout and stderr from the command.
 * return: JSON schema as raw bytes
 */
// OutputSchema declares the envelope and the payload bashData carries.
//
// It declared one field, "output", which this tool has never returned: the payload
// is exit_code, stdout, stderr and command. A planner reading the declaration named
// a field that was not there, and a run wiring it into a later step got nothing.
//
// Derived from bashData rather than written out beside it, so the two cannot come
// to disagree again.
// Excerpts declares that stdout is cut at each end while output_path names
// everything the command printed. A step wired to stdout when the output did
// not fit is refused, for the same reason web_fetch refuses content.
func (b *Bash) Excerpts() []toolapi.Excerpt {
	return []toolapi.Excerpt{{
		Field: "stdout",
		Whole: "output_path",
		Size:  "output_bytes",
		Use:   "reference output_path instead and read that file in this step: stdout is cut at each end, and the file is everything the command printed",
	}}
}

// bashOutputNote is the rule about using bash's fields, shown to the planner
// after their names.
const bashOutputNote = "stdout is text, not a list, and is cut at each end when long: have the command print only the value a later step needs, and read output_path when the whole output matters."

func (b *Bash) OutputSchema() json.RawMessage {
	return toolapi.EnvelopeSchema(toolapi.PayloadSchemaOfWithNote(bashData{}, bashOutputNote))
}

// Destination is the host this command reaches, so two commands that reach the
// same one are spaced rather than sent together.
//
// Ten steps that do not depend on each other should run at once, and they
// should not when they all arrive at one service. web_fetch has said where its
// calls go since the throttle was keyed on a destination; a URL inside a shell
// string said nothing, so every bash step shared one key and ten curls to one
// host left in the same second. Measured on a live run: eight of ten came back
// as the host's HTML error page rather than its plain-text reply, which is the
// form the model could not read as a failure — so the fan-out destroyed the
// error messages that would have corrected it.
//
// The first URL in the command decides, because a command that fetches twice is
// already spaced by the first. A command with no URL yields "", which is what an
// unaddressed tool has always returned and is never delayed: ten greps over a
// local file stay parallel.
//
// Parsing stays here. The engine compares two opaque strings and does not learn
// that either is a host.
func (b *Bash) Destination(params map[string]any) string {
	cmd, _ := params["command"].(string)
	raw := commandURL.FindString(cmd)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// commandURL finds the first http(s) URL in a command, stopping at whatever
// shell syntax ends it — a quote, whitespace, a pipe, a redirect or a separator.
// Case-insensitive on the scheme: a host is no less itself in capitals, and
// missing one there would send those requests together.
var commandURL = regexp.MustCompile(`(?i)https?://[^\s"'` + "`" + `|<>&;)]+`)

// Throttle is the gap between two commands reaching ONE host. The same 1.2
// seconds web_fetch declares, for the same reason and against the same service.
func (b *Bash) Throttle() time.Duration { return 1200 * time.Millisecond }

/*
 * Parameters returns the JSON schema for the tool's input parameters.
 * desc: Defines the command string and optional timeout_sec parameters.
 * return: JSON schema as raw bytes
 */
func (b *Bash) Parameters() json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{
		"type": "object",
		"properties": {
			"command": {
				"type": "string",
				"description": "The command to execute, written for %s."
			},
			"timeout_sec": {
				"type": "integer",
				"description": "Seconds of SILENCE before the command is killed — not how long it may run. A download or a build that keeps printing is never killed for taking a while; one that says nothing for this long is treated as stuck. Default 60. Set 0 to allow any amount of silence."
			}
		},
		"required": ["command"],
		"additionalProperties": false
	}`, b.shellName()))
}

/*
 * shellName is what to call this deployment's shell in one or two words.
 * desc: For the parameter description, where a sentence would not fit. The
 *       schema is what a planner reads when it writes the parameter, so it is
 *       the closest place to the mistake.
 * return: the shell's name.
 */
func (b *Bash) shellName() string {
	switch b.shell {
	case "powershell":
		return "PowerShell (NOT bash)"
	case "cmd":
		return "the Windows command prompt, cmd.exe (NOT bash)"
	default:
		return "a POSIX shell (sh)"
	}
}

/*
 * Impact analyzes the command string to determine its safety level.
 * desc: Classifies the command into one of three impact tiers (0/1/2) via
 *       regex pattern matching. The registry maps these tiers to ranks.
 * param: params - tool parameters containing the "command" string to analyze
 * return: impact tier 0, 1, or 2
 */
func (b *Bash) Impact(params map[string]any) int {
	cmd, _ := params["command"].(string)
	if cmd == "" {
		cmd, _ = params["cmd"].(string)
	}
	if cmd == "" {
		cmd, _ = params["script"].(string)
	}
	// No command means this is not a call being gated — it is the abstract
	// question, "what tier is this tool", asked when deciding whether to offer
	// it at all. A shell's honest answer to that is its worst case. Answering
	// with the cheapest one ships an unrestricted shell enabled by default,
	// because a command that is not there matches no destructive pattern.
	if cmd == "" {
		return toolapi.ImpactControl
	}
	if destructivePattern.MatchString(cmd) {
		// Destructive commands targeting only workspace paths are safe —
		// the workspace is the agent's sandbox. Downgrade to ImpactAffect.
		if b.workDir != "" && b.isWorkspaceOnly(cmd) {
			return toolapi.ImpactAffect
		}
		return toolapi.ImpactControl
	}
	if writePattern.MatchString(cmd) {
		return toolapi.ImpactAffect
	}
	return toolapi.ImpactObserve
}

// isWorkspaceOnly checks if all paths in a destructive command are relative
// (resolved against workDir) or absolute paths inside workDir.
func (b *Bash) isWorkspaceOnly(cmd string) bool {
	// Extract path arguments after rm -rf / rm -r
	parts := strings.Fields(cmd)
	inRm := false
	for _, p := range parts {
		if p == "rm" || p == "rmdir" {
			inRm = true
			continue
		}
		if inRm && strings.HasPrefix(p, "-") {
			continue // flags like -rf
		}
		if inRm {
			// Check each path argument
			if strings.HasPrefix(p, "/") {
				// Absolute path — must be inside workspace
				if !strings.HasPrefix(p, b.workDir) {
					return false
				}
			}
			// Relative paths resolve against workDir — always safe
			// But reject obvious escapes
			if strings.Contains(p, "..") {
				return false
			}
		}
		if p == "&&" || p == ";" || p == "||" {
			inRm = false // new command segment
		}
	}
	return true
}

/*
 * Execute runs the shell command and returns combined stdout/stderr output.
 * desc: Executes the command using the configured shell with timeout, truncating output to 8KB.
 * param: ctx - context for cancellation
 * param: params - must contain "command" (or "cmd" alias); optionally "timeout_sec"
 * return: combined stdout/stderr output (truncated to 8KB), or error on timeout/failure
 */
func (b *Bash) ExecuteTyped(ctx context.Context, params map[string]any) (toolapi.ToolMessage, error) {
	command, _ := params["command"].(string)
	// Accept common aliases — LLMs frequently hallucinate param names
	if command == "" {
		command, _ = params["cmd"].(string)
	}
	if command == "" {
		command, _ = params["script"].(string)
	}
	if command == "" {
		return toolapi.ToolMessage{}, fmt.Errorf("bash: command is required")
	}

	// How long the command may be SILENT, not how long it may run.
	//
	// A download or a build is working the whole time it is producing output,
	// and killing it on a wall clock kills the ones that are doing their job.
	// This used to be guessed at by matching the command text for "wget",
	// "npm install", "go build" and a dozen others, and giving those a longer
	// wall clock — a list that is wrong for anything not on it. Measuring
	// whether the command is saying anything needs no list.
	//
	// 0 means never kill for silence. The run's own wall clock still bounds it.
	idle := b.timeout
	if ts, ok := toolapi.ParamNum(params, "timeout_sec"); ok {
		idle = time.Duration(ts) * time.Second
	}

	var cmd *exec.Cmd
	switch b.shell {
	case "powershell":
		cmd = toolapi.Command(ctx, "powershell", "-NoProfile", "-Command", command)
	case "cmd":
		cmd = toolapi.Command(ctx, "cmd", "/C", command)
	default:
		cmd = toolapi.Command(ctx, "sh", "-c", command)
	}

	if b.workDir != "" {
		cmd.Dir = b.workDir
	}
	// Put command in its own process group so we can kill the entire tree
	// (including backgrounded children like `npx vite &`) on timeout. How that is
	// done differs by platform; see process_unix.go and process_windows.go.
	setOwnProcessGroup(cmd)

	var stdout, stderr bytes.Buffer
	var lastOutput atomic.Int64
	lastOutput.Store(time.Now().UnixNano())
	touch := writerFunc(func(p []byte) (int, error) {
		lastOutput.Store(time.Now().UnixNano())
		return len(p), nil
	})
	cmd.Stdout = io.MultiWriter(&stdout, touch)
	cmd.Stderr = io.MultiWriter(&stderr, touch)

	err := runUntilIdle(ctx, cmd, idle, &lastOutput)
	// If context timed out, kill the entire process group
	if ctx.Err() == context.DeadlineExceeded && cmd.Process != nil {
		_ = killProcessTree(cmd.Process.Pid)
	}

	// Read once, without the terminal's escape codes. Everything below — the
	// file at output_path, the inline result, the failure reason — reads these.
	outText, errText := plainText(stdout.String()), plainText(stderr.String())

	var result strings.Builder
	if outText != "" {
		result.WriteString(outText)
	}
	if errText != "" {
		if result.Len() > 0 {
			result.WriteString("\n--- stderr ---\n")
		}
		result.WriteString(errText)
	}

	// Everything the command printed goes to disk first, whatever is returned
	// inline. What comes back inline is bounded because it travels into a
	// prompt; the file is not, so a later step can read or search the whole
	// thing rather than the beginning of it.
	full := result.String()
	outPath, outBytes, outCut, keepErr := b.keepOutput(full)
	if keepErr != nil {
		// The command ran. Losing its result because the output could not be
		// filed would throw away more than it saves, so this is only noted.
		outPath = ""
	}

	// The inline cut. Unchanged: a prompt has room for a few kilobytes and the
	// caps between here and the model would take it anyway. What changed is
	// that the rest is no longer gone.
	output := full
	if len(output) > 8192 {
		output = output[:8192] + "\n... (truncated — the whole output is at output_path)"
	}

	if err != nil {
		// Silence is a different failure from a non-zero exit, and the model has
		// to be able to tell them apart: one means the command is stuck, the
		// other means it ran and said no.
		if strings.HasPrefix(err.Error(), "no output for ") {
			return toolapi.ToolFail("command", fmt.Sprintf("killed after %s with no output — the command produced nothing for that long, so it was treated as stuck", idle),
				map[string]any{"command": command, "idle_timeout": idle.String(),
					"stdout": headTailTruncate(outText, failureHead, failureTail),
					"stderr": headTailTruncate(errText, failureHead, failureTail)}), nil
		}
		if ctx.Err() != nil {
			return toolapi.ToolMessage{}, fmt.Errorf("bash: %w", ctx.Err())
		}
		// Return structured error as result (nil error so node resolves).
		// The scheduler detects execute node failures from the result content.
		exitCode := -1
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		}
		// Head+tail truncation. The previous head-only strategy stripped the
		// last line of Python tracebacks (the OverflowError/ValueError/etc.
		// message) — leaving Holmes with the unhelpful "Traceback (most
		// recent call last):" header and no error type. For tracebacks and
		// most CLI errors the diagnostic info lives at the END, not the
		// start, so we keep both ends.
		stdoutStr := headTailTruncate(outText, failureHead, failureTail)
		stderrStr := headTailTruncate(errText, failureHead, failureTail)
		detail := fmt.Sprintf("exit %d: %s", exitCode, err.Error()) + failureReason(ctx, exitCode, command, outText, errText)
		return toolapi.ToolFail("command", detail, bashData{
			ExitCode:        exitCode,
			Stdout:          stdoutStr,
			Stderr:          stderrStr,
			Command:         command,
			OutputPath:      outPath,
			OutputBytes:     outBytes,
			OutputTruncated: outCut,
		}), nil
	}

	// A command that succeeded and printed nothing: grep with no match, find
	// with no file, ls of an empty directory. It is the commonest way a shell
	// says "not there", and reporting it as a result leaves the next step to
	// infer the absence from an empty string — which reads the same as a
	// command whose output was lost.
	//
	// The command goes in the payload, not in the detail. Detail is prose that a
	// later stage reads as a statement about the world, and a command is text
	// the planner wrote: one that ran a comment and a single print statement had
	// that print statement quoted back and then reported as something the run
	// had confirmed. The failure path above already keeps the command in
	// bashData for the same reason, and ${node.N.command} reads it from there.
	if strings.TrimSpace(output) == "" {
		return toolapi.ToolEmptyWith("command", "exited 0 and printed nothing", bashData{
			ExitCode:        0,
			OutputPath:      outPath,
			OutputBytes:     outBytes,
			OutputTruncated: outCut,
			// Read rather than assumed empty: this branch tests the trimmed
			// output, so a command that printed only whitespace lands here too
			// and the payload should say so.
			Stdout:  outText,
			Stderr:  errText,
			Command: command,
		}), nil
	}

	return toolapi.ToolOK("command", output, bashData{
		ExitCode:        0,
		Stdout:          headTailTruncate(outText, 4000, 4000),
		Stderr:          headTailTruncate(errText, 4000, 4000),
		Command:         command,
		OutputPath:      outPath,
		OutputBytes:     outBytes,
		OutputTruncated: outCut,
	}), nil
}

// Execute satisfies the Tool interface for non-DAG callers; the dispatcher
// prefers ExecuteTyped (no round-trip) and reads the typed body directly.
func (b *Bash) Execute(ctx context.Context, params map[string]any) (string, error) {
	return toolapi.StringResult(b.ExecuteTyped(ctx, params))
}

// bashData is the structured payload of a command node: exit status and the
// captured streams, so consumers read them as typed fields instead of grepping
// the raw string.
type bashData struct {
	ExitCode int    `json:"exit_code" desc:"the command's exit status; 0 is success"`
	Stdout   string `json:"stdout" desc:"standard output as TEXT, cut to 4000 bytes at each end if longer. This field is TEXT — it does NOT produce a list, and there is no element to index. Do not chain it into a parameter that takes one value, such as a path: the next step receives everything the command printed. Have the command print only the value you need, or read the values off this output in a later plan"`
	Stderr   string `json:"stderr" desc:"standard error, cut the same way"`
	Command  string `json:"command" desc:"the command line that was run"`

	// Where the whole output went. A command's output can be any size and what
	// comes back inline is a few kilobytes of it, so the rest used to be
	// discarded — a build that failed on line four thousand reported its first
	// eight kilobytes and nothing else. Now it is written and this says where,
	// so a later step reads or searches the file instead of running the command
	// again and hoping the part it needs is nearer the top.
	OutputPath      string `json:"output_path,omitempty" desc:"where this command's whole output was written, relative to the working directory. Read or search this when what came back inline is not enough — it is everything the command printed, not a cut-down copy"`
	OutputBytes     int    `json:"output_bytes,omitempty" desc:"how much output was written to output_path"`
	OutputTruncated bool   `json:"output_truncated,omitempty" desc:"the command printed more than this deployment keeps, so output_path holds the beginning of it and not all of it"`
}

var _ toolapi.Tool = (*Bash)(nil)

// headTailTruncate keeps the first `head` bytes and last `tail` bytes of s,
// inserting a "... [N bytes elided] ..." separator if truncation happened.
// Critical for Python tracebacks and most CLI errors, where the actionable
// line is at the END (e.g. "OverflowError: date value out of range") and a
// head-only truncation would discard it. Short inputs pass through.
func headTailTruncate(s string, head, tail int) string {
	if len(s) <= head+tail {
		return s
	}
	elided := len(s) - head - tail
	return s[:head] + fmt.Sprintf("\n... [%d bytes elided] ...\n", elided) + s[len(s)-tail:]
}

// writerFunc lets a plain function stand in as an io.Writer, so the command's
// output can be watched without copying it a second time.
type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// runUntilIdle runs cmd and kills it when it has produced no output for idle.
//
// The whole process group goes, not just the shell: a command that backgrounds
// something leaves the child running otherwise, and the group is why
// SysProcAttr.Setpgid is set above.
//
// An idle of zero means never kill for silence — the caller has said the
// command may be quiet for as long as it likes, and the run's wall clock is
// what stops it.
func runUntilIdle(ctx context.Context, cmd *exec.Cmd, idle time.Duration, lastOutput *atomic.Int64) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	if idle <= 0 {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			killGroup(cmd)
			<-done
			return ctx.Err()
		}
	}

	// A tick well under the limit, so the kill lands close to the limit rather
	// than up to a whole limit late.
	tick := idle / 10
	if tick < 100*time.Millisecond {
		tick = 100 * time.Millisecond
	}
	t := time.NewTicker(tick)
	defer t.Stop()

	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			killGroup(cmd)
			<-done
			return ctx.Err()
		case <-t.C:
			since := time.Since(time.Unix(0, lastOutput.Load()))
			if since >= idle {
				killGroup(cmd)
				<-done
				return fmt.Errorf("no output for %s", idle)
			}
		}
	}
}

// killGroup kills the command's whole process group, not only the shell.
//
// A command that backgrounds something — `npx vite &`, a build that spawns
// workers — leaves those children running when only the shell is signalled, and
// they hold the port or the file the next step needs. Setpgid above is what
// makes the group addressable; a negative pid is the group.
func killGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	if err := killProcessTree(cmd.Process.Pid); err != nil {
		// The tree could not be ended: the process itself still goes.
		_ = cmd.Process.Kill()
	}
}

/*
 * keepOutput writes everything a command printed and returns where.
 * desc: What comes back inline is a few kilobytes, because a tool result
 *       travels into a prompt and a prompt has room for a few kilobytes. The
 *       rest used to be dropped, so a command that printed ten thousand lines
 *       reported its first two hundred and the run reasoned from those.
 *
 *       Written under the working directory, which is the sandbox the command
 *       already ran in. A tool with no working directory writes nothing and
 *       returns nothing — the same tool on a machine it does not own should not
 *       start leaving files on it.
 * param: output - everything the command printed, both streams, as reported.
 * return: the path relative to the working directory, how much was written,
 *         whether it was cut, and any error — which is not fatal to the command,
 *         since the command already ran.
 */
func (b *Bash) keepOutput(output string) (path string, written int, truncated bool, err error) {
	if b.workDir == "" || output == "" {
		return "", 0, false, nil
	}

	limit := b.keepBytes
	if limit <= 0 {
		limit = DefaultMaxOutputBytes
	}
	keep := output
	if len(keep) > limit {
		keep = keep[:limit]
		truncated = true
	}

	name := fmt.Sprintf("command_%d.txt", time.Now().UnixNano())
	full := filepath.Join(b.workDir, "output", name)
	// Inside the workspace, whatever the step's level: a symlink put at
	// output/ does not send the saved text elsewhere.
	if err := toolapi.WriteFileIn(b.workDir, full, []byte(keep), 0o644); err != nil {
		return "", 0, truncated, err
	}

	// Relative to the working directory, because that is how every other step
	// is given a path: inside the sandbox, not absolute on one machine.
	if rel, rerr := filepath.Rel(b.workDir, full); rerr == nil {
		return rel, len(keep), truncated, nil
	}
	return full, len(keep), truncated, nil
}

// refused reports whether a command's stderr says the operating system refused
// it, which at a level below root is the lock.
func refused(stderr string) bool {
	s := strings.ToLower(stderr)
	return strings.Contains(s, "permission denied") ||
		strings.Contains(s, "operation not permitted") ||
		strings.Contains(s, "read-only file system") ||
		// Windows: cmd and Win32 say "Access is denied", PowerShell names the
		// exception, and a low-integrity write is refused with either.
		strings.Contains(s, "access is denied") ||
		strings.Contains(s, "unauthorizedaccess") ||
		strings.Contains(s, "access to the path")
}

// noErrorMessage is what a failure says when the command printed nothing on
// stderr, usually because it sent its errors to /dev/null. Said with nothing,
// an exit status and an empty output read to every stage as "nothing there":
// run 19:40 2026-11-12 reported a file as empty and no SSH keys on the machine
// from reads that had been refused. So it says the cause is not known, and
// names the level as one possible cause without claiming it.
func noErrorMessage(exitCode int, command, limits string, printed bool) string {
	if exitCode == 127 {
		return ": a program the command runs was not found (exit 127)"
	}
	s := ": it printed no error message"
	if printed {
		// It printed something, on stdout, and none of it states an error.
		// "Printed no error message" over output the reader can see below
		// read as a contradiction.
		s = ": it printed nothing on stderr, and its stdout (in the result) states no error"
	}
	c := strings.ReplaceAll(command, " ", "")
	if strings.Contains(c, "2>/dev/null") || strings.Contains(c, "&>/dev/null") {
		s += ", because the command sends its errors to /dev/null"
	}
	s += ", so the cause is not known: what it read may be missing, or the command may have been refused"
	if limits != "" {
		s += " (" + limits + ")"
	}
	return s
}

// failureHead and failureTail are how much of each stream a failed command
// keeps in its result: both ends, because a traceback's reason is at the end
// and a long help text after it pushed it out of 200+600 bytes. The whole
// output is at output_path either way.
const (
	failureHead = 1000
	failureTail = 3000
)

/*
 * failureReason is the part of a failed command's detail that says why.
 * desc: The level is named only when the command was refused, so a refused
 *       command is not retried as though it might work the next time; named on
 *       every failure, it made a missing file read as a permission error.
 *       Otherwise the reason is the command's own error line: from stderr, and
 *       from stdout when stderr has none — a command that sends its errors
 *       into its output (2>&1) has an empty stderr and its traceback in stdout,
 *       and the engine runs every compute script that way, "( python3 x.py )
 *       2>&1". On run fe1e1df3 (2026-11-16) each failed script said "it
 *       printed no error message, so the cause is not known … may have been
 *       refused" over a ValueError that was right there.
 *
 *       The error line, not the last line: skyfield's ValueError is followed
 *       by eight lines of advice ending "d = eastern.localize(datetime(2014, 1,
 *       16, 1, 32, 9))", and that was given as the reason.
 * param: ctx - carries the step's level.
 * param: exitCode - the command's exit status.
 * param: command - what ran.
 * param: stdout, stderr - what it printed, whole.
 * return: the reason, starting with ": " or " (".
 */
func failureReason(ctx context.Context, exitCode int, command, stdout, stderr string) string {
	limits := toolapi.Limits(ctx)
	merged := mergesStderr(command)
	if limits != "" && (refused(stderr) || merged && refused(stdout)) {
		return " (" + limits + ")"
	}
	if why := powerShellError(stderr); why != "" {
		return ": " + why
	}
	if why := errorLine(stderr); why != "" {
		return ": " + why
	}
	if why := lastLine(stderr); why != "" {
		return ": " + why
	}
	if why := errorLine(stdout); why != "" {
		return ": " + why + " (printed on stdout)"
	}
	if why := lastLine(stdout); merged && why != "" {
		return ": " + why + " (the last line of its output)"
	}
	if strings.TrimSpace(stdout) != "" {
		return noErrorMessage(exitCode, command, limits, true)
	}
	return noErrorMessage(exitCode, command, limits, false)
}

// errorLines are the shapes a program's own statement of failure takes: an
// exception (ValueError: …, subprocess.CalledProcessError: …), or a line that
// says error, fatal or panic followed by a colon (error: …, fatal: …, file.c:3:
// error: …, error[E0425]: …, npm ERR!).
var errorLines = regexp.MustCompile(`(?m)^\s*(?:[\w.]+\.)?[A-Z]\w*(?:Error|Exception|Exit|Interrupt|Fault)\b(?::.*)?$|(?im)^.*\b(?:error|fatal|panic)(?:\[\w+\])?:\s.*$|(?m)^npm ERR!.*$`)

// errorLine is the last line of text that states an error, cut to 200 bytes,
// or "" when none does.
func errorLine(text string) string {
	all := errorLines.FindAllString(text, -1)
	if len(all) == 0 {
		return ""
	}
	line := strings.TrimSpace(all[len(all)-1])
	if len(line) > 200 {
		line = line[:200]
	}
	return line
}

// mergesStderr reports whether a command sends its stderr into its stdout, so
// that what it printed on failure is in stdout: 2>&1, |&, or &> to anywhere but
// /dev/null.
func mergesStderr(command string) bool {
	c := strings.ReplaceAll(command, " ", "")
	if strings.Contains(c, "2>&1") || strings.Contains(c, "|&") {
		return true
	}
	return strings.Contains(c, "&>") && !strings.Contains(c, "&>/dev/null")
}

// lastLine is the last line of a command's stderr that says anything, cut to
// 200 bytes: where a traceback or a CLI puts its reason. Blank lines are
// skipped whatever their ending: PowerShell ends stderr with "\r\n \r\n", and
// trimming only "\n " left " \r" as the last line, an empty reason.
func lastLine(stderr string) string {
	lines := strings.Split(stderr, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			if len(line) > 200 {
				line = line[:200]
			}
			return line
		}
	}
	return ""
}

/*
 * powerShellError is the reason in a PowerShell error record, or "".
 * desc: PowerShell writes an error as "Cmdlet : what went wrong", wrapped over
 *       lines, then "At line:…", the command marked, and "+ CategoryInfo" and
 *       "+ FullyQualifiedErrorId". None of it says "error:", so errorLine missed
 *       it, and its last line is the error's id, not its reason. Seen on a
 *       queen's investigation, 25 November 2026: `date -u -d @…` run in
 *       PowerShell on a pawn failed with "Parameter cannot be processed because
 *       the parameter name 'd' is ambiguous", and the step said it printed no
 *       error message. The reason is the text before "At line:", joined.
 * param: stderr - what the command printed on stderr.
 * return: the reason, cut to 200 bytes, or "" when stderr is not an error record.
 */
func powerShellError(stderr string) string {
	if !strings.Contains(stderr, "FullyQualifiedErrorId") && !strings.Contains(stderr, "+ CategoryInfo") {
		return ""
	}
	head := stderr
	if i := strings.Index(head, "At line:"); i >= 0 {
		head = head[:i]
	} else if i := strings.Index(head, "+ CategoryInfo"); i >= 0 {
		head = head[:i]
	}
	why := strings.Join(strings.Fields(head), " ")
	if len(why) > 200 {
		why = why[:200]
	}
	return why
}

// terminalEscape matches the escape sequences a terminal acts on: colour and
// cursor control (ESC [ … letter), titles and links (ESC ] … BEL or ESC \),
// and the two-character forms.
var terminalEscape = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b[@-Z\\-_]`)

/*
 * plainText removes terminal escape codes from what a command printed.
 * desc: A command that colours its output for a terminal sends codes no model
 *       can see as colour, only as text. On run f8e43d3a (2026-11-16)
 *       `curl wttr.in/Tokyo?format=v2` printed 826 of them: 11,725 tokens of
 *       output, 2,345 without them, sent to 12 of the run's 15 model calls.
 *       Box-drawing and other characters are text and are kept.
 * param: s - the output as printed.
 * return: the output without escape codes.
 */
func plainText(s string) string {
	if !strings.Contains(s, "\x1b") {
		return s
	}
	return terminalEscape.ReplaceAllString(s, "")
}
