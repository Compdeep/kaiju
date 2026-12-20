package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/Compdeep/kaiju/agent/gates"
	"github.com/Compdeep/kaiju/agent/llm"
	"github.com/Compdeep/kaiju/agent/prompt"
)

/*
 * reflectionOutput is the structured response from a reflection checkpoint.
 * desc: Contains the reflection decision (continue/replan/conclude), optional
 *       outcome text, and the `next` move handed to the executive on replan.
 *       A stray "investigate" (removed decision) is coerced to "replan".
 */
type reflectionOutput struct {
	Decision   string          `json:"decision"`            // "continue", "replan", "conclude" ("investigate" coerced → "replan")
	Progress   string          `json:"progress,omitempty"`  // "productive", "diminishing", "stuck" — scheduler-consumed; "" defaults to productive
	Summary    string          `json:"summary"`             // status description
	Problem    string          `json:"problem,omitempty"`   // only for investigate: what's wrong (passed to Holmes)
	Next       string          `json:"next,omitempty"`      // only for replan: the concrete next step the executive should plan (steps succeeded and revealed more work)
	Failure    string          `json:"failure,omitempty"`   // only for replan after a failure: what was tried and what came back, quoted — see the split below
	RawOutcome json.RawMessage `json:"outcome"`             // only for conclude — may be string or object
	Outcome    string          `json:"-"`                   // parsed from RawOutcome
	Aggregate  *bool           `json:"aggregate,omitempty"` // only for conclude
}

// Next and Failure are separate because they come from different places, and
// nothing downstream can tell them apart once they are in one string.
//
// Failure is READ: the inputs a step used and the text that came back. Next is
// DECIDED: what should happen instead. Written into one field, a value the
// reflector read off an error and a value it supplied from memory arrive looking
// identical — and reframe_plan is told to preserve operational specifics exactly,
// correctly, because it cannot know which is which either.
//
// Measured across two runs of the same request. Every value the reflector took
// from a result was right; every value it supplied was wrong, and each one cost
// a round:
//
//	read off the API's own error, "try YYYY-MMM-DD {HH:MN} format"
//	  '2026-Sep-15'                                            accepted
//	supplied from memory
//	  '2026-09-15_00:00:00'   Cannot interpret date
//	  '2026-09-15_00:00'      Cannot interpret date
//	  '@500@10'               Cannot find central body
//
// So the cut is by provenance, at the only stage that knows it. The planner
// receives what failed and chooses the replacement itself, which is the stage
// that owns parameters.

/*
 * ReflectionBody is the typed output of a reflection (or interjection) node.
 * desc: Carries the full parsed decision so no field is lost at storage. This
 *       is the fix for the old conclude path, which stored only the outcome
 *       string and dropped Decision/Next/Summary/Aggregate from the node. Raw
 *       holds the reflector's original tool-call JSON for faithful rendering
 *       (Evidence) and template access (Field), matching pre-refactor behavior.
 */
type ReflectionBody struct {
	RawBacked
	Out reflectionOutput
}

// newReflectionBody keeps the whole reflection: the decision and its reasons,
// and the raw tool-call JSON behind them.
func newReflectionBody(out reflectionOutput, raw string) ReflectionBody {
	return ReflectionBody{RawBacked: RawBacked{Raw: raw}, Out: out}
}

// Evidence returns the reflector's raw JSON — the same text the pre-refactor
// continue/replan paths stored, now also carried on conclude so decision, next,
// summary and aggregate survive rather than collapsing to the outcome alone.
//
// Overrides the embedded RawBacked, which returns Raw unchanged. A reflection
// that produced no raw JSON still has a summary worth showing, and returning
// empty there would blank the trace line.
func (b ReflectionBody) Evidence() string {
	if b.Raw != "" {
		return b.Raw
	}
	return b.Out.Summary
}

// Summary renders a short "decision: summary" line for the frontend trace.
func (b ReflectionBody) Summary() string {
	reason := Text.TruncateLog(b.Out.Summary, 160)
	if b.Out.Decision == "" {
		return reason
	}
	return b.Out.Decision + ": " + reason
}

/*
 * fireReflection runs a reflection checkpoint LLM call.
 * desc: Reviews node returns, worklog, and previous debug attempts to decide
 *       continue / conclude / investigate. Context is built by the caller via
 *       ContextGate and passed in as a ContextResponse.
 * param: ctx - context for the LLM call.
 * param: rNode - the reflection node in the graph.
 * param: graph - the investigation graph.
 * param: budget - the execution budget.
 * param: ch - channel to send the reflection's completion result.
 * param: trigger - the investigation trigger.
 * param: gateCtx - assembled context from ContextGate.
 * param: intent - optional IGX intent level.
 */
func (a *Agent) fireReflection(ctx context.Context, rNode *Node, graph *Graph,
	budget *Budget, ch chan<- nodeCompletion, trigger Trigger, gateCtx *ContextResponse, intent ...gates.Intent) {

	defer a.guardNodeCompletion("fireReflection", rNode.ID, ch)

	// Prepend SOUL.md (identity + persistence litany) — same reach as the
	// aggregator. Without this the reflector lacks the "don't give up / don't
	// punt to other apps" cluster and takes the easy "conclude · too complex"
	// exit on hard queries.
	sysPrompt := ComposeSystemPrompt(a.soulPrompt, fmt.Sprintf(prompt.Reflector, a.FormatRule())) + a.environmentSection()
	// The scheduler stamps a plain-English budget line ("replan round 2 of 3,
	// 3m40s elapsed") into the reflection node's params so the reflector can
	// self-regulate. Empty for reflection sites that don't set it.
	budgetLine, _ := rNode.Params["budget"].(string)
	// What the run has done so far, in the words of the request rather than as
	// a list of steps. The reader below is choosing between more work and
	// stopping, and the thing it most needs told is what is already in hand and
	// unused — see edge_reframe.go. Placed in the prompt among the sections
	// that change each round, not first: see reflectorPrompt.
	brief := a.EdgeReFrame(ctx, graph, a.formatTrigger(trigger)+"\n\n"+taskSection(graph), ReframeToReflector)
	sysPrompt = withReframeHook(sysPrompt, brief)
	userPrompt := a.reflectorPrompt(graph, gateCtx, trigger, budgetLine, brief)

	// Said in the prompt rather than by removing the field from the schema. The
	// two drifted once already — the prompt asked for "verdict" while the schema
	// declared "outcome", so three quarters of concluding reflections had their
	// answer dropped on the floor — and keeping one shape with one instruction
	// beside it is what stops that happening again.
	if a.aggregatorWillWriteTheAnswer(trigger, graph) {
		userPrompt += "\n\n## Do not write the answer\n\n" +
			"Another stage writes the reply this user reads, and it is given the same " +
			"evidence you have. Whatever you put in `outcome` is discarded on this run.\n\n" +
			"Leave `outcome` empty and decide. Your `summary` is what carries forward: " +
			"say what happened, what state the run is in, and the exact error text of " +
			"anything that failed."
	}

	// What each arc produced, as the calls that produced it, alongside the
	// prose. The two are disjoint by construction: a payload carries a tool's
	// declared fields and never its content, and ## Node Results carries the
	// content and never the fields — see NodeBody.Payload and Evidence.
	//
	// Not because this stage has to carry a value onward. It does not any more:
	// the planner is handed the same arcs directly, which is what closed the
	// gap. Measured against the executor model, a reflector holding a path in a
	// tool message still wrote "check the correct file path" when asked to name
	// it — a small model will not retype a value however it is given one, and
	// the design stopped asking it to.
	//
	// It is here because a failure reaches this stage as {"error": …} rather
	// than as a sentence about a failure, and because one representation across
	// the stages is one thing to reason about instead of two.
	messages := BuildMessagesWithResults(sysPrompt, userPrompt, nil, graph.Arcs())

	// Surface the reflection checkpoint as a live node so the UI shows it running
	// (the executive/tool/aggregator nodes broadcast; reflection didn't until now).
	a.broadcastDAGEvent(graph, DAGEvent{Type: "node", SessionID: trigger.SessionID, NodeID: rNode.ID, Node: &NodeInfo{
		ID: rNode.ID, Type: "reflection", State: "running", Tag: "reflect",
	}})

	started := time.Now()
	reflectID := TraceID{NodeID: rNode.ID, NodeType: "reflector", Tag: rNode.Tag}
	if gateCtx != nil {
		reflectID.GateReturned = gateCtx.Sources
	}
	// The reasoning model, with its thinking off: the decision to go on, replan
	// or conclude is the run's judgement, and the executor model made it badly,
	// while thinking on a forced decision this small spends the reply budget
	// the call is for (see llm.WithoutReasoning).
	resp, err := a.completeHeavyChecked(withTrace(ctx, reflectID), llm.WithoutReasoning(&llm.ChatRequest{
		Messages:    messages,
		Tools:       []llm.ToolDef{reflectorSchema()},
		ToolChoice:  "required",
		Temperature: a.cfg.Temperature,
		MaxTokens:   a.replyBudget(ctx, Heavy, replyDecisionBudget),
	}))

	if err != nil {
		a.broadcastDAGEvent(graph, DAGEvent{Type: "node", SessionID: trigger.SessionID, NodeID: rNode.ID, Node: &NodeInfo{
			ID: rNode.ID, Type: "reflection", State: "failed", Tag: "reflect", Ms: time.Since(started).Milliseconds(), Error: err.Error(),
		}})
		ch <- nodeCompletion{NodeID: rNode.ID, Err: fmt.Errorf("reflection LLM: %w", err)}
		return
	}

	raw, err := extractToolArgs(resp)
	if err != nil {
		a.broadcastDAGEvent(graph, DAGEvent{Type: "node", SessionID: trigger.SessionID, NodeID: rNode.ID, Node: &NodeInfo{
			ID: rNode.ID, Type: "reflection", State: "failed", Tag: "reflect", Ms: time.Since(started).Milliseconds(), Error: err.Error(),
		}})
		ch <- nodeCompletion{NodeID: rNode.ID, Err: fmt.Errorf("reflection: %w", err)}
		return
	}

	log.Printf("[dag] reflection output: %s", Text.TruncateLog(raw, 200))

	a.broadcastDAGEvent(graph, DAGEvent{Type: "node", SessionID: trigger.SessionID, NodeID: rNode.ID, Node: &NodeInfo{
		ID: rNode.ID, Type: "reflection", State: "resolved", Tag: "reflect", Ms: time.Since(started).Milliseconds(),
	}})
	ch <- nodeCompletion{NodeID: rNode.ID, Result: raw, TokensIn: resp.Usage.PromptTokens, TokensOut: resp.Usage.CompletionTokens}
}

// assembleReflectorPrompt builds the reflector's user message from a gate
// response. Sections: Original Request, Budget, Graph Summary, FAILURES
// DETECTED, Evidence, Previous Debug Attempts. `budgetLine` is an optional
// plain-English budget line the scheduler passes so the reflector knows its
// position (replan round X of Y, elapsed) and self-regulates.
func (a *Agent) assembleReflectorPrompt(graph *Graph, gateCtx *ContextResponse, trigger Trigger, budgetLine string) string {
	return a.reflectorPrompt(graph, gateCtx, trigger, budgetLine, "")
}

/*
 * reflectorPrompt is assembleReflectorPrompt with the reframe brief placed in it.
 * desc: Sections that stay the same from round to round come first, and those
 *       that change come after: a provider reads a request's start from its
 *       cache only up to the first character that differs from the call
 *       before, so one changing section near the top made every section under
 *       it, however unchanged, billed in full each round. In order:
 *       Original Request, What the planner was working to, Node Results from
 *       earlier rounds (grows at its end), then History, the brief ("## What
 *       happened so far"), Graph Summary, Node Results for this round and the
 *       failures, Execution Timeline. Each is found by its heading, which is
 *       how the prompts refer to them.
 * param: brief - what EdgeReFrame returned, or "".
 */
func (a *Agent) reflectorPrompt(graph *Graph, gateCtx *ContextResponse, trigger Trigger, budgetLine, brief string) string {
	var sb strings.Builder
	var returns string
	if gateCtx != nil {
		returns = gateCtx.Sources[SourceNodeReturns]
	}
	earlierResults, currentResults := splitEarlierRounds(returns)

	sb.WriteString("## Original Request\n\n")
	sb.WriteString(a.formatTrigger(trigger))
	sb.WriteString("\n\n")
	// What the conversation asked for, kept between turns: done is judged
	// against it. A goal line rebuilt from "make a change to it" was met by a
	// docstring (chat 554d9311, 2026-12-20).
	sb.WriteString(taskSection(graph))

	// What the planner was working to, beside what the user said.
	//
	// These two were different and only the first reached here. A turn asked
	// "report back to me on the changes"; preflight read the conversation and
	// built an objective of "rewrite the prose in this section, then report the
	// changes", and the planner planned both. The rewrite was blocked twice by a
	// bad path. This stage saw only the user's seven words, judged the reporting
	// half complete — which it was — and concluded with three replan rounds
	// unused, while the step the planner had planned twice had never run.
	//
	// Both, labelled, because each catches what the other cannot. Only the
	// request, and a planned action can finish unexecuted without this stage
	// knowing it was wanted. Only the objective, and an identifier preflight
	// invented becomes the thing being judged, with no copy of what was actually
	// asked to notice it by — one turn had a guessed filename in there three
	// times, once under "Exact values and rules", for a file that did not exist.
	if graph != nil && graph.Preflight != nil && !graph.Preflight.Context.Empty() {
		sb.WriteString("## What the planner was working to\n\n")
		sb.WriteString(graph.Preflight.Context.Text())
		sb.WriteString("\n\nThis is preflight's reading of the request above, and it is what the plan was written against. Where it names something the request does not, it is a reading and not a fact. Where it names work the request implies and the evidence does not show done, that work is still open.\n\n")
	}

	if earlierResults != "" {
		sb.WriteString(earlierRoundsHeading + "\n\n")
		sb.WriteString(earlierResults)
		sb.WriteString("\n\n")
	}

	// ## History — the running record of this investigation: the round counter +
	// wall clock (the soft brake), then one compact line per prior replan and per
	// prior debug fix, so the reflector can SEE what earlier rounds already tried
	// and not loop on a move that already returned nothing. Merges what used to be
	// separate "Budget" and "Previous Debug Attempts" sections.
	{
		var replans, debugAttempts []string
		if graph != nil {
			replans = graph.ReplanRecords()
			for _, gn := range graph.ResolvedByType(NodeMicroPlanner) {
				var mp struct {
					Summary string `json:"summary"`
				}
				if TryParseLLMJSON(gn.Result, &mp) && mp.Summary != "" {
					debugAttempts = append(debugAttempts, mp.Summary)
				}
			}
		}
		if budgetLine != "" || len(replans) > 0 || len(debugAttempts) > 0 {
			sb.WriteString("## History\n\n")
			if budgetLine != "" {
				sb.WriteString(budgetLine)
				sb.WriteString("\n\n")
			}
			if len(replans) > 0 {
				sb.WriteString("Replans already tried — do NOT repeat a move that returned nothing or was blocked:\n")
				for _, r := range replans {
					sb.WriteString("- " + r + "\n")
				}
				sb.WriteString("\n")
			}
			if len(debugAttempts) > 0 {
				sb.WriteString("Debug fixes already attempted and DID NOT solve it — name a DIFFERENT root cause:\n")
				for i, att := range debugAttempts {
					sb.WriteString(fmt.Sprintf("%d. %s\n", i+1, att))
				}
				sb.WriteString("\n")
			}
		}
	}

	if brief != "" {
		sb.WriteString(brief)
		sb.WriteString("\n\n")
	}

	// Graph summary — quick counts
	if graph != nil {
		failed := len(graph.FailedNodes())
		skipped := len(graph.SkippedNodes())
		pending := len(graph.PendingNodes())
		resolved := len(graph.ResolvedResultsSoFar())
		sb.WriteString("## Graph Summary\n\n")
		sb.WriteString(fmt.Sprintf("%d resolved, %d failed, %d skipped, %d pending\n", resolved, failed, skipped, pending))
		if skipped > 0 {
			sb.WriteString(fmt.Sprintf("(%d nodes were PRUNED because a dependency failed. Do NOT claim success for pruned work.)\n", skipped))
		}
		sb.WriteString("\n")
	}

	// Node returns from the gate (failures + resolved). The gate filters and
	// formats this; we just include the section.
	if gateCtx != nil {
		if currentResults != "" {
			sb.WriteString("## Node Results\n\n")
			sb.WriteString(currentResults)
			sb.WriteString("\n\n")
		}
		if wl := gateCtx.Sources[SourceWorklog]; wl != "" {
			sb.WriteString("## Execution Timeline\n\n```\n")
			sb.WriteString(wl)
			sb.WriteString("\n```\n\n")
		}
	}

	return sb.String()
}

// interjectionReflectionPrompt moved to prompt.Interjection
// (internal/agent/prompt/prompts.md).

/*
 * fireInterjectionReflection runs a reflection checkpoint triggered by a human message.
 * desc: Unlike fireReflection, the human message is the primary focus, not a
 *       side-channel. Builds context from the operator message, gate-fetched
 *       evidence, and intent-filtered tools.
 * param: ctx - context for the LLM call.
 * param: rNode - the interjection reflection node in the graph.
 * param: graph - the investigation graph.
 * param: budget - the execution budget.
 * param: ch - channel to send the reflection's completion result.
 * param: trigger - the investigation trigger.
 * param: humanMsg - the operator's message text.
 * param: gateCtx - assembled context from ContextGate.
 * param: intent - optional IGX intent level.
 */
func (a *Agent) fireInterjectionReflection(ctx context.Context, rNode *Node, graph *Graph,
	budget *Budget, ch chan<- nodeCompletion, trigger Trigger, humanMsg string, gateCtx *ContextResponse, intent ...gates.Intent) {

	resolvedIntent := gates.Intent(0)
	if len(intent) > 0 {
		resolvedIntent = intent[0]
	}

	// Tool list for system prompt
	var toolSection strings.Builder
	toolSection.WriteString("\n## Available Tools (for re-investigation)\n")
	toolSection.WriteString(fmt.Sprintf("Only tools with impact ≤ %d (%s) will succeed.\n\n", int(resolvedIntent), resolvedIntent))
	a.toolSectionLines(&toolSection, int(resolvedIntent), agentToolName)

	sysPrompt := ComposeSystemPrompt(a.soulPrompt, prompt.Interjection) + toolSection.String() + a.environmentSection()

	// User prompt — operator message first, then graph state
	var userBuf strings.Builder
	userBuf.WriteString("## Operator Message\n\n")
	userBuf.WriteString(humanMsg)
	userBuf.WriteString("\n\n")
	userBuf.WriteString(fmt.Sprintf("## Intent Level\n\n%s\n\n", resolvedIntent.String()))
	userBuf.WriteString(a.assembleReflectorPrompt(graph, gateCtx, trigger, ""))

	messages := []llm.Message{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: userBuf.String()},
	}

	interjectID := TraceID{
		NodeID:   rNode.ID,
		NodeType: "interjection",
		Tag:      rNode.Tag,
		Input: map[string]string{
			"operator_message": humanMsg,
			"intent":           resolvedIntent.String(),
		},
	}
	if gateCtx != nil {
		interjectID.GateReturned = gateCtx.Sources
	}
	// The same lane and thinking as the reflector above.
	resp, err := a.completeHeavyChecked(withTrace(ctx, interjectID), llm.WithoutReasoning(&llm.ChatRequest{
		Messages:    messages,
		Tools:       []llm.ToolDef{reflectorSchema()},
		ToolChoice:  "required",
		Temperature: a.cfg.Temperature,
		MaxTokens:   a.replyBudget(ctx, Heavy, replyDecisionBudget),
	}))

	if err != nil {
		ch <- nodeCompletion{NodeID: rNode.ID, Err: fmt.Errorf("interjection reflection LLM: %w", err)}
		return
	}

	raw, err := extractToolArgs(resp)
	if err != nil {
		ch <- nodeCompletion{NodeID: rNode.ID, Err: fmt.Errorf("interjection reflection: %w", err)}
		return
	}

	log.Printf("[dag] interjection reflection output: %s", Text.TruncateLog(raw, 200))

	ch <- nodeCompletion{NodeID: rNode.ID, Result: raw}
}

/*
 * parseReflectionOutput extracts the reflection decision from LLM output.
 * desc: Strips code fences, parses JSON, normalizes the outcome field
 *       (which may be a string or object), and validates the decision.
 *       Falls back to using reason as outcome if decision is "conclude"
 *       but outcome is empty.
 * param: raw - the raw LLM output string.
 * return: parsed reflectionOutput pointer, or error if JSON is invalid.
 */
func parseReflectionOutput(raw string) (*reflectionOutput, error) {
	var output reflectionOutput
	if err := ParseLLMJSON(raw, &output); err != nil || output.Decision == "" {
		// Try locating a JSON object containing "decision" in the raw output
		if idx := strings.Index(raw, `"decision"`); idx >= 0 {
			for i := idx; i >= 0; i-- {
				if raw[i] == '{' {
					if err2 := ParseLLMJSON(raw[i:], &output); err2 == nil && output.Decision != "" {
						break
					}
				}
			}
		}
		if output.Decision == "" {
			if err != nil {
				return nil, fmt.Errorf("invalid reflection JSON: %w", err)
			}
			return nil, fmt.Errorf("reflection JSON missing decision field")
		}
	}

	// `investigate` was removed as a decision — repair now flows through
	// `replan` → the executive plans a `debug` super-tool step. Coerce any
	// stray "investigate" (an old prompt or model) into `replan`, carrying its
	// problem statement into `next` so the executive still gets the failure.
	if output.Decision == "investigate" {
		output.Decision = "replan"
		if output.Next == "" {
			output.Next = output.Problem
		}
	}

	switch output.Decision {
	case "continue", "replan", "conclude":
		// valid
	default:
		return nil, fmt.Errorf("unknown reflection decision: %q", output.Decision)
	}

	// Parse outcome for conclude
	if len(output.RawOutcome) > 0 {
		var s string
		if json.Unmarshal(output.RawOutcome, &s) == nil {
			output.Outcome = s
		} else {
			output.Outcome = string(output.RawOutcome)
		}
	}
	if output.Decision == "conclude" && output.Outcome == "" {
		output.Outcome = output.Summary
	}

	return &output, nil
}

// The move a stuck run has not tried.
//
// A reflector reporting "stuck" has said the evidence it can reach does not
// settle the question. Left alone it replans for more of the same — another
// file, another process listing — and a run that could not account for what it
// saw with six reads does not account for it with nine. What changes the
// outcome is naming the thing that cannot be explained and letting Holmes form
// a hypothesis about the mechanism behind it.
//
// Only the executive can plan a `debug` step, so this goes into the replan's
// `next` — the field the executive reads as "the concrete next step" — rather
// than replacing the decision. Replan stays the door; this says what to walk
// through it for.
//
// Appended, never substituted. The reflector's own `next` is what it concluded
// from evidence this function cannot see, and a run whose remaining work is a
// real fetch should still do it.

// diagnosisBias is the sentence appended to a stuck replan. Written as one
// sentence because it is read by a planner that is already holding a long
// prompt, and as an instruction rather than a suggestion because a hint at that
// position is reliably ignored.
const diagnosisBias = "Then plan one `debug` step. Do not gather more of the same evidence — " +
	"this run has already reported that it cannot get further with it. State in `problem` " +
	"exactly what remains unexplained: the actor, the target, what has been ruled out, and " +
	"why the evidence gathered does not account for it."

/*
 * biasNextToDiagnosis points a stuck replan at a diagnosis.
 * desc: Returns the reflector's own next move with the diagnosis instruction
 *       appended. An empty next falls back to the reflector's summary, because
 *       the executive is given `next` as the whole move and an instruction with
 *       no subject reads as a step about nothing.
 *
 *       Idempotent: an input already carrying the instruction is returned
 *       unchanged, so a caller that applies it twice cannot stack it.
 * param: next - the reflector's `next`, possibly empty.
 * param: summary - the reflector's summary, used when next is empty.
 * return: the next move to hand the executive.
 */
func biasNextToDiagnosis(next, summary string) string {
	next = strings.TrimSpace(next)
	if strings.Contains(next, diagnosisBias) {
		return next
	}
	if next == "" {
		next = strings.TrimSpace(summary)
	}
	if next == "" {
		return diagnosisBias
	}
	return next + "\n\n" + diagnosisBias
}

// earlierRoundsHeading heads the earlier rounds' results in the reflector's
// prompt, where they come before the sections that change each round.
const earlierRoundsHeading = "## Node Results from earlier rounds"

/*
 * splitEarlierRounds takes the "### Resolved in earlier rounds" part out of the
 * gate's node returns.
 * desc: That part is the same from one round to the next apart from what is
 *       added at its end, so the reflector places it among the sections that
 *       come first; the rest (this round's results, those judged not useful,
 *       the failures) changes every round.
 * param: returns - the gate's SourceNodeReturns text.
 * return: the earlier rounds' entries without their heading, and the rest.
 */
func splitEarlierRounds(returns string) (earlier, rest string) {
	i := strings.Index(returns, earlierRoundsSubheading)
	if i < 0 {
		return "", returns
	}
	body := returns[i+len(earlierRoundsSubheading):]
	end := len(body)
	if j := strings.Index(body, "\n### "); j >= 0 {
		end = j + 1
	}
	earlier = strings.TrimSpace(body[:end])
	rest = strings.TrimSpace(returns[:i] + body[end:])
	return earlier, rest
}
