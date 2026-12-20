package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Compdeep/kaiju/agent/gates"
	"github.com/Compdeep/kaiju/agent/llm"
	"github.com/Compdeep/kaiju/agent/prompt"
	"github.com/Compdeep/kaiju/agent/skillmd"
	"github.com/Compdeep/kaiju/agent/toolapi"
	"github.com/Compdeep/kaiju/agent/toolfind"
)

/*
 * ResolvedScope defines the effective tool permissions for a request.
 * desc: nil means full access (local CLI user, backward-compatible).
 *       Contains username, allowed tools set, per-tool impact caps,
 *       and maximum intent level.
 */
type ResolvedScope struct {
	Username     string          `json:"username,omitempty"`
	AllowedTools map[string]bool `json:"allowed_tools,omitempty"`
	MaxImpact    map[string]int  `json:"max_impact,omitempty"`
	MaxIntent    int             `json:"max_intent,omitempty"`
	// Targets are the targets this run may run tools on, each with the most
	// impact a step there may have, named as Trigger.Target and Node.Target
	// are, and this node by its own id. Nil places no limit; an empty map
	// allows no target, so a run that should only reason never touches one.
	// Only tools that require a target are checked (see target_scope.go).
	Targets map[string]int `json:"targets,omitempty"`
}

/*
 * Trigger describes what initiated an investigation.
 * desc: Contains the trigger type, the caller's own id, the raw data payload,
 *       DAG mode override, data directory override, IGX intent cap, tool
 *       access scope, session ID, and conversation history.
 */
type Trigger struct {
	// Target names the target this run is about, if any. Steps calling tools
	// that require a target inherit it; see applyRunTarget. What goes in here,
	// and how it is chosen, is the caller's business.
	//
	// Named Target, not TargetNode: "node" already means a DAG node in this
	// package, and a target is not one.
	Target string `json:"target,omitempty"`

	Type          string          `json:"type"` // "chat_query", "api_query", "scheduled", "event", "command"
	ID            string          `json:"id"`
	Data          json.RawMessage `json:"data"`
	Source        string          `json:"source"`                   // who sent it, or "local"
	DAGMode       string          `json:"dag_mode"`                 // optional override: "reflect", "nReflect", "orchestrator"
	DataDir       string          `json:"data_dir"`                 // override data dir for retrieval skills (a forwarded run uses a temp path)
	MaxIntent     *int            `json:"max_intent,omitempty"`     // optional IGX cap (can only lower intent, never escalate)
	Scope         *ResolvedScope  `json:"scope,omitempty"`          // tool access scope (nil = full access)
	SessionID     string          `json:"session_id,omitempty"`     // conversation session for memory
	History       []llm.Message   `json:"history,omitempty"`        // conversation history
	AggMode       int             `json:"agg_mode,omitempty"`       // 0=skip aggregator, 1=executor model (default), 2=reasoning model
	ExecutionMode string          `json:"execution_mode,omitempty"` // per-request override: "chat", "auto" or "agent"
	// TaskRecord is what the conversation has asked for, kept by the
	// application between turns; nil keeps none (autonomous runs, the CLI).
	// Preflight updates it in place. See taskrecord.go.
	TaskRecord *TaskRecord `json:"-"`
	// Per-request model routing (all optional; empty ⇒ configured default).
	// Provider is a name in cfg.Providers; Model is that provider's model id.
	// Heavy lane = executive/aggregator/reasoning; Light lane = the executor
	// (classify/route/reflect/observe). Keys are never carried here.
	Provider         string `json:"provider,omitempty"`
	Model            string `json:"model,omitempty"`
	ExecutorProvider string `json:"executor_provider,omitempty"`
	ExecutorModel    string `json:"executor_model,omitempty"`
	AnswerProvider   string `json:"answer_provider,omitempty"`
	AnswerModel      string `json:"answer_model,omitempty"`
	// ReasoningEffort is how hard the chosen model is asked to think on THIS
	// run: minimal, low, medium, high, xhigh or max. Empty leaves the node's
	// setting in force rather than asking for nothing.
	//
	// Sent only where the catalog says the model was measured to act on it —
	// every provider accepts the parameter and not every model does anything
	// with it, so an unnarrowed effort is a setting that appears to work.
	ReasoningEffort    string `json:"reasoning_effort,omitempty"`
	HeartbeatThreshold int    `json:"heartbeat_threshold,omitempty"` // consecutive stuck ticks before kernel interjects (0 = default 3; raise for long-running work like downloads)

	// Cause carries whatever the application knows about what prompted this
	// run — a monitoring event, a sensor reading, a support ticket. It is
	// opaque here: carried, handed back, never interpreted.
	//
	// The only thing that reads it is the application's own DescribeTrigger,
	// which turns it into the text the planner sees. That keeps the vocabulary
	// of one product out of this package while still letting the planner be
	// told what it is looking at.
	//
	// Deliberately not serialised: a Trigger is passed in-process, and typing
	// this as `any` costs nothing because nothing marshals the struct whole.
	Cause any `json:"-"`
}

/*
 * BuildMessagesWithHistory constructs a message array with optional history injection.
 * desc: Pattern: [system, ...history, user_query]. Used by executive, aggregator,
 *       and ReAct loop to build LLM message sequences.
 * param: system - the system prompt string.
 * param: userQuery - the user's query or trigger text.
 * param: history - conversation history messages to insert.
 * return: ordered slice of LLM messages.
 */
func BuildMessagesWithHistory(system, userQuery string, history []llm.Message) []llm.Message {
	return BuildMessagesWithResults(system, userQuery, history, nil)
}

/*
 * BuildMessagesWithResults is BuildMessagesWithHistory with what the run has
 * already produced, carried as the calls that produced it.
 * desc: Each arc becomes an assistant turn naming the calls, then one tool
 *       message per call holding what it returned. A stage reads a value from
 *       a field rather than from a sentence somebody wrote about it.
 *
 *       The assistant turn is constructed here, not emitted by a model. No
 *       model made those calls — a plan did, and the engine dispatched it. It
 *       is still the truthful shape: the plan really is the decision to call
 *       those tools, and it is the shape every provider is trained to read a
 *       return value in.
 *
 *       Ordering is the protocol's, not a preference: every tool message must
 *       follow the assistant turn that declared its id, with nothing between
 *       them. Arcs are emitted oldest first, then the objective last, so the
 *       thing being asked is the final thing read.
 * param: system - the system prompt.
 * param: userQuery - the objective, sent last.
 * param: history - prior conversation, sent before the results.
 * param: arcs - what each arc produced, oldest first. Empty arcs are skipped.
 * return: the messages, ready to send.
 */
func BuildMessagesWithResults(system, userQuery string, history []llm.Message, arcs [][]StepResult) []llm.Message {
	msgs := make([]llm.Message, 0, 2+len(history)+len(arcs)*4)
	msgs = append(msgs, llm.Message{Role: "system", Content: system})
	msgs = append(msgs, history...)

	var seen []seenText
	for _, arc := range arcs {
		seen = seenTexts(arc, seen)
		calls := make([]llm.ToolCall, 0, len(arc))
		for _, r := range arc {
			args, err := json.Marshal(withSeenTextsReferenced(r.Params, seen, r.Name))
			if err != nil {
				args = []byte("{}")
			}
			calls = append(calls, llm.ToolCall{
				ID:       stepCallID(r.NodeID),
				Type:     "function",
				Function: llm.FunctionCall{Name: r.Tool, Arguments: string(args)},
			})
		}
		if len(calls) == 0 {
			continue
		}
		msgs = append(msgs, llm.Message{Role: "assistant", ToolCalls: calls})
		for _, r := range arc {
			msgs = append(msgs, llm.Message{
				Role:       "tool",
				ToolCallID: stepCallID(r.NodeID),
				Name:       r.Tool,
				Content:    stepResultContent(r),
			})
		}
	}

	msgs = append(msgs, llm.Message{Role: "user", Content: userQuery})
	return msgs
}

// A result's text pasted into a later call is written once.
//
// A step that reads an earlier step by reference, ${step.fetch_page.content},
// runs on the text that reference stood for: the dispatcher pastes it into the
// parameters before the step fires, and the pasted parameters are what the
// step's record keeps. Replayed as they are, every later call carried that text
// twice, once as the earlier step's own result and once inside this step's
// arguments. On run 10:00 2026-11-22 one compute step's arguments were 65k
// characters, three research pages it had named by reference, beside the same
// three pages as results, in every planner, reflector and aggregator call after
// it. So the replay compares each argument against the texts the results so far
// hold, and writes a text it finds again as the reference to the step that
// produced it. The tool ran on the text; the stage reading the replay has it
// once, in the tool message it belongs to.

// seenTextMin is the shortest result text the replay replaces. A shorter value,
// a url, a path, a number, reads better pasted and saves nothing referenced.
const seenTextMin = 200

// seenText is one result text the replay knows, and the reference it writes in
// its place.
type seenText struct {
	step string // the step whose result it is
	text string
	ref  string
}

// seenTexts adds an arc's result texts to seen: each step's text and each
// string field of its payload that is long enough to be worth a reference.
// Fields in key order, so the same arcs give the same list on every call.
func seenTexts(arc []StepResult, seen []seenText) []seenText {
	for _, r := range arc {
		if len(r.Content) >= seenTextMin {
			seen = append(seen, seenText{r.Name, r.Content, "${step." + r.Name + ".content}"})
		}
		if len(r.Payload) == 0 {
			continue
		}
		var fields map[string]any
		if json.Unmarshal(r.Payload, &fields) != nil {
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(fields)) {
			if s, ok := fields[key].(string); ok && len(s) >= seenTextMin {
				seen = append(seen, seenText{r.Name, s, "${step." + r.Name + "." + key + "}"})
			}
		}
	}
	return seen
}

// withSeenTextsReferenced is v with every seen text inside its strings written
// as that text's reference. A new value, never v changed: the parameters are
// the node's own and other readers want them as the tool received them. A
// step's own result is not referenced from its own arguments; a tool that
// echoes its input would otherwise be shown reading itself.
func withSeenTextsReferenced(v any, seen []seenText, step string) any {
	switch x := v.(type) {
	case string:
		out := x
		for _, s := range seen {
			if s.step != step && strings.Contains(out, s.text) {
				out = strings.ReplaceAll(out, s.text, s.ref)
			}
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = withSeenTextsReferenced(val, seen, step)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = withSeenTextsReferenced(val, seen, step)
		}
		return out
	}
	return v
}

// stepCallID is the id pairing a tool message with the call that produced it.
// Node ids are unique within a graph, so no two calls collide and the same
// messages are built the same way twice.
func stepCallID(nodeID string) string { return "call_" + nodeID }

// stepResultContent is what one tool message carries: which step this was, the
// step's fields when it declared any, its text when it did not, and why it
// failed when it did.
//
// A failure is a result. A stage deciding what to do next needs the error more
// than it needs the successes, and a step that failed still says what it was
// called with — which is in the assistant turn above it.
//
// The step's NAME travels in the content because the two protocol fields that
// could have carried it are spoken for: a tool message's name must be the tool
// that ran, and the call id pairs it with the assistant turn above. Without it a
// run that fetched twice presented two web_fetch results and nothing saying
// which was which — the names were in the worklog, several thousand characters
// away and truncated, and a planner asked to use a finished step's value had to
// match them up by their parameters.
func stepResultContent(r StepResult) string {
	if r.Err != "" {
		out := map[string]any{"error": r.Err}
		if r.Name != "" {
			out["step"] = r.Name
		}
		if len(r.Payload) > 0 {
			out["data"] = json.RawMessage(r.Payload)
		}
		b, err := json.Marshal(out)
		if err != nil {
			return r.Err
		}
		return string(b)
	}
	if r.NotUseful != "" {
		// Beside the fields, not around them, as withStepName does, so a
		// reference into the payload reads the same path.
		out := map[string]any{"not_useful": r.NotUseful}
		if len(r.Payload) > 0 {
			var obj map[string]any
			if json.Unmarshal(r.Payload, &obj) == nil {
				for k, v := range obj {
					out[k] = v
				}
			} else {
				out["data"] = json.RawMessage(r.Payload)
			}
		} else if r.Content != "" {
			out["content"] = r.Content
		}
		if r.Name != "" {
			out["step"] = r.Name
		}
		if b, err := json.Marshal(out); err == nil {
			return string(b)
		}
	}
	if len(r.Payload) > 0 && r.Content != "" {
		// Fields and text both: the text goes in beside the fields, as
		// "content", so a field is read at the same path as before and the page
		// a fetch read is in front of the stage too.
		var obj map[string]any
		if json.Unmarshal(r.Payload, &obj) == nil {
			if _, taken := obj["content"]; !taken {
				obj["content"] = r.Content
				if r.Name != "" {
					obj["step"] = r.Name
				}
				if b, err := json.Marshal(obj); err == nil {
					return string(b)
				}
			}
		}
		out := map[string]any{"data": json.RawMessage(r.Payload), "content": r.Content}
		if r.Name != "" {
			out["step"] = r.Name
		}
		if b, err := json.Marshal(out); err == nil {
			return string(b)
		}
	}
	if len(r.Payload) > 0 {
		return withStepName(r.Payload, r.Name)
	}
	if r.Name != "" && r.Content != "" {
		if b, err := json.Marshal(map[string]any{"step": r.Name, "content": r.Content}); err == nil {
			return string(b)
		}
	}
	return r.Content
}

/*
 * withStepName puts the step's name beside the fields it returned.
 * desc: Added to the payload object rather than wrapped around it, so a stage
 *       reading a field reads it at the same path it always did — a wrapper
 *       would move every field one level down and break every reader at once.
 *
 *       A payload that is not an object (an array, a bare value) is returned
 *       untouched: there is nowhere to put the name that would not change the
 *       shape the reader expects.
 * param: payload - the step's fields, as returned.
 * param: name - the step's name, empty when it has none.
 * return: the payload, with "step" added when it could be.
 */
func withStepName(payload json.RawMessage, name string) string {
	if name == "" {
		return string(payload)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil {
		return string(payload) // not an object — leave the shape alone
	}
	if _, taken := obj["step"]; taken {
		return string(payload) // the tool declared its own "step"; do not shadow it
	}
	named, err := json.Marshal(name)
	if err != nil {
		return string(payload)
	}
	obj["step"] = named
	out, err := json.Marshal(obj)
	if err != nil {
		return string(payload)
	}
	return string(out)
}

/*
 * Intent returns the effective IGX intent for this trigger.
 * desc: For chat queries with no explicit override, returns IntentAuto so the
 *       executive can infer the appropriate level. All other trigger types return
 *       their structural intent (never auto — autonomous runs are hardcoded).
 *       MaxIntent can only LOWER intent for non-chat triggers (defense in depth).
 * return: the resolved IGX Intent value.
 */
func (t Trigger) Intent() gates.Intent {
	// No pin: a chat is left to the planner, and so is anything else that did
	// not say. Go has no knowledge of which rank suits which trigger type —
	// that policy lives in the caller or its config — so there is nothing to
	// return here but auto.
	if t.MaxIntent == nil {
		return gates.IntentAuto
	}
	// A pin never takes a run past the ceiling its scope allows. The field
	// says it "can only lower intent, never escalate", and the scheduler holds
	// an INFERRED intent to the ceiling — but a pinned one was returned as
	// given, so a caller that pinned above the ceiling was trusted outright.
	// kaiju's own API clamps before it builds the trigger; the dashboard did
	// not; and the engine must not depend on every caller remembering to. A
	// nil scope is a local caller with full access, and the pin stands.
	pinned := gates.Intent(*t.MaxIntent)
	if t.Scope != nil && gates.Intent(t.Scope.MaxIntent) < pinned {
		return gates.Intent(t.Scope.MaxIntent)
	}
	return pinned
}

/*
 * localClearance implements gates.ClearanceSource with a mutex-protected int.
 * desc: Thread-safe wrapper around the node's IGX clearance level.
 */
type localClearance struct {
	mu      sync.RWMutex
	value   int
	ceiling func() int // IdentityConfig.ClearanceCeiling; nil for none
}

/*
 * capToClearance lowers a run's intent to this node's clearance.
 * desc: Whether the intent was pinned by the caller or inferred by the
 *       planner, a run never goes past the clearance: the clearance is what an
 *       operator sets to say how much this node may do, and a pin may only
 *       lower a run, never take it past that. Auto is left as auto.
 * param: intent - the run's intent.
 * return: the intent, at most the clearance.
 */
func (a *Agent) capToClearance(intent gates.Intent) gates.Intent {
	if intent == gates.IntentAuto || a.clearance == nil {
		return intent
	}
	if clr := gates.Intent(a.clearance.Clearance()); intent > clr {
		log.Printf("[agent] intent %s is above the clearance %d, capping", intent, clr)
		return clr
	}
	return intent
}

/*
 * pinToClearance lowers a trigger's pinned intent to this node's clearance.
 * desc: Done once where a run starts, so the planner, the plan check
 *       (validatePlanIntent) and the chat lane all read the lowered pin. A pin
 *       lowered only in the scheduler was planned and checked at its old value,
 *       and the plan's steps were then refused one by one as they ran.
 * param: t - the trigger.
 * return: the trigger, its pin at most the clearance; no pin is left as none.
 */
func (a *Agent) pinToClearance(t Trigger) Trigger {
	if t.MaxIntent == nil {
		return t
	}
	if capped := int(a.capToClearance(gates.Intent(*t.MaxIntent))); capped != *t.MaxIntent {
		t.MaxIntent = &capped
	}
	return t
}

/*
 * Clearance returns the current clearance level.
 * desc: Thread-safe read of the clearance value, never above the ceiling.
 * return: the current clearance integer.
 */
func (lc *localClearance) Clearance() int {
	lc.mu.RLock()
	v := lc.value
	lc.mu.RUnlock()
	if lc.ceiling != nil {
		if c := lc.ceiling(); c < v {
			v = c
		}
	}
	return v
}

/*
 * Set updates the clearance level.
 * desc: Thread-safe write of the clearance value.
 * param: v - the new clearance level.
 */
func (lc *localClearance) Set(v int) {
	lc.mu.Lock()
	lc.value = v
	lc.mu.Unlock()
}

/*
 * ClearanceChecker validates tool execution against external authorization endpoints.
 * desc: Returns nil if no endpoint configured (default allow) or if authorized.
 *       Returns error if denied, unreachable, or timed out.
 */
type ClearanceChecker interface {
	Check(ctx context.Context, toolName string, params map[string]any, user string) error
}

/*
 * Agent is the agentic reasoning engine.
 * desc: Core agent struct that orchestrates investigations via DAG or ReAct loop.
 *       Manages LLM clients, tool registry, IGX gate, memory, transports,
 *       embeddings, skill watching, the environment description, and live
 *       DAG streaming.
 */
type Agent struct {
	admitRun        AdmitFunc         // nil = every run is admitted
	isUnattended    UnattendedFunc    // nil = ExecutionMode decides
	tokenCategoryFn TokenCategoryFunc // nil = the built-in lane split
	refine          RefineFunc        // nil = preflight's own answer stands
	answer          AnswerFunc        // nil = the built-in aggregator writes every answer

	// classifyStub stands in for the two classification calls, so a test can
	// drive the pipeline around them — the routing, the autonomous override, the
	// short-circuit, the refinement — without a model.
	//
	// Unexported and set only by tests. It is not a way for an application to
	// replace classification: nothing has needed that, and an extension point
	// with no user is one more thing to keep working. The pipeline had no tests
	// at all before this existed.
	classifyStub  func(query string, history []llm.Message) *PreflightResult
	allowToolFn   AllowToolFunc              // nil = every call the gate allowed proceeds
	auditFn       AuditFunc                  // nil = gate decisions go to the file alone
	remoteExec    RemoteExecutor             // nil = steps naming a target run locally
	outputCheck   OutputCheckFunc            // nil = tool results reach the model unchecked
	privileged    RemoteExecutor             // nil = root steps on this target run here
	targetResolve TargetResolver             // nil = a step runs on the target it names
	targetLister  TargetLister               // nil = a run concerns only its own Target
	platformOf    func(target string) string // nil = every tool described as on this node

	cfg      Config
	llm      *llm.Client // reasoning model (executive, aggregator, classifier)
	executor *llm.Client // executor model (reflection, observer, micro-planner)
	// providerClients holds one client per configured provider for per-request
	// model routing (see model_route.go). Nil/empty ⇒ routing off, everything
	// uses llm/executor as today.
	providerClients map[string]*llm.Client
	// Reasoning lane thinking: "on", "off", or empty for the model's default.
	// The only lane that asks — see internal/config.LLMConfig.Reasoning for why
	// the other four do not.
	llmReasoning string
	// Vision lane default — the model that answers image questions directly
	// (see api handleExecute). Provider is a name from providerClients.
	visionProvider string
	visionModel    string
	// Chat lane default — direct completion, no planner/tools. Empty ⇒ reasoning.
	chatProvider  string
	chatModel     string
	routeProvider string
	routeModel    string
	// Answer lane default — the model that writes the FINAL answer (aggregator +
	// chat). Empty ⇒ the heavy/reasoning lane. Open-ended generation, so a thinking
	// model is fine here (unlike the planner/executor/router tool-call lanes).
	answerProvider    string
	answerModel       string
	registry          *toolapi.Registry
	gate              *gates.Gate
	clearanceCheck    ClearanceChecker // external authorization (nil = no check)
	clearance         *localClearance  // IGX node clearance
	clearanceExplicit bool             // true if cfg.NodeClearance was set; false means we're on the bootstrap default
	memory            *Memory
	// messages is where the chat lane reads earlier conversation from when the
	// router says the answer needs it. Nil leaves recall off.
	messages toolapi.MessageStore
	triggers chan Trigger
	// toolIndex ranks the registry against what a run is trying to do. Never
	// nil after New: without an embedding endpoint it ranks on words, which is
	// all a registry small enough to show whole needs.
	toolIndex toolfind.Index

	soulPrompt    string                      // from SOUL.md → BOOT.md body → default
	skillGuidance map[string]*skillmd.SkillMD // guidance-only skills (no CommandDispatch)
	// environment is Config.Environment: the application's description of the
	// surroundings a run happens in, appended to planning and reflection
	// prompts. It replaced a provider whose vocabulary belonged to one
	// product, which was removed with it.
	environment func() string
	// describeTrigger is Config.DescribeTrigger: how the application words its
	// own kinds of work for the planner. Nil falls back to the built-in
	// rendering, so this is additive for every existing caller.
	describeTrigger func(Trigger) string
	// describeBackground is Config.DescribeBackground: what came with the
	// trigger that only the stages that plan and answer need to read. Nil
	// means there is none.
	describeBackground func(Trigger) string
	// queueRank is Config.QueueRank, read through rankInQueue. Nil ranks
	// every run 0.
	queueRank      func(Trigger) int
	intentRegistry *IntentRegistry // DB-backed intent registry; loaded at startup
	// Per-investigation state (active skill cards, preflight result) lives on the
	// Graph (Graph.ActiveCards / Graph.Preflight), not on the Agent — concurrent
	// investigations each carry their own Graph, so nothing here is shared or raced.
	eventStore EventStore // nil if no event store

	kernel *Kernel // core runtime — owns the scheduler + investigation lifecycle

	// stopped is closed by Stop and read by Start, which is how an agent ends
	// without ending the context around it. A channel rather than a cancel func
	// because Stop can arrive before Start does.
	stopped  chan struct{}
	stopOnce sync.Once

	// DAG observation (live thought process streaming). Subscribers receive every
	// investigation's events; each event is tagged with its own Graph's SessionID
	// at emission, so consumers can route by session.
	dagMu    sync.RWMutex
	dagSubs  map[int]dagSub // subscriber ID → its channels
	dagSubID int

	// Streamed text, held back briefly so one reply is a few events rather
	// than hundreds. Keyed by session and event type — see streamChunk.
	streamMu  sync.Mutex
	streamBuf map[string]*streamPending
}

// dagSub is one subscriber: the events it receives, and a signal that it missed
// one it could not afford to miss.
//
// lost is how a dropped state event stops being silent. The events channel is
// deliberately lossy for streamed text — a chunk the reader could not keep up
// with is text that is already on its way to the database — but a node reaching
// its terminal state is not recoverable from anywhere else, and dropping one
// leaves a spinner turning for the rest of the session. A subscriber that misses
// one is told to go away and come back, which it can recover from.
type dagSub struct {
	ch   chan DAGEvent
	lost chan struct{}
}

// streamPending is text waiting to go out as one event, and the timer that will
// send it.
type streamPending struct {
	session string
	evType  string
	text    string
	timer   *time.Timer
}

// isStreamedText says whether an event carries a piece of a reply rather than a
// fact about the run. The two are treated differently on the way out: text may
// be coalesced and may be dropped, a fact may be neither.
func isStreamedText(evType string) bool {
	return evType == "outcome" || evType == "reasoning"
}

// streamFlushDelay is how long a chunk waits for the ones behind it.
//
// Long enough that a reply of a few thousand tokens becomes tens of events
// instead of hundreds — which is what stopped filling a subscriber's buffer and
// taking the terminal event queued behind it. Short enough that text still
// arrives as something being typed rather than in paragraphs.
const streamFlushDelay = 50 * time.Millisecond

/*
 * New creates an Agent with the given configuration.
 * desc: Initializes all subsystems: LLM client, tool registry, IGX gate,
 *       memory, prompts, and skill card. Returns the configured agent.
 * param: cfg - agent configuration.
 * return: pointer to the new Agent, or error.
 */
func New(cfg Config) (*Agent, error) {
	if cfg.MetadataDir == "" {
		cfg.MetadataDir = cfg.Workspace
	}

	// Resolve system prompts once at boot. Fail-closed: a missing or malformed
	// override leaves a required prompt empty, and running with an empty system
	// prompt is a security hazard — abort rather than silently degrade.
	if err := prompt.Load(cfg.DataDir); err != nil {
		log.Fatalf("[agent] prompt load failed: %v", err)
	}

	client := llm.NewClientWithProvider(cfg.LLMProvider, cfg.LLMEndpoint, cfg.LLMAPIKey, cfg.LLMModel).Limits(cfg.Limits).Thinks(cfg.Thinks).Catalog(cfg.Catalog).Transport(cfg.LLMTransport)

	reg := toolapi.NewRegistry()

	// IGX clearance: use configured value. Before the intent registry is
	// loaded we have no concept of a "default working rank", so we start at
	// 0 (the safest possible) and LoadIntentRegistry() bumps us to the
	// registry's default rank after config/DB seeding has run.
	clearanceExplicit := cfg.NodeClearance > 0
	clrValue := 0
	if clearanceExplicit {
		clrValue = cfg.NodeClearance
	}
	clr := &localClearance{value: clrValue, ceiling: cfg.ClearanceCeiling}

	agentDir := cfg.DataDir + "/agent"
	gate, err := gates.NewGate(gates.GateConfig{
		MaxTurns:  cfg.MaxTurns,
		RateLimit: cfg.RateLimit,
		AuditDir:  agentDir,
		Clearance: clr,
	})
	if err != nil {
		return nil, err
	}

	mem, err := NewMemory(agentDir)
	if err != nil {
		return nil, err
	}

	// Load externalized prompts
	soul := loadSoulPrompt(cfg.DataDir)
	builtinSkills := loadBuiltinSkills(cfg.BuiltinSkills)

	// Executor defaults to same client if not configured separately
	executorClient := client

	// One client per configured provider for per-request model routing. The
	// map key is the routing name (what a request selects); Type is the wire
	// protocol (defaults to the name). Model is left empty — the per-request
	// model overrides it at the call seam (see model_route.go).
	providerClients := make(map[string]*llm.Client, len(cfg.Providers))
	for name, p := range cfg.Providers {
		if p.APIKey == "" {
			log.Printf("[agent] provider %q has no api_key, skipping", name)
			continue
		}
		providerClients[name] = providerClient(cfg, name, p)
	}
	if len(providerClients) > 0 {
		names := make([]string, 0, len(providerClients))
		for n := range providerClients {
			names = append(names, n)
		}
		log.Printf("[agent] model routing enabled, providers: %v", names)
	}

	a := &Agent{
		stopped:           make(chan struct{}),
		cfg:               cfg,
		llm:               client,
		executor:          executorClient,
		providerClients:   providerClients,
		registry:          reg,
		gate:              gate,
		clearance:         clr,
		clearanceExplicit: clearanceExplicit,
		memory:            mem,
		triggers:          make(chan Trigger, 16),
		dagSubs:           make(map[int]dagSub),
		skillGuidance:     builtinSkills,
		soulPrompt:        soul,
		intentRegistry:    NewIntentRegistry(),
	}

	// The tool index, built here rather than by a call the application has to
	// remember. It re-reads the registry whenever the registry changes, so
	// building it before a single tool is registered is correct — and it is the
	// only order New can offer, since tools are registered against the agent it
	// returns.
	a.toolIndex = a.openToolIndex()

	// Wire the handlers the application supplied, so the agent is
	// fully formed when New returns rather than after a dozen further calls.
	a.applyHandlers(cfg)
	return a, nil
}

/*
 * openToolIndex builds the index relevantTools ranks with.
 * desc: An embedding client only when one is configured — the index ranks on
 *       words without it, which is what every deployment gets before anyone
 *       sets an endpoint. Embeddings are computed in the background and cached
 *       under the agent's data directory, so a boot is never delayed by them
 *       and a restart does not pay for them again.
 * return: the index. Never nil: a failure to open is logged and answered with
 *         an index over the registry alone, because a run with no ranking is
 *         better than a run with no tools.
 */
func (a *Agent) openToolIndex() toolfind.Index {
	var embed *llm.Client
	if a.cfg.EmbeddingsEnabled {
		endpoint := a.cfg.EmbedEndpoint
		if endpoint == "" {
			endpoint = a.cfg.LLMEndpoint
		}
		apiKey := a.cfg.EmbedAPIKey
		if apiKey == "" {
			apiKey = a.cfg.LLMAPIKey
		}
		embed = llm.NewClient(endpoint, apiKey, a.cfg.EmbedModel).Transport(a.cfg.LLMTransport)
		log.Printf("[agent] tool ranking: embeddings on (%s)", a.cfg.EmbedModel)
	}
	ix, err := toolfind.Open(a.cfg.DataDir, a.registry, embed)
	if err != nil {
		log.Printf("[agent] tool index unavailable, ranking on registry order: %v", err)
		return nil
	}
	return ix
}

/*
 * LoadIntentRegistry populates the in-memory intent registry from the DB.
 * desc: Called from main.go after DB migrations run and config-seeded
 *       intents are in place. Requires restart to pick up DB changes.
 *       When the config did not explicitly set NodeClearance, this also
 *       resolves the default clearance to the registry's default rank
 *       (the middle level).
 * param: src - where the intent table is read from.
 * return: error if loading fails.
 */
func (a *Agent) LoadIntentRegistry(src IntentSource) error {
	if err := a.intentRegistry.Load(src); err != nil {
		return err
	}
	if !a.clearanceExplicit {
		a.clearance.Set(a.intentRegistry.DefaultRank())
	}
	// The plan schema's intent enum is built from the registry that just
	// loaded, so this is the first moment every stage's schema is the one a
	// request would carry. See schema_check.go for what it reads and why the
	// answer cannot be had from a reply.
	a.LogStageSchemas()
	return nil
}

/*
 * IntentRegistry returns the agent's intent registry for read access.
 */
func (a *Agent) Intents() *IntentRegistry { return a.intentRegistry }

/*
 * Registry returns the skill registry for external registration.
 * desc: Exposes the tool registry so callers can register additional skills.
 * return: pointer to the toolapi.Registry.
 */
func (a *Agent) Registry() *toolapi.Registry {
	return a.registry
}

/*
 * Memory returns the agent's persistent memory.
 * desc: Exposes the memory subsystem for external read/write access.
 * return: pointer to the Memory instance.
 */
func (a *Agent) Memory() *Memory {
	return a.memory
}

func (a *Agent) Workspace() string {
	return a.cfg.Workspace
}

// SoulPrompt returns the agent's resolved soul/persona prompt — the operator's
// SOUL override (dataDir/prompts.md or SOUL.md) if present, else the embedded
// default. Exposed so API-layer lanes (the vision fallback) can compose the same
// persona; the chat lane uses a.soulPrompt directly via Converse.
func (a *Agent) SoulPrompt() string {
	return a.soulPrompt
}

/*
 * Submit queues a trigger for investigation.
 * desc: Non-blocking enqueue. Drops the trigger if the queue is full.
 * param: t - the Trigger to queue.
 */
// The kernel owns the worker pool, so these are one-line accessors onto it.
// They are on Agent because a host with a dashboard adjusts concurrency while
// the process runs, and reaching through Kernel() for that is ceremony.

// InFlight reports whether any run is currently executing.
func (a *Agent) InFlight() bool { return a.kernel.InFlight() }

// SetConcurrency live-resizes how many runs execute at once.
func (a *Agent) SetConcurrency(n int) { a.kernel.SetConcurrency(n) }

// Concurrency returns the current limit on concurrent runs.
func (a *Agent) Concurrency() int { return a.kernel.Concurrency() }

/*
 * SubmitSync runs a trigger and waits for its result.
 * desc: Submit queues and returns immediately; this blocks until the run
 *       finishes, which is what an interactive caller needs — a chat request
 *       has somebody waiting on the other end.
 * param: ctx - cancels the wait, not necessarily the run.
 * param: t - the trigger.
 * return: the result, or an error.
 */
func (a *Agent) SubmitSync(ctx context.Context, t Trigger) (*SyncResult, error) {
	return a.kernel.SubmitSync(ctx, t)
}

func (a *Agent) Submit(t Trigger) {
	select {
	case a.triggers <- t:
		log.Printf("[agent] trigger queued: type=%s id=%s", t.Type, t.ID)
	default:
		log.Printf("[agent] trigger dropped (queue full): type=%s id=%s", t.Type, t.ID)
	}
}

// InitKernel builds the kernel + its built-in modules and spawns the event
// loop in a goroutine. Callers that need SubmitSync before Start blocks on
// its main loop can call InitKernel synchronously first — kernel is non-nil
// as soon as InitKernel returns. Start calls InitKernel itself, so if you
// use Start you don't need to call this.
func (a *Agent) InitKernel(ctx context.Context) {
	if a.kernel != nil {
		return
	}
	a.kernel = NewKernel(a)
	a.kernel.Register(NewHeartbeatModule(30 * time.Second))
	a.kernel.Register(&ExecutiveModule{})
	go a.kernel.Run(ctx)
}

/*
 * Start runs the agent loop: dequeue trigger, investigate, repeat.
 * desc: Blocks until ctx is cancelled. Periodically prunes expired memory entries.
 * param: ctx - context controlling the agent's lifetime.
 */
/*
 * Stop ends this agent, whatever the context it was given is doing.
 * desc: For an application that replaces its agent while the process keeps
 *       running — a model setting changed, a role changed. Without it the
 *       agent being replaced holds its kernel, its scheduler workers and its
 *       event loop until the process exits, because every rebuild is handed
 *       the same process-lifetime context.
 *
 *       Safe before Start, safe twice, safe from any goroutine. Returns as
 *       soon as the stop is signalled rather than waiting for the workers to
 *       drain, which is what a caller replacing an agent wants: the work in
 *       flight belongs to the old agent and ends with it.
 */
func (a *Agent) Stop() {
	a.stopOnce.Do(func() { close(a.stopped) })
}

func (a *Agent) Start(ctx context.Context) {
	dagLabel := "off"
	if a.cfg.DAGEnabled {
		dagLabel = "on"
	}
	log.Printf("[agent] started (model=%s, maxTurns=%d, rateLimit=%d/hr, dag=%s)",
		a.cfg.LLMModel, a.cfg.MaxTurns, a.cfg.RateLimit, dagLabel)

	// An agent can be stopped on its own, not only by ending the context it was
	// given. An application that replaces its agent — because a model setting
	// changed, or a role did — hands the replacement the same process-lifetime
	// context, so without this the one being replaced keeps its kernel, its
	// scheduler workers and this loop running until the process exits.
	//
	// Derived here rather than in New because this is where the context arrives,
	// and read through a channel closed by Stop so that stopping an agent before
	// it has started still stops it. Start is usually called in a goroutine, so
	// the two orders are both real.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Warm the tool index now that the tools are in it.
	//
	// New builds the index before an application has registered anything, which
	// is the only order it can offer — tools are registered against the agent it
	// returns. The index catches up by itself on its first use, but "its first
	// use" is the first plan of the first run, which would then be ranked on
	// words while the embeddings were still being fetched. Doing it here costs a
	// boot nothing and means the first query is ranked like the thousandth.
	//
	// After the cancel above, not before: this goroutine reads ctx, and the line
	// above REASSIGNS it. Started earlier, the two race — one goroutine reading
	// the variable while another writes it — and the warming would also outlive
	// a stopped agent, since it held the context from before the cancel was
	// derived.
	if a.toolIndex != nil {
		warmCtx := ctx
		go func() {
			a.toolIndex.Rank(warmCtx, "")
			if indexed, total := a.toolIndex.Ready(); total > 0 && indexed < total {
				log.Printf("[agent] tool index warming: %d of %d tools", indexed, total)
			}
		}()
	}
	go func() {
		select {
		case <-a.stopped:
			cancel()
		case <-ctx.Done():
		}
	}()

	a.InitKernel(ctx)

	// Memory prune ticker
	pruneTicker := time.NewTicker(10 * time.Minute)
	defer pruneTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			a.gate.Close()
			log.Printf("[agent] stopped")
			return

		case trigger := <-a.triggers:
			a.kernel.Submit(trigger)

		case <-pruneTicker.C:
			if n := a.memory.Prune(); n > 0 {
				log.Printf("[agent] pruned %d expired memory entries", n)
			}
		}
	}
}

// Kernel returns the kernel instance. Used by API/CLI for SubmitSync.
func (a *Agent) Kernel() *Kernel {
	return a.kernel
}

// InitEmbeddings is retained for applications that called it. It does nothing:
// the tool index is built by New and warms itself in the background, so there
// is no longer a call an application has to remember to make after registering
// its tools — which was the failure mode, since nothing in this repository ever
// made it.
//
// Deprecated: remove the call. It will be deleted.
func (a *Agent) InitEmbeddings(context.Context) error { return nil }

/*
 * relevantTools returns the ranked list of executable tools (registry entries
 * with Execute methods).
 * desc: "Tools" here means things that DO work — bash, file_read, compute,
 *       etc. Uses embedding-based semantic ranking if enabled, else returns
 *       all registered tools. Guidance-only SkillMD entries (planning
 *       guidance, no Execute) are NOT included — those live in
 *       a.skillGuidance and are consumed separately via the classifier /
 *       preflight pipeline.
 * param: ctx - context for the embedding API call.
 * param: triggerText - the trigger text to rank tools against.
 * param: scope - resolved tool access scope (nil for full access).
 * return: ordered slice of tool names visible to the executive.
 */
func (a *Agent) relevantTools(ctx context.Context, graph *Graph, trigger Trigger, objective string) ([]string, []string) {
	scope := trigger.Scope
	if objective == "" {
		objective = a.formatTriggerWithBackground(trigger)
	}

	// How the registry becomes the list, step by step.
	//
	// Written whether or not a step changes anything: most of them leave the
	// list alone in the ordinary case, and a step that changed nothing is the
	// answer most of the time. Reading "why was the planner shown all of them"
	// used to mean reading five functions.
	var narrowing []string
	step := func(name string, before int, after int, why string) {
		entry := fmt.Sprintf("%s %d->%d", name, before, after)
		if why != "" {
			entry += ", " + why
		}
		narrowing = append(narrowing, entry)
	}

	var base []string
	ranked := "words"
	if a.toolIndex != nil {
		base = a.toolIndex.Rank(ctx, objective)
		if a.cfg.EmbeddingsEnabled {
			ranked = "vectors"
		}
	} else {
		base = a.registry.List()
		ranked = "registry order, no index"
	}
	step("rank", len(base), len(base), "ordered by "+ranked)

	// The agent tool is never offered to the executive/planner — that would let
	// an agent spawn an agent (unbounded recursion). It is reachable only when a
	// lane names it directly (the chat lane's chat_tools). Strip it here.
	if len(base) > 0 {
		pruned := make([]string, 0, len(base))
		for _, n := range base {
			if n != agentToolName {
				pruned = append(pruned, n)
			}
		}
		before := len(base)
		base = pruned
		step("strip-agent-tool", before, len(base), "")
	}

	// The shell goes first, whatever the ranking made of it.
	//
	// It is the one tool that covers what no other tool does, and a search over
	// descriptions has no way to know that: asked for the latest transactions on
	// a blockchain, the ranking put the three web tools at the top and the shell
	// fourteenth, when reading an RPC endpoint with curl is a route to the
	// answer. Ranking answers "what is this task about"; the shell is there for
	// when the answer to that question turns out to be wrong.
	base = shellFirst(base)
	step("shell-first", len(base), len(base), "bash promoted, none removed")

	// A run with nobody watching does not get the tools that exist to be asked
	// for. A tool says so itself (toolapi.InteractiveOnly); this package only
	// asks whether anyone is there, which the application states by marking the
	// run autonomous.
	if a.unattended(trigger) {
		before := len(base)
		kept := base[:0]
		for _, name := range base {
			if tool, ok := a.registry.Get(name); ok && toolapi.RequiresHuman(tool) {
				continue
			}
			kept = append(kept, name)
		}
		base = kept
		step("unattended", before, len(base), "dropped tools that exist to be asked for")
	} else {
		step("unattended", len(base), len(base), "someone is watching, nothing dropped")
	}

	// Apply scope filtering — tools not in scope are invisible to the executive.
	// nil scope = full access (CLI local user).
	// Wildcard "*" in AllowedTools means all tools.
	if scope != nil && !scope.AllowedTools["*"] {
		before := len(base)
		filtered := base[:0]
		for _, name := range base {
			if scope.AllowedTools[name] {
				filtered = append(filtered, name)
			}
		}
		base = filtered
		step("scope", before, len(base), "caller's allowed tools")
	} else {
		step("scope", len(base), len(base), "no scope set, all allowed")
	}

	// The groups preflight picked decide how much of each tool is shown, not
	// which tools are: their tools in full, the rest in one line. See
	// toolIndexEntry.
	if groups := pickedGroups(graph); len(groups) > 0 {
		full := len(a.toolsInGroups(base, groups))
		step("groups", len(base), len(base), fmt.Sprintf("preflight picked %s: %d in full, %d in one line",
			strings.Join(groups, ", "), full, len(base)-full))
	} else {
		step("groups", len(base), len(base), "none picked, every tool in full")
	}

	// Last, and only here, does the list get shorter for reasons of size. The
	// planner is shown a signature and a return shape per tool, and that is what
	// stops fitting once a registry is large. Trimming after the visibility
	// rules means the budget is spent on tools this run could actually call.
	beforeFit := len(base)
	base = a.fitToolIndex(graph, base)
	step("fit-budget", beforeFit, len(base), "trimmed from the bottom only if over budget")
	return base, narrowing
}

// shellFirst moves the shell to the front, leaving everything else in order.
// A registry without one is returned untouched.
func shellFirst(names []string) []string {
	for i, n := range names {
		if n != shellToolName {
			continue
		}
		if i == 0 {
			return names
		}
		out := make([]string, 0, len(names))
		out = append(out, n)
		out = append(out, names[:i]...)
		return append(out, names[i+1:]...)
	}
	return names
}

// fitToolIndex drops from the end of names until the planner's tool index fits
// toolIndexBudgetChars.
//
// A registry small enough to show whole is shown whole, which is the case this
// engine has shipped in so far: twenty-seven tools compile to roughly seventeen
// thousand characters. Narrowing is what a large registry costs, not a thing
// done to a small one, and the caller has already put the tools most likely to
// be needed at the front.
func (a *Agent) fitToolIndex(graph *Graph, names []string) []string {
	if a == nil || a.registry == nil || len(names) == 0 {
		return names
	}
	indexCap := a.budget(toolIndexBudget)
	total := 0
	for i, n := range names {
		total += toolIndexEntrySize(a.registry, n, pickedGroups(graph))
		if total > indexCap {
			// Never return nothing: one tool too large for the budget is still
			// the tool this run was told to use.
			if i == 0 {
				i = 1
			}
			log.Printf("[agent] tool index over budget: showing %d of %d tools (%d chars)",
				i, len(names), indexCap)
			// Counted in tools rather than characters: what a planner lost here
			// is not part of a value, it is a tool it cannot see at all.
			graph.recordCut("tool index", len(names), i)
			return names[:i]
		}
	}
	return names
}

// toolSectionLines appends the body of an "## Available Tools" section to sb — one
// bullet "- **name**: desc — `params`" per registered tool whose resolved intent
// rank is within `intent`. Names in `exclude` are skipped: the self-spawn guards
// (agent everywhere; debug for Holmes) live here so every DAG node that lists tools
// to a model applies them the same way the executive's relevantTools does. The
// caller writes its own header/caption; this writes only the tool bullets.
func (a *Agent) toolSectionLines(sb *strings.Builder, intent int, exclude ...string) {
	skip := make(map[string]bool, len(exclude))
	for _, n := range exclude {
		skip[n] = true
	}
	for _, name := range a.registry.List() {
		if skip[name] {
			continue
		}
		sk, ok := a.registry.Get(name)
		if !ok {
			continue
		}
		if a.intentRegistry.ResolveToolIntent(name, sk, nil) > intent {
			continue
		}
		sb.WriteString(fmt.Sprintf("- **%s**: %s — `%s`\n", name, sk.Description(), string(sk.Parameters())))
	}
}

/*
 * Interject sends a user message to an active investigation.
 * desc: Non-blocking enqueue of a human message for injection into the
 *       investigation as an interjection reflection.
 * param: msg - the operator's message text.
 * return: false if no investigation is running or the channel is full.
 */
func (a *Agent) Interject(session, msg string) bool {
	if a.kernel == nil {
		return false
	}
	return a.kernel.Interject(session, msg)
}

// Cancel stops the running investigation for a session — the Stop button. Returns
// true if one was running. Unlike a client disconnect (which only stops the API
// handler waiting), this cancels the job's context so the DAG actually unwinds.
func (a *Agent) Cancel(session string) bool {
	if a.kernel == nil {
		return false
	}
	return a.kernel.Cancel(session)
}

/*
 * SubscribeDAG creates a subscriber channel for DAG events.
 * desc: Returns a read-only channel and an unsubscribe function. The channel
 *       receives all DAGEvent values broadcast during investigations.
 * return: read-only DAGEvent channel and cleanup function.
 */
func (a *Agent) SubscribeDAG() (<-chan DAGEvent, <-chan struct{}, func()) {
	a.dagMu.Lock()
	defer a.dagMu.Unlock()

	a.dagSubID++
	id := a.dagSubID
	sub := dagSub{ch: make(chan DAGEvent, 64), lost: make(chan struct{}, 1)}
	a.dagSubs[id] = sub

	unsub := func() {
		a.dagMu.Lock()
		delete(a.dagSubs, id)
		a.dagMu.Unlock()
		// Drain any buffered events so senders don't block
		for {
			select {
			case <-sub.ch:
			default:
				return
			}
		}
	}
	return sub.ch, sub.lost, unsub
}

/*
 * dagFanOut reads from a Graph observer channel and broadcasts to all subscribers.
 * desc: Runs as a goroutine, forwarding every event from the graph observer
 *       to all registered DAG subscribers. The graph tags each event with its
 *       own SessionID so concurrent investigations stay separable downstream.
 * param: src - the source channel from the Graph observer.
 * param: graph - the investigation that owns this observer channel.
 */
func (a *Agent) dagFanOut(src <-chan DAGEvent, graph *Graph) {
	defer guardLoop("the DAG event fan-out")
	for evt := range src {
		a.broadcastDAGEvent(graph, evt)
	}
}

/*
 * broadcastDAGEvent sends an event to all DAG subscribers (non-blocking per sub).
 * desc: Drops events for slow subscribers to prevent blocking the pipeline.
 *       Tags the event with the emitting graph's SessionID when the caller
 *       hasn't set one, so subscribers can route by session. graph may be nil
 *       for paths with no investigation graph (e.g. the ReAct loop), in which
 *       case the event's own SessionID (if any) is kept as-is.
 * param: graph - the investigation that emitted the event (may be nil).
 * param: evt - the DAGEvent to broadcast.
 */
func (a *Agent) broadcastDAGEvent(graph *Graph, evt DAGEvent) {
	if evt.SessionID == "" && graph != nil {
		evt.SessionID = graph.SessionID
	}
	if graph != nil && evt.Type == "node" {
		graph.shown.put(evt.Node)
	}

	// Anything that is not a piece of a reply goes out behind the text already
	// waiting, not in front of it. A reader that received "done" and then the
	// last of the answer would append text after the turn it belongs to.
	if !isStreamedText(evt.Type) {
		a.flushStreams(evt.SessionID)
	}
	a.deliver(evt)
}

/*
 * streamChunk holds a piece of streamed text for the ones behind it.
 * desc: Every chunk used to be its own broadcast. A reply of a couple of
 *       thousand tokens is hundreds of events, all through one 64-deep channel
 *       per subscriber, and the send that finds it full is dropped — so the
 *       event lost was whichever came next, which is the node reaching its
 *       terminal state or the run reporting itself done. The run finished, the
 *       answer was stored, and the trace kept spinning on "synthesize" until the
 *       page was reloaded. The frontend already carried a note saying exactly
 *       this, and a repair that only runs inside the handler for the event being
 *       dropped.
 *
 *       Coalescing is the half that removes the cause: tens of events instead of
 *       hundreds, and a buffer that stops filling. Not dropping state is the
 *       half that makes the rest survivable — see deliver.
 * param: graph - the run's graph, or nil.
 * param: session - the session this text belongs to.
 * param: evType - "outcome" or "reasoning"; they are held separately so the
 *        answer and the thinking do not interleave into one blob.
 * param: chunk - the text as it arrived.
 */
func (a *Agent) streamChunk(graph *Graph, session, evType, chunk string) {
	if session == "" && graph != nil {
		session = graph.SessionID
	}
	key := session + "\x00" + evType

	a.streamMu.Lock()
	if a.streamBuf == nil {
		a.streamBuf = make(map[string]*streamPending)
	}
	p, ok := a.streamBuf[key]
	if !ok {
		p = &streamPending{session: session, evType: evType}
		a.streamBuf[key] = p
	}
	p.text += chunk
	if p.timer == nil {
		// The tail needs no separate flush: the last chunk schedules this, and it
		// fires whether or not another chunk follows.
		p.timer = time.AfterFunc(streamFlushDelay, func() { a.flushStreamKey(key) })
	}
	a.streamMu.Unlock()
}

// flushStreamKey sends one pending buffer, if it still holds anything.
func (a *Agent) flushStreamKey(key string) {
	a.streamMu.Lock()
	p := a.streamBuf[key]
	if p == nil || p.text == "" {
		if p != nil {
			p.timer = nil
		}
		a.streamMu.Unlock()
		return
	}
	text, session, evType := p.text, p.session, p.evType
	p.text = ""
	p.timer = nil
	a.streamMu.Unlock()

	a.deliver(DAGEvent{Type: evType, Text: text, SessionID: session})
}

// flushStreams sends everything a session is still holding, in order, before an
// event that must not arrive ahead of it.
func (a *Agent) flushStreams(session string) {
	a.streamMu.Lock()
	var keys []string
	for key, p := range a.streamBuf {
		if p.session == session && p.text != "" {
			keys = append(keys, key)
		}
	}
	a.streamMu.Unlock()
	for _, key := range keys {
		a.flushStreamKey(key)
	}
}

/*
 * deliver hands one event to every subscriber.
 * desc: Streamed text may be dropped when a subscriber cannot keep up — it is
 *       already on its way to the database and the page refetches it. Everything
 *       else is a fact about the run that exists nowhere else, so a subscriber
 *       that cannot take one is signalled instead of silently skipped: its
 *       reader closes the connection, the browser reconnects, and it resyncs.
 *       A forced reconnect is something a client recovers from. A dropped
 *       terminal event is not.
 * param: evt - the event, with its SessionID already set.
 */
func (a *Agent) deliver(evt DAGEvent) {
	lossless := !isStreamedText(evt.Type)

	a.dagMu.RLock()
	defer a.dagMu.RUnlock()

	for _, sub := range a.dagSubs {
		select {
		case sub.ch <- evt:
		default:
			if !lossless {
				continue // text: the page can fetch it back
			}
			select {
			case sub.lost <- struct{}{}:
				log.Printf("[dag] subscriber buffer full on a %q event — asking it to reconnect", evt.Type)
			default: // already told
			}
		}
	}
}

/*
 * LLMClient returns the agent's LLM client for fallback chat.
 * desc: Exposes the reasoning LLM client for direct use by API handlers.
 * return: pointer to the llm.Client.
 */
func (a *Agent) LLMClient() *llm.Client {
	return a.llm
}

/*
 * DAGEnabled returns true if the DAG investigation engine is configured.
 * desc: Reads the DAGEnabled flag from the agent configuration.
 * return: true if DAG mode is enabled.
 */
func (a *Agent) DAGEnabled() bool {
	return a.cfg.DAGEnabled
}

/*
 * SetExecutionMode sets whether a turn is routed before it is planned.
 * desc: Read at run time by the scheduler, which chooses between routing the
 *       query and going straight to a plan, and by unattended(), which withholds
 *       every tool declaring RequiresHuman from an autonomous run. Settable
 *       because it is a policy, not a connection: an operator changing it means
 *       the next turn, not the next process. Refuses a value
 *       ParseExecutionMode does not recognise, leaving the mode as it was —
 *       a config door that accepted a typo and stored it would put the daemon
 *       back in the state that parser exists to prevent.
 * param: mode - "chat", "auto", "agent", or "" to mean auto.
 * return: whether the mode was recognised and applied.
 */
func (a *Agent) SetExecutionMode(mode string) bool {
	parsed, ok := ParseExecutionMode(mode)
	if !ok {
		return false
	}
	a.cfg.ExecutionMode = parsed
	return true
}

/*
 * SetReasoning sets the reasoning lane's thinking switch.
 * desc: Read at run time by prepare(), on every call that lane makes, and by the
 *       two clocks that size a reasoning run. Settable for the same reason as
 *       the mode above, and needed for a sharper one: this value was
 *       reachable through the config API before it was reachable here, so
 *       setting it wrote the file and left the running lane on its previous
 *       answer. A setting that persists without taking effect is worse than one
 *       that does neither, because the file then disagrees with the behaviour
 *       and the file is what an operator reads.
 * param: mode - "on", "off", or "" for the model's own default.
 * return: whether the value was recognised and applied.
 */
func (a *Agent) SetReasoning(mode string) bool {
	parsed, ok := ParseReasoning(mode)
	if !ok {
		return false
	}
	a.llmReasoning = parsed
	return true
}

/*
 * SetPlanLimits sets how many times a run may investigate and re-plan.
 * desc: Both are read at run time by the scheduler, each time it decides whether
 *       to open another investigation or ask for another plan. Grouped because they are patched together and were orphaned together:
 *       each was written to the config file and persisted, and each was read by
 *       the engine from its own copy taken at construction, so an operator
 *       raising a limit in the settings pane changed the file and nothing else
 *       until the next restart.
 *
 *       A zero or negative value leaves that number alone rather than setting a
 *       limit of none — the patch carries only the fields it means to change,
 *       and the ones it omits arrive here as zero.
 *
 *       The safety level is not here. It reaches the engine as the node's
 *       clearance rank, which SetClearance already changes.
 * param: maxInvestigations, maxReplans - the new values, or zero to leave each unchanged.
 */
func (a *Agent) SetPlanLimits(maxInvestigations, maxReplans int) {
	if maxInvestigations > 0 {
		a.cfg.MaxInvestigations = maxInvestigations
	}
	if maxReplans > 0 {
		a.cfg.MaxReplans = maxReplans
	}
}

/*
 * SetDAGMode sets which graph shape a run uses.
 * desc: Read at run time by the scheduler and the executive, each run, when they
 *       decide what shape of graph to build. Orphaned the same way the limits
 *       above were.
 * param: mode - the DAG mode name; empty leaves it unchanged.
 */
func (a *Agent) SetDAGMode(mode string) {
	if mode != "" {
		a.cfg.DAGMode = mode
	}
}

/*
 * SetDAGEnabled toggles DAG mode at runtime.
 * desc: Allows live switching between DAG and ReAct execution for benchmarking.
 * param: enabled - true for DAG, false for ReAct
 */
func (a *Agent) SetDAGEnabled(enabled bool) {
	a.cfg.DAGEnabled = enabled
}

// SetVisionModel sets the default vision lane (provider name + model id). Empty
// model disables the dedicated lane.
//
// Callable at run time because builtin_vision.go reads it when image_read runs,
// so an operator changing the vision model changes the next image a run opens
// rather than the next process.
func (a *Agent) SetVisionModel(provider, model string) {
	a.visionProvider = provider
	a.visionModel = model
}

// VisionModel returns the default vision lane (provider, model).
func (a *Agent) VisionModel() (provider, model string) {
	return a.visionProvider, a.visionModel
}

// SetChatModel sets the default chat lane (provider, model). Empty model ⇒ the
// chat lane uses the reasoning model.
//
// Callable at run time because resolveChat reads it per request, so a change
// lands on the next message rather than needing the service restarted.
func (a *Agent) SetChatModel(provider, model string) {
	a.chatProvider = provider
	a.chatModel = model
}

// ChatModel returns the default chat lane (provider, model).
func (a *Agent) ChatModel() (provider, model string) {
	return a.chatProvider, a.chatModel
}

// SetRouteModel pins the model that makes the routing decision (empty ⇒ the
// executor lane). Live-applied so the config API/CLI can change it at runtime.
func (a *Agent) SetRouteModel(provider, model string) {
	a.routeProvider = provider
	a.routeModel = model
}

// RouteModel returns the pinned routing model (provider, model).
func (a *Agent) RouteModel() (provider, model string) {
	return a.routeProvider, a.routeModel
}

// SetAnswerModel pins the model that writes the FINAL answer — the aggregator
// (investigate path) and the chat lane. Empty ⇒ the heavy/reasoning lane. This is
// the model a user perceives as "the AI"; it does open-ended generation, not tool
// calls, so a thinking model is fine here.
//
// Callable at run time because model_route.go reads it on every answer-lane
// call, so a change reaches a run already under way.
func (a *Agent) SetAnswerModel(provider, model string) {
	a.answerProvider = provider
	a.answerModel = model
}

// AnswerModel returns the pinned answer model (provider, model).
func (a *Agent) AnswerModel() (provider, model string) {
	return a.answerProvider, a.answerModel
}

/*
 * DAGMode returns the configured DAG execution mode.
 * desc: Returns the DAG mode string from the agent configuration.
 * return: one of "reflect", "nReflect", or "orchestrator".
 */
func (a *Agent) DAGMode() string {
	return a.cfg.DAGMode
}

/*
 * InitSkills loads SKILL.md skills and starts the hot-reload watcher.
 * desc: Scans default and extra directories for SKILL.md files, registers
 *       them (skipping builtins), and starts a polling watcher for changes.
 * param: ctx - context controlling the watcher's lifetime.
 * param: extraDirs - additional directories to scan for SKILL.md files.
 * param: pollSec - watcher polling interval in seconds.
 * return: error if directory scanning fails.
 */
// AddPluginSkill takes a plugin's skill card as text and makes it guidance the
// planner sees, the same place a SKILL.md on disk ends up.
//
// A plugin ships a skill because its tool description cannot carry order. The
// description says what image_edit does; the skill says probe the file before
// editing it. Before this existed the bridge fetched each card and logged that it
// was holding one, so that instruction never reached the planner it was written
// for.
//
// A card that will not parse is named and skipped, because a run behaves as
// though it was never written either way, and silence there is the bug this
// method exists to fix.
func (a *Agent) AddPluginSkill(name, markdown string) {
	fm, body, err := skillmd.Parse([]byte(markdown))
	if err != nil {
		log.Printf("[agent] plugin %q ships a skill that will not parse, so it is not loaded: %v", name, err)
		return
	}
	if fm.Name == "" {
		fm.Name = name
	}
	if a.registry.IsBuiltin(fm.Name) {
		log.Printf("[agent] plugin skill %q not loaded: a builtin of that name exists", fm.Name)
		return
	}
	// No baseDir and no filePath: this card came over HTTP, not off disk, so
	// nothing should try to re-read or watch it.
	a.skillGuidance[fm.Name] = skillmd.NewSkillMD(fm, body, "", "", time.Now(), a.registry)
	log.Printf("[agent] loaded plugin skill %q (%d bytes of guidance)", fm.Name, len(body))
}

func (a *Agent) InitSkills(ctx context.Context, extraDirs []string, pollSec int) error {
	dirs := skillmd.DefaultDirs(a.cfg.DataDir, a.cfg.Workspace)
	dirs = append(dirs, extraDirs...)

	loaded, err := skillmd.LoadFromDirs(dirs, a.registry)
	if err != nil {
		return err
	}

	var toolCount, guidanceCount int
	for _, s := range loaded {
		// Skip if a builtin already has this name
		if a.registry.IsBuiltin(s.Name()) {
			log.Printf("[agent] skip SKILL.md %q: builtin exists", s.Name())
			continue
		}
		if s.HasCommandDispatch() {
			// Skills with CommandDispatch wrap a real tool — register in tool registry
			a.registry.Replace(s, "skillmd:"+s.FilePath())
			toolCount++
		} else {
			// Guidance-only skills — store separately for executive injection
			a.skillGuidance[s.Name()] = s
			guidanceCount++
		}
	}

	interval := time.Duration(pollSec) * time.Second
	w := skillmd.NewWatcher(dirs, a.registry, interval)
	for _, s := range loaded {
		if !a.registry.IsBuiltin(s.Name()) {
			w.SetManaged(s)
		}
	}
	go w.Start(ctx)

	if len(loaded) > 0 {
		log.Printf("[agent] loaded %d SKILL.md skills (%d tools, %d guidance), watcher started (%ds interval)",
			len(loaded), toolCount, guidanceCount, pollSec)
	}
	return nil
}

/*
 * ToolsInfo returns metadata for all tools/skills (dashboard).
 * desc: Delegates to the registry's ListInfo method.
 * return: slice of ToolInfo structs for all registered tools.
 */
func (a *Agent) ToolsInfo() []toolapi.ToolInfo {
	return a.registry.ListInfo()
}

/*
 * SetToolReach sets how far a tool may be called from (dashboard).
 * desc: Off means nothing may call it, local means this agent's own runs may,
 *       everywhere adds whatever the application lets call in from elsewhere.
 *       The third state is the one a boolean cannot hold: a tool that is fine
 *       to run here can be a poor thing to let a stranger trigger.
 * param: name - the tool name.
 * param: reach - the desired reach.
 * return: error if the tool is not found.
 *
 * Callable at run time because reach is consulted on every lookup — Get
 * requires ReachLocal, GetForRemote requires ReachEverywhere — so withdrawing
 * a tool takes effect on the next call rather than the next restart. That is
 * the point of it: an operator narrowing what a node will do for strangers
 * is not waiting for a restart to be obeyed.
 */
func (a *Agent) SetToolReach(name string, reach toolapi.Reach) error {
	return a.registry.SetReach(name, reach)
}

/*
 * GateInfo returns current gate configuration including IGX clearance and lockdown.
 * desc: Exposes gate settings for dashboard display.
 * return: rateLimit, maxTurns, clearance level, and lockdown status.
 */
func (a *Agent) GateInfo() (rateLimit, maxTurns, clearance int, lockdown bool) {
	rl, mt := a.gate.Info()
	return rl, mt, a.clearance.Clearance(), a.gate.Lockdown()
}

// providerClient is the client for one entry of the provider catalog. Its wire
// is the entry's Type, or its name.
func providerClient(cfg Config, name string, p ProviderCreds) *llm.Client {
	wire := p.Type
	if wire == "" {
		wire = name
	}
	return llm.NewClientWithProvider(wire, p.Endpoint, p.APIKey, "").Limits(cfg.Limits).Thinks(cfg.Thinks).Catalog(cfg.Catalog).Transport(cfg.LLMTransport)
}

/*
 * SetProvider replaces one entry of the provider catalog the lanes route
 * through, at run time. An empty key removes it.
 * desc: The map is replaced, not written to, so a lane reading the old one
 *       mid-call is not reading a map being changed.
 */
func (a *Agent) SetProvider(name string, p ProviderCreds) {
	clients := maps.Clone(a.providerClients)
	creds := maps.Clone(a.cfg.Providers)
	if clients == nil {
		clients = map[string]*llm.Client{}
	}
	if creds == nil {
		creds = map[string]ProviderCreds{}
	}
	creds[name] = p
	if p.APIKey == "" {
		delete(clients, name)
	} else {
		clients[name] = providerClient(a.cfg, name, p)
	}
	a.providerClients, a.cfg.Providers = clients, creds
}

/*
 * SetLLMClient hot-swaps the reasoning LLM client at runtime.
 * desc: Creates a new client with the given provider settings and updates config.
 * param: provider - the LLM provider name.
 * param: endpoint - the API endpoint URL.
 * param: apiKey - the API key.
 * param: model - the model identifier.
 *
 * Callable at run time because model_route.go resolves the heavy lane through
 * this client on every call, so a re-pointed endpoint takes effect on work
 * already going.
 */
func (a *Agent) SetLLMClient(provider, endpoint, apiKey, model string) {
	a.llm = llm.NewClientWithProvider(provider, endpoint, apiKey, model).Limits(a.cfg.Limits).Thinks(a.cfg.Thinks).Catalog(a.cfg.Catalog).Transport(a.cfg.LLMTransport)
	a.cfg.LLMEndpoint = endpoint
	a.cfg.LLMAPIKey = apiKey
	a.cfg.LLMModel = model
}

/*
 * SetExecutorClient hot-swaps the executor LLM client at runtime.
 * desc: Creates a new client for the executor model (reflection, observer, micro-planner).
 * param: provider - the LLM provider name.
 * param: endpoint - the API endpoint URL.
 * param: apiKey - the API key.
 * param: model - the model identifier.
 *
 * Callable at run time because model_route.go resolves the light lane through
 * this client on every call, and dispatcher.go hands it to compute steps.
 */
func (a *Agent) SetExecutorClient(provider, endpoint, apiKey, model string) {
	a.executor = llm.NewClientWithProvider(provider, endpoint, apiKey, model).Limits(a.cfg.Limits).Thinks(a.cfg.Thinks).Catalog(a.cfg.Catalog).Transport(a.cfg.LLMTransport)
}

/*
 * ExecutorClient returns the executor LLM client (for compactor etc.).
 * desc: Exposes the executor client for external use.
 * return: pointer to the executor llm.Client.
 */
func (a *Agent) ExecutorClient() *llm.Client {
	return a.executor
}

/*
 * SetClearanceChecker sets the external authorization checker.
 * desc: Configures the agent to validate tool calls against an external
 *       authorization endpoint before execution.
 * param: cc - the ClearanceChecker implementation.
 *
 * Callable at run time because clearance.go asks it on every gated tool call,
 * which is what lets an operator put a checker in front of a running agent
 * rather than restarting to gain one.
 */
func (a *Agent) SetClearanceChecker(cc ClearanceChecker) {
	a.clearanceCheck = cc
}

/*
 * SetClearance updates the node's IGX clearance rank at runtime.
 * desc: Called externally to update clearance at runtime. The value is a
 *       raw rank from the intent registry — callers are responsible for
 *       resolving names to ranks before passing them in.
 * param: level - the new clearance rank.
 */
func (a *Agent) SetClearance(level int) {
	a.clearance.Set(level)
}

/*
 * NodeClearance returns the current IGX clearance level.
 * desc: Thread-safe read of the current clearance value.
 * return: the current clearance integer.
 */
func (a *Agent) NodeClearance() int {
	return a.clearance.Clearance()
}

/*
 * UpdateGate modifies gate configuration at runtime.
 * desc: Updates rate limit, max turns, clearance and lockdown as specified.
 *       nil values are left unchanged.
 *
 *       Setting the clearance marks it explicit, so a later registry load
 *       does not overwrite the operator's choice with the registry's default
 *       — which is the whole point of raising or lowering it by hand.
 * param: rateLimit - new rate limit (nil to keep current).
 * param: maxTurns - new max turns (nil to keep current).
 * param: clearance - new clearance rank (nil to keep current).
 * param: lockdown - new lockdown state (nil to keep current).
 */
func (a *Agent) UpdateGate(rateLimit, maxTurns, clearance *int, lockdown *bool) {
	a.gate.Update(rateLimit, maxTurns)
	if clearance != nil {
		a.clearance.Set(*clearance)
		a.clearanceExplicit = true
	}
	if lockdown != nil {
		a.gate.SetLockdown(*lockdown)
	}
}
