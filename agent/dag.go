package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Compdeep/kaiju/agent/llm"
	"github.com/Compdeep/kaiju/agent/toolapi"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

/*
 * DAG execution modes control how the investigation adapts during execution.
 *
 *   reflect:        Forced serialization. Reflection nodes are injected structurally
 *                   between depth batches, gating all downstream nodes. The executive's
 *                   depends_on step dependencies get rewritten through
 *                   reflection barriers.
 *                   Most conservative — pauses everything between each "layer" of work.
 *
 *   nReflect:       True DAG scheduling (nodes fire when individual deps resolve).
 *                   A blocking reflection is injected every N skill completions
 *                   (configurable via BatchSize). Balances parallelism with oversight.
 *                   Default for autonomous operation.
 *
 *   orchestrator:   True DAG scheduling + a lightweight per-node LLM "orchestrator" that
 *                   evaluates each skill result and can inject/cancel/escalate without
 *                   blocking the DAG. Orchestrators use a separate budget (MaxObserverCalls).
 *                   Most powerful but most expensive. Default for interactive chat.
 */
const (
	DAGModeReflect      = "reflect"
	DAGModeNReflect     = "nReflect"
	DAGModeOrchestrator = "orchestrator"
	// DAGModeReAct leaves the graph entirely: the run goes to the ReAct loop
	// instead (see RunReActSync). For testing only, and deliberately NOT
	// reachable from outside: ParseDAGMode refuses it, so it is absent from the
	// request field, from the config file and from the capability listing. A
	// Trigger built in Go can still carry it, which is how the tests reach it.
	//
	// Named here rather than left as a bare literal at the one place that reads
	// it, so that "which modes are there" has an answer in one file.
	DAGModeReAct = "react"
	// DAGModeUnset inherits: a request takes the node's configured mode, and the
	// configured default is orchestrator.
	DAGModeUnset = ""
)

/*
 * ParseDAGMode reports whether s names a graph shape a caller may ask for.
 * desc: Empty is valid and means unset. Anything else is refused rather than
 *       corrected, for the reason ParseExecutionMode gives — and with a sharper
 *       edge here, because an unrecognised mode does not fall back to a named
 *       default: it fails every comparison in turn and the run takes whichever
 *       branch is written last.
 *
 *       DAGModeReAct is refused with everything else. It exists for testing and
 *       is not offered, so the one door it can come through is a Trigger built
 *       in Go by a test.
 * param: s - the value as written in a request or a config file.
 * return: the mode, and whether it was one.
 */
func ParseDAGMode(s string) (string, bool) {
	switch s {
	case DAGModeUnset, DAGModeReflect, DAGModeNReflect, DAGModeOrchestrator:
		return s, true
	default:
		return "", false
	}
}

// DAGModes lists the shapes a caller may ask for, for an error message or a
// capability listing. Two absences are deliberate: the unset value, which is the
// absence of a choice, and DAGModeReAct, which is for testing.
func DAGModes() []string {
	return []string{DAGModeReflect, DAGModeNReflect, DAGModeOrchestrator}
}

/*
 * NodeType classifies what a DAG node does.
 * desc: Enum type representing the kind of work a node performs in the investigation DAG.
 */
type NodeType int

const (
	NodeTool         NodeType = iota // executes a registered tool
	NodeCompute                      // LLM-powered code generation + execution
	NodeExecutive                    // initial plan LLM call
	NodeMicroPlanner                 // scoped failure-repair LLM call
	NodeAggregator                   // final synthesis LLM call
	NodeActuator                     // terminal action after aggregator
	NodeReflection                   // inter-batch reflection checkpoint
	NodeObserver                     // per-node completion observer (observer mode)
	NodeInterjection                 // human-triggered reflection (operator message)
	NodeHolmes                       // ReAct investigator iteration (root-cause analysis)
	NodeChat                         // the chat lane's single answering call, as a node
	NodeGroupReview                  // reads one tool's sibling calls together, once they are all in
)

/*
 * String converts a NodeType to its string representation.
 * desc: Returns a human-readable label for the node type.
 * return: string label such as "tool", "executive", "aggregator", etc.
 */
func (t NodeType) String() string {
	switch t {
	case NodeTool:
		return "tool"
	case NodeGroupReview:
		return "group_review"
	case NodeCompute:
		return "compute"
	case NodeExecutive:
		return "executive"
	case NodeMicroPlanner:
		return "micro_planner"
	case NodeAggregator:
		return "aggregator"
	case NodeActuator:
		return "actuator"
	case NodeReflection:
		return "reflection"
	case NodeObserver:
		return "observer"
	case NodeInterjection:
		return "interjection"
	case NodeHolmes:
		return "holmes"
	case NodeChat:
		return "chat"
	default:
		return "unknown"
	}
}

/*
 * NodeState tracks a node's lifecycle.
 * desc: Enum type representing the current execution state of a DAG node.
 */
type NodeState int

const (
	StatePending  NodeState = iota // waiting for dependencies
	StateRunning                   // goroutine executing
	StateResolved                  // completed successfully
	StateFailed                    // execution error
	StateSkipped                   // cascaded skip from failed dependency
)

/*
 * String converts a NodeState to its string representation.
 * desc: Returns a human-readable label for the node state.
 * return: string label such as "pending", "running", "resolved", etc.
 */
func (s NodeState) String() string {
	switch s {
	case StatePending:
		return "pending"
	case StateRunning:
		return "running"
	case StateResolved:
		return "resolved"
	case StateFailed:
		return "failed"
	case StateSkipped:
		return "skipped"
	default:
		return "unknown"
	}
}

/*
 * Node is a single vertex in the investigation DAG.
 * desc: Contains all metadata for one unit of work: its type, state,
 *       tool binding, parameters, step dependencies, result, and timing.
 */
type Node struct {
	ID string
	// Round is the planning round this node was added in. Stamped by AddNode,
	// read by the sources that describe the run so that earlier rounds can be
	// presented as history rather than as the current situation.
	Round     int
	Type      NodeType
	State     NodeState
	ToolName  string
	Params    map[string]any // may embed ${node.<id>(.path)?} templates resolved by the dispatcher before execution
	DependsOn []string       // node IDs that must resolve before this fires
	// Target names the target this node runs on; empty means here. Opaque to
	// this package and passed through exactly as the planner set it — see
	// remote.go.
	Target string
	Result string
	Body   NodeBody // typed output; Result is a cached render of this during the migration
	Error  error
	// NotUseful is why a stage that judges output (the group reviewer) did not
	// accept what this step returned. The step keeps the state its tool gave
	// it; this is a verdict about its output, not a failure of the call, and
	// its output is not evidence. Empty when nobody rejected it.
	NotUseful string
	Children  []string // node IDs spawned by this node
	SpawnedBy string   // parent node ID (empty for executive-created nodes)
	Tag       string   // human-readable label from executive
	// OperatorMessage, on an interjection node, is the human's injected query
	// text. Kept on the node so the trace can show what the operator asked,
	// distinct from the reflection decision that message produced.
	OperatorMessage string
	// Retry names the tier that already retried this node — "blind" or
	// "twotime" — and is empty until one has. It is what stops a node being
	// retried twice.
	//
	// That state used to live in the Tag: a retry appended " [blind_retry]" and
	// the guard looked for a bracket. Which worked while a tag was a label, and
	// stops working the moment it is the name a reference resolves against —
	// the step is renamed mid-run, and the new name has a space and brackets in
	// it, so no reference can address it at all.
	Retry string

	// NotBefore holds a retry back until a moment has passed. Zero means run as
	// soon as the scheduler reaches it.
	//
	// Some failures are the other end asking to be left alone: HTTP 429 and 503
	// say so outright. Rerunning those the instant they fail is the one thing
	// certain not to work, and it spends the node's single retry proving it —
	// measured at 51ms on a 429, which failed again the same way.
	//
	// The wait happens in the node's own dispatch goroutine, not in the
	// scheduler, so a step serving out a pause does not hold up the steps beside
	// it. See fireNode.
	NotBefore time.Time

	Source    string       // tool source: "builtin", "skillmd", "custom"
	Actions   []NodeAction // side-effects from tool execution
	Skills    []string     // skill cards names whose sections shaped this node's prompts (compute only)
	StartedAt time.Time
	EndedAt   time.Time
	TokensIn  int // prompt tokens consumed by this node's LLM call
	TokensOut int // completion tokens generated by this node's LLM call

	// SupersededByDebug is set when a debugger cycle successfully addressed this
	// failed node. Filtered out of FailedNodes() so the reflector doesn't keep
	// re-reporting fixed failures.
	SupersededByDebug bool

	// RunGrafted is set on an architect node once the nodes that run and check
	// its coders' output have been grafted. The graft is attempted each time one
	// of its coders reaches a terminal state, and this is what makes the last one
	// the only one that acts.
	RunGrafted bool

	// AddressesFailures snapshots the IDs of failed nodes this debugger was
	// dispatched to fix. When the debugger's grafted children all resolve
	// successfully, those failed nodes get marked SupersededByDebug.
	// Only set on NodeMicroPlanner nodes.
	AddressesFailures []string
}

/*
 * IsTerminal returns true if the node is in a final state.
 * desc: Checks whether the node has reached a terminal lifecycle state
 *       (resolved, failed, or skipped).
 * return: true if the node will not transition to another state.
 */
func (n *Node) IsTerminal() bool {
	return n.State == StateResolved || n.State == StateFailed || n.State == StateSkipped
}

/*
 * DAGEvent is emitted by Graph whenever node state changes.
 * desc: Serializable event sent to SSE subscribers for live dashboard updates.
 */
type DAGEvent struct {
	Type   string      `json:"type"` // "start", "node", "add", "done", "outcome"
	NodeID string      `json:"id,omitempty"`
	Node   *NodeInfo   `json:"node,omitempty"`  // for "node" and "add"
	Nodes  []*NodeInfo `json:"nodes,omitempty"` // for "start"/"done" (full snapshot)
	// TriggerID is the caller's reference, shown to a person. RunID is what a
	// consumer groups a run's events by: one reference can produce several
	// runs, and grouping by it draws the second run into the first one's view.
	TriggerID string   `json:"trigger_id,omitempty"` // for "start"
	RunID     string   `json:"run_id,omitempty"`
	SessionID string   `json:"session_id,omitempty"` // session this event belongs to (for frontend routing)
	Targets   []string `json:"targets,omitempty"`    // for "start": the targets this run concerns, so a frontend can show each as busy
	Text      string   `json:"text,omitempty"`       // for "outcome" (streaming token chunk)
}

/*
 * NodeAction is a side-effect emitted by a tool alongside its result.
 * desc: Actions are first-class on the API — frontends and external consumers
 *       read node.actions to decide what to display, navigate, notify, etc.
 */
type NodeAction struct {
	Type    string `json:"type"`             // "panel_show", "notify", etc.
	Plugin  string `json:"plugin,omitempty"` // panel plugin id
	Title   string `json:"title,omitempty"`
	Path    string `json:"path,omitempty"`    // file path
	Content string `json:"content,omitempty"` // inline content
	Mime    string `json:"mime,omitempty"`    // content type hint
	Line    int    `json:"line,omitempty"`    // scroll-to line
	Message string `json:"message,omitempty"` // for notify actions
}

/*
 * NodeInfo is a serializable snapshot of a single DAG node.
 * desc: JSON-safe representation of a node's current state, used for
 *       SSE events and dashboard display.
 */
type NodeInfo struct {
	ID         string          `json:"id"`
	Type       string          `json:"type"`
	State      string          `json:"state"`
	Tag        string          `json:"tag"`
	Tool       string          `json:"tool,omitempty"`
	DependsOn  []string        `json:"deps,omitempty"`
	SpawnedBy  string          `json:"spawn,omitempty"`
	Ms         int64           `json:"ms,omitempty"` // elapsed ms
	Error      string          `json:"err,omitempty"`
	ResultSize int             `json:"result_size,omitempty"` // bytes of result
	Result     string          `json:"result,omitempty"`      // truncated result for frontend display
	Payload    json.RawMessage `json:"payload,omitempty"`     // the tool's own fields, long values shortened
	Summary    string          `json:"summary,omitempty"`     // short human-readable summary line
	Params     string          `json:"params,omitempty"`      // compact params summary
	Impact     int             `json:"impact,omitempty"`      // tool impact level for this call
	ErrType    string          `json:"err_type,omitempty"`    // "gate", "clearance", "timeout", "exec", "skipped", "not_useful"
	Retry      string          `json:"retry,omitempty"`       // the retry tier that ran: "blind" or "twotime"
	Source     string          `json:"source,omitempty"`      // "builtin", "skillmd", "custom"
	Actions    []NodeAction    `json:"actions,omitempty"`     // side-effects: panel_show, notify, etc.
	Skills     []string        `json:"skills,omitempty"`      // skill cards whose sections shaped this node's prompts
	TokensIn   int             `json:"tokens_in,omitempty"`   // prompt tokens
	TokensOut  int             `json:"tokens_out,omitempty"`  // completion tokens
	StartedAt  string          `json:"started_at,omitempty"`  // "Apr 13 11:30:05"
	// StartedMs is the same instant in epoch milliseconds. StartedAt is to the
	// second, and a run's length is one of these subtracted from another.
	StartedMs int64 `json:"started_ms,omitempty"`
	// OperatorMessage is the human's injected query on an interjection node.
	OperatorMessage string `json:"operator_message,omitempty"`

	// Tools is what a planning node was shown, in the order it was shown them,
	// and Objective is the text they were ranked against. Set on executive
	// nodes only; every other node type leaves them empty.
	Tools     []string `json:"tools,omitempty"`
	Objective string   `json:"objective,omitempty"`
	// ToolNarrowing is how the registry became that list, step by step.
	//
	// Six things stand between the registry and the planner's prompt, and only
	// one of them removes a tool for being irrelevant. Four leave the list
	// untouched in the ordinary case and say nothing when they do, so a planner
	// shown fifty-four of fifty-four looks the same as one shown a chosen
	// fifty-four — and answering "why did it see them all" meant reading five
	// functions instead of one line.
	//
	// Each entry is "<step> <before>-><after><, why>", recorded whether or not
	// the step changed anything, because a step that changed nothing IS the
	// answer most of the time.
	ToolNarrowing []string `json:"tool_narrowing,omitempty"`
	// Decided is what a classifying node settled, as "<label>: <value>" lines.
	//
	// Set on preflight nodes. Its one-line summary says the lane, the rank and
	// the guidance, which is what a reader needs first — but the categories it
	// chose are what the tool index is then narrowed by, and they were visible
	// nowhere. A run showing every tool and a run showing a chosen few looked
	// the same, and the reason was in a field nothing rendered.
	Decided []string `json:"decided,omitempty"`
}

/*
 * Graph is a concurrency-safe DAG of investigation nodes.
 * desc: Thread-safe container for the investigation graph. Supports observer
 *       channels for live event streaming and monotonic node ID assignment.
 */
// ValidatorDef is a stored validation check from the architect's plan.
// The scheduler re-grafts these after reflector replans complete to verify
// that fixes actually worked, without needing a new LLM call.
type ValidatorDef struct {
	Name  string
	Check string
}

type Graph struct {
	mu    sync.RWMutex
	nodes map[string]*Node
	// caps tallies what the content caps cut during this run — see
	// budget_account.go. A run that was starved and a run that was not look
	// identical without it.
	caps capAccount

	// debug records what each stage produced, for tests that ask whether a
	// value reached a stage. Write-only: nothing in the engine reads it back and
	// no record reaches a model — see debugrecord.go.
	debug debugLog

	// payloadCap is how many characters one node's fields may take when a stage
	// reads them, resolved once from the deployed model's window. Zero keeps the
	// compiled floor, which is what a run with no model catalog gets.
	payloadCap int

	// evidenceCap is how much of one step's text a stage's tool message carries
	// beside its fields, resolved the same way. Zero keeps
	// toolapi.EvidenceBudget.
	evidenceCap int

	// shown is the part of the run's token account that the trace has put on a
	// node so far — see showTokens.
	shown shownTokens

	// order is the ids in the order they were added, which for a plan's steps
	// is the order the planner wrote them.
	//
	// The map above answers "which node is this" and cannot answer "what came
	// first" — Go randomises its iteration deliberately, so every reader that
	// walked it got a different order each run. Independent steps therefore
	// launched in no fixed order, and a reader of the run saw them in another.
	//
	// Kept rather than recovered. Node ids happen to be n1, n2, … so a reader
	// could sort them back, but that is reconstructing what was thrown away one
	// line earlier and it binds every reader to the shape of an id.
	order     []string
	counter   int
	round     int // which planning round nodes added now belong to; see BeginRound
	observer  chan<- DAGEvent
	SessionID string // conversation session for per-session state (blueprints + interfaces.json)

	// RunID identifies this run, and only this run. Distinct from the trigger's
	// correlation id, which identifies what CAUSED the run and is shared by
	// every attempt at it: an event that could not be acted on and is tried
	// again later is one cause and two runs, with two sets of actions and two
	// outcomes to record.
	RunID       string
	ProjectRoot string         // project root path set by the architect (e.g. "project/kaiju_webapp"); empty means legacy "project/"
	Validators  []ValidatorDef // architect-declared validation checks, stored for replay after replans
	Context     *ContextGate   // per-investigation context API; constructed at investigation start
	ActiveCards []string       // skill card keys selected by preflight; read by skill_guidance source and DAG-path callers
	// DirectAnswer is what the planner wrote when it planned no steps. It is the
	// planner's own prose, addressed to the stage it was told was downstream of
	// it — the EXECUTIVE prompt opens "You do not answer the user directly" — so
	// it reads as notes, in the third person, about the person who asked. It used
	// to be returned verbatim as the reply. Carried here so the aggregator can
	// say the same things to the reader they were written about.
	DirectAnswer string
	// NoStepReason is what the planner wrote when a re-plan added no step: its
	// reason, a question or a refusal. Not the answer — the steps that ran are
	// — but the person is told it, so a refusal can be answered.
	NoStepReason string
	Preflight    *PreflightResult // preflight result (mode/intent/skills/compute-mode); per-investigation, read by the planner
	replanLog    []string         // one compact line per completed replan round, for the reflector's ## History (mu-protected)
}

// AddReplanRecord appends a one-line record of a replan round, so a later
// reflection can see what earlier rounds already tried and not repeat a move
// that returned nothing / was blocked.
func (g *Graph) AddReplanRecord(s string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.replanLog = append(g.replanLog, s)
}

// ReplanRecords returns a copy of the per-round replan history.
func (g *Graph) ReplanRecords() []string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]string, len(g.replanLog))
	copy(out, g.replanLog)
	return out
}

/*
 * NewGraph creates an empty graph.
 * desc: Initializes a Graph with an empty node map and zero counter.
 * return: pointer to the new Graph.
 */
func NewGraph() *Graph {
	return &Graph{
		nodes: make(map[string]*Node),
	}
}

/*
 * SetObserver sets the channel that receives DAGEvents on state mutations.
 * desc: Assigns the observer channel used for live event streaming.
 *       Only one observer is supported; subsequent calls replace the previous one.
 * param: ch - channel to receive DAGEvent values.
 */
func (g *Graph) SetObserver(ch chan<- DAGEvent) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.observer = ch
}

/*
 * emit sends an event to the observer channel (non-blocking).
 * desc: Pushes a DAGEvent to the observer. Drops the event if the channel
 *       is full — dashboard streaming is non-critical. Must be called while
 *       g.mu is held (write lock).
 * param: evt - the DAGEvent to send.
 */
func (g *Graph) emit(evt DAGEvent) {
	if g.observer == nil {
		return
	}
	select {
	case g.observer <- evt:
	default: // drop if full — dashboard is non-critical
	}
}

/*
 * Snapshot returns a thread-safe snapshot of all nodes.
 * desc: Acquires a read lock and copies every node into a NodeInfo slice.
 * return: slice of NodeInfo pointers representing the current graph state.
 */
func (g *Graph) Snapshot() []*NodeInfo {
	g.mu.RLock()
	defer g.mu.RUnlock()
	infos := make([]*NodeInfo, 0, len(g.nodes))
	for _, id := range g.order {
		n, ok := g.nodes[id]
		if !ok {
			continue
		}
		infos = append(infos, g.nodeInfo(n))
	}
	return infos
}

/*
 * nodeInfo converts a Node to a serializable NodeInfo.
 * desc: Builds a JSON-safe snapshot of a single node including timing,
 *       truncated result, summary, params, actions, and error classification.
 *       Caller must hold the graph lock.
 * param: n - the Node to convert.
 * return: pointer to the populated NodeInfo.
 */
func (g *Graph) nodeInfo(n *Node) *NodeInfo {
	info := &NodeInfo{
		ID:        n.ID,
		Type:      n.Type.String(),
		State:     n.State.String(),
		Tag:       n.Tag,
		Tool:      n.ToolName,
		DependsOn: n.DependsOn,
		SpawnedBy: n.SpawnedBy,
		Retry:     n.Retry,
		Source:    n.Source,
	}
	// Interjection nodes carry the operator's query so the trace can show it
	// even before the reflection decision lands (Result is still empty then).
	if n.OperatorMessage != "" {
		info.OperatorMessage = n.OperatorMessage
	}
	if !n.StartedAt.IsZero() {
		end := n.EndedAt
		if end.IsZero() {
			end = time.Now()
		}
		info.Ms = end.Sub(n.StartedAt).Milliseconds()
		info.StartedAt = n.StartedAt.UTC().Format(llmTimeFormat)
		info.StartedMs = n.StartedAt.UnixMilli()
	}
	if n.Result != "" {
		info.ResultSize = len(n.Result)
		// Truncate result for frontend display (keep first 512 chars)
		if len(n.Result) <= 512 {
			info.Result = n.Result
		} else {
			info.Result = n.Result[:512] + "…"
		}
	}

	// The summary and the fields belong to the BODY, not to the text. They used
	// to be computed inside the guard above, so a step that returned fields and
	// no prose — or nothing at all — rendered as a row with a tick and nothing
	// else, which reads exactly like a step that worked.
	//
	// Prefer the typed body's own summary (reflection decision, compute files,
	// tool kind and status); RawTextBody is opaque, so it keeps the richer
	// nodeSummary heuristics.
	info.Payload = nodePayload(n)
	if n.Body != nil {
		if _, raw := n.Body.(RawTextBody); raw {
			info.Summary = nodeSummary(n)
		} else {
			info.Summary = n.Body.Summary()
		}
	} else if n.Result != "" {
		info.Summary = nodeSummary(n)
	}

	// A step that finished having produced nothing says so. Silence is the one
	// thing a reader cannot tell apart from success: no text, no size, nothing
	// to expand, and a tick. Only the steps that exist to produce something are
	// named this way — a stage that decides or plans is allowed to be quiet.
	if info.Summary == "" && info.Result == "" && len(info.Payload) == 0 &&
		n.State == StateResolved &&
		(n.Type == NodeTool || n.Type == NodeCompute || n.Type == NodeActuator) {
		info.Summary = "returned nothing"
	}
	if n.Params != nil {
		info.Params = compactParams(n.Params)
	}
	if len(n.Actions) > 0 {
		info.Actions = n.Actions
	}
	if len(n.Skills) > 0 {
		info.Skills = n.Skills
	}
	if n.TokensIn > 0 || n.TokensOut > 0 {
		info.TokensIn = n.TokensIn
		info.TokensOut = n.TokensOut
	}
	if n.NotUseful != "" && n.Error == nil {
		info.ErrType = "not_useful"
		info.Error = "not useful: " + n.NotUseful
	}
	if n.Error != nil {
		errStr := n.Error.Error()
		info.Error = errStr
		// A step skipped because an earlier step had nothing to give did not
		// fail: say so, and say why, rather than showing the wrapped error,
		// which reads "dependency injection failed: template on n12: …".
		var blocked *blockedByDep
		if n.State == StateSkipped && errors.As(n.Error, &blocked) {
			info.ErrType = "skipped"
			info.Error = "skipped: " + g.blockedReason(blocked)
			return info
		}
		// Classify error type
		if strings.HasPrefix(errStr, "gate:") {
			info.ErrType = "gate"
		} else if strings.HasPrefix(errStr, "clearance:") {
			info.ErrType = "clearance"
		} else if strings.Contains(errStr, "timed out") || strings.Contains(errStr, "deadline exceeded") {
			info.ErrType = "timeout"
		} else {
			info.ErrType = "exec"
		}
	}
	return info
}

// compactParams builds the short params line shown in the trace tree. It LEADS with
// the identifying value (a web_fetch's url, a web_search's query) so it survives the
// length cap — json.Marshal sorts keys alphabetically, which otherwise buries the
// url behind "focus" and the frontend shows only the tool name. Falls back to
// compact JSON for tools without a url/query.
func compactParams(params map[string]any) string {
	if u, ok := params["url"].(string); ok && u != "" {
		return capStr(u, 200)
	}
	if q, ok := params["query"].(string); ok && q != "" {
		return `"query":"` + capStr(q, 160) + `"`
	}
	if b, err := json.Marshal(params); err == nil {
		return capStr(string(b), 120)
	}
	return ""
}

// capStr caps s to n runes (rune-safe so it never splits a multi-byte char),
// appending an ellipsis when truncated.
func capStr(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

/*
 * nodeSummary generates a short human-readable summary from a node's result.
 * desc: For reflection/observer nodes, extracts decision + reason from JSON.
 *       For tool nodes, extracts the first meaningful line (title, status, etc).
 * param: n - the Node whose result to summarize.
 * return: a short summary string, or empty string if no result.
 */
func nodeSummary(n *Node) string {
	if n.Result == "" {
		return ""
	}

	// Reflection / interjection / observer — parse JSON decision
	if n.Type == NodeReflection || n.Type == NodeInterjection || n.Type == NodeObserver {
		var parsed struct {
			Decision string `json:"decision"`
			Action   string `json:"action"`
			Reason   string `json:"reason"`  // observer and interjection
			Summary  string `json:"summary"` // reflection
		}
		if TryParseLLMJSON(n.Result, &parsed) {
			decision := parsed.Decision
			if decision == "" {
				decision = parsed.Action
			}
			reason := parsed.Reason
			if reason == "" {
				reason = parsed.Summary
			}
			if len(reason) > 80 {
				reason = reason[:80] + "…"
			}
			if decision != "" && reason != "" {
				return decision + ": " + reason
			}
			if decision != "" {
				return decision
			}
		}
	}

	// Validator nodes — show clear PASS/FAIL with evidence
	if strings.HasPrefix(n.Tag, "verify_") || strings.HasPrefix(n.Tag, "revalidate_") {
		if n.State == StateFailed || n.Error != nil {
			errMsg := ""
			if n.Error != nil {
				errMsg = n.Error.Error()
			}
			if len(errMsg) > 100 {
				errMsg = errMsg[:100] + "…"
			}
			return "FAIL: " + errMsg
		}
		result := strings.TrimSpace(n.Result)
		if result == "" {
			return "FAIL: empty response"
		}
		if len(result) > 80 {
			result = result[:80] + "…"
		}
		return "PASS: " + result
	}

	// Tool nodes — try structured extraction, then first-line fallback
	r := n.Result

	// Try JSON: look for common summary fields
	if len(r) > 0 && (r[0] == '{' || r[0] == '[') {
		var obj map[string]any
		if json.Unmarshal([]byte(r), &obj) == nil {
			for _, key := range []string{"result", "output", "message", "status", "content", "title", "name"} {
				if v, ok := obj[key]; ok {
					if s, ok := v.(string); ok && s != "" {
						if len(s) > 80 {
							s = s[:80] + "…"
						}
						return s
					}
				}
			}
		}
	}

	// Skip HTTP status prefix if present (e.g. "HTTP 200 200 OK\n")
	if strings.HasPrefix(r, "HTTP ") {
		if idx := strings.Index(r, "\n"); idx > 0 {
			status := strings.TrimSpace(r[:idx])
			rest := strings.TrimSpace(r[idx+1:])
			// Look for a Title: line
			if strings.HasPrefix(rest, "Title: ") {
				if end := strings.Index(rest, "\n"); end > 0 {
					title := rest[7:end]
					if len(title) > 60 {
						title = title[:60] + "…"
					}
					return status + " — " + title
				}
				title := rest[7:]
				if len(title) > 60 {
					title = title[:60] + "…"
				}
				return status + " — " + title
			}
			if len(status) > 80 {
				status = status[:80] + "…"
			}
			return status
		}
	}

	// Generic: first non-empty line
	for _, line := range strings.SplitN(r, "\n", 5) {
		line = strings.TrimSpace(line)
		if line != "" {
			if len(line) > 80 {
				line = line[:80] + "…"
			}
			return line
		}
	}
	return ""
}

/*
 * SnapshotNode returns a serializable snapshot of a single node.
 * desc: Looks up a node by ID and returns its NodeInfo representation.
 * param: id - the node ID to look up.
 * return: pointer to NodeInfo, or nil if the node is not found.
 */
func (g *Graph) SnapshotNode(id string) *NodeInfo {
	g.mu.RLock()
	defer g.mu.RUnlock()
	n, ok := g.nodes[id]
	if !ok {
		return nil
	}
	return g.nodeInfo(n)
}

/*
 * AddNode inserts a node with StatePending and assigns a monotonic ID.
 * desc: Adds the node to the graph, sets its state to pending, assigns
 *       a unique "nN" ID, and emits an "add" event.
 * param: n - the Node to insert.
 * return: the assigned node ID string.
 */
func (g *Graph) AddNode(n *Node) string {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.counter++
	n.ID = fmt.Sprintf("n%d", g.counter)
	n.State = StatePending
	n.Round = g.round
	g.nodes[n.ID] = n
	g.order = append(g.order, n.ID)
	g.emit(DAGEvent{Type: "add", NodeID: n.ID, Node: g.nodeInfo(n)})
	return n.ID
}

/*
 * BeginRound starts a new planning round.
 * desc: Nodes added from here on carry the new number, so a stage reading the
 *       run can tell what it just did from what it did earlier. Without it every
 *       step of a long run is presented as equally current, and a problem solved
 *       in the first round is still described as the situation in the fifth.
 *
 *       Called once where the round counter moves. Nothing else sets it, and a
 *       run that never replans leaves every node in round 0.
 */
func (g *Graph) BeginRound() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.round++
}

/*
 * Round reports the round a graph is currently adding nodes in.
 */
/*
 * PreflightThinking is whether the router judged this turn worth reasoning
 * about, or WantAuto when it had no opinion or never ran.
 * desc: Under the lock, like every other read of a field the scheduler writes.
 * return: the judgement.
 */
func (g *Graph) PreflightThinking() llm.Want {
	if g == nil {
		return llm.WantAuto
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.Preflight == nil {
		return llm.WantAuto
	}
	return g.Preflight.Thinking
}

func (g *Graph) Round() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.round
}

/*
 * Get returns a node by ID (nil if not found).
 * desc: Thread-safe lookup of a node. Caller must not mutate the returned node.
 * param: id - the node ID to look up.
 * return: pointer to the Node, or nil.
 */
func (g *Graph) Get(id string) *Node {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.nodes[id]
}

/*
 * ReadyNodes returns pending nodes whose dependencies are all resolved or skipped.
 * desc: Scans all pending nodes and returns those whose every dependency
 *       has reached a terminal state.
 * return: slice of Node pointers that are ready to fire.
 */
/*
 * SiblingCalls returns every call to one tool in one planning round.
 * desc: The set a reply can be judged against. Bounded by the round because a
 *       re-plan asks a different question — comparing this round's calls with
 *       the last round's would compare answers to two questions.
 * param: toolName - the tool they all ran.
 * param: round - the planning round.
 * return: the calls, in the order they were planned.
 */
func (g *Graph) SiblingCalls(toolName string, round int) []*Node {
	g.mu.RLock()
	defer g.mu.RUnlock()

	var out []*Node
	for _, id := range g.order {
		n, ok := g.nodes[id]
		if !ok || n.Type != NodeTool || n.ToolName != toolName || n.Round != round {
			continue
		}
		out = append(out, n)
	}
	return out
}

func (g *Graph) ReadyNodes() []*Node {
	g.mu.RLock()
	defer g.mu.RUnlock()

	var ready []*Node
	for _, id := range g.order {
		n, ok := g.nodes[id]
		if !ok || n.State != StatePending {
			continue
		}
		allDepsReady := true
		for _, depID := range n.DependsOn {
			dep, ok := g.nodes[depID]
			if !ok || !dep.IsTerminal() {
				allDepsReady = false
				break
			}
		}
		if allDepsReady {
			ready = append(ready, n)
		}
	}
	return ready
}

/*
 * HasPendingDependents returns true if any pending node lists nodeID in its
 * DependsOn. Used to decide whether a failed node should use the retry proxy
 * pattern (hold open for dependents) or just fail normally.
 */
func (g *Graph) HasPendingDependents(nodeID string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, n := range g.nodes {
		if n.State != StatePending {
			continue
		}
		for _, dep := range n.DependsOn {
			if dep == nodeID {
				return true
			}
		}
	}
	return false
}

/*
 * PruneBranch marks all transitive dependents of nodeID as StateSkipped.
 * desc: BFS traversal from nodeID outward, skipping every pending node
 *       that directly or transitively depends on the failed node.
 * param: nodeID - the root node whose dependents should be skipped.
 * return: the tags of the nodes that were skipped, for the caller to report.
 *         A caller that says what did not run saves the reflector working it
 *         out from an absence.
 */
func (g *Graph) PruneBranch(nodeID string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()

	// BFS through dependents
	var skipped []string
	queue := []string{nodeID}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		for _, n := range g.nodes {
			if n.State != StatePending {
				continue
			}
			for _, dep := range n.DependsOn {
				if dep == current {
					n.State = StateSkipped
					skipped = append(skipped, n.Tag)
					g.emit(DAGEvent{Type: "node", NodeID: n.ID, Node: g.nodeInfo(n)})
					queue = append(queue, n.ID)
					break
				}
			}
		}
	}
	return skipped
}

/*
 * SetState updates a node's state.
 * desc: Sets the node's lifecycle state and emits a "node" event.
 *       Only the scheduler should call this.
 * param: nodeID - the ID of the node to update.
 * param: state - the new NodeState value.
 */
func (g *Graph) SetState(nodeID string, state NodeState) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n, ok := g.nodes[nodeID]; ok {
		n.State = state
		g.emit(DAGEvent{Type: "node", NodeID: n.ID, Node: g.nodeInfo(n)})
	}
}

// A trace has to show what a tool returned, and a tool that returns a page
// returns more than a trace can hold — so values are shortened and the shape is
// not.
//
// 4000 per value, not 400: the same values are the tool results every stage
// reads, and a fetched page's summary runs to about 3,500 characters. At 400 the
// Horizons documentation summary reached the planner as its first and last 200
// characters, the parameter list in between was lost, and the planner guessed
// parameters six times (run ea4397c6, 2026-11-12).
const (
	payloadValueChars = 4000  // per string value
	payloadWholeChars = 12000 // the whole structure, after shortening
)

/*
 * nodePayload renders a node's own fields for the trace.
 * desc: The trace carried only the rendered evidence text, cut at 512
 *       characters. A tool whose evidence is short showed every field. A tool
 *       whose evidence is long showed the opening of one value and none of its
 *       other fields, so a file it had written was invisible to anyone reading
 *       the run. Which fields a reader can see should not depend on how much
 *       text one of them happens to hold, so every field is sent and long
 *       values are cut rather than the structure around them.
 *
 *       The work is the body's own — see NodeBody.Payload. It was written here
 *       first, for the trace, while the stages that needed the same fields had
 *       no way to ask for them. This is now the trace asking the same question
 *       every stage asks, in the same place.
 * param: n - the node whose body to render
 * return: the fields as JSON, or nil when there is no body or it will not marshal
 */
func nodePayload(n *Node) json.RawMessage {
	if n == nil || n.Body == nil {
		return nil
	}
	return n.Body.Payload()
}

// payloadCapper is a body whose payload cap can be raised past the compiled
// floor for a deployment with a window to spare. A body without one keeps the
// floor, which is what every body had before there was a budget to ask.
type payloadCapper interface {
	payloadWithin(cap int) (json.RawMessage, int)
}

/*
 * payloadOf renders a body's fields against this run's payload cap.
 * desc: The cap the deployment resolved, not the compiled floor — the floor is
 *       what a deployment with no model catalog gets, and a 128K model should
 *       not lose a payload sized for an 8K one.
 *
 *       A dropped payload is recorded. It is the quietest loss in the engine: a
 *       step that returned fields returns none, the stage downstream reads the
 *       prose instead, and nothing anywhere says a value was lost.
 * param: b - the body to render.
 * return: the fields as JSON, or nil when there are none or they did not fit.
 */
func (g *Graph) payloadOf(b NodeBody) json.RawMessage {
	out, needed := g.payloadSized(b)
	if out == nil && needed > 0 {
		g.recordCut("payload", needed, 0)
	}
	return out
}

// payloadSized is payloadOf without the tally: the fields as a stage receives
// them, and the size they needed when they were dropped for being too large.
func (g *Graph) payloadSized(b NodeBody) (json.RawMessage, int) {
	if b == nil {
		return nil, 0
	}
	capper, ok := b.(payloadCapper)
	if !ok {
		return b.Payload(), 0
	}
	cap := payloadWholeChars
	if g != nil && g.payloadCap > cap {
		cap = g.payloadCap
	}
	return capper.payloadWithin(cap)
}

/*
 * textBesideFields is a step's text, for a tool message that carries its fields.
 * desc: A tool that declares fields and also writes text keeps the text in
 *       Content and the fields in Data: web_fetch's page, web_research's
 *       sources read. StepResults used to send the fields alone whenever there
 *       were any, so the page itself never reached a stage that reads the run
 *       through tool messages. The replan reads it only that way. On run
 *       a9489bca (2026-11-16) the planner saw web_research's list of sources
 *       and their sizes, and saw the text only because a failed compute had
 *       carried it in its arguments.
 *
 *       Empty when the text is one of the fields already (a command whose
 *       stdout is all it printed), when there is no text, or when the step did
 *       not finish ok: a failure's output is written by stepResultContent from
 *       the error and the fields.
 * param: b - the step's body.
 * param: payload - the fields as the stage receives them.
 * return: the text, cut to the evidence budget, and whether it was cut.
 */
func (g *Graph) textBesideFields(b NodeBody, payload json.RawMessage) (string, bool) {
	tm, ok := b.(toolMessageBody)
	if !ok || tm.msg.Status != toolapi.StatusOK || strings.TrimSpace(tm.msg.Content) == "" {
		return "", false
	}
	var obj map[string]any
	if json.Unmarshal(payload, &obj) == nil {
		for _, v := range obj {
			if s, ok := v.(string); ok && s == tm.msg.Content {
				return "", false
			}
		}
	}
	text := tm.msg.Content + tm.handleLine()
	budget := toolapi.EvidenceBudget
	if g != nil && g.evidenceCap > budget {
		budget = g.evidenceCap
	}
	if len(text) <= budget {
		return text, false
	}
	return Text.TruncateEvidenceTo(text, budget), true
}

/*
 * outputInToolMessage reports whether the tool message a stage is given for
 * this step (StepResults, then stepResultContent) holds the step's output — the
 * text node_returns writes, n.Result — whole.
 * desc: Three cases, each an exact match, so nothing is judged by likeness:
 *       - no fields reach the stage: the tool message is the output itself;
 *       - the output is the fields (a tool with no text): the fields reach the
 *         stage uncut;
 *       - the output is the tool's text and the text is one of its fields,
 *         uncut (a command whose stdout is all it printed). A file the text
 *         names in a line of its own (handleLine) is a field too.
 *       Anything else — text the fields do not hold, a field cut on the way —
 *       is not held whole.
 * param: n - a resolved step.
 * return: true when the tool message holds the output whole.
 */
func (g *Graph) outputInToolMessage(n *Node) bool {
	if n == nil || n.Body == nil || n.Result == "" || n.Body.Evidence() != n.Result {
		return false
	}
	payload, _ := g.payloadSized(n.Body)
	if payload == nil {
		return true // the tool message is the output itself
	}
	// The text rides beside the fields (textBesideFields), so the tool message
	// holds it whole unless that text had to be cut.
	if text, cut := g.textBesideFields(n.Body, payload); text != "" && !cut {
		if tm, ok := n.Body.(toolMessageBody); ok && n.Result == tm.msg.Content+tm.handleLine() {
			return true
		}
	}
	var fields any
	if json.Unmarshal(payload, &fields) != nil {
		return false
	}
	var output any
	if json.Unmarshal([]byte(n.Result), &output) == nil && reflect.DeepEqual(output, fields) {
		return true
	}
	tm, ok := n.Body.(toolMessageBody)
	if !ok || tm.msg.Status != toolapi.StatusOK || tm.msg.Content == "" ||
		n.Result != tm.msg.Content+tm.handleLine() {
		return false
	}
	obj, ok := fields.(map[string]any)
	if !ok {
		return false
	}
	for _, v := range obj {
		if s, ok := v.(string); ok && s == tm.msg.Content {
			return true
		}
	}
	return false
}

/*
 * failureInToolMessage reports whether the tool message a stage is given for
 * this failed step (StepResults, then stepResultContent) holds what the step
 * printed, whole.
 * desc: The "### Failed" list wrote every failure's output again beside its
 *       tool message: on run 798fce9d (2026-11-16) the planner's last call
 *       carried 12,000 characters of tracebacks it also had as tool results.
 *       Each text is matched exactly against the tool message's own strings —
 *       the error and every field as the stage receives them — so a stream the
 *       payload cap shortened is not held whole and is still written out.
 *       - a command: its stderr and its stdout, each one;
 *       - anything else: the failure's detail as extractFailureDetail writes it.
 * param: n - a failed step.
 * return: true when the tool message holds the output whole.
 */
func (g *Graph) failureInToolMessage(n *Node) bool {
	if n == nil {
		return false
	}
	var held []string
	if n.Error != nil {
		held = append(held, n.Error.Error())
	}
	if n.Body != nil {
		payload, _ := g.payloadSized(n.Body)
		if payload == nil {
			held = append(held, n.Body.Evidence())
		} else {
			var fields any
			if json.Unmarshal(payload, &fields) != nil {
				return false
			}
			held = appendStrings(held, fields)
		}
	}
	holds := func(text string) bool {
		text = strings.TrimSpace(text)
		if text == "" {
			return true
		}
		for _, h := range held {
			if strings.Contains(h, text) {
				return true
			}
		}
		return false
	}
	if d, ok := commandData(n); ok {
		return holds(d.Stderr) && holds(d.Stdout)
	}
	return holds(extractFailureDetail(n))
}

// appendStrings adds every string value inside v to out.
func appendStrings(out []string, v any) []string {
	switch t := v.(type) {
	case string:
		out = append(out, t)
	case map[string]any:
		for _, inner := range t {
			out = appendStrings(out, inner)
		}
	case []any:
		for _, inner := range t {
			out = appendStrings(out, inner)
		}
	}
	return out
}

/*
 * shortenPayloadValues walks a decoded payload and cuts long strings, leaving
 * every key, every nesting level and every list length as they were. What is
 * lost is the middle of a long value; what survives is which fields exist, and
 * both ends of each one.
 *
 * Both ends, because the end is where a failure says what it was. The bash tool
 * already keeps the head and the tail of stderr for exactly that reason — its
 * comment records that a head-only cut left "Traceback (most recent call last):"
 * with no error type under it — and this function then re-cut the same string
 * head-only and threw that tail away again.
 *
 * A real trace: a step that computed the solar system barycenter printed its
 * results, then raised TypeError on a trailing line. Its stderr was a download
 * progress bar followed by the traceback, and what reached the trace was 400
 * characters of progress bar. The reflector had the error and concluded
 * correctly; an operator reading the trace saw a failed node with no cause.
 *
 * The budget is unchanged, only split. A value short enough to keep is still
 * untouched, and the marker still says how long the whole thing was.
 */
func shortenPayloadValues(v any, max int) any {
	switch t := v.(type) {
	case string:
		if len(t) <= max {
			return t
		}
		// Split the same budget rather than widening it: a trace that grew to
		// keep tails would be cut somewhere else instead, by payloadWholeChars,
		// which drops a payload whole rather than shortening it.
		head := max / 2
		tail := max - head
		// Runes, not bytes. Cutting mid-character leaves a replacement glyph in
		// the middle of a path or a Japanese message, and json.Marshal happily
		// carries it to a reader who cannot tell it from the data.
		r := []rune(t)
		if len(r) <= head+tail {
			return t
		}
		return string(r[:head]) + fmt.Sprintf("… (%d chars) …", len(t)) + string(r[len(r)-tail:])
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, inner := range t {
			out[k] = shortenPayloadValues(inner, max)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, inner := range t {
			out[i] = shortenPayloadValues(inner, max)
		}
		return out
	}
	return v
}

/*
 * SetResult sets a node's result and marks it resolved.
 * desc: Records the result string, transitions state to StateResolved,
 *       stamps EndedAt, and emits a "node" event.
 * param: nodeID - the ID of the node to update.
 * param: result - the result string from tool execution.
 */
func (g *Graph) SetResult(nodeID, result string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n, ok := g.nodes[nodeID]; ok {
		n.Result = result
		n.Body = RawText(result)
		n.State = StateResolved
		n.EndedAt = time.Now()
		g.recordNodeLocked(n)
		g.emit(DAGEvent{Type: "node", NodeID: n.ID, Node: g.nodeInfo(n)})
	}
}

/*
 * SetBody sets a node's typed body and marks it resolved.
 * desc: Records the typed NodeBody, keeps Result as a cached render (Evidence)
 *       of it for the frontend/persistence contract during the typed-body
 *       migration, transitions state to StateResolved, stamps EndedAt, and
 *       emits a "node" event.
 * param: nodeID - the ID of the node to update.
 * param: body - the typed output produced by the node.
 */
/*
 * SetParam writes one of a node's parameters.
 * desc: The graph's lock, for the same reason every other setter takes it: a
 *       node's Params is read under RLock by nodeInfo, which every broadcast
 *       goes through, and written here.
 *
 *       The twotime retry rewrites a failed command in place and used to assign
 *       into the map directly from its own goroutine. A retry firing while the
 *       trace was being rendered tore the read — a narrow window, which is why
 *       it survived, and a real one: the race detector catches it on the
 *       envelope-retry test.
 * param: nodeID - the node to write to.
 * param: key - the parameter name.
 * param: value - what to set it to.
 */
/*
 * SetRetry records which retry tier has run for a node.
 * desc: Under the lock, like every other node mutation — a retry runs on its
 *       own goroutine while the trace is being rendered.
 * param: nodeID - the node that was retried.
 * param: tier - "blind" or "twotime".
 */
func (g *Graph) SetRetry(nodeID, tier string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n, ok := g.nodes[nodeID]; ok {
		n.Retry = tier
	}
}

/*
 * HoldUntil delays a node's next attempt.
 * desc: Through the graph because the scheduler sets it while the node's own
 *       goroutine and the trace read the node — see Graph.SetParam for the race
 *       this shape avoids.
 * param: nodeID - the node to hold.
 * param: d - how long from now. Zero or less is a no-op.
 */
func (g *Graph) HoldUntil(nodeID string, d time.Duration) {
	if d <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if n, ok := g.nodes[nodeID]; ok {
		n.NotBefore = time.Now().Add(d)
	}
}

/*
 * holdFor reports how long a node must still wait before running.
 * return: the remaining wait, or zero when there is none.
 */
func (g *Graph) holdFor(nodeID string) time.Duration {
	g.mu.RLock()
	defer g.mu.RUnlock()
	n, ok := g.nodes[nodeID]
	if !ok || n.NotBefore.IsZero() {
		return 0
	}
	return time.Until(n.NotBefore)
}

func (g *Graph) SetParam(nodeID, key string, value any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	n, ok := g.nodes[nodeID]
	if !ok {
		return
	}
	if n.Params == nil {
		n.Params = map[string]any{}
	}
	n.Params[key] = value
}

/*
 * Param reads one of a node's parameters.
 * desc: The other half of SetParam. A caller reading a parameter it may be
 *       racing a retry for takes the lock rather than indexing the map.
 * param: nodeID - the node to read from.
 * param: key - the parameter name.
 * return: the value and whether it was there.
 */
func (g *Graph) Param(nodeID, key string) (any, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	n, ok := g.nodes[nodeID]
	if !ok || n.Params == nil {
		return nil, false
	}
	v, ok := n.Params[key]
	return v, ok
}

func (g *Graph) SetBody(nodeID string, body NodeBody) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n, ok := g.nodes[nodeID]; ok {
		n.Body = body
		n.Result = body.Evidence()
		n.State = StateResolved
		n.EndedAt = time.Now()
		g.recordNodeLocked(n)
		g.emit(DAGEvent{Type: "node", NodeID: n.ID, Node: g.nodeInfo(n)})
	}
}

/*
 * SetError sets a node's error and marks it failed.
 * desc: Records the error, transitions state to StateFailed,
 *       stamps EndedAt, and emits a "node" event.
 * param: nodeID - the ID of the node to update.
 * param: err - the error from tool execution.
 */
func (g *Graph) SetError(nodeID string, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n, ok := g.nodes[nodeID]; ok {
		n.Error = err
		n.State = StateFailed
		n.EndedAt = time.Now()
		g.recordNodeLocked(n)
		g.emit(DAGEvent{Type: "node", NodeID: n.ID, Node: g.nodeInfo(n)})
	}
}

/*
 * SetBlocked marks a node as skipped, keeping the reason it never ran.
 * desc: A step whose dependency failed without leaving anything to read did
 *       not fail — nothing about it was attempted. SetError would record it as
 *       a failure, which reports one broken step twice and gives the reflector
 *       and the aggregator a second thing to explain. The reason is kept on the
 *       node so the trace still says why the step did not run.
 * param: nodeID - the node that never ran.
 * param: reason - what blocked it.
 */
func (g *Graph) SetBlocked(nodeID string, reason error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n, ok := g.nodes[nodeID]; ok {
		n.Error = reason
		n.State = StateSkipped
		n.EndedAt = time.Now()
		g.emit(DAGEvent{Type: "node", NodeID: n.ID, Node: g.nodeInfo(n)})
	}
}

/*
 * AddChild records that parentID spawned childID.
 * desc: Appends childID to the parent node's Children slice.
 * param: parentID - the ID of the parent node.
 * param: childID - the ID of the child node.
 */
/*
 * WaitAlsoOn makes pending nodes that read a field off parentID wait for childID.
 * desc: A field a node produces AFTER it resolves cannot be read by a dependent
 *       that becomes ready the moment it resolves. compute is the case: it
 *       resolves, an exec child is grafted to run the script it wrote, and only
 *       when that child finishes is its stdout merged onto the parent as
 *       `output`. A step wired to ${node.<compute>.output} depends on the
 *       compute node, so it and the child become ready together and the step can
 *       be dispatched first — reading a field that has not arrived and failing
 *       with "field \"output\" absent".
 *
 *       Adding the child as a second dependency lets the graph do the ordering,
 *       with no waiting, retrying or new state. Only nodes that actually name
 *       the field are touched, so anything else keeps the dependencies it had.
 * param: parentID - the node producing the field late
 * param: childID - the node whose completion produces it
 * param: field - the field name those dependents must wait for
 * return: the ids of the nodes given the extra dependency
 */
func (g *Graph) WaitAlsoOn(parentID, childID, field string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()

	var waited []string
	for id, n := range g.nodes {
		if id == childID || n.State != StatePending || !slices.Contains(n.DependsOn, parentID) {
			continue
		}
		if slices.Contains(n.DependsOn, childID) {
			continue
		}
		for _, ref := range FindRefs(n.Params) {
			if ref.Type != "node" || ref.NodeID != parentID || len(ref.Path) == 0 || ref.Path[0] != field {
				continue
			}
			n.DependsOn = append(n.DependsOn, childID)
			waited = append(waited, id)
			break
		}
	}
	sort.Strings(waited)
	return waited
}

/*
 * AlsoWaitFor makes every pending node that already waits on any of afterIDs
 * wait on each of newIDs too.
 * desc: For nodes grafted after the ones they must follow. WaitAlsoOn does this
 *       for a node that reads a named field through a template, which is how the
 *       shallow path orders its exec child. The architect's run and check nodes
 *       are referenced by nobody — they carry literal commands — so there is no
 *       field to match on, and the relation needed here is plainer: whatever was
 *       waiting for the coders must also wait for what runs their output.
 * param: afterIDs - the already-grafted nodes to look for in DependsOn.
 * param: newIDs - the newly grafted nodes to add.
 * return: the ids of the nodes that gained a dependency.
 */
func (g *Graph) AlsoWaitFor(afterIDs, newIDs []string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()

	after := make(map[string]bool, len(afterIDs))
	for _, id := range afterIDs {
		after[id] = true
	}
	isNew := make(map[string]bool, len(newIDs))
	for _, id := range newIDs {
		isNew[id] = true
	}

	var changed []string
	for id, n := range g.nodes {
		if n.State != StatePending || isNew[id] {
			continue
		}
		waits := false
		for _, dep := range n.DependsOn {
			if after[dep] {
				waits = true
				break
			}
		}
		if !waits {
			continue
		}
		added := false
		for _, nid := range newIDs {
			if !slices.Contains(n.DependsOn, nid) {
				n.DependsOn = append(n.DependsOn, nid)
				added = true
			}
		}
		if added {
			changed = append(changed, id)
		}
	}
	sort.Strings(changed)
	return changed
}

func (g *Graph) AddChild(parentID, childID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n, ok := g.nodes[parentID]; ok {
		n.Children = append(n.Children, childID)
	}
}

/*
 * NodeCount returns the total number of nodes.
 * desc: Thread-safe count of all nodes in the graph regardless of state.
 * return: the number of nodes.
 */
func (g *Graph) NodeCount() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.nodes)
}

/*
 * ReflectionStats counts the points a run stopped to reconsider, and how many
 * of those went on to do more work.
 * desc: A reflection did more work when it has children — whatever was grafted
 *       after it. The second return was called `replans`, which is a different
 *       thing in this package: a replan is one kind of follow-up, and the
 *       count includes the others.
 * return: reflections - reflection and interjection nodes.
 * return: followUps - how many of those grafted further work.
 */
func (g *Graph) ReflectionStats() (reflections, followUps int) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, n := range g.nodes {
		if n.Type == NodeReflection || n.Type == NodeInterjection {
			reflections++
			if len(n.Children) > 0 {
				followUps++
			}
		}
	}
	return
}

/*
 * AllDone returns true when no nodes are pending or running.
 * desc: Checks whether every node in the graph has reached a terminal state.
 * return: true if all nodes are resolved, failed, or skipped.
 */
func (g *Graph) AllDone() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, n := range g.nodes {
		if n.State == StatePending || n.State == StateRunning {
			return false
		}
	}
	return true
}

/*
 * ResolvedResultsSoFar returns resolved results from tool and reflection nodes.
 * desc: Used by reflection checkpoints to see all evidence gathered so far.
 *       Results are keyed by tag or tool name, with deduplication suffixes.
 * return: map of label to truncated result string.
 */
/*
 * ResolvedResultsByRound splits the resolved results into what the current
 * planning round produced and what earlier rounds did.
 * desc: Same results and the same labels as ResolvedResultsSoFar, in two maps
 *       instead of one, so a stage describing the run can say which of it is
 *       the situation now and which is how it got here. Presenting them as one
 *       list is how a step from the first round goes on being read as the
 *       current state for the rest of the run.
 * return: this round's results, and every earlier round's.
 */
func (g *Graph) ResolvedResultsByRound() (current, earlier map[string]string) {
	current, earlier, _, _ = g.resolvedResultsByRoundInOrder()
	return current, earlier
}

// resolvedResultsByRoundInOrder is ResolvedResultsByRound with each map's
// labels in graph order, for a prompt that lists them.
func (g *Graph) resolvedResultsByRoundInOrder() (current, earlier map[string]string, currentOrder, earlierOrder []string) {
	round := g.Round()
	current, earlier = map[string]string{}, map[string]string{}
	nodes, order := g.resolvedResultNodesInOrder()
	for _, label := range order {
		n := nodes[label]
		if n.Round < round {
			earlier[label] = n.Result
			earlierOrder = append(earlierOrder, label)
		} else {
			current[label] = n.Result
			currentOrder = append(currentOrder, label)
		}
	}
	return current, earlier, currentOrder, earlierOrder
}

func (g *Graph) ResolvedResultsSoFar() map[string]string {
	g.mu.RLock()
	defer g.mu.RUnlock()

	results := make(map[string]string)
	for _, id := range g.order {
		n, ok := g.nodes[id]
		if !ok {
			continue
		}
		if n.State != StateResolved {
			continue
		}
		// Only tool and compute results — skip reflections, micro-planners,
		// aggregators, observers. The Type check above already excludes
		// them (they're NodeReflection/NodeObserver/etc., not NodeTool).
		// The old `n.Source == "builtin"` filter was dead weight that
		// accidentally excluded web_search / bash / file_read / web_fetch
		// results — the primary evidence — from every reflector and
		// aggregator call. Removed 2026-04-18.
		if n.Type != NodeTool && n.Type != NodeCompute {
			continue
		}
		if n.NotUseful != "" {
			continue // judged not useful: not evidence
		}
		// Label with tool and key param for clarity
		label := formatNodeLabel(n)
		if _, exists := results[label]; exists {
			label = fmt.Sprintf("%s (%s)", label, n.ID)
		}
		results[label] = n.Result
	}
	return results
}

/*
 * resolvedResultNodes is the labelling ResolvedResultsSoFar does, keeping the
 * node so a caller can ask it something the result text cannot answer.
 * desc: Same rule for which nodes count and the same labels, written once so
 *       the two readers cannot disagree about either.
 * return: label to node, for every resolved tool or compute node.
 */
/*
 * Arcs returns what each arc of the run produced, oldest first.
 * desc: One entry per planning round that got as far as running something, so a
 *       stage reads what the arcs before it did rather than what another stage
 *       said about them. Rounds that ran nothing are skipped — an assistant
 *       turn declaring no calls is not a legal message.
 * return: the arcs, oldest first, or nil for a run that has done nothing.
 */
func (g *Graph) Arcs() [][]StepResult {
	if g == nil {
		return nil
	}
	var arcs [][]StepResult
	for round := 0; round <= g.Round(); round++ {
		if steps := g.StepResults(round); len(steps) > 0 {
			arcs = append(arcs, steps)
		}
	}
	return arcs
}

// StepResult is one step of an arc, as data: the call that was made and what
// came back.
//
// It is what a stage is GIVEN, as opposed to what it reads. A stage receiving
// these can wire the next step to a value; a stage receiving the rendered text
// can only read about one, which is how a path that was correct and on disk
// reached the planner as a placeholder somebody had retyped.
//
// Name is the step's own name, the one a reference addresses it by. Positions
// restart with every arc; a name does not.
type StepResult struct {
	NodeID  string          // the graph's id, unique for a call id
	Tool    string          // what was called
	Name    string          // the step's name — what a reference addresses
	Params  map[string]any  // what it was called with
	Payload json.RawMessage // what it returned, as fields. Nil for a body with none.
	Content string          // what it returned as text, for a tool that has only text
	Err     string          // why it failed, empty when it did not
	// NotUseful is why its output was judged not useful, empty when it was not.
	NotUseful string
}

/*
 * StepResults returns the steps of one arc, in the order they were created.
 * desc: Tool and compute nodes only — the steps a plan asked for. Reflections,
 *       observers and debuggers are stages reasoning about the run, not results
 *       of it, and a stage reading this wants what the run produced.
 *
 *       Failed steps are included. A stage deciding what to do next needs the
 *       failures more than the successes, and a step that failed still says
 *       what it was called with.
 * param: round - the arc to return. Negative returns every arc.
 * return: the steps, in creation order.
 */
/*
 * FinishedStep finds a step this run has already run, by the name a plan gave
 * it.
 * desc: Positions restart with every plan, so a reference can only address
 *       steps in the plan being written. A name does not restart — the run
 *       keeps every node it ever made — so a name is the one handle that still
 *       reaches a finished step, and this is what turns it back into a node.
 *
 *       The newest wins. A name used twice means the same work was planned
 *       again, and a reference written after both was written by a planner
 *       reading the later one's result. A node that RESOLVED wins over a newer
 *       one that did not, because a failed step has no value to read and
 *       reaching further back for one is better than resolving to nothing.
 *
 *       Only steps a plan can name: the run also grafts nodes of its own —
 *       "reflect", "operator", "debug_1" — and those are not the planner's
 *       vocabulary.
 * param: name - the tag a plan gave the step.
 * return: the node's id and its round, and whether one was found.
 */
func (g *Graph) FinishedStep(name string) (id string, round int, found bool) {
	if g == nil || name == "" {
		return "", 0, false
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	bestResolved, bestAny := -1, -1
	var idResolved, idAny string
	for _, nid := range g.order {
		n, ok := g.nodes[nid]
		if !ok || n.Tag != name {
			continue
		}
		if n.Type != NodeTool && n.Type != NodeCompute {
			continue
		}
		if n.Round >= bestAny {
			bestAny, idAny = n.Round, nid
		}
		if n.State == StateResolved && n.Round >= bestResolved {
			bestResolved, idResolved = n.Round, nid
		}
	}
	if idResolved != "" {
		return idResolved, bestResolved, true
	}
	if idAny != "" {
		return idAny, bestAny, true
	}
	return "", 0, false
}

func (g *Graph) StepResults(round int) []StepResult {
	g.mu.RLock()
	defer g.mu.RUnlock()

	var nodes []*Node
	for _, id := range g.order {
		n, ok := g.nodes[id]
		if !ok {
			continue
		}
		if n.Type != NodeTool && n.Type != NodeCompute {
			continue
		}
		if n.State != StateResolved && n.State != StateFailed {
			continue
		}
		if round >= 0 && n.Round != round {
			continue
		}
		nodes = append(nodes, n)
	}

	out := make([]StepResult, 0, len(nodes))
	for _, n := range nodes {
		r := StepResult{
			NodeID: n.ID,
			Tool:   n.ToolName,
			Name:   n.Tag,
			Params: n.Params,
		}
		// A step the planner left unnamed is addressed by its id, so a
		// reference always has something to name.
		if r.Name == "" {
			r.Name = n.ID
		}
		if n.Body != nil {
			r.Payload = g.payloadOf(n.Body)
			if r.Payload == nil {
				r.Content = n.Body.Evidence()
			} else {
				r.Content, _ = g.textBesideFields(n.Body, r.Payload)
			}
		}
		if n.Error != nil {
			r.Err = n.Error.Error()
		}
		r.NotUseful = n.NotUseful
		out = append(out, r)
	}
	return out
}

func (g *Graph) resolvedResultNodes() map[string]*Node {
	out, _ := g.resolvedResultNodesInOrder()
	return out
}

/*
 * resolvedResultNodesInOrder is resolvedResultNodes with its labels in the
 * order the steps were added to the graph.
 * desc: A map is read back in a different order every time, so a prompt section
 *       written by ranging over one lists the same results in a new order on
 *       every call. That defeats a provider's prompt cache, which matches only
 *       up to the first character that differs, and makes two calls on the
 *       same material read differently.
 * return: the label-to-node map, and its labels in graph order.
 */
func (g *Graph) resolvedResultNodesInOrder() (map[string]*Node, []string) {
	g.mu.RLock()
	defer g.mu.RUnlock()

	out := make(map[string]*Node)
	var order []string
	for _, id := range g.order {
		n, ok := g.nodes[id]
		if !ok {
			continue
		}
		if n.State != StateResolved {
			continue
		}
		if n.Type != NodeTool && n.Type != NodeCompute {
			continue
		}
		if n.NotUseful != "" {
			continue // judged not useful: not evidence
		}
		label := formatNodeLabel(n)
		if _, exists := out[label]; exists {
			label = fmt.Sprintf("%s (%s)", label, n.ID)
		}
		out[label] = n
		order = append(order, label)
	}
	return out, order
}

// formatNodeLabel creates a descriptive label like "file_read(project/frontend/package.json)"
// or "bash(cd project/frontend && npm install)" for evidence and log readability.
func formatNodeLabel(n *Node) string {
	tag := n.Tag
	tool := n.ToolName
	if tag == "" {
		tag = tool
	}
	// Extract the most useful param for context
	detail := ""
	switch tool {
	case "file_read", "file_write", "file_list":
		if p, ok := n.Params["path"].(string); ok {
			detail = p
		}
	case "bash":
		if c, ok := n.Params["command"].(string); ok {
			if len(c) > 60 {
				c = c[:60] + "..."
			}
			detail = c
		}
	case "service":
		if name, ok := n.Params["name"].(string); ok {
			action, _ := n.Params["action"].(string)
			detail = action + " " + name
		}
	case "compute":
		if g, ok := n.Params["goal"].(string); ok {
			if len(g) > 60 {
				g = g[:60] + "..."
			}
			detail = g
		}
	}
	if detail != "" {
		return fmt.Sprintf("%s — %s(%s)", tag, tool, detail)
	}
	return fmt.Sprintf("%s — %s", tag, tool)
}

// ResolvedByType returns all resolved nodes of a given type.
func (g *Graph) ResolvedByType(t NodeType) []*Node {
	g.mu.RLock()
	defer g.mu.RUnlock()
	var out []*Node
	for _, id := range g.order {
		n, ok := g.nodes[id]
		if !ok {
			continue
		}
		if n.Type == t && n.State == StateResolved {
			out = append(out, n)
		}
	}
	return out
}

/*
 * PendingNodes returns all nodes in StatePending.
 * desc: Scans the graph and returns nodes that are waiting for dependencies.
 * return: slice of Node pointers in the pending state.
 */
func (g *Graph) PendingNodes() []*Node {
	g.mu.RLock()
	defer g.mu.RUnlock()

	var pending []*Node
	for _, id := range g.order {
		n, ok := g.nodes[id]
		if !ok {
			continue
		}
		if n.State == StatePending {
			pending = append(pending, n)
		}
	}
	return pending
}

/*
 * SkippedNodes returns all nodes in the skipped state.
 * desc: Used by the reflector to surface cascade-skipped work.
 */
func (g *Graph) SkippedNodes() []*Node {
	g.mu.RLock()
	defer g.mu.RUnlock()
	var out []*Node
	for _, id := range g.order {
		n, ok := g.nodes[id]
		if !ok {
			continue
		}
		if n.State == StateSkipped {
			out = append(out, n)
		}
	}
	return out
}

/*
 * FailedNodes returns all nodes in the failed state.
 * desc: Used by the reflector to surface permanent failures.
 */
func (g *Graph) FailedNodes() []*Node {
	g.mu.RLock()
	defer g.mu.RUnlock()
	var out []*Node
	for _, id := range g.order {
		n, ok := g.nodes[id]
		if !ok {
			continue
		}
		if n.State == StateFailed && !n.SupersededByDebug {
			out = append(out, n)
		}
	}
	return out
}

// SupersedeFailuresIfDebugSucceeded walks debugger nodes; for each one whose
// grafted children have all terminated without failures, it marks the failures
// it was addressing as SupersededByDebug. This prevents future reflectors from
// re-reporting failures that have already been fixed.
//
// Returns the number of failed nodes newly marked as superseded, plus the
// debugger nodes that just completed a successful cycle in this call (so the
// caller can write FIXED markers to the worklog).
func (g *Graph) SupersedeFailuresIfDebugSucceeded() (int, []*Node) {
	g.mu.Lock()
	defer g.mu.Unlock()

	marked := 0
	var newlyFixed []*Node
	for _, dbg := range g.nodes {
		if dbg.Type != NodeMicroPlanner {
			continue
		}
		if len(dbg.AddressesFailures) == 0 {
			continue
		}
		// Find children of this debugger
		if len(dbg.Children) == 0 {
			continue
		}
		// All children must be terminal, and none failed (other than builtin
		// validators which are expected to re-fail if the real fix didn't land).
		allDone := true
		anyFailed := false
		sawRealFix := false
		for _, cid := range dbg.Children {
			child := g.nodes[cid]
			if child == nil {
				continue
			}
			if !child.IsTerminal() {
				allDone = false
				break
			}
			// Validators (re-grafted after debug) can fail without invalidating
			// the debug cycle — they might catch a fresh issue. Only count
			// compute/coder/user-tool failures.
			if child.Source == "builtin" && (strings.HasPrefix(child.Tag, "revalidate_") || strings.HasPrefix(child.Tag, "verify_")) {
				continue
			}
			sawRealFix = true
			if child.State == StateFailed {
				anyFailed = true
			}
		}
		if !allDone || anyFailed || !sawRealFix {
			continue
		}
		// Supersede the failures this debugger addressed
		newMarks := 0
		for _, fid := range dbg.AddressesFailures {
			if fn := g.nodes[fid]; fn != nil && fn.State == StateFailed && !fn.SupersededByDebug {
				fn.SupersededByDebug = true
				marked++
				newMarks++
			}
		}
		// Only announce a debugger as "newly fixed" if it actually transitioned
		// failures in this call. Otherwise repeated calls would re-announce the
		// same fix.
		if newMarks > 0 {
			newlyFixed = append(newlyFixed, dbg)
		}
	}
	return marked, newlyFixed
}

/*
 * HasNodeOfType returns true if the graph contains at least one node of the given type.
 * desc: Scans all nodes checking for a matching NodeType.
 * param: t - the NodeType to search for.
 * return: true if at least one node matches.
 */
func (g *Graph) HasNodeOfType(t NodeType) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, n := range g.nodes {
		if n.Type == t {
			return true
		}
	}
	return false
}

/*
 * ExecutedTool records a tool+params combination that has been executed.
 * desc: Used by reflection to avoid replanning with identical tool calls.
 */
type ExecutedTool struct {
	Tool       string
	Params     map[string]any
	ResultSize int
}

/*
 * ExecutedTools returns a list of tool+params combinations that have been
 * executed (resolved, failed, or skipped).
 * desc: Used by reflection to avoid replanning with identical tool calls.
 * return: slice of ExecutedTool records for all terminal tool nodes.
 */
func (g *Graph) ExecutedTools() []ExecutedTool {
	g.mu.RLock()
	defer g.mu.RUnlock()

	var out []ExecutedTool
	for _, n := range g.nodes {
		if n.Type != NodeTool && n.Type != NodeCompute {
			continue
		}
		if n.State == StatePending || n.State == StateRunning {
			continue
		}
		out = append(out, ExecutedTool{
			Tool:       n.ToolName,
			Params:     n.Params,
			ResultSize: len(n.Result),
		})
	}
	return out
}

/*
 * GatePending adds gateID as a dependency to all currently pending nodes.
 * desc: Forces pending nodes to wait for the gate node before they can fire.
 *       Nodes already running are not affected.
 * param: gateID - the ID of the gating node.
 * return: the number of nodes that were gated.
 */
func (g *Graph) GatePending(gateID string) int {
	g.mu.Lock()
	defer g.mu.Unlock()

	gated := 0
	for _, n := range g.nodes {
		if n.State != StatePending || n.ID == gateID {
			continue
		}
		// Check if already depends on this gate
		alreadyDeps := false
		for _, d := range n.DependsOn {
			if d == gateID {
				alreadyDeps = true
				break
			}
		}
		if !alreadyDeps {
			n.DependsOn = append(n.DependsOn, gateID)
			gated++
		}
	}
	return gated
}

/*
 * CancelByTags marks pending nodes matching any of the given tags as StateSkipped.
 * desc: Used by observers to cancel planned steps that are no longer needed.
 * param: tags - slice of tag strings or node IDs to match.
 * return: the count of nodes cancelled.
 */
func (g *Graph) CancelByTags(tags []string) int {
	g.mu.Lock()
	defer g.mu.Unlock()

	tagSet := make(map[string]bool, len(tags))
	for _, t := range tags {
		tagSet[t] = true
	}

	cancelled := 0
	for _, n := range g.nodes {
		if n.State != StatePending {
			continue
		}
		if tagSet[n.Tag] || tagSet[n.ID] {
			n.State = StateSkipped
			g.emit(DAGEvent{Type: "node", NodeID: n.ID, Node: g.nodeInfo(n)})
			cancelled++
		}
	}
	return cancelled
}

/*
 * SkipAllPending marks all pending nodes as StateSkipped.
 * desc: Used when reflection concludes early or replans (old pending nodes
 *       are replaced).
 * return: the number of nodes skipped.
 */
func (g *Graph) SkipAllPending() int {
	g.mu.Lock()
	defer g.mu.Unlock()

	count := 0
	for _, n := range g.nodes {
		if n.State == StatePending {
			n.State = StateSkipped
			g.emit(DAGEvent{Type: "node", NodeID: n.ID, Node: g.nodeInfo(n)})
			count++
		}
	}
	return count
}

/*
 * SkipUnfinished marks every pending or running node as StateSkipped.
 * desc: Called once, when the run ends: a loop cut short by its clock or a
 *       refused key does not wait for the steps in flight, and they would be
 *       saved as running. Not for a replan, where running steps carry on.
 */
func (g *Graph) SkipUnfinished() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, n := range g.nodes {
		if n.State == StatePending || n.State == StateRunning {
			n.State = StateSkipped
			if n.EndedAt.IsZero() {
				n.EndedAt = time.Now()
			}
			g.emit(DAGEvent{Type: "node", NodeID: n.ID, Node: g.nodeInfo(n)})
		}
	}
}

/*
 * Budget enforces resource limits on the DAG execution.
 * desc: Tracks total nodes, LLM calls, observer calls, and per-tool batch
 *       counters using atomic operations for concurrency safety.
 */
type Budget struct {
	MaxNodes         int32
	MaxPerSkill      int32
	MaxLLMCalls      int32
	MaxObserverCalls int32 // separate budget for observer LLM calls
	WallClock        time.Duration

	nodeCount     atomic.Int32
	llmCount      atomic.Int32
	observerCount atomic.Int32 // observer calls used
	perSkill      sync.Map     // string → *atomic.Int32 (total across investigation)
	batchPerSkill sync.Map     // string → *atomic.Int32 (resets at reflection boundaries)
}

/*
 * NewBudget creates a budget with the given limits.
 * desc: Initializes a Budget struct with the specified maximum values.
 * param: maxNodes - maximum total nodes allowed.
 * param: maxPerSkill - maximum calls per skill per batch.
 * param: maxLLMCalls - maximum LLM calls allowed.
 * param: maxObserverCalls - maximum observer LLM calls allowed.
 * param: wallClock - maximum wall-clock duration.
 * return: pointer to the new Budget.
 */
func NewBudget(maxNodes, maxPerSkill, maxLLMCalls, maxObserverCalls int, wallClock time.Duration) *Budget {
	return &Budget{
		MaxNodes:         int32(maxNodes),
		MaxPerSkill:      int32(maxPerSkill),
		MaxLLMCalls:      int32(maxLLMCalls),
		MaxObserverCalls: int32(maxObserverCalls),
		WallClock:        wallClock,
	}
}

/*
 * TryObserverCall atomically checks and increments the observer counter.
 * desc: Uses a CAS loop to prevent races where two goroutines both see budget
 *       available and both increment, overshooting the limit.
 * return: false if the observer budget is exhausted.
 */
func (b *Budget) TryObserverCall() bool {
	for {
		cur := b.observerCount.Load()
		if cur >= b.MaxObserverCalls {
			return false
		}
		if b.observerCount.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

/*
 * ObserverCount returns the current number of observer calls used.
 * desc: Atomic read of the observer call counter.
 * return: current observer call count.
 */
func (b *Budget) ObserverCount() int32 {
	return b.observerCount.Load()
}

/*
 * LLMRemaining returns the number of LLM calls left in the budget.
 * desc: Subtracts current usage from the maximum.
 * return: remaining LLM call budget.
 */
func (b *Budget) LLMRemaining() int32 {
	return b.MaxLLMCalls - b.llmCount.Load()
}

/*
 * TrySpawnNode atomically checks and increments counters.
 * desc: Enforces total node, LLM, and per-skill batch limits using CAS loops.
 *       Pass skillName="" to skip per-skill batch limits (used at plan time).
 *       Budget enforcement uses CAS loops on nodeCount and llmCount to prevent
 *       races. The per-skill batch counter uses optimistic increment since
 *       overshooting the soft per-batch limit by 1-2 is acceptable.
 * param: skillName - the skill name for per-skill tracking ("" to skip).
 * param: isLLM - true if this node consumes an LLM call.
 * return: false if any limit would be exceeded.
 */
func (b *Budget) TrySpawnNode(skillName string, isLLM bool) bool {
	// Infrastructure LLM calls (preflight, executive, reflections, aggregator)
	// pass skillName="" and isLLM=true. These only count against the LLM
	// budget, not the node budget — the node budget is for actual work nodes.
	infraOnly := skillName == "" && isLLM

	if !infraOnly {
		// CAS loop for total node budget
		for {
			cur := b.nodeCount.Load()
			if cur >= b.MaxNodes {
				return false
			}
			if b.nodeCount.CompareAndSwap(cur, cur+1) {
				break
			}
		}
	}

	// CAS loop for LLM budget
	if isLLM {
		for {
			cur := b.llmCount.Load()
			if cur >= b.MaxLLMCalls {
				// Roll back node count since we can't proceed
				if !infraOnly {
					b.nodeCount.Add(-1)
				}
				return false
			}
			if b.llmCount.CompareAndSwap(cur, cur+1) {
				break
			}
		}
	}

	// Per-skill batch counter (soft limit — optimistic increment is acceptable
	// since this only caps batching, not correctness)
	if skillName != "" {
		batchCounter := b.getBatchSkillCounter(skillName)
		if batchCounter.Load() >= b.MaxPerSkill {
			// Roll back counters
			if !infraOnly {
				b.nodeCount.Add(-1)
			}
			if isLLM {
				b.llmCount.Add(-1)
			}
			return false
		}
		b.getSkillCounter(skillName).Add(1)
		batchCounter.Add(1)
	}
	return true
}

/*
 * ResetBatchCounters clears the per-batch skill counters.
 * desc: Called at reflection boundaries so the next batch gets a fresh per-skill budget.
 */
func (b *Budget) ResetBatchCounters() {
	b.batchPerSkill.Range(func(key, _ any) bool {
		b.batchPerSkill.Delete(key)
		return true
	})
}

/*
 * NodeCount returns the current number of spawned nodes.
 * desc: Atomic read of the total node counter.
 * return: current node count.
 */
func (b *Budget) NodeCount() int32 {
	return b.nodeCount.Load()
}

/*
 * LLMCount returns the current number of LLM calls used.
 * desc: Atomic read of the LLM call counter.
 * return: current LLM call count.
 */
func (b *Budget) LLMCount() int32 {
	return b.llmCount.Load()
}

/*
 * getSkillCounter returns the atomic counter for total calls to a skill.
 * desc: Lazily initializes a per-skill counter in the perSkill sync.Map.
 * param: name - the skill name.
 * return: pointer to the atomic counter for this skill.
 */
func (b *Budget) getSkillCounter(name string) *atomic.Int32 {
	if v, ok := b.perSkill.Load(name); ok {
		return v.(*atomic.Int32)
	}
	counter := &atomic.Int32{}
	actual, _ := b.perSkill.LoadOrStore(name, counter)
	return actual.(*atomic.Int32)
}

/*
 * getBatchSkillCounter returns the atomic counter for per-batch calls to a skill.
 * desc: Lazily initializes a per-skill batch counter in the batchPerSkill sync.Map.
 * param: name - the skill name.
 * return: pointer to the atomic counter for this skill's current batch.
 */
func (b *Budget) getBatchSkillCounter(name string) *atomic.Int32 {
	if v, ok := b.batchPerSkill.Load(name); ok {
		return v.(*atomic.Int32)
	}
	counter := &atomic.Int32{}
	actual, _ := b.batchPerSkill.LoadOrStore(name, counter)
	return actual.(*atomic.Int32)
}

/*
 * ActuatorAction describes a terminal action to execute after aggregation.
 * desc: Contains tool name and parameters for post-aggregation side-effects.
 */
type ActuatorAction struct {
	Tool   string         `json:"tool"`
	Params map[string]any `json:"params"`
}

/*
 * nodeCompletion is sent from a worker goroutine to the scheduler.
 * desc: Carries the node ID, result string, and optional error from execution.
 */
type nodeCompletion struct {
	NodeID    string
	Result    string
	Body      NodeBody // typed output when the tool used ExecuteTyped; nil for legacy string tools
	Err       error
	TokensIn  int
	TokensOut int
}

// EvidenceStats summarises how much usable evidence the investigation's TOOLS
// gathered: how many terminal tool nodes ran, how many failed, and how many
// resolved with a non-empty result. The outcome gate uses this to refuse a
// "malicious" call that has no evidence behind it (unreachable node, tool errors)
// — deterministic, rather than trusting the model to notice its tools failed.
func (g *Graph) EvidenceStats() (toolNodes, failed, withResult int) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, n := range g.nodes {
		if n.Type != NodeTool || !n.IsTerminal() {
			continue
		}
		toolNodes++
		switch {
		// A step judged not useful counts with the failures, as it did when
		// the reviewer set it failed: it is not evidence, and Enbarr's verdict
		// gate (alert_answer.go) reads this to refuse a verdict with none.
		case n.State == StateFailed, n.NotUseful != "":
			failed++
		case n.State == StateResolved && strings.TrimSpace(n.Result) != "":
			withResult++
		}
	}
	return
}

// HasComputeWork reports whether this investigation is a compute/coder task —
// either preflight classified it as one (ComputeMode set) or a compute node has
// been planned. The context gate uses this to keep coding-only context
// (blueprint, workspace, function map) out of non-coding investigations.
func (g *Graph) HasComputeWork() bool {
	if g == nil {
		return false
	}
	if g.Preflight != nil && g.Preflight.ComputeMode != "" {
		return true
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	for _, n := range g.nodes {
		if n.Type == NodeCompute {
			return true
		}
	}
	return false
}

// Two questions the scheduler asks about how much a run actually gathered,
// before it chooses how to write the answer.

// runFanout counts how many tool nodes actually resolved — a structural proxy for
// how complex the run turned out to be, independent of the preflight's guess. A
// query that fanned out to many gather steps earned a real synthesis even if
// preflight underestimated it.
func (a *Agent) runFanout(graph *Graph) int {
	if graph == nil {
		return 0
	}
	return len(graph.ResolvedByType(NodeTool))
}

// hasUsableEvidence reports whether any resolved tool node returned a successful
// (ok) result. A run that gathered nothing usable has nothing to synthesize — the
// reflector's honest "couldn't get the data" outcome is the right answer, not an
// aggregator pass over emptiness.
func (a *Agent) hasUsableEvidence(graph *Graph) bool {
	if graph == nil {
		return false
	}
	for _, n := range graph.ResolvedByType(NodeTool) {
		tb, ok := n.Body.(toolMessageBody)
		if !ok {
			continue
		}
		switch tb.Envelope().Status {
		case toolapi.StatusOK, toolapi.StatusUnclassified:
			// Unclassified counts. The tool ran and returned something readable;
			// all that is missing is its own word on whether that counts as
			// evidence. Excluding it would tell decideAutoAggMode there is nothing
			// to aggregate on a run whose evidence came entirely from tools that
			// do not declare an outcome — which, until the tools are migrated, is
			// most of them.
			return true
		}
	}
	return false
}

// blockedReason says, for the trace, why a step never ran: the reason the
// resolver gave, or which step it was waiting on and how that step ended. The
// graph's lock is held.
func (g *Graph) blockedReason(b *blockedByDep) string {
	if b.Why != "" {
		return b.Why
	}
	name := b.DepID
	if dep, ok := g.nodes[b.DepID]; ok && dep.Tag != "" {
		name = dep.Tag
	}
	return fmt.Sprintf("needs %s, which %s with nothing to read", name, b.State)
}

/*
 * SetNotUseful records that a stage judged a step's output not useful.
 * desc: The step's state is left as its tool gave it: the call worked, and
 *       saying it failed sent the reflector after a fault that did not happen.
 * param: nodeID - the step.
 * param: why - the reason given.
 */
func (g *Graph) SetNotUseful(nodeID, why string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if n, ok := g.nodes[nodeID]; ok {
		n.NotUseful = why
		g.emit(DAGEvent{Type: "node", NodeID: n.ID, Node: g.nodeInfo(n)})
	}
}

// NotUsefulNodes is every step whose output was judged not useful, in order.
func (g *Graph) NotUsefulNodes() []*Node {
	g.mu.RLock()
	defer g.mu.RUnlock()
	var out []*Node
	for _, id := range g.order {
		if n, ok := g.nodes[id]; ok && n.NotUseful != "" && n.Error == nil {
			out = append(out, n)
		}
	}
	return out
}
