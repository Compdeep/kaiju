package memory

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
)

// What a stored turn actually did, read back off its DAG trace.
//
// A turn's role and content do not say whether it ran anything. An assistant
// message that fired fourteen tools and wrote three files is the same shape as one
// the tool-less chat lane invented, so a later turn reading the thread cannot tell
// a result from a claim. One of them answered "Confirmed in source and generated
// outputs" about files a previous turn had written, which from where it stood was
// indistinguishable from honest work.
//
// Nothing new is recorded for this. Every assistant row already carries dag_trace,
// and GetRecentMessages already selects it — it was being dropped where the rows
// became llm.Messages.

// traceNode is the part of agent.NodeInfo this needs. Declared here rather than
// imported so internal/memory does not depend on the agent package; the fields
// are in the frozen trace format and a test pins them against real stored traces.
type traceNode struct {
	Type    string         `json:"type"`
	Tool    string         `json:"tool"`
	State   string         `json:"state"`
	Err     string         `json:"err"`
	Payload map[string]any `json:"payload"`
}

// stepFact is what one step of a turn did, read from its trace node: the tool,
// whether it succeeded, the file it wrote and a command's exit code. It says
// nothing about whether the request was met; the trace cannot know that.
type stepFact struct {
	tool    string
	outcome string // "done", "failed: <why>", "exit <n>"
	file    string // base name of a file written; "" for none
}

func (f stepFact) String() string {
	name := f.tool
	if f.file != "" {
		name += " " + f.file
	}
	return name + ": " + f.outcome
}

// maxFacts bounds the line: a long run is summarised by its last steps and a
// count of the earlier ones, so one turn cannot fill the planner's history.
const maxFacts = 12

// Provenance returns what a turn ran, one entry per step in order, e.g.
// "file_read: done; edit_file ces_sender.py: done; bash: exit 1", repeats
// folded ("file_read: done ×3"). A turn that planned no steps is "no tools ran".
//
// It came from the trace, never the reply: a reply said "I have no editor" and
// the next turns believed it, with nothing to show an edit had worked (chat
// 554d9311, 2026-12-20).
//
// "" covers no trace stored, a trace that will not parse, and a chat-lane turn
// on purpose. A caller must treat all three as "say nothing": most stored
// history predates tracing, and chat-lane, vision and CLI replies never write a
// trace at all, so reporting absence as "ran nothing" would describe the back
// catalogue as fabricated.
func Provenance(dagTrace string) string {
	if strings.TrimSpace(dagTrace) == "" {
		return ""
	}
	var nodes []traceNode
	if err := json.Unmarshal([]byte(dagTrace), &nodes); err != nil {
		return ""
	}
	planned := false
	var facts []stepFact
	for _, n := range nodes {
		if n.Type == "executive" {
			planned = true
		}
		// compute is the coder: it writes files, so it counts as work done even
		// though the thing it ran is not a named tool. A skipped step never ran.
		if (n.Type != "tool" && n.Type != "compute") || n.State == "skipped" {
			continue
		}
		facts = append(facts, factOf(n))
	}
	if len(facts) == 0 {
		if planned {
			return "no tools ran"
		}
		return ""
	}
	var parts []string
	for i := 0; i < len(facts); {
		j := i + 1
		for j < len(facts) && facts[j] == facts[i] {
			j++
		}
		part := facts[i].String()
		if j-i > 1 {
			part += fmt.Sprintf(" ×%d", j-i)
		}
		parts = append(parts, part)
		i = j
	}
	// The latest steps are kept: a run's last failure is what the next turn
	// most needs to know.
	if n := len(parts) - maxFacts; n > 0 {
		parts = append([]string{fmt.Sprintf("%d earlier steps not shown", n)}, parts[n:]...)
	}
	return strings.Join(parts, "; ")
}

func factOf(n traceNode) stepFact {
	f := stepFact{tool: n.Tool}
	if f.tool == "" {
		f.tool = n.Type
	}
	switch {
	case n.State == "failed":
		why := strings.Join(strings.Fields(n.Err), " ")
		if r := []rune(why); len(r) > 80 {
			why = string(r[:80]) + "…"
		}
		f.outcome = "failed"
		if why != "" {
			f.outcome += " (" + why + ")"
		}
		return f
	case n.State != "resolved" && n.State != "done":
		f.outcome = n.State
		return f
	}
	f.outcome = "done"
	if code, ok := n.Payload["exit_code"].(float64); ok {
		f.outcome = fmt.Sprintf("exit %d", int(code))
	}
	// The file a step wrote: compute and edit_file report code_path,
	// file_write path. Only those tools: file_read's path was read, not changed.
	switch f.tool {
	case "edit_file", "compute":
		f.file, _ = n.Payload["code_path"].(string)
	case "file_write":
		f.file, _ = n.Payload["path"].(string)
	}
	if f.file != "" {
		f.file = filepath.Base(f.file)
	}
	return f
}
