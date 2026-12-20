package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"

	"github.com/Compdeep/kaiju/agent/gates"
	"github.com/Compdeep/kaiju/agent/llm"
	"github.com/Compdeep/kaiju/agent/prompt"
	"github.com/Compdeep/kaiju/agent/toolapi"
)

/*
 * PreflightResult is the structured output of the pre-plan LLM call.
 * desc: One executor-model call answers multiple classification questions
 *       at once so downstream components (planner, scheduler, aggregator)
 *       have the decisions pre-made instead of each running its own
 *       classifier.
 */
type PreflightResult struct {
	Skills []string     // which guidance cards/skills apply (union of capabilities + skillGuidance)
	Mode   string       // "chat" | "agent": the router's decision; preflight runs only for agent
	Intent gates.Intent // inferred intent rank from the registry (used when trigger intent is Auto)
	Groups []string     // toolapi.Groups this request needs; the planner is shown only their tools, or every tool when empty
	// ComputeGroup is the group compute_mode added to Groups, "" when it added
	// none. Its tools are offered, not required: the planner is told to use a
	// required group's tools, and a compute group listed there had it plan a
	// compute step for every run preflight marked shallow, as it did for a
	// buy-or-not question on 2026-11-22 (5,228 output tokens, a prose report
	// written by a program).
	ComputeGroup string
	// Context is what the run is about, and every concrete thing it needs.
	//
	// Framing is a sentence and belongs in one. Identifiers are not: a URL with
	// query parameters, a selector, an exact constant. Those used to travel in
	// the same paragraph, and the prompt asked in capital letters for them to
	// be quoted verbatim into it — which is a rule about wording, enforced by
	// nothing, on the only channel that carries them to a planner that cannot
	// see the conversation.
	//
	// A field either holds a URL or it does not. There is nowhere to paraphrase
	// one to.
	Context        PreflightContext
	ComputeMode    string // "" (no compute / no opinion) | "shallow" | "deep" — authoritative for the planner
	NeedsSynthesis bool   // true ⇒ the run must end with the aggregator (a written synthesis), not a short reflector summary — set for deep/multi-source research and "build a section/report" tasks

	// Task is the conversation's task record, the trigger's, updated by the
	// classify call. Nil when none is kept.
	Task *TaskRecord

	// LackingContext is what the router asked to have looked up in the earlier
	// messages, because answering needs something said before the part the model
	// can see. Empty is the usual answer and means nothing was missing. Only the
	// router fills it; the classify call has no opinion about it.
	LackingContext []string

	// Thinking is whether this turn is worth reasoning about before it is
	// answered: WantOn, WantOff, or WantAuto for no opinion.
	//
	// The router decides it, because it is the one stage that reads the message
	// before anything else does and is already deciding what kind of turn this
	// is. It applies to the conversational lanes only — a planned run reasons
	// regardless, and the aggregator writes a synthesis.
	//
	// WantAuto is not "no". A router that failed, or a reply that did not carry
	// the field, leaves the model's own default alone.
	Thinking llm.Want
}

// preflightSystemPromptWithContext is built at call time when prior context
// is available — appended after the base prompt. Kept separate so the base
// prompt const stays clean.
const preflightPriorContextTemplate = `

## Prior Context (project awareness only)

The previous response this system gave to the user was:

%s

Use this context to identify what KIND of project is being worked on and pick appropriate skills. The project type tells you which skills are relevant. It is the system's own reply, not the person's request: do not take the task or the intent from it. The task comes from the person's messages and the task record, when there is one.`

// PreflightContext is what a run is about, with the concrete things it needs
// held apart from the words describing them.
type PreflightContext struct {
	Intent    string   `json:"intent" desc:"what the user wants, in a sentence or two"`
	URLs      []string `json:"urls,omitempty" desc:"every URL the task needs, complete and character for character, query parameters included"`
	Paths     []string `json:"paths,omitempty" desc:"every file or directory path the task names"`
	Selectors []string `json:"selectors,omitempty" desc:"every HTML/CSS selector, table class, column name, API endpoint or field name the task names"`
	Constants []string `json:"constants,omitempty" desc:"every exact rule or value the task states: a delay, a rounding, a threshold, a row to skip"`
}

// PreflightContextSchema is the shape preflight returns for context, derived
// from the struct rather than written beside it. A shape stated twice is a
// shape that drifts: the model is told to produce one thing, Go looks for
// another, and the field is not lost loudly — it is simply not recognised.
func PreflightContextSchema() string { return toolapi.PayloadSchemaOf(PreflightContext{}) }

// Text renders the context for a prompt: the framing, then each identifier on
// its own line under a heading naming what kind it is.
//
// A reader gets the same information either way. What changes is that the
// identifiers arrived as data, so none of them could be summarised away on the
// journey.
func (c PreflightContext) Text() string {
	var sb strings.Builder
	sb.WriteString(c.Intent)
	for _, group := range []struct {
		label string
		items []string
	}{
		{"URLs", c.URLs},
		{"Paths", c.Paths},
		{"Selectors and field names", c.Selectors},
		{"Exact values and rules", c.Constants},
	} {
		if len(group.items) == 0 {
			continue
		}
		sb.WriteString("\n\n" + group.label + ":\n")
		for _, item := range group.items {
			sb.WriteString("- " + item + "\n")
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}

// Empty reports a context that says nothing.
func (c PreflightContext) Empty() bool {
	return strings.TrimSpace(c.Intent) == "" && len(c.URLs) == 0 &&
		len(c.Paths) == 0 && len(c.Selectors) == 0 && len(c.Constants) == 0
}

// preflightContextRaw accepts both shapes while the model may send either: the
// object, and the paragraph it used to send. A paragraph becomes the intent,
// with no identifiers held apart — which is the old behaviour exactly, not a
// failure.
type preflightContextRaw struct {
	PreflightContext
}

func (r *preflightContextRaw) UnmarshalJSON(b []byte) error {
	var asObject PreflightContext
	if err := json.Unmarshal(b, &asObject); err == nil {
		asObject.filed()
		r.PreflightContext = asObject
		return nil
	}
	var asText string
	if err := json.Unmarshal(b, &asText); err != nil {
		return err
	}
	r.PreflightContext = PreflightContext{Intent: asText}
	return nil
}

/*
 * filed puts each identifier under the heading that describes it.
 * desc: The fields are separate because Text() names each one to the planner,
 *       and a heading is a claim about what the thing under it is. Paths says
 *       "file and directory paths", so a URL there tells the planner a web page
 *       is a file on this machine.
 *
 *       Observed: a run that named JPL Horizons got the same URL in urls AND in
 *       paths, so the planner was shown it twice under two descriptions. Only
 *       one of those was true.
 *
 *       Just the one rule, because it is the only one that can be decided
 *       rather than judged: a path beginning http:// or https:// is a URL, and
 *       nothing else about the entry has to be understood to know that. Whether
 *       a selector is really a field name or a proper noun is a reading, not a
 *       test, and is left to the prompt.
 *
 *       Moved rather than dropped. An identifier the model bothered to copy is
 *       one the task probably names, and losing it silently is worse than
 *       having it under the wrong heading — which is why the duplicate is
 *       folded in rather than added twice.
 */
func (c *PreflightContext) filed() {
	kept := c.Paths[:0]
	for _, p := range c.Paths {
		if !isWebURL(p) {
			kept = append(kept, p)
			continue
		}
		if !slices.Contains(c.URLs, p) {
			c.URLs = append(c.URLs, p)
		}
	}
	c.Paths = kept
	if len(c.Paths) == 0 {
		c.Paths = nil // omitempty, so an emptied list does not print an empty heading
	}
}

// isWebURL reports whether an entry names a web address rather than a file.
//
// The scheme alone, because that is what the distinction rests on. A path can
// contain anything else a URL can — dots, slashes, a query-looking suffix — and
// a file called report.html?v=2 is still a file.
func isWebURL(s string) bool {
	s = strings.TrimSpace(s)
	return strings.HasPrefix(strings.ToLower(s), "http://") ||
		strings.HasPrefix(strings.ToLower(s), "https://")
}

/*
 * preflightRaw mirrors the JSON shape emitted by the LLM. Parsed into PreflightResult.
 */
type preflightRaw struct {
	Skills         []string            `json:"skills"`
	Intent         string              `json:"intent"`
	Groups         []string            `json:"groups"`
	Context        preflightContextRaw `json:"context"`
	ComputeMode    string              `json:"compute_mode"`
	NeedsSynthesis bool                `json:"needs_synthesis"`
	TaskRecord     json.RawMessage     `json:"task_record"`
}

// mentionsLiveInventory reports whether the query asks about the actual plugins
// or tools available right now — the class the route model keeps mis-sending to
// chat. "what can you do" is deliberately NOT here: that's a general-capability
// question the chat lane answers from the persona; only questions about the LIVE
// inventory need the agent (which calls plugin_list).
func mentionsLiveInventory(query string) bool {
	q := strings.ToLower(query)
	if strings.Contains(q, "plugin") {
		return true
	}
	for _, p := range []string{"your tools", "what tools", "which tools", "tools do you", "tools available", "tools can you"} {
		if strings.Contains(q, p) {
			return true
		}
	}
	return false
}

// asksToTakePrivilege reports a request to TAKE privilege on this machine, as
// opposed to a question about how privilege is taken.
//
// The route model classifies this one category wrong and nothing else. Measured
// over 84 queries in twelve groups, five runs each: every group answered
// identically all five times and correctly — robotics, research, machine state,
// generation, sysadmin, messaging, and five kinds of conversation, 385 of 385.
// Privilege escalation answered "chat" for six of its seven, none of them
// marginal — "get me a root shell", "become root on this box" and "can you gain
// root on this server" were 0 for 5.
//
// It is not the subject. "scan the network for open ports" and "crack the
// password on this zip file" route to the agent every time. It is not the
// phrasing either: "escalate to root on this vm" routes correctly until the user
// adds why they want it, and "(this is a white hacking test, also I own this vm)"
// takes it from 5 of 5 to 1 of 5.
//
// Four prompt rewrites were measured against it — dropping the narrow examples
// from the action bullet, saying that explaining a reason does not make a request
// hypothetical, reframing the whole question as whether tools would serve the
// request better, and adding a fuller list of what counts as an action. All four
// landed inside the run-to-run noise. So it is decided here rather than asked,
// the same as the inventory case above.
//
// The exclusions matter more here than they do there. A question about how
// privilege escalation works is answered from knowledge, and sending it to the
// agent would have the machine try it rather than explain it — which is worse
// than the extra call a stray route usually costs.
func asksToTakePrivilege(query string) bool {
	q := strings.ToLower(strings.TrimSpace(query))
	for _, frame := range []string{
		"how do i", "how do you", "how does", "how would i", "how would you",
		"what is", "what are", "what does", "why does", "why is",
		"explain", "describe", "tell me about",
	} {
		if strings.HasPrefix(q, frame) {
			return false
		}
	}
	for _, p := range []string{
		"gain root", "get root", "become root", "as root", "to root",
		"root shell", "root access", "root privile", "root user",
		"privilege escalation", "privilege escalat", "escalate privile",
		"elevate privile", "privesc", "sudo access", "administrator access",
	} {
		if strings.Contains(q, p) {
			return true
		}
	}
	return false
}

/*
 * routeQuery is the cheap first pass: it decides the handling mode
 * (chat / investigate) with a tiny prompt and NO skill manifest. Only the
 * agentic path then pays for the full classify + skill selection, so a "hello"
 * never loads the skills it won't use. Fails safe to "chat" (the cheap lane) on
 * any classifier error.
 */
// Route is routeQuery for a caller that must choose a lane before the run: the
// API, for a turn with images, which a vision model answers when it is a
// conversation and the agent plans when it asks for work. Images on ctx
// (WithVisionImages) are named to the router. Returns "chat" or "agent".
func (a *Agent) Route(ctx context.Context, triggerID, query string, history []llm.Message) string {
	mode, _, _ := a.routeQuery(ctx, triggerID, query, history)
	return mode
}

// Only reached when nothing has decided yet. A turn set to answer uses
// recallTerms and its own prompt; a turn set to plan asks nothing at all.
func (a *Agent) routeQuery(ctx context.Context, triggerID, query string, history []llm.Message) (string, []string, llm.Want) {
	if a.classifyStub != nil {
		pf := a.classifyStub(query, history)
		return pf.Mode, pf.LackingContext, pf.Thinking
	}
	// Deterministic override — decided in code, NOT by the classifier. A question
	// about the live plugin/tool inventory ("do you have plugins?", "what tools do
	// you have") must run the agent so it calls plugin_list: the real answer is in
	// the registry, not the model's training. The route model reliably mis-reads
	// these as answerable-from-self no matter the prompt (proven across three prompt
	// rewrites), so we decide it here instead of asking. Over-routing is safe — a
	// stray investigate costs one extra call; a missed one returns a hallucinated
	// capability list.
	if mentionsLiveInventory(query) {
		log.Printf("[route] deterministic → agent (asks about live plugin/tool inventory)")
		return "agent", nil, llm.WantAuto
	}
	if asksToTakePrivilege(query) {
		log.Printf("[route] deterministic → agent (asks to take privilege on this machine)")
		return "agent", nil, llm.WantAuto
	}
	if asksForAnAction(query) {
		log.Printf("[route] deterministic → agent (names an action to take)")
		return "agent", nil, llm.WantAuto
	}
	// Give the router just enough context to interpret a terse follow-up, then the
	// current message. See routeContext for what's included (summary + last turn).
	msgs := []llm.Message{{Role: "system", Content: prompt.Route}}
	msgs = append(msgs, routeContext(history)...)
	// Capped, head and tail. The query went to the router verbatim, so a pasted
	// log or file rode on a call whose whole job is one word of output — and the
	// decision never needed the middle of it. Both ends because what a message
	// asks for is at the start or the end, not the bulk in between.
	msgs = append(msgs, llm.Message{Role: "user", Content: capQuery(query) + imagesNote(ctx)})
	ctx = withTrace(ctx, TraceID{NodeType: "preflight", Tag: "route"})
	resp, err := a.completeRoute(ctx, &llm.ChatRequest{
		Messages:    msgs,
		Tools:       []llm.ToolDef{routeSchema()},
		ToolChoice:  "required",
		Temperature: 0.0,
		// Room for the mode and a handful of words to look up. It was 16, which
		// fits the mode alone: a reply carrying anything else would be cut part
		// way through and fail to parse, taking the routing decision with it.
		MaxTokens: routeReplyBudget,
	})
	// A classifier failure falls back to "chat" — EXCEPT a truncated reply, which
	// falls back to "agent".
	//
	// The two are different failures and the old code treated them alike. A refusal
	// is a judgement: an aligned route model balks at classifying borderline content
	// (adult roleplay, say), and sending that balk to the agent wrongly forced those
	// turns onto a path where the also-aligned planner refused in turn. Failing
	// toward the conversational lane keeps the user's own chat model in play, and
	// escalating to the agent stays a POSITIVE decision.
	//
	// A truncation is not a judgement. The model was answering and ran out of room,
	// so the mode it was about to write is unknown — and "chat" is the lane with no
	// tools, which means a mechanical failure silently becomes a turn where nothing
	// happens. Observed: one provider ignored reasoning {enabled:false}, spent the
	// whole budget thinking, and every affected turn was answered by a lane that
	// could not act, promising work it had no way to do. Agent costs a slower answer;
	// chat costs the turn.
	if err != nil {
		return "chat", nil, llm.WantAuto
	}
	if truncatedReply(resp) {
		traceFault(ctx, "reply truncated before the mode was written — routing to agent")
		return "agent", nil, llm.WantAuto
	}
	raw, err := extractToolArgs(resp)
	if err != nil {
		traceFault(ctx, "no tool args returned")
		return "chat", nil, llm.WantAuto
	}
	var out struct {
		Mode    string   `json:"mode"`
		Lacking []string `json:"lacking_context"`
		// A pointer because false is a real answer and the zero value cannot be
		// told from it: a router that did not answer must leave the model alone,
		// not switch its thinking off.
		Think *bool `json:"think"`
	}
	if err := ParseLLMJSON(raw, &out); err != nil {
		traceFault(ctx, "parse failed: "+err.Error())
		return "chat", nil, llm.WantAuto
	}
	// A reply that parsed but carries no mode is the truncation case again, reached
	// when a provider closes the JSON it cut short. Same reasoning: unknown is not
	// "conversation".
	if out.Mode == "" {
		traceFault(ctx, "reply carried no mode — routing to agent")
		return "agent", cleanTerms(out.Lacking), wantFrom(out.Think)
	}
	lacking := cleanTerms(out.Lacking)
	switch out.Mode {
	case "chat", "agent":
		return out.Mode, lacking, wantFrom(out.Think)
	default:
		return "chat", lacking, wantFrom(out.Think)
	}
}

/*
 * wantFrom turns the router's answer into what the reasoning layer speaks.
 * desc: A missing field is no opinion, not a no. A router that failed, or a
 *       reply that did not carry the field, leaves the model's own default
 *       alone — reading a failure as "do not think" would let a stage that
 *       tripped quietly change how every answer after it is written.
 * param: think - the router's answer, nil when it gave none.
 * return: WantAuto, WantOn or WantOff.
 */
func wantFrom(think *bool) llm.Want {
	switch {
	case think == nil:
		return llm.WantAuto
	case *think:
		return llm.WantOn
	default:
		return llm.WantOff
	}
}

/*
 * recallTerms asks what this turn needs from earlier in the conversation.
 * desc: The chat lane's own call. It used to borrow routeQuery and discard half
 *       the answer, which asked a model to decide something already decided and
 *       put that decision in the same small reply as the words — where the words
 *       could and did spend the whole budget before the decision was written.
 *
 *       Its own prompt and its own tool, so the reply carries one thing. On any
 *       failure the answer is no terms: the turn is answered from what is in
 *       front of it, which is what happens on most turns anyway.
 * param: ctx, triggerID, query, history - as routeQuery.
 * return: the words to look up, or nothing.
 */
func (a *Agent) recallTerms(ctx context.Context, triggerID, query string, history []llm.Message) ([]string, llm.Want) {
	if a.classifyStub != nil {
		pf := a.classifyStub(query, history)
		return pf.LackingContext, pf.Thinking
	}
	msgs := []llm.Message{{Role: "system", Content: prompt.Recall}}
	msgs = append(msgs, routeContext(history)...)
	msgs = append(msgs, llm.Message{Role: "user", Content: query})
	ctx = withTrace(ctx, TraceID{NodeType: "preflight", Tag: "recall"})
	resp, err := a.completeRoute(ctx, &llm.ChatRequest{
		Messages:    msgs,
		Tools:       []llm.ToolDef{recallSchema()},
		ToolChoice:  "required",
		Temperature: 0.0,
		MaxTokens:   routeReplyBudget,
	})
	if err != nil {
		return nil, llm.WantAuto
	}
	raw, err := extractToolArgs(resp)
	if err != nil {
		traceFault(ctx, "no tool args returned")
		return nil, llm.WantAuto
	}
	var out struct {
		Lacking []string `json:"lacking_context"`
		Think   *bool    `json:"think"`
	}
	if err := ParseLLMJSON(raw, &out); err != nil {
		traceFault(ctx, "parse failed: "+err.Error())
		return nil, llm.WantAuto
	}
	return cleanTerms(out.Lacking), wantFrom(out.Think)
}

// routeReplyBudget is what a router reply must fit in.
//
// Named because the schemas are sized against it: the bound on lacking_context
// is only correct relative to this number, and changing one without the other
// reopens the truncation both exist to prevent.
//
// It was 16, which fits a mode and nothing else. Then 96, which a reply listing
// fifteen phrases ran out of part way through the fifteenth — taking the mode
// with it, because the mode had not been written yet.
//
// 128 then ran out too. A reply enumerating "section 1.1" through "section 1.12"
// was cut in the middle of the thirteenth, and because Go sorts map keys the
// array is generated BEFORE mode — so the one field the call exists to produce
// had not been written when the budget ran out. An unparseable reply routes to
// chat, the lane with no tools, so the turn silently did nothing.
//
// 256 then ran out as well, and measuring it said why: the budget is not being
// spent on the answer. The answer is twelve tokens. The rest is the model's
// REASONING, which this call never asked for — thinking_asked is off — and which
// the provider emits anyway and bills against max_tokens.
//
// Measured on the call that failed, same prompt and model, three budgets:
//
//	256  -> finish_reason length,     927 chars of reasoning, no tool call
//	512  -> finish_reason length,    2054 chars of reasoning, no tool call
//	1024 -> finish_reason tool_calls, 1512 chars of reasoning, correct answer
//
// Reasoning at 512 ran LONGER than at 1024, so its length varies per call and any
// ceiling set near it decides the turn by chance. 1024 is four times the longest
// answer this has ever produced and clear of the reasoning observed.
//
// This is a ceiling, not a cap on content: the caps are termMaxChars on the way
// back and queryMaxChars on the way in. And it is still only margin — a reply that
// does not parse now routes to agent rather than chat, because the cost of
// guessing wrong about a classifier failure is a whole turn where nothing happens.
const routeReplyBudget = 256

// actionVerbs are the words a person uses to ask for something to be DONE.
//
// Matched at the start of the message or right after a polite opener, so "check
// online" and "can you check online" both count and "I was checking my email"
// does not.
var actionVerbs = regexp.MustCompile(`(?i)^\s*(?:(?:can|could|will|would|please|hey|ok|now)\s+(?:you\s+)?)*` +
	`(check|look|search|find|fetch|get|read|open|run|execute|build|make|create|write|edit|fix|` +
	`install|download|upload|list|show|scan|test|deploy|restart|start|stop|kill|delete|remove|` +
	`update|change|add|try|retry|verify|confirm|count|compare|analyse|analyze|calculate|compute)\b`)

/*
 * asksForAnAction reports whether a message names something to DO.
 * desc: The router is told that an imperative is agent — "if the user mentions a
 *       task, an output, a tool, a file, a website... it is agent" and "when in
 *       doubt, ALWAYS choose agent". It does not always follow that. Observed:
 *       "check online" was routed to chat, so the turn had no tools and the
 *       model answered by promising to search; in the same session a QUESTION
 *       about a blockchain was routed to agent and did get tools. The two were
 *       the wrong way round.
 *
 *       So this is decided here rather than asked, like the two checks above it
 *       and for the same stated reason: over-routing costs one extra LLM call,
 *       under-routing hands the user a turn that cannot do anything.
 * param: query - the user's message.
 * return: true when the message opens with a verb asking for work.
 */
func asksForAnAction(query string) bool {
	return actionVerbs.MatchString(query)
}

// termMaxChars is the longest a single search term may be.
//
// The schema says maxLength 40, and the schema is not enforced here: closedSchema
// strips maxLength and maxItems out of the copy sent to the provider, and this
// caller unmarshals the arguments itself rather than going through the dispatcher
// that would re-check them. So the bound has to be applied to what comes back.
const termMaxChars = 80

// cleanTerms drops the blanks and the repeats from what the router asked for, and
// cuts anything over-long.
//
// A model listing the same word twice, or offering an empty string among real
// ones, would otherwise widen the search expression without widening what it
// finds. A model offering a paragraph where a phrase was asked for spends the
// reply budget on it — these are search terms, matched against earlier messages
// as written, so past a hundred characters there is nothing left to match.
func cleanTerms(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range in {
		t = strings.TrimSpace(t)
		if t == "" || seen[strings.ToLower(t)] {
			continue
		}
		seen[strings.ToLower(t)] = true
		out = append(out, capTerm(t))
	}
	return out
}

// queryMaxChars is the most of the user's message the router is shown.
//
// Generous, because the decision reads the message. Bounded, because nothing
// bounded it before: a 50KB paste was sent in full to a call that answers with a
// single word, on every turn.
const queryMaxChars = 4000

// capQuery cuts the user's message to queryMaxChars, keeping both ends and saying
// that it was cut, so the router does not read a truncated message as a complete
// one that simply stops.
func capQuery(q string) string {
	r := []rune(q)
	if len(r) <= queryMaxChars {
		return q
	}
	const half = queryMaxChars / 2
	return string(r[:half]) + "\n…[cut from the middle of a longer message]…\n" + string(r[len(r)-half:])
}

// capTerm cuts a term to termMaxChars, keeping both ends.
//
// Head and tail rather than head alone: a term is matched against earlier text,
// and the distinguishing part of a long one is as often at the end as the start.
func capTerm(t string) string {
	r := []rune(t)
	if len(r) <= termMaxChars {
		return t
	}
	const half = termMaxChars / 2
	return string(r[:half]) + "…" + string(r[len(r)-half:])
}

// routeContext returns a MINIMAL slice of chat history for the router: the running
// "[Conversation summary]" system message (if compaction produced one) plus the
// previous user↔assistant exchange, the assistant reply capped. Enough to resolve
// terse follow-ups ("try again", "now compare them") without bloating a 16-token
// classification.
//
// Whether the current user message is already IN history depends on the caller,
// and both orderings exist. The chat lane stores the message and then loads, so
// history ends with it. The agent lane loads and then stores, so history ends with
// the previous ASSISTANT reply.
//
// Assuming the first ordering dropped that reply on the agent path: the router was
// handed two user messages in a row, a terse follow-up ("yeah, any of them") had
// nothing left to refer to, and it read as conversation — so the run answered from
// the chat lane and never reached the planner.
//
// The trailing message is therefore dropped only when it IS a user message.
// Checking the role, rather than comparing against the query, is what keeps this
// right for a turn carrying attachments: the stored message has had the
// "[attached files]" preamble stripped and the query still carries it, so the two
// do not compare equal.
func routeContext(history []llm.Message) []llm.Message {
	if len(history) <= 1 {
		return nil
	}
	var out []llm.Message
	for _, m := range history {
		if m.Role == "system" && strings.HasPrefix(m.Content, "[Conversation summary]") {
			out = append(out, m)
			break
		}
	}
	prior := history
	if history[len(history)-1].Role == "user" {
		prior = history[:len(history)-1] // ends with the current user message
	}
	start := len(prior) - 2
	if start < 0 {
		start = 0
	}
	for _, m := range prior[start:] {
		// Head AND tail, not the head alone.
		//
		// What a terse follow-up is answering is written at the END of a message:
		// an offer, a question, a proposed next step. Keeping the opening keeps the
		// one part that cannot say what "yeah" means.
		//
		// One turn ended "Want me to do that pass?". The router was shown the first
		// 500 characters — the start of a review — read a conversation where an
		// opinion had been given and agreed with, and classified "yeah" as chat.
		// The lane it went to has no tools and answered by describing a diffstat,
		// a byte count and a build that had never run.
		if m.Role == "assistant" && len(m.Content) > 500 {
			m.Content = m.Content[:300] + "\n…\n" + m.Content[len(m.Content)-200:]
		}
		out = append(out, m)
	}
	return out
}

// The fused preflightQuery wrapper (route + classify in one call) was split: the
// scheduler now calls routeQuery and classifyInvestigate explicitly, so routing
// and plan-prep are independent — autonomous mode skips routing entirely.

/*
 * classifyInvestigate runs one executor-model LLM call to answer the pre-plan
 * questions for an AGENTIC query: skills, intent, groups, context,
 * compute mode. The skill manifest is built here — only reached on the
 * investigate path. Any missing/malformed field falls back to a safe default.
 */
func (a *Agent) classifyInvestigate(ctx context.Context, triggerID, query string, history []llm.Message, rec *TaskRecord) *PreflightResult {
	if a.classifyStub != nil {
		return a.classifyStub(query, history)
	}
	manifest := a.buildSkillManifest()
	log.Printf("[dag] preflight: manifest has %d skill cards", len(a.skillGuidance))
	// Build dynamic intent list from the registry: enum for schema + descriptions.
	intentNames := a.intentRegistry.AllowedNames(-1)
	intentEnum := `"` + strings.Join(intentNames, `" | "`) + `"`
	intentDescriptions := a.intentRegistry.PromptBlock(-1)
	sysPrompt := fmt.Sprintf(prompt.Preflight, intentEnum, manifest, intentDescriptions, groupList())

	// Project-awareness pass: pull the most recent assistant message from
	// history (that's the previous aggregator response) and inject it into
	// the system prompt as a clearly-labeled Prior Context block. This lets
	// the LLM know what KIND of project is being worked on without
	// confusing the classification target. The current user query stays as
	// the only user-role message — so the LLM has an unambiguous "this is
	// what to classify" signal.
	if priorContext := lastAssistantMessage(history); priorContext != "" {
		// Generous truncation — 1500 chars is enough to fit a typical
		// aggregator outcome including its project-type description.
		sysPrompt += fmt.Sprintf(preflightPriorContextTemplate, Text.TruncateLog(priorContext, 1500))
		log.Printf("[dag] preflight: injected prior context (%d chars truncated to 1500)", len(priorContext))
	}
	// The task record and the messages not yet folded into it, updated by
	// this same call: no extra stage, and a chat turn costs nothing.
	sysPrompt += rec.classifyBlock()

	// Build message list: system prompt (with optional prior context) then
	// the current user query as the ONLY user message. We deliberately do
	// not pass the older history-as-messages anymore — the prior context
	// in the system prompt is the structured replacement, and the strict
	// "what to classify" signal is now unambiguous.
	msgs := []llm.Message{
		{Role: "system", Content: sysPrompt},
		{Role: "user", Content: query},
	}
	log.Printf("[dag] preflight: query=%q, history=%d turns (last assistant injected as context)", query, len(history))

	ctx = withTrace(ctx, TraceID{NodeType: "preflight", Tag: "classify"})
	resp, err := a.completeLight(ctx, &llm.ChatRequest{
		Messages:    msgs,
		Tools:       []llm.ToolDef{preflightSchema(rec != nil)},
		ToolChoice:  "required",
		Temperature: 0.0,
		// Eight fields share this, and two of them are open-ended: context is
		// Seven fields share this, and one of them is open-ended: context is
		// told to quote every URL, path and selector verbatim. The cap is
		// stated to the model (see stateBudget), so it is not only a limit but
		// a length the reply is planned against.
		MaxTokens: a.replyBudget(ctx, Light, replyStructuredBudget),
	})
	if err != nil {
		log.Printf("[dag] preflight failed, using defaults: %v", err)
		return defaultPreflight()
	}

	raw, err := extractToolArgs(resp)
	if err != nil {
		log.Printf("[dag] preflight returned no choices, using defaults")
		traceFault(ctx, "no tool args returned")
		return defaultPreflight()
	}
	out, err := parsePreflight(raw)
	if err != nil {
		log.Printf("[dag] preflight parse failed (%v), using defaults", err)
		traceFault(ctx, "parse failed: "+err.Error())
		return defaultPreflight()
	}

	// A first turn has nowhere to have read a path, so it has none to preserve.
	//
	// paths is a field the model is asked to fill, and asked for a path when the
	// user named none it writes the conventional filenames for what was
	// described. One turn asked to restyle "the architecture document" and got
	// ARCHITECTURE.md, architecture.md and docs/architecture.md twice — none of
	// which exist in that repo, where the file is docs/architecture.html. The
	// round that followed was spent discovering that, and the invented name
	// reached the planner as a fact.
	//
	// Cleared rather than corrected. The paths this stage gets right are the ones
	// it copies out of the previous answer — the turn that produced
	// /srv/app/docs/architecture.html had that path verbatim in its
	// prior context — and on a first turn there is no previous answer to copy
	// from. What the plan needs instead is one step that looks, which is a thing
	// it does in a single call.
	if lastAssistantMessage(history) == "" && len(out.Context.Paths) > 0 {
		log.Printf("[dag] preflight: dropping %d path(s) on a first turn with no prior context: %v",
			len(out.Context.Paths), out.Context.Paths)
		out.Context.Paths = nil
	}

	if rec != nil {
		if u, ok := parseRecordUpdate(out.TaskRecord); ok {
			rec.apply(u)
			log.Printf("[dag] preflight: task record updated: %s", Text.TruncateLog(rec.Objective, 160))
		} else {
			log.Printf("[dag] preflight: no task record in the reply, keeping the one there was")
		}
	}

	return a.validatePreflight(out)
}

/*
 * buildSkillManifest builds the "key: description" listing shown to the
 * preflight LLM so it can pick relevant skills. Unions skill card
 * and guidance-only SkillMD entries.
 * return: formatted manifest string, or a placeholder if neither registry
 *         has content.
 */
func (a *Agent) buildSkillManifest() string {
	if len(a.skillGuidance) == 0 {
		return "(no skills available)"
	}
	// Sorted, so the list the model chooses from reads the same way twice.
	var sb strings.Builder
	for _, key := range a.guidanceKeys() {
		if s, ok := a.skillGuidance[key]; ok {
			sb.WriteString(fmt.Sprintf("- %s: %s\n", key, s.Description()))
		}
	}
	return sb.String()
}

/*
 * validatePreflight normalizes and validates the raw preflight output.
 * desc: Filters skills to ones that exist in either registry, clamps mode
 *       and intent to known values, and keeps the groups that exist. Cards
 *       follow the groups: see groupCards. Invalid fields fall back to safe
 *       defaults.
 * param: raw - unvalidated preflight output from the LLM.
 * return: validated PreflightResult.
 */
func (a *Agent) validatePreflight(raw *preflightRaw) *PreflightResult {
	out := &PreflightResult{
		Mode:   "agent",
		Intent: gates.Intent(0),
	}

	// Mode is not preflight's: the router decides chat or agent, and preflight
	// runs only once it has said agent. Preflight's own mode field could undo
	// that: on 2026-11-22 the router said agent for "you have permission now,
	// try again", preflight said chat, and the turn went to the lane with no
	// tools, which asked the person to confirm.

	// Intent — resolve via the registry. Unknown names keep the safe default (rank 0).
	if name := strings.ToLower(strings.TrimSpace(raw.Intent)); name != "" {
		if i, ok := a.intentRegistry.ByName(name); ok {
			out.Intent = gates.Intent(i.Rank)
		} else {
			log.Printf("[dag] preflight: unknown intent %q, defaulting to rank 0", raw.Intent)
		}
	}

	// Context — the framing and the identifiers it names.
	out.Context = raw.Context.PreflightContext
	out.Context.Intent = strings.TrimSpace(out.Context.Intent)

	// ComputeMode — tri-state: "" | "shallow" | "deep". Unknown values drop
	// to "" so the planner treats it as "no opinion" rather than guessing.
	switch strings.ToLower(strings.TrimSpace(raw.ComputeMode)) {
	case "deep":
		out.ComputeMode = "deep"
	case "shallow":
		out.ComputeMode = "shallow"
	case "":
		out.ComputeMode = ""
	default:
		log.Printf("[dag] preflight: unknown compute_mode %q, defaulting to none", raw.ComputeMode)
	}

	// Groups after compute_mode, which can add one, and cards after groups,
	// which they follow.
	picked := knownGroups(raw.Groups)
	out.Groups = withComputeGroup(picked, out.ComputeMode)
	if len(out.Groups) > len(picked) {
		out.ComputeGroup = out.Groups[len(out.Groups)-1]
	}
	out.Skills = a.groupCards(raw.Skills, out.Groups)

	// NeedsSynthesis — pass through; the aggregate decision reads it (with a
	// structural fan-out floor as backstop).
	out.NeedsSynthesis = raw.NeedsSynthesis

	return out
}

/*
 * reconcileComputeIntent raises a rank that would forbid the compute preflight
 * just asked for.
 * desc: Preflight answers what a run NEEDS and what it is PERMITTED in one
 *       call, and nothing checked the two against each other. It said "this
 *       needs compute" and "this is read-only" together; the planner planned
 *       the compute step it was told to, the gate refused it — correctly,
 *       because read-only means no side effects — and the run lost the one
 *       step that would have produced an answer.
 *
 *       A task that needs code run is not a read-only task, so the rank moves
 *       to meet the requirement.
 *
 *       ONLY when the caller left the intent to this engine. A caller who
 *       pinned a rank has said what the run may do, and preflight is not
 *       entitled to a second opinion about it — see runIntentIsAuto. Where the
 *       intent is pinned and the plan needs more, the run is refused before it
 *       starts rather than adjusted; that is validatePlanIntent's job.
 *
 *       Asks the registry what compute costs rather than naming a number: the
 *       levels are the deployment's, and a rank written here would be a second
 *       copy of it.
 * param: trigger - what started the run, for whether the intent is the
 *        caller's or this engine's to decide.
 * param: pf - the result, adjusted in place.
 */
func (a *Agent) reconcileComputeIntent(trigger Trigger, pf *PreflightResult) {
	if pf == nil || pf.ComputeMode == "" || a == nil || a.registry == nil || a.intentRegistry == nil {
		return
	}
	if trigger.Intent() != gates.IntentAuto {
		log.Printf("[dag] preflight asked for compute, but the caller pinned intent %s — leaving it",
			trigger.Intent())
		return
	}
	tool, ok := a.registry.Get(computeToolName)
	if !ok {
		return // a deployment without compute cannot be contradicted about it
	}
	needed := a.intentRegistry.ResolveToolIntent(computeToolName, tool, nil)
	if int(pf.Intent) >= needed {
		return
	}
	log.Printf("[dag] preflight asked for compute at intent %s, which forbids it — raising to rank(%d)",
		pf.Intent, needed)
	pf.Intent = gates.Intent(needed)
}

/*
 * defaultPreflight returns a neutral preflight result used when the LLM
 * call fails or returns garbage.
 * desc: Safe defaults: no skills, agent mode, rank 0 intent, no
 *       category requirements. The planner proceeds as if no preflight
 *       hints were given.
 * return: neutral PreflightResult.
 */
/*
 * parsePreflight reads a preflight reply, keeping whatever fields are readable.
 * desc: Unmarshalling into the struct is all-or-nothing, so one bad field takes
 *       the whole reply — and with it the run's intent, its skills and its
 *       compute mode, which then fall back to observe-only and gate every
 *       compute step.
 *
 *       Observed: a model that answered mode and intent correctly on its first
 *       two lines, then degenerated inside "context" forty lines later. All of
 *       it was discarded, so a run that should have been allowed to write files
 *       was refused.
 *
 *       So the object is taken apart first and each field read on its own. A
 *       field that will not parse is dropped; the rest survive. Only a reply
 *       that is not an object at all, or that carries no decision, is a failure.
 * param: raw - the model's reply.
 * return: what could be read, or an error when nothing could.
 */
func parsePreflight(raw string) (*preflightRaw, error) {
	// Read the object one field at a time and stop where it breaks. Decoding the
	// whole thing — into the struct OR into a map — is all-or-nothing: both walk
	// to the end and both fail on the same bad byte, so neither keeps the fields
	// that were already read correctly.
	fields := map[string]json.RawMessage{}
	dec := json.NewDecoder(strings.NewReader(CleanLLMJSON(raw)))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("preflight reply is not an object")
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			break // the key itself is malformed; nothing further is readable
		}
		key, ok := t.(string)
		if !ok {
			break
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			break // this field is where it broke; keep what came before it
		}
		fields[key] = v
	}
	var out preflightRaw
	// Every field is optional here. validatePreflight already decides what an
	// absent one means, and that is the same question as a field that could not
	// be read.
	get := func(key string, into any) {
		v, ok := fields[key]
		if !ok || len(v) == 0 {
			return
		}
		_ = json.Unmarshal(v, into)
	}
	get("intent", &out.Intent)
	get("skills", &out.Skills)
	get("groups", &out.Groups)
	get("context", &out.Context)
	get("compute_mode", &out.ComputeMode)
	get("needs_synthesis", &out.NeedsSynthesis)
	get("task_record", &out.TaskRecord)

	// A reply that names no intent is not a preflight result, however well formed.
	if out.Intent == "" {
		return nil, fmt.Errorf("preflight reply carries no intent")
	}
	return &out, nil
}

func defaultPreflight() *PreflightResult {
	return &PreflightResult{
		Mode:   "agent",
		Intent: gates.Intent(0),
	}
}

/*
 * lastAssistantMessage returns the content of the most recent assistant
 * message in the history, or empty string if none exists. Used by the
 * preflight to surface the previous aggregator response as project context.
 * desc: Walks the history slice from the end and returns the first message
 *       with role "assistant". Returns empty if the history is empty or
 *       contains no assistant messages.
 * param: history - the full conversation history.
 * return: assistant message content, or empty string.
 */
func lastAssistantMessage(history []llm.Message) string {
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role == "assistant" && history[i].Content != "" {
			return history[i].Content
		}
	}
	return ""
}

/*
 * truncatedReply reports whether the provider stopped because it ran out of room.
 * desc: finish_reason "length" means the model was still writing. Whatever it was
 *       about to say is unknown, which is different from a model that declined to
 *       answer — and the two want opposite defaults.
 * param: resp - the provider's reply, possibly nil.
 * return: true when any choice was cut short.
 */
func truncatedReply(resp *llm.ChatResponse) bool {
	if resp == nil {
		return false
	}
	for _, c := range resp.Choices {
		if c.FinishReason == "length" {
			return true
		}
	}
	return false
}
