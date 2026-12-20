package agent

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"
)

// TaskRecord is what a conversation has asked for, kept between turns.
//
// Each turn used to rebuild the request from its own message and the reply
// before it, so the request swung with how each message was worded: "make a
// change with your tools" lost which change, "agent only mode" lost the task,
// and a correction made two turns back lost to an older remark (chat 554d9311,
// 2026-12-20). The record is updated by preflight's one classify call from the
// messages it has not yet seen, and read by the planner, the reframe, the
// reflector and the aggregator.
//
// The application stores it (one per conversation) and owns Through and Done:
// Through is which messages have been folded in, by the application's own
// message ids, and Done is what the tools did, read from each run's trace, never
// from a reply. The model writes the rest.
type TaskRecord struct {
	Objective   string   `json:"objective"`
	Constraints []string `json:"constraints,omitempty"`
	Facts       []string `json:"facts,omitempty"`
	Corrections []string `json:"corrections,omitempty"`
	Pending     []string `json:"pending,omitempty"`
	Done        []string `json:"done,omitempty"`
	Through     int64    `json:"through,omitempty"`

	// Since is the person's messages after Through, oldest first, not counting
	// the one this run answers. Set by the application for one run, never stored.
	Since []string `json:"-"`
	// Folded is set when a run folded Since and its own message into the
	// record, which is when the application should store it and move Through.
	Folded bool `json:"-"`
}

// Bounds on what the model writes, so the record stays a page and not a
// transcript. Enforced here: a schema limit is stripped for strict providers.
const (
	recordItems    = 8
	recordItemLen  = 300
	recordSinceMax = 10
)

// recordUpdate is the part of the record preflight's reply carries.
type recordUpdate struct {
	SameTask    bool     `json:"same_task"`
	Objective   string   `json:"objective"`
	Constraints []string `json:"constraints"`
	Facts       []string `json:"facts"`
	Corrections []string `json:"corrections"`
	Pending     []string `json:"pending"`
}

// taskRecordSchema is the task_record property of submit_preflight.
const taskRecordSchema = `{
	"type": "object",
	"description": "The task record, updated from the messages above. Rewrite it whole: it replaces the record you were given.",
	"properties": {
		"same_task": {"type": "boolean", "description": "False when this message starts a new, unrelated request; the record then describes only that one."},
		"objective": {"type": "string", "description": "What the person wants done, in their words, with every later correction applied."},
		"constraints": {"type": "array", "items": {"type": "string"}, "description": "What must stay as it is or must not be done. At most 8, one line each."},
		"facts": {"type": "array", "items": {"type": "string"}, "description": "Values the work depends on, verbatim: addresses, file names, settings, numbers. At most 8."},
		"corrections": {"type": "array", "items": {"type": "string"}, "description": "What the person replaced or withdrew, so it is not brought back. At most 8."},
		"pending": {"type": "array", "items": {"type": "string"}, "description": "What the objective still needs, judged against the done list. At most 8."}
	},
	"required": ["same_task", "objective", "constraints", "facts", "corrections", "pending"]
}`

// classifyBlock is what preflight is shown of the record and the messages it
// has not yet folded in, with what to do with them. "" when no record is kept.
func (r *TaskRecord) classifyBlock() string {
	if r == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n## Task record\n\n")
	if r.Objective == "" && len(r.Done) == 0 {
		b.WriteString("(none yet)\n")
	} else {
		b.WriteString(r.render())
	}
	if len(r.Since) > 0 {
		b.WriteString("\n## The person's messages since the record was last updated, oldest first\n\n")
		for _, m := range r.Since {
			fmt.Fprintf(&b, "- %s\n", clip(m, 600))
		}
	}
	b.WriteString("\nUpdate the record in task_record from those messages and the current one. " +
		"A later message overrides an earlier one where they conflict: what it replaces goes in corrections. " +
		"Keep every fact the work still depends on. Done is written by the system from what the tools did; " +
		"move an item from pending only when done shows it. " +
		"Classify the current message as a step of the objective: for a message that refers to the task " +
		"(\"do it\", \"use your tools\", \"try again\"), the record says what it refers to and the message says " +
		"what to do with it, and context.intent says that.\n")
	return b.String()
}

// apply folds preflight's update into the record. A new task drops the done
// list, which belonged to the old one.
func (r *TaskRecord) apply(u recordUpdate) {
	if r == nil || strings.TrimSpace(u.Objective) == "" {
		return
	}
	if !u.SameTask {
		r.Done = nil
	}
	r.Objective = clip(u.Objective, 2*recordItemLen)
	r.Constraints = clipItems(u.Constraints)
	r.Facts = clipItems(u.Facts)
	r.Corrections = clipItems(u.Corrections)
	r.Pending = clipItems(u.Pending)
	r.Folded = true
}

// AddDone records what a run's tools did, newest last, keeping the latest few.
// line is the run's account read from its trace; "" adds nothing.
func (r *TaskRecord) AddDone(line string) {
	if r == nil || strings.TrimSpace(line) == "" {
		return
	}
	r.Done = append(r.Done, clip(line, 2*recordItemLen))
	if len(r.Done) > recordItems {
		r.Done = r.Done[len(r.Done)-recordItems:]
	}
}

// SetSince gives the record the person's messages after Through, keeping the
// latest few.
func (r *TaskRecord) SetSince(msgs []string) {
	if r == nil {
		return
	}
	if len(msgs) > recordSinceMax {
		log.Printf("[task] %d message(s) not yet in the task record; the oldest %d are left out, the latest %d kept",
			len(msgs), len(msgs)-recordSinceMax, recordSinceMax)
		msgs = msgs[len(msgs)-recordSinceMax:]
	}
	r.Since = msgs
}

// section is the record for the stages that plan and judge the work. "" when
// there is none.
func (r *TaskRecord) section() string {
	if r == nil || r.Objective == "" {
		return ""
	}
	return "## Task record\n\n" + r.render() +
		"\nThis is what the person has asked for across the conversation, kept between turns, " +
		"with their corrections applied. Use it to read short follow-ups and references to earlier instructions; " +
		"a new instruction or correction from the person takes precedence over an entry it conflicts with. " +
		"The request is met when its objective is met within its constraints and nothing in pending is left; " +
		"a change that is not the one asked for does not meet it.\n\n"
}

func (r *TaskRecord) render() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Objective: %s\n", r.Objective)
	list := func(name string, items []string) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&b, "%s:\n", name)
		for _, it := range items {
			fmt.Fprintf(&b, "- %s\n", it)
		}
	}
	list("Constraints", r.Constraints)
	list("Facts", r.Facts)
	list("Corrections", r.Corrections)
	list("Pending", r.Pending)
	list("Done (from what the tools did)", r.Done)
	return b.String()
}

// parseRecordUpdate reads task_record out of preflight's reply; ok is false
// when it is missing or unreadable, and the record is then left as it was.
func parseRecordUpdate(raw json.RawMessage) (recordUpdate, bool) {
	var u recordUpdate
	if len(raw) == 0 || json.Unmarshal(raw, &u) != nil || strings.TrimSpace(u.Objective) == "" {
		return recordUpdate{}, false
	}
	return u, true
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func clipItems(items []string) []string {
	var out []string
	for _, it := range items {
		if it = clip(it, recordItemLen); it != "" {
			out = append(out, it)
		}
		if len(out) == recordItems {
			break
		}
	}
	return out
}

// taskSection is the run's task record for a stage's prompt, or "".
func taskSection(graph *Graph) string {
	if graph == nil || graph.Preflight == nil {
		return ""
	}
	return graph.Preflight.Task.section()
}
