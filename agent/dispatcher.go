package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Compdeep/kaiju/agent/gates"
	"github.com/Compdeep/kaiju/agent/toolapi"
	"github.com/Compdeep/kaiju/sandbox"
)

/*
 * toolThrottle serializes concurrent calls to the same tool so that
 * external API rate limits are respected.
 * desc: Each tool gets its own mutex and last-fire timestamp. Goroutines
 *       calling waitThrottle block until the declared cooldown has elapsed
 *       since the previous call.
 */
type toolThrottle struct {
	mu    sync.Mutex
	gates map[string]*throttleGate
}

/*
 * throttleGate is a mutex and timestamp for one throttle key.
 * desc: Serializes the calls sharing that key, with a minimum gap between them.
 */
type throttleGate struct {
	mu       sync.Mutex
	lastFire time.Time
}

/*
 * newToolThrottle creates a new toolThrottle.
 * desc: Initializes the throttle with an empty gate map.
 * return: pointer to the new toolThrottle.
 */
func newToolThrottle() *toolThrottle {
	return &toolThrottle{gates: make(map[string]*throttleGate)}
}

/*
 * gate returns the throttle gate for a key, creating one if needed.
 * desc: Thread-safe lazy initialization. The key is a tool and the destination
 *       its call is addressed to, so two calls to one service wait for each
 *       other and two calls to different services do not.
 * param: name - the throttle key.
 * return: pointer to the throttleGate for this key.
 */
func (st *toolThrottle) gate(name string) *throttleGate {
	st.mu.Lock()
	defer st.mu.Unlock()
	g, ok := st.gates[name]
	if !ok {
		g = &throttleGate{}
		st.gates[name] = g
	}
	return g
}

/*
 * waitThrottle blocks until this key's cooldown has elapsed.
 * desc: Acquires the key's mutex, checks elapsed time since the last fire,
 *       sleeps for the remaining cooldown if needed, then records the new fire
 *       time. Returns early if context is cancelled.
 *
 *       The wait is served in the calling node's own goroutine, so the steps
 *       beside it keep running — a plan does not stop because one service is
 *       being asked for too much.
 * param: ctx - context for cancellation.
 * param: key - the tool and destination to throttle.
 * param: cooldown - minimum duration between calls sharing the key.
 * return: duration since the last fire time after waiting.
 */
func (st *toolThrottle) waitThrottle(ctx context.Context, key string, cooldown time.Duration) time.Duration {
	g := st.gate(key)
	g.mu.Lock()
	defer g.mu.Unlock()

	since := time.Since(g.lastFire)
	if since < cooldown {
		wait := cooldown - since
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return time.Since(g.lastFire)
		}
	}
	g.lastFire = time.Now()
	return time.Since(g.lastFire)
}

/*
 * fireNode runs a single tool node and sends the result on ch.
 * desc: Applies per-tool throttle if the tool declares one. If the node's
 *       params contain ${node.<id>.field} placeholders, the dispatcher
 *       substitutes them from upstream node outputs first. Attaches tool
 *       display hints as NodeActions before sending completion.
 * param: ctx - context for execution.
 * param: n - the Node to execute.
 * param: graph - the investigation graph.
 * param: budget - the execution budget.
 * param: ch - channel to send the completion result.
 * param: triggerID - the caller's own id for this run.
 * param: throttle - the tool throttle instance.
 * param: intent - the IGX intent level.
 * param: scope - resolved tool access scope (nil for full access).
 */
/*
 * finish is how a step ends, wherever it ran.
 * desc: A step runs here or on another target, and the two paths were kept
 *       level with each other by hand. The remote one has been found short four
 *       times now — the scope, clearance and AllowTool checks; the envelope it
 *       did not parse; a target with no executor falling through to local
 *       execution; and the display hint, which the local path attached and it
 *       did not, so a panel never appeared for a step that ran elsewhere.
 *
 *       Each was fixed where it was found, and nothing stopped the next one. So
 *       everything a completion carries beyond its four fields is assembled
 *       here, once, and neither path can be given something the other is not.
 *
 *       It returns the completion rather than sending it. The send has to stay
 *       at the call site: the panic guard sends one completion unconditionally,
 *       which is only correct while nothing runs after a send, and
 *       TestNodeCompletionsAreTerminal holds that property by reading the sends
 *       where they are written.
 * param: n - the node that ran. Its Actions gain the tool's display hint.
 * param: result - what the tool returned, empty on failure.
 * param: body - the typed body, nil for a tool that returned a string.
 * param: err - why it failed, nil on success.
 * return: the completion to send.
 */
func (a *Agent) finish(ctx context.Context, n *Node, result string, body NodeBody, err error) nodeCompletion {
	// The result is checked before any model reads it, here because both
	// paths, the step run here and the step run on a target, end here.
	// Withheld parts replace the originals; the note goes above them, and
	// the typed body is read again from the checked result so a field
	// reference cannot reach what was withheld.
	if err == nil && a.outputCheck != nil && result != "" {
		target := ""
		if a.remoteFor(n) {
			target = n.Target
		}
		if checked, note := a.checkOutput(ctx, n.ToolName, target, result); checked != result || note != "" {
			body = nil
			if msg, ok := toolapi.ParseToolMessage(checked); ok {
				body = toolMessageBody{msg: msg}
			}
			result = checked
			if note != "" {
				result = note + "\n" + checked
			}
		}
	}

	// A hint is derived from the tool as this node has it, so a step that ran
	// elsewhere gets one only when the same tool is registered here too. That is
	// the honest limit: without the tool there is nothing to ask.
	//
	// And a hint that names a PATH is only meaningful where the file is. The
	// panel opens it on the machine running the dashboard, so a path from a
	// step that ran elsewhere shows nothing — or, worse, shows this node's
	// file of that name as though it were the target's. A hint carrying
	// inline content makes no such assumption and travels.
	//
	// This is the one thing the two paths do differently, and it is written
	// here rather than by one of them quietly not doing it.
	if err == nil {
		if tool, ok := a.registry.Get(n.ToolName); ok {
			hint := toolapi.GetDisplayHint(tool, n.Params, result)
			if hint != nil && hint.Path != "" && a.remoteFor(n) {
				log.Printf("[dag] node %s ran on %s; its panel names a path on that target, so it is not shown here",
					n.ID, Text.TruncateLog(n.Target, 12))
				hint = nil
			}
			if hint != nil {
				n.Actions = append(n.Actions, NodeAction{
					Type:    "panel_show",
					Plugin:  hint.Plugin,
					Title:   hint.Title,
					Path:    hint.Path,
					Content: hint.Content,
					Mime:    hint.Mime,
					Line:    hint.Line,
				})
			}
		}
	}
	return completionOf(n.ID, result, body, err)
}

/*
 * completionOf packs a finished tool call, with its failure rolled up.
 * desc: The one place a tool's outcome becomes a completion, and so the one
 *       place that has to know a tool has two ways to say it failed: return a Go
 *       error, or return a result whose status is error. The branches above
 *       produce both — a typed tool puts the failure in its message, a legacy
 *       tool returns an error — and they rejoin here.
 *
 *       Rolled up rather than left for the reader. Every stage above this reads
 *       Err, and any stage that forgets the other half turns a failure into a
 *       success: the completion arrives with no error and no result, the node
 *       resolves carrying nothing, and the run counts a failed step as work that
 *       worked. That happened twice — once to the scheduler, once to the retry —
 *       and the second time was a repair path silently reporting success for
 *       every tool that is not a shell command.
 *
 *       The message is kept as it was. The roll-up adds the failure to Err; it
 *       does not take it out of the body, which is where the detail lives.
 * param: nodeID - the node this completes.
 * param: result - the tool's text output.
 * param: body - the tool's typed output, nil for a legacy tool.
 * param: err - the Go error, nil when the tool reported failure in its result.
 * return: the completion, with Err set whenever the step did not succeed.
 */
func completionOf(nodeID, result string, body NodeBody, err error) nodeCompletion {
	comp := nodeCompletion{NodeID: nodeID, Result: result, Body: body, Err: err}
	if comp.Err == nil {
		if toolErr, failed := toolReportedFailure(comp); failed {
			comp.Err = toolErr
		}
	}
	return comp
}

func (a *Agent) fireNode(ctx context.Context, n *Node, graph *Graph,
	budget *Budget, ch chan<- nodeCompletion, triggerID string,
	throttle *toolThrottle, intent gates.Intent, scope *ResolvedScope) {

	defer a.guardNodeCompletion("fireNode", n.ID, ch)

	// A retry the other end asked us to wait for. Served here, in this node's
	// own goroutine, rather than in the scheduler: the steps beside this one
	// keep running, which is the whole point — a plan does not stop because one
	// host is rate-limiting.
	if wait := graph.holdFor(n.ID); wait > 0 {
		log.Printf("[dag] holding %s (%s) for %s before retrying", n.ID, n.ToolName, wait.Round(time.Millisecond))
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			ch <- nodeCompletion{NodeID: n.ID, Err: ctx.Err()}
			return
		}
	}

	// Tag every node with the investigation's active skills so the
	// frontend can show which skills guided this run. Skills are
	// investigation-wide (set by preflight), not tool-specific.
	if n.Skills == nil && graph != nil && len(graph.ActiveCards) > 0 {
		n.Skills = graph.ActiveCards
	}

	// Data-flow validation lives at the executive-output boundary
	// (validatePlanSteps in executive.go), not here. Architect-grafted
	// coder nodes (NodeCompute children of a compute(deep) parent)
	// legitimately use depends_on for sequencing while communicating via
	// files on disk — they don't need ${step.N.field} placeholders.
	// Validating at dispatch time blanket-rejected them; the executive
	// boundary is the right layer because that's where the validator's
	// failure mode (planner LLM under-wiring) actually originates.

	// Substitute ${node.<id>(.path)?} templates in params from dependency
	// outputs. planStepsToNodes already rewrote the planner's
	// ${step.N(.path)?} form to ${node.<id>(.path)?}, so by this point
	// every reference points at a concrete node id. Fails fast if the
	// dep hasn't resolved or the named field is absent — same recovery
	// chain handles that case.
	if err := substituteTemplates(n, graph, a.registry); err != nil {
		log.Printf("[dag] node %s template substitution failed: %v", n.ID, err)
		ch <- a.finish(ctx, n, "", nil, fmt.Errorf("dependency injection failed: %w", err))
		return
	}

	// Direct-param validation: reject keys the tool's schema doesn't
	// declare (and whose schema forbids extras). Closes the silent-drop
	// class where the planner invents params like bash(cwd: ...).
	if tool, ok := a.registry.Get(n.ToolName); ok {
		if err := validateDirectParams(tool, n.Params); err != nil {
			ch <- a.finish(ctx, n, "", nil, err)
			return
		}
	}

	// The target as the application knows it. A step's target is what the
	// model wrote; asked first, so the scope and the dispatch below both see
	// the target the step will run on. A refusal is recorded, as every other
	// refusal of a step for a target is.
	if n.Type == NodeTool && n.Target != "" {
		resolved, err := a.resolveTarget(n.Target)
		if err != nil {
			log.Printf("[dag] node %s: invalid target %q: %v", n.ID, n.Target, err)
			err = fmt.Errorf("invalid target %q: %w", n.Target, err)
			a.audit(gates.AuditEntry{Tool: n.ToolName, Params: n.Params, Target: n.Target,
				Username: usernameOf(scope), TriggerID: triggerID,
				RunID: actionRunID(ctx, graph, triggerID), Intent: int(intent), Error: err.Error()})
			ch <- a.finish(ctx, n, "", nil, err)
			return
		}
		if resolved != n.Target {
			log.Printf("[dag] node %s: target %q is %q", n.ID, n.Target, resolved)
			n.Target = resolved
		}
	}

	// The target the step runs on: named, and allowed by the run's scope at
	// the step's impact. Asked before the step goes to this node or another,
	// so neither path can skip it. See target_scope.go.
	if err := a.checkTarget(n, scope); err != nil {
		log.Printf("[dag] node %s: %v", n.ID, err)
		ch <- a.finish(ctx, n, "", nil, err)
		return
	}

	// A step naming another target with no way to reach one is refused, not
	// run here. Falling through to local execution was defended as behaving
	// "exactly as before targets existed", which stopped being true the moment
	// a planner could name a target: process_kill aimed at another host then
	// kills a process on this one, and nothing says so.
	//
	// A target equal to this node's own id means "here" and is not this case.
	// The refusal is an error rather than a tool failure because no choice of
	// parameters fixes it — remote execution is either configured or it is not,
	// and the run should say that rather than work around it.
	if n.Type == NodeTool && n.Target != "" && n.Target != a.cfg.NodeID && a.remoteExec == nil {
		log.Printf("[dag] node %s: step is for %s and no remote executor is configured", n.ID, Text.TruncateLog(n.Target, 12))
		unreachable := fmt.Errorf("step is for %q and this agent has no remote executor, so it was not run", n.Target)
		ch <- a.finish(ctx, n, "", nil, unreachable)
		return
	}

	// A node type that is not a tool keeps running here whatever its target
	// says: compute and the other LLM-bearing types run where the agent runs.
	// Said out loud because the target is being ignored, and silence about
	// ignoring an instruction reads as having followed it.
	if n.Type != NodeTool && n.Target != "" && n.Target != a.cfg.NodeID {
		log.Printf("[dag] node %s: %s runs where the agent runs; the target %s is ignored",
			n.ID, n.Type, Text.TruncateLog(n.Target, 12))
	}

	// Remote execution: the planner named a target and the embedding
	// application supplied an executor, so hand the call over rather than
	// running it here. Local throttling is deliberately skipped — the cooldown
	// protects THIS process's rate limits, and the work is not happening in
	// this process.
	//
	// Whatever authorisation the far end applies is its own business; nothing
	// here assumes the receiving side trusts the intent travelling with the
	// request.
	if a.remoteFor(n) {
		// Three of executeToolNode's checks are asked here as well, because the
		// far end cannot ask them: it knows its own clearance and its own tool
		// list, and nothing about who asked on this side. The other three stay
		// below and are deliberately not repeated — the registry lookup and the
		// IGX gate are the RECEIVING target's to make against its own state,
		// and the throttle protects this process's rate limits, which a call
		// running elsewhere does not spend.
		// Every one of these lines is written here or nowhere. The local path
		// audits four times over — a throttle refusal, a gate refusal, a
		// clearance refusal, and the call itself — and a call that leaves this
		// node went through none of that code.
		auditRemote := func(result string, err error) {
			e := gates.AuditEntry{
				Tool:      n.ToolName,
				Params:    n.Params,
				Target:    n.Target,
				Username:  usernameOf(scope),
				TriggerID: triggerID,
				RunID:     actionRunID(ctx, graph, triggerID),
				Intent:    int(intent),
			}
			if err != nil {
				e.Error = err.Error()
			} else {
				e.Result = Text.TruncateLog(result, 500)
			}
			a.audit(e)
		}

		if err := scopeAllows(n.ToolName, scope); err != nil {
			auditRemote("", err)
			ch <- a.finish(ctx, n, "", nil, err)
			return
		}
		if err := a.checkClearance(ctx, n.ToolName, n.Params, usernameOf(scope)); err != nil {
			auditRemote("", err)
			ch <- a.finish(ctx, n, "", nil, err)
			return
		}
		// Asked last here as it is below, and after the target check for the same
		// reason the local path asks it after the gate: the rule may write to the
		// parameter map, so nothing that judges the parameters may run after it.
		// A refusal is the call's result rather than an error, so the model reads
		// why and does something else.
		if allow, reason := a.allowTool(ctx, ToolCallRequest{
			Trigger: triggerFrom(ctx, graph),
			Graph:   graph,
			Tool:    n.ToolName,
			Params:  n.Params,
			Target:  n.Target,
		}); !allow {
			ch <- a.finish(ctx, n, reason, nil, nil)
			return
		}
		log.Printf("[dag] remote exec %s (%s) -> %s", n.ID, n.ToolName, Text.TruncateLog(n.Target, 12))
		result, err := a.remoteExecute(ctx, RemoteRequest{
			Target:        n.Target,
			Tool:          n.ToolName,
			Params:        n.Params,
			Intent:        remoteLevel(intent, scope, n.ToolName, n.Target),
			CorrelationID: triggerID,
		})
		// Parse the envelope the far end returned, so a result that ran
		// elsewhere arrives in the same shape as one that ran here. Without it
		// every consumer that reads the typed body — the failure detector, the
		// field references, the coverage statement — sees nothing for a remote
		// step and reads absence as success. A far end that returned something
		// other than an envelope leaves the body nil, exactly as before.
		var body NodeBody
		if msg, ok := toolapi.ParseToolMessage(result); ok {
			body = toolMessageBody{msg: msg}
		}
		// The executor's error is the far end's, and it may not mention which
		// target it came from — "dial tcp: i/o timeout" names nothing. The
		// step's whole point was the target, so the failure says it.
		if err != nil {
			err = fmt.Errorf("step on %q failed: %w", n.Target, err)
		}
		auditRemote(result, err)
		ch <- a.finish(ctx, n, result, body, err)
		return
	}

	// Enforce the cooldown before executing, per destination rather than per
	// tool. The scheduler fires everything ready at once, so a plan with ten
	// calls to one service sends ten at the same instant and the service
	// answers some of them with a refusal — measured, on a run that lost three
	// of nine that way. Ten calls to ten services have no such problem and must
	// not be slowed down for one.
	//
	// A tool that does not say where a call goes keeps exactly its old
	// behaviour: one destination, throttled as a whole.
	if tool, ok := a.registry.Get(n.ToolName); ok {
		if cooldown := toolapi.GetThrottle(tool); cooldown > 0 {
			throttle.waitThrottle(ctx, n.ToolName+"\x00"+toolapi.GetDestination(tool, n.Params), cooldown)
		}
	}

	if len(n.Params) > 0 {
		paramJSON, _ := json.Marshal(n.Params)
		log.Printf("[dag] exec %s (%s) params=%s", n.ID, n.ToolName, Text.TruncateLog(string(paramJSON), 200))
	}

	result, body, err := a.executeToolNode(ctx, n, graph, budget, n.ToolName, n.Params, triggerID, intent, scope)
	ch <- a.finish(ctx, n, result, body, err)
}

/*
 * substituteTemplates resolves ${node.<id>(.path)?} placeholders in the
 * node's params from dependency outputs. Walks every string value in
 * params (including nested maps/arrays), replaces each match by looking
 * up the named dep node, extracting the named field via dot-path, and
 * substituting the value. Bare placeholders (the entire string IS the
 * placeholder) replace the param value with the raw extracted value;
 * embedded placeholders inside larger strings interpolate as text.
 *
 * Returns error if any dep is missing, has empty Result, or the field
 * is absent from a valid JSON Result. Tool-output that isn't valid JSON
 * gracefully degrades to the full Result string for non-bare cases.
 *
 * Bash failures whose Result is the bash_error JSON blob are treated as
 * legitimate dep output — the planner often chains on stderr to drive
 * the next step's diagnosis.
 */
func substituteTemplates(n *Node, graph *Graph, reg *toolapi.Registry) error {
	if n.Params == nil {
		return nil
	}
	// A ${step.N…} reference is rewritten to ${node.<id>…} when the plan is
	// finalised, so one that survives to here was never rewritten — grafted by a
	// stage that bypassed finalisation, most likely. Say so: the regexes below
	// match only the node form, so it would otherwise be left in the parameter
	// as literal text and handed to the tool.
	for _, ref := range FindRefs(n.Params) {
		if ref.Type == "step" {
			return fmt.Errorf("template %s on %s: a step reference reached fire time, so the rewrite to ${node.<id>…} was missed", ref.Raw, n.ID)
		}
	}

	// 3. Resolved once per dependency rather than once per reference: a node
	// referenced five times was parsed five times.
	resolved := make(map[string]any, 4)
	var firstErr error
	required := requiredParamSet(reg, n)
	for key, val := range n.Params {
		// A reference in an optional parameter whose step has nothing to give
		// does not stop this step: the parameter, or its "name=value" entry,
		// is left out or marked missing and the step runs on the rest. In a
		// required parameter it blocks the step. Unknown tool: all required.
		optional := required != nil && !required[key]
		fn := templateLeaf(n, graph, reg, resolved, &firstErr, optional)
		if str, ok := val.(string); ok {
			if newVal, replaced := fn(str); replaced {
				n.Params[key] = newVal
			}
		} else {
			walkParams(val, fn)
		}
	}
	pruneMissingInputs(n.Params)
	if firstErr != nil {
		return firstErr
	}
	return refuseUnresolvedReference(n)
}

// missingInput marks a parameter value left out because the step it read from
// had nothing to give; pruneMissingInputs removes it.
type missingInput struct{}

// contextEntryRe is the "name=value" form a list parameter such as compute's
// context carries one input in.
var contextEntryRe = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_.-]*)=`)

/*
 * requiredParamSet is the parameters n's tool requires, or nil when the tool or
 * its schema is unknown (every parameter is then treated as required).
 */
func requiredParamSet(reg *toolapi.Registry, n *Node) map[string]bool {
	if reg == nil {
		return nil
	}
	tool, ok := reg.Get(n.ToolName)
	if !ok {
		return nil
	}
	schema, err := parseToolSchema(tool.Parameters())
	if err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, k := range schema.Required {
		out[k] = true
	}
	for _, c := range schema.Conditional {
		if c.applies(n.Params) {
			for _, k := range c.Require {
				out[k] = true
			}
		}
	}
	return out
}

// pruneMissingInputs drops every missingInput from params: a map key holding
// one is deleted, a list entry holding one is removed.
func pruneMissingInputs(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if _, gone := val.(missingInput); gone {
				delete(x, k)
				continue
			}
			x[k] = pruneMissingInputs(val)
		}
		return x
	case []any:
		out := x[:0]
		for _, val := range x {
			if _, gone := val.(missingInput); gone {
				continue
			}
			out = append(out, pruneMissingInputs(val))
		}
		return out
	}
	return v
}

/*
 * templateLeaf returns the function that resolves the placeholders in one
 * string of a parameter.
 * param: optional - whether the parameter the string is in is optional.
 */
func templateLeaf(n *Node, graph *Graph, reg *toolapi.Registry, resolved map[string]any, firstErr *error, optional bool) func(string) (any, bool) {
	fail := func(err error) {
		if *firstErr == nil {
			*firstErr = err
		}
	}
	// missing handles a reference whose step had nothing to give: in an
	// optional parameter the string is marked missing (kept by name when it is
	// a "name=value" entry, so the step is told) and true is returned.
	missing := func(s string, err error) (any, bool) {
		var blocked *blockedByDep
		if !optional || !errors.As(err, &blocked) || blocked.Why == "" {
			return nil, false
		}
		log.Printf("[dag] inject %s: optional input left out: %s", n.ID, blocked.Why)
		if m := contextEntryRe.FindStringSubmatch(s); m != nil {
			return m[1] + "=(not available: " + blocked.Why + ")", true
		}
		return missingInput{}, true
	}
	return func(s string) (any, bool) {
		// Special case: the WHOLE string is a single bare placeholder.
		// In that case, replace the param value with the extracted
		// value as-is (preserving its original type — string, number,
		// object, etc.) instead of stringifying.
		if m := nodeTemplateBareRe.FindStringSubmatch(s); m != nil {
			depID := m[1]
			field := m[2]
			val, err := resolveTemplateFieldCached(graph, resolved, depID, field, n.ID, reg)
			if err != nil {
				if v, ok := missing(s, err); ok {
					return v, true
				}
				fail(err)
				return s, false
			}
			// Widened here and not inside resolution because only this branch
			// keeps the value's type. The embedded branch below turns whatever
			// it gets into text, and an object rendered into the middle of a
			// sentence would be worse than the text it replaced.
			if widened, ok := wholeBesideExcerpt(reg, graph, depID, field, val); ok {
				log.Printf("[dag] inject %s ← node %s.%s widened to %d keys: %d bytes inline, plus the file holding all of it",
					n.ID, depID, field, len(widened), len(fmt.Sprint(val)))
				return widened, true
			}
			log.Printf("[dag] inject %s ← node %s%s (%d bytes)", n.ID, depID, dotPrefix(field), len(fmt.Sprint(val)))
			return oneLineValue(val), true
		}
		// Embedded placeholders inside a larger string: replace each
		// match with its string form.
		var gone any
		out := nodeTemplateRe.ReplaceAllStringFunc(s, func(match string) string {
			m := nodeTemplateRe.FindStringSubmatch(match)
			depID := m[1]
			field := m[2]
			val, err := resolveTemplateFieldCached(graph, resolved, depID, field, n.ID, reg)
			if err != nil {
				if gone == nil {
					if v, ok := missing(s, err); ok {
						gone = v
						return match
					}
				}
				fail(err)
				return match
			}
			return injectedString(val)
		})
		if gone != nil {
			return gone, true
		}
		if out != s {
			return out, true
		}
		return s, false
	}
}

// unresolvedReferenceRe matches this engine's own reference syntax and nothing
// else. A shell command may legitimately carry ${HOME}, and a template a tool
// writes may carry ${anything}; neither is a reference to an earlier step.
var unresolvedReferenceRe = regexp.MustCompile(`\$\{(?:step|node)\.[^}]*\}`)

/*
 * refuseUnresolvedReference fails a node whose parameters still name a step.
 * desc: A reference that resolves is replaced by a value. One that does not used
 *       to stay in the parameter as text, and text is handed to whatever runs
 *       next — so a model was shown a placeholder in prose, read it as a data
 *       path, and looked the value up under keys that do not exist. A reference
 *       nobody could resolve is broken wiring, and broken wiring should stop the
 *       step rather than travel on as prose.
 * param: n - the node about to run
 * return: an error naming every reference left unresolved, or nil
 */
func refuseUnresolvedReference(n *Node) error {
	if n == nil || n.Params == nil {
		return nil
	}
	seen := map[string]bool{}
	var left []string
	walkParams(n.Params, func(s string) (any, bool) {
		for _, m := range unresolvedReferenceRe.FindAllString(s, -1) {
			if !seen[m] {
				seen[m] = true
				left = append(left, m)
			}
		}
		return s, false
	})
	if len(left) == 0 {
		return nil
	}
	sort.Strings(left)
	return fmt.Errorf("%s still names %s after substitution: nothing in this run produced it, "+
		"so the value it stands for was never supplied. Reference a step that ran, by its tag or its position",
		n.ID, strings.Join(left, ", "))
}

// resolveTemplateField looks up dep node by ID, verifies it has a
// non-empty Result, and extracts the named field. Returns the extracted
// value (any-typed for bare matches) plus an error describing the exact
// failure mode if anything is wrong.
//
// owner is included in error messages so the recovery chain can name
// which step failed.
func resolveTemplateFieldCached(graph *Graph, cache map[string]any, depID, field, owner string, reg *toolapi.Registry) (any, error) {
	key := depID + "\x00" + field
	if v, ok := cache[key]; ok {
		return v, nil
	}
	v, err := resolveTemplateField(graph, depID, field, owner)
	if err != nil {
		return nil, err
	}
	cache[key] = v
	return v, nil
}

// blockedByDep says a step never ran because the step it reads from failed
// without leaving anything to read.
//
// Nothing about this step was tried, so calling it a failure reports one broken
// step twice — the run that ended this way showed "2 failed" for a single
// cause, and gave the reflector a second thing to account for. It carries a
// type rather than only a message so the scheduler can tell it apart from the
// step's own errors and mark the node skipped instead.
//
// A dependency that failed but still produced output is not this: its output is
// injected as it always was, because a command that exits non-zero has its
// stderr in the result and the next step often wants it.
//
// It is also raised for a dependency whose tool reported empty or error and so
// returned no field to read; Why then says which step and what it reported.
type blockedByDep struct {
	Owner string
	DepID string
	State NodeState
	Why   string
}

func (e *blockedByDep) Error() string {
	if e.Why != "" {
		return fmt.Sprintf("template on %s: %s", e.Owner, e.Why)
	}
	return fmt.Sprintf("template on %s: dep %s has empty result (%s)", e.Owner, e.DepID, e.State)
}

func resolveTemplateField(graph *Graph, depID, field, owner string) (any, error) {
	dep := graph.Get(depID)
	if dep == nil {
		return nil, fmt.Errorf("template on %s: dep node %s not found", owner, depID)
	}
	if dep.Result == "" {
		// A dependency that reached a terminal state with nothing to show
		// blocks this step. One that resolved empty is a different thing — the
		// wiring named a step that produces nothing — and stays a failure.
		if dep.State == StateFailed || dep.State == StateSkipped {
			return nil, &blockedByDep{Owner: owner, DepID: depID, State: dep.State}
		}
		return nil, fmt.Errorf("template on %s: dep %s has empty result (%s)", owner, depID, dep.State)
	}
	if dep.State == StateFailed {
		log.Printf("[dag] template on %s: injecting from failed dep %s", owner, depID)
	}
	if field == "" {
		// No path: the whole result. Ask the body for it, so a tool that
		// returns an envelope gives its payload rather than the line of text
		// the envelope renders for a human. Reading dep.Result directly used to
		// give that line, because SetBody stores the evidence text there — so a
		// step wanting the data of the step before it received prose.
		//
		// Parsed when what comes back is text, so a step receives the object its
		// predecessor produced rather than the text of one: a tool given a
		// string where it expected a map fails on the far side, where the cause
		// is no longer visible.
		if dep.Body != nil {
			if v, ok := dep.Body.Field(""); ok {
				if text, isText := v.(string); isText {
					return parseResultForTemplate(text), nil
				}
				return v, nil
			}
		}
		return parseResultForTemplate(dep.Result), nil
	}
	// Resolve the dot-path through the node's typed body — the single field
	// access primitive. RawTextBody (the default for tools today) parses its
	// JSON and walks the path, exactly as before; typed bodies may read their
	// own fields. A hit returns the typed value.
	if dep.Body != nil {
		if v, ok := dep.Body.Field(field); ok {
			return v, nil
		}
	}
	// Body.Field missed. A tool that reported its status says why: empty or
	// error means there is no such field to read, so this step is blocked with
	// that reason; ok means the plan named a field the tool does not return.
	//
	// Without this, the fallback below fired for every typed tool, because a
	// typed tool's Result is its rendered text and never JSON: an empty
	// web_search handed "(no search: no reachable results …)" to web_fetch as
	// its URL, and the run reported "invalid URL" instead of "the search found
	// nothing" (runs d9d652e3 and b09e2b84).
	if env, ok := dep.Body.(interface{ Envelope() toolapi.ToolMessage }); ok {
		msg := env.Envelope()
		name := dep.Tag
		if name == "" {
			name = depID
		}
		switch msg.Status {
		case toolapi.StatusEmpty:
			return nil, &blockedByDep{Owner: owner, DepID: depID, State: dep.State,
				Why: fmt.Sprintf("%s found nothing (%s), so it has no %s to give", name, Text.TruncateLog(msg.Detail, 200), field)}
		case toolapi.StatusError:
			return nil, &blockedByDep{Owner: owner, DepID: depID, State: dep.State,
				Why: fmt.Sprintf("%s failed (%s), so it has no %s to give", name, Text.TruncateLog(msg.Detail, 200), field)}
		case toolapi.StatusOK:
			return nil, fmt.Errorf("template on %s: field %q absent in dep %s", owner, field, depID)
		}
	}
	// Plain text from a tool with no status (unclassified). Distinguish
	// "result not JSON" (degrade gracefully to the raw string so a working
	// pipeline doesn't break) from "JSON valid but field absent" (a planner bug
	// — fail loud).
	var probe any
	if json.Unmarshal([]byte(dep.Result), &probe) != nil {
		log.Printf("[dag] template on %s: dep %s result is not JSON, injecting full result (upstream tool bug, not rejecting)", owner, depID)
		return dep.Result, nil
	}
	return nil, fmt.Errorf("template on %s: field %q absent in dep %s", owner, field, depID)
}

// oneLineValue is a string that is one line and the line end a command printed
// after it, without that line end; any other value is returned as it is.
//
// A step that prints one value (date -u ..., Get-FileHash ...) ends it with
// "\n", or "\r\n" from PowerShell, and the next step was handed the time or
// hash with the line end still on it: get_system_logs refused
// "2026-11-26T02:48:59Z\r\n" as not a time, and a reputation service answered
// "illegal_hash". Text of more than one line is kept whole, so a file's
// contents passed on keep their last line end.
func oneLineValue(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	t := strings.TrimRight(s, "\r\n")
	if t == s || strings.ContainsAny(t, "\r\n") {
		return v
	}
	return t
}

// injectedString renders a resolved value for a placeholder sitting inside a
// larger string.
//
// fmt.Sprint was used, which writes Go's own debug syntax. A directory entry
// reached file_read as the path map[name:kaiju-prompts size:4096 type:dir], and
// a number as large as a million arrives as 1e+06. Neither is a value any tool
// can act on, and neither reads as anything a person can diagnose — the first
// looks like the memory was corrupted rather than like an object was put where a
// filename goes.
//
// JSON is what every producer in a run already speaks, so a step embedding a
// structure into a shell command gets something jq can read instead of something
// nothing can. Where it is still the wrong value for the slot, the tool fails on
// a string that says what it is.
//
// A string is passed through as it is: it is already text, and a path is /tmp/x
// rather than "/tmp/x" with the quotes JSON would add.
func injectedString(v any) string {
	if s, ok := oneLineValue(v).(string); ok {
		return s
	}
	if b, err := json.Marshal(v); err == nil {
		return string(b)
	}
	return fmt.Sprint(v)
}

/*
 * parseResultForTemplate returns a node's result as a value.
 * desc: Parsed when it looks like JSON, the raw string otherwise — so a tool
 *       that returns prose is injected as prose, and one that returns an object
 *       is injected as an object.
 * param: s - the node's result.
 * return: the value to inject.
 */
func parseResultForTemplate(s string) any {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return s
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return s
	}
	return parsed
}

// nodeTemplateRe matches embedded ${node.<id>(.path)?} placeholders
// anywhere within a string. nodeTemplateBareRe enforces that the WHOLE
// string is a single placeholder (no surrounding text), used to decide
// whether to do a value-preserving substitution or a string-form
// interpolation.
var (
	nodeTemplateRe     = regexp.MustCompile(`\$\{node\.([a-zA-Z0-9_-]+)(?:\.([^}]+))?\}`)
	nodeTemplateBareRe = regexp.MustCompile(`^\$\{node\.([a-zA-Z0-9_-]+)(?:\.([^}]+))?\}$`)
)

// walkParams recursively visits every string-typed leaf in v and lets
// fn rewrite it. fn returns (newValue, replaced) — when replaced is
// true and newValue is not a string, the leaf is replaced with the
// non-string value as-is (preserving type for bare-placeholder
// substitution). Maps and slices are walked; other types untouched.
func walkParams(v any, fn func(string) (any, bool)) {
	switch x := v.(type) {
	case map[string]any:
		for k, val := range x {
			if s, ok := val.(string); ok {
				if newVal, ok := fn(s); ok {
					x[k] = newVal
				}
			} else {
				walkParams(val, fn)
			}
		}
	case []any:
		for i, val := range x {
			if s, ok := val.(string); ok {
				if newVal, ok := fn(s); ok {
					x[i] = newVal
				}
			} else {
				walkParams(val, fn)
			}
		}
	}
}

/*
 * remoteLevel is the most a step sent to another target may do, as far as this
 * side knows: the run's intent, lowered by the scope's cap for the tool and by
 * the run's ceiling for that target. The far end lowers it again by its own
 * clearance and gates the tool against it, and below control it locks the
 * programs the tool starts (toolapi.Command), so a cap set here has to travel
 * with the request: the run's intent alone would leave a step this side would
 * have locked unlocked there.
 */
func remoteLevel(intent gates.Intent, scope *ResolvedScope, tool, target string) int {
	level := int(intent)
	if scope == nil {
		return level
	}
	if c, ok := scope.MaxImpact[tool]; ok && c < level {
		level = c
	}
	if c, ok := scope.Targets[target]; ok && c < level {
		level = c
	}
	return level
}

/*
 * lockContext puts on ctx the most a step may do, so the programs its tool
 * starts are locked below control (toolapi.Command), and names the workspace,
 * where generated code is written and run, as writable.
 * desc: A step that runs here runs on this node, so the run's ceiling for this
 *       node holds as well, as remoteLevel holds a remote step to its target's.
 *       Without it a run allowed only to read this node still ran a command
 *       the planner rated a read, such as bash, unlocked. A run with a target
 *       list that leaves this node out may not change anything here.
 * param: scope - the run's scope, or nil.
 * param: scopeCap - the scope's cap for the tool, or -1 for none.
 */
func (a *Agent) lockContext(ctx context.Context, intent gates.Intent, scope *ResolvedScope, scopeCap int) context.Context {
	if scope != nil && scope.Targets != nil {
		here := scope.Targets[a.cfg.NodeID] // absent: 0
		if scopeCap < 0 || here < scopeCap {
			scopeCap = here
		}
	}
	ctx = toolapi.WithLevel(ctx, a.gate.Ceiling(intent, scopeCap))
	if a.cfg.Workspace != "" {
		ctx = toolapi.WithWritable(ctx, a.cfg.Workspace)
	}
	return ctx
}

// dotPrefix is a one-liner: "" → "", "x" → ".x". Pure log cosmetic.
func dotPrefix(s string) string {
	if s == "" {
		return ""
	}
	return "." + s
}

/*
 * executeToolNode runs a tool through the IGX gate pipeline.
 * desc: Performs scope check, rate limit check, IGX triad check (impact <=
 *       min(intent, clearance, scope_cap)), optional external clearance check,
 *       then executes the tool. Audits all attempts and records side-effects
 *       in the event store. Every tool is called the same way; the run state a
 *       tool like compute needs travels on the ctx.
 * param: ctx - context for execution.
 * param: n - the node being executed (may be nil for actuator path).
 * param: graph - the investigation graph (may be nil for actuator path).
 * param: budget - the execution budget (may be nil for actuator path).
 * param: toolName - the name of the tool to execute.
 * param: params - the tool parameters.
 * param: triggerID - the caller's own id for this run.
 * param: intent - the IGX intent level.
 * param: scope - resolved tool access scope (nil for full access).
 * return: result string and error.
 */
func (a *Agent) executeToolNode(ctx context.Context, n *Node, graph *Graph, budget *Budget,
	toolName string, params map[string]any, triggerID string, intent gates.Intent, scope *ResolvedScope) (string, NodeBody, error) {

	if err := scopeAllows(toolName, scope); err != nil {
		return "", nil, err
	}

	tool, ok := a.registry.Get(toolName)
	if !ok {
		return "", nil, fmt.Errorf("unknown tool: %s", toolName)
	}

	// Ensure params is not nil, before anything reads it.
	if params == nil {
		params = make(map[string]any)
	}

	/*
	 * The call is held to the shape its tool asked for, before the gate reads it.
	 *
	 * Before the gate and not before execution, because the gate's decision is
	 * computed FROM these parameters: EnvList returns ImpactAffect or
	 * ImpactObserve depending on show_sensitive, and Git and Clipboard branch on
	 * action. Impact() and ExecuteTyped() read the map separately, so the day one
	 * coerces more loosely than the other, a call classified Observe executes as
	 * Affect. Checking here means the gate reasons about a map that matched what
	 * was declared, or about one whose departure from it has been said out loud.
	 *
	 * Logged, not refused. Models produce off-spec parameters routinely — one
	 * deployment's log holds 27 plan-parse failures — and tools cope with
	 * slightly wrong ones today, so refusing on sight would fail runs that work
	 * and we would hear about it from an operator rather than from a log line.
	 * What rejects, and what is coerced instead, is a decision to make after
	 * reading what real traffic actually produces. The violations also catch the
	 * other thing worth knowing: a schema that is wrong about its own tool.
	 *
	 * Beside validateDirectParams rather than instead of it. That one runs in
	 * fireNode, so it sees planned nodes and not the ReAct loop's calls, and it
	 * reads a schema for two things: required names, and names the schema does
	 * not declare when it is closed. It reads no types at all, which is the half
	 * that matters here — a declared string arriving as a number is what becomes
	 * the empty string, and neither path noticed. This runs where both paths
	 * meet.
	 */
	for _, v := range toolapi.ValidateParams(tool.Parameters(), params) {
		log.Printf("[params] %s.%s", toolName, v)
	}

	// Resolve the tool's effective impact via the intent registry (DB
	// override wins, falls back to tool.Impact() default).
	impact := a.intentRegistry.ResolveToolIntent(toolName, tool, params)
	// Gate: rate limit (rank-0 tools exempt — reading local files should not be throttled)
	if impact > 0 {
		if err := a.gate.CheckRateLimit(); err != nil {
			a.audit(gates.AuditEntry{
				Tool:      toolName,
				Username:  usernameOf(scope),
				TriggerID: triggerID,
				RunID:     actionRunID(ctx, graph, triggerID),
				Error:     err.Error(),
			})
			return "", nil, err
		}
	}

	// Gate: IGX triad check with scope cap — impact <= min(intent, clearance, scope_cap)
	scopeCap := -1
	if scope != nil {
		if cap, ok := scope.MaxImpact[toolName]; ok {
			scopeCap = cap
		}
	}
	if err := a.gate.CheckTriadWithScope(intent, toolName, impact, scopeCap); err != nil {
		a.audit(gates.AuditEntry{
			Tool:      toolName,
			Username:  usernameOf(scope),
			TriggerID: triggerID,
			RunID:     actionRunID(ctx, graph, triggerID),
			Error:     err.Error(),
			Intent:    int(intent),
			Impact:    impact,
		})
		return "", nil, err
	}

	// The programs the tool starts are locked unless this step may do
	// everything; see toolapi.Command.
	ctx = a.lockContext(ctx, intent, scope, scopeCap)
	ctx = a.withFolders(ctx, graph)

	// Clearance: check external authorization endpoint (if configured)
	if a.clearanceCheck != nil {
		if err := a.checkClearance(ctx, toolName, params, usernameOf(scope)); err != nil {
			a.audit(gates.AuditEntry{
				Tool:      toolName,
				Username:  usernameOf(scope),
				TriggerID: triggerID,
				RunID:     actionRunID(ctx, graph, triggerID),
				Error:     err.Error(),
				Intent:    int(intent),
				Impact:    impact,
			})
			return "", nil, err
		}
	}

	// The application's own rules, asked last so it can only narrow what the
	// gate already allowed, never widen it. A refusal is handed to the model as
	// the call's result, so it learns why instead of trying again. See
	// allowtool.go.
	// Target is left empty on purpose: reaching here means the call runs on this
	// node, whatever the node happens to name.
	if allow, reason := a.allowTool(ctx, ToolCallRequest{
		Trigger: triggerFrom(ctx, graph),
		Graph:   graph,
		Tool:    toolName,
		Params:  params,
	}); !allow {
		return reason, nil, nil
	}

	// Execute. A tool that returns a ToolMessage takes the typed path; anything
	// else returns a string. A structured envelope is pipeline data — a compute
	// plan carries follow_up graft instructions — and must not be truncated.
	var result string
	var body NodeBody
	var err error
	uncapped := false

	// Build the run state once, before choosing a path, and put it on the ctx.
	// It used to be built inside the contextual branch only, which meant a tool
	// that returned a typed message could never receive it — the typed branch
	// wins the fork below, so its graph and budget were simply never built. Now
	// the two questions are separate: the branch decides what a tool returns,
	// the ctx carries what it can reach. See WithExecContext.
	var ec *ExecuteContext
	if n != nil {
		var activeCards []string
		if graph != nil {
			activeCards = graph.ActiveCards
		}
		cards, cardNames := a.resolveComputeSkillCards(activeCards)
		ec = &ExecuteContext{
			Ctx:        ctx,
			Node:       n,
			Graph:      graph,
			Budget:     budget,
			LLM:        a.llm,
			Executor:   a.executor,
			Workspace:  a.cfg.Workspace,
			TriggerID:  triggerID,
			Intent:     intent,
			SkillCards: cards,
		}
		ec.cardNames = cardNames
		ctx = WithExecContext(ctx, ec)
	}

	level, _ := toolapi.LevelOf(ctx)
	if a.privileged != nil && toolapi.RequiresTarget(tool) && sandbox.AllowsRoot(level) {
		// A step that acts on this target as root runs in the application's
		// privileged program, which may check who decided it; the result
		// comes back as a remote step's does (Handlers.Privileged).
		log.Printf("[dag] %s at level %d runs in the privileged program", toolName, level)
		result, err = a.privilegedExecute(ctx, toolName, params, level, triggerID)
		if msg, ok := toolapi.ParseToolMessage(result); ok && err == nil {
			body = toolMessageBody{msg: msg}
		}
	} else if tx, ok := tool.(toolapi.TypedExecutor); ok {
		// Typed path: the tool returns a ToolMessage directly — no JSON round-trip.
		// The node records which cards contributed guidance, so a trace shows
		// what this run was coding against. Only the tools that consume the
		// cards claim them — every tool has an ExecuteContext, and marking them
		// all would say a file_read was guided by the coder doctrine.
		if ec != nil && len(ec.cardNames) > 0 && (toolName == "compute" || toolName == "edit_file") {
			n.Skills = ec.cardNames
		}
		var msg toolapi.ToolMessage
		if msg, err = tx.ExecuteTyped(ctx, params); err == nil {
			body = toolMessageBody{msg: msg}
			result = msg.JSON()
			// Exempt from the dispatch cap — the compute envelope only. See the
			// cap below for why it is not every typed tool.
			uncapped = toolName == computeToolName
		}
	} else {
		result, err = tool.Execute(ctx, params)
	}

	// Audit
	entry := gates.AuditEntry{
		Tool:      toolName,
		Params:    params,
		Username:  usernameOf(scope),
		TriggerID: triggerID,
		RunID:     actionRunID(ctx, graph, triggerID),
		Intent:    int(intent),
		Impact:    impact,
	}
	if err != nil {
		entry.Error = err.Error()
	} else {
		entry.Result = Text.TruncateLog(result, 500)
	}
	a.audit(entry)

	// Record side-effect actions in event store for audit trail
	if a.eventStore != nil && impact > 0 {
		paramsJSON := ""
		if params != nil {
			if b, e := json.Marshal(params); e == nil {
				paramsJSON = string(b)
			}
		}
		a.storeAction(Action{
			ID:         fmt.Sprintf("act-%d", time.Now().UnixNano()),
			NodeID:     a.cfg.NodeID,
			Timestamp:  time.Now().Unix(),
			ActionType: toolName,
			Params:     paramsJSON,
			Result:     Text.TruncateLog(result, 500),
			RunID:      actionRunID(ctx, graph, triggerID),
			Intent:     int(intent),
			Impact:     impact,
		})
	}

	if err != nil {
		return "", nil, err
	}

	// The second of the five caps — see maxToolResultLen for the other four
	// and the order they apply in.
	//
	// Compute is exempt, and only compute. The scheduler unmarshals its envelope
	// for graft instructions (scheduler.go, computePayload) and shrinking a field
	// inside one would corrupt an instruction rather than shorten a result.
	//
	// It used to exempt every tool implementing TypedExecutor, which is very
	// nearly all of them — so this cap governed a handful of string-only tools
	// and nothing else. The tools most able to return something enormous are
	// exactly the typed ones that fetch: one web_fetch returned 434,493
	// characters, which was wired into a compute step's prompt and then into
	// every stage downstream of it. Five model calls failed in a row on the same
	// context-length error, each paying for a round trip to discover it, and only
	// the last reached the reader.
	//
	// truncateToolResult is what makes this safe for the rest: it parses the
	// envelope and head+tails the longest STRING field, so every key survives and
	// a downstream ${node.X.field} still resolves. It was written for exactly
	// this and the exemption was never narrowed to match.
	if cap := a.budget(toolResultBudget); !uncapped && len(result) > cap {
		before := len(result)
		result = truncateToolResult(result, cap, Text.HeadTail)
		graph.recordCut("tool result", before, len(result))
	}

	return result, body, nil
}

/*
 * scopeAllows reports whether the principal behind this run may use a tool.
 * desc: The permission list belongs to whoever asked — a logged-in dashboard
 *       user, typically — so it has to be applied wherever the call is going.
 *       A target at the far end enforces its own clearance and knows nothing
 *       about who asked here, so this is the one check that has no counterpart
 *       on the receiving side.
 *
 *       A nil scope is full access: a run with no principal, which is what an
 *       unattended investigation is.
 * param: toolName - the tool about to be called.
 * param: scope - the resolved permissions, or nil.
 * return: nil when the tool may be used.
 */
func scopeAllows(toolName string, scope *ResolvedScope) error {
	if scope == nil || scope.AllowedTools["*"] || scope.AllowedTools[toolName] {
		return nil
	}
	return fmt.Errorf("gate: %s not in user scope", toolName)
}

/*
 * usernameOf names the principal a scope belongs to, if any.
 * param: scope - the resolved permissions, or nil.
 * return: the username, empty when the run has no principal.
 */
func usernameOf(scope *ResolvedScope) string {
	if scope == nil {
		return ""
	}
	return scope.Username
}
