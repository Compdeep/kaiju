package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/Compdeep/kaiju/agent/llm"
	"github.com/Compdeep/kaiju/agent/prompt"
	"github.com/Compdeep/kaiju/agent/toolapi"
)

// ChatTurn is the input to the chat lane. History is the conversation so far
// (from memory), INCLUDING the current user message as its last entry; Query is
// a fallback used only when there is no memory/session and History is empty.
type ChatTurn struct {
	Provider  string
	Model     string
	History   []llm.Message
	Query     string
	Images    []string // data URIs; attached only if Model is vision-capable
	TriggerID string
	MaxTurns  int
	// SessionID correlates a routed agent sub-run's step events back to this
	// conversation so the UI can show the agent working live. It is used for event
	// attribution only — the sub-run writes no memory to it.
	SessionID string
	// Base is the request's Trigger. When the turn goes to the agent, the sub-run
	// is a COPY of this — so it inherits everything the request specified (models,
	// intent, scope, session, history) with nothing to thread by hand.
	Base Trigger
	// Recalled is earlier messages of this conversation, from before the part
	// History carries, that the router said the answer needs. Empty on almost
	// every turn. Converse puts them in the request; nothing stores them, because
	// a stored copy would be summarised at the next compaction and recalled
	// again, and the conversation would fill with repetitions of itself.
	Recalled []toolapi.FoundMessage
	// RecallTerms is what those messages were found by looking for, so the model
	// is told what the search was and can judge a match that is not relevant.
	RecallTerms []string
	// Say is what the planner, which has the tools, wrote to tell the person
	// when it planned no steps: an answer, a question, or why it will not or
	// cannot do the work. This lane says it in its own voice and keeps its
	// meaning. Empty for an ordinary chat turn.
	Say string

	// Thinking is whether this turn is worth reasoning about before it is
	// answered: WantOn, WantOff, or WantAuto for no opinion, which leaves the
	// model's own default alone.
	//
	// A caller that has decided keeps its answer; Chat asks for one when it has
	// none. See PreflightResult.Thinking.
	Thinking llm.Want
}

// ChatResult is the outcome of a chat turn.
type ChatResult struct {
	Content   string
	ToolCalls int
	LLMCalls  int
	Tokens    int
	Nodes     int // >0 when the turn was handled by the agent (a sub-DAG)
}

// Chat is the chat FRONT DOOR — call this, not Converse, from every surface (API,
// CLI). It routes a turn to one of two lanes:
//
//   - The AGENT path (RunAgentTask) for any turn that needs a tool. The chat lane
//     has no planner/reflection/validator/aggregator, so running tools there yields
//     hallucinated answers and silently-mishandled tool failures (a fetch 401s and
//     the model invents a result). The agent path has that correctness machinery —
//     it retries, reflects, and won't synthesize an answer that ignores a failed
//     tool. A turn goes to the agent when it names ANY real tool, or when the
//     "agent" tool is offered and the tuned classifier judges the query needs
//     investigation.
//   - The tool-less CHAT lane (Converse) for everything else — plain conversation
//     and non-tool (roleplay) models. It never receives tools.
//
// The agent's steps stream as DAG events for live progress; its models, intent,
// scope, and history are inherited from the request's Base trigger.
func (a *Agent) Chat(ctx context.Context, t ChatTurn) (ChatResult, error) {
	// This lane answers and stays answering. It used to ask the router first and
	// leave for the planner mid-turn when the router said the message needed
	// tools, which meant asking for chat bought a conversation that might not
	// stay one — and a caller who wanted the guarantee had to send a second flag
	// that no interface offered.
	//
	// A turn that should be allowed to become an investigation says so with the
	// auto mode, which is the one that asks the router. Chat is now the answer to
	// "keep this a conversation", and the only answer needed.
	//
	// One question, asked with this lane's own prompt: what does answering need
	// from earlier in this conversation? Nothing is classified here — the mode
	// already said this turn is a conversation — and the reply carries no mode
	// to ask about, which is what stops the words spending the budget the
	// decision used to need.
	//
	// This is the only way to reach back on this lane: there are no tools here,
	// so "what did we say about X earlier" is answerable only by looking.
	lacking, want := a.recallTerms(ctx, t.TriggerID, t.Query, t.History)
	t.Recalled, t.RecallTerms = a.recall(ctx, t, lacking), lacking
	// Whether this turn needs reasoning, asked in the same call as the words to
	// look up. A turn an operator sent straight to chat never reaches the
	// router, and would otherwise be the one kind of turn nothing decided this
	// for. A caller that already decided keeps its answer.
	if t.Thinking == llm.WantAuto {
		t.Thinking = want
	}
	return a.Converse(ctx, t)
}

// Converse runs the CHAT lane: a planner-less, TOOL-LESS conversational turn —
// the unified path for plain conversation and non-tool (roleplay) models. Any
// turn that needs a tool is routed to the agent by Chat BEFORE it reaches here;
// the chat lane has no reflection/validator/aggregator, so it must not run tools
// (that produced confident, hallucinated answers when a tool failed).
//
//   - Persona = the agent's soul (operator SOUL override honoured) + prompt.Chat.
//   - Memory is supplied by the caller in History (verbatim; no planner truncation).
//   - Vision: images attach when Model is vision-capable, so an image message is
//     handled on this same lane (no separate vision path needed).
func (a *Agent) Converse(ctx context.Context, t ChatTurn) (ChatResult, error) {
	// The turn names its own provider and model, and this call writes an answer
	// for a person to read — so it is the answer lane, told what this turn
	// chose. Stamping the selection rather than resolving a client here is what
	// puts the call through the door, and with it the reply cap.
	//
	// The answer lane falls back to the heavy lane, which defaults to a.llm —
	// the same client clientFor returns for an empty provider — so a turn that
	// names nothing reaches what it always did.
	ctx = withLaneSelection(ctx, laneSelection{answerProvider: t.Provider, answerModel: t.Model})

	system := ComposeSystemPrompt(a.soulPrompt, prompt.Chat)
	// What the recent turns actually ran, beside the conversation rather than inside
	// it. This lane has no tools, so a turn in front of it that reports a build or a
	// file written was either an agent run or an invention, and role and content do
	// not say which. One turn read "the docs were rebuilt" in the message above it
	// and answered "Confirmed in source and generated outputs", which it could not
	// have checked.
	//
	// Beside, not inside: LoadChatHistory promises the turns verbatim because a
	// roleplay thread needs them exact, so nothing is prefixed onto a message the
	// way prefixAssistantHistory does for the executive.
	//
	// And just before the current message, not in the system prompt: the note
	// says "2 turns back", which is different on every turn, and a system prompt
	// that changes makes the provider read the whole conversation again instead
	// of from its prompt cache.
	var messages []llm.Message
	if len(t.History) > 0 {
		// History already ends with the current user message (stored, then loaded).
		messages = append([]llm.Message{{Role: "system", Content: system}}, t.History...)
		if note := historyProvenanceNote(t.History); note != "" {
			messages = withRecall(messages, note)
		}
	} else {
		messages = BuildMessagesWithHistory(system, t.Query, nil)
	}
	messages = withRecall(messages, sayBlock(t.Say))
	if len(t.Images) > 0 && IsVisionModel(t.Model) {
		llm.AttachImages(messages, t.Images)
	}

	// One completion, streamed token-by-token to the frontend as outcome events
	// (the same channel the agent lane streams on). With no tools in play, no
	// tool-call JSON can ever reach the stream.
	//
	// replyDecisionBudget, not replyBriefBudget. Brief bounds "one stage's
	// judgement, in a sentence or two" — an observer deciding whether a step is
	// worth acting on. This lane writes the answer a person reads, where the cap
	// IS the answer.
	res := ChatResult{LLMCalls: 1}
	resp, err := a.writeProse(ctx, proseTurn{
		Lane:        Answer,
		Messages:    messages,
		Reply:       replyDecisionBudget,
		Temperature: 0.7,
		Model:       t.Model,
		Think:       t.Thinking,
		Recalled:    recallBlock(t.Recalled, t.RecallTerms),
		SessionID:   t.SessionID,
	})
	if err != nil {
		return res, err
	}
	res.Tokens += resp.Usage.TotalTokens
	res.Content = proseOf(resp)
	return res, nil
}

// sayBlock is the planner's reply, given to this lane as what to say. Without
// it the lane answered from the message alone and, told it has no tools, gave
// "there is no editor" as the reason for work the planner had declined for
// another (chat 554d9311, 2026-12-20). "" when there is none.
func sayBlock(say string) string {
	say = strings.TrimSpace(say)
	if say == "" {
		return ""
	}
	return "The planning stage, which has the tools, planned no steps for this message and wrote what to tell the person:\n\n" +
		say + "\n\n" +
		"Say this to the person in your own voice, changing the wording only for readability. Keep its meaning: " +
		"keep every reason, limitation and refusal it gives, do not leave any out, give no other reason, " +
		"and do not say that tools are unavailable unless it says so."
}

// historyProvenanceNote lists what recent turns ran, newest last, read from their
// traces: their steps and outcomes, or "no tools ran" for a turn that planned
// none. "" when nothing is known for any of them.
//
// Only turns with provenance are listed. A turn with none is left out rather than
// called toolless: most stored history predates tracing, and a chat-lane reply never
// wrote a trace at all, so "ran nothing" would be a claim about the record rather
// than a reading of it.
func historyProvenanceNote(history []llm.Message) string {
	type entry struct {
		back  int
		tools string
	}
	var found []entry
	assistants := 0
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role != "assistant" {
			continue
		}
		assistants++
		if history[i].Provenance != "" {
			found = append(found, entry{assistants, history[i].Provenance})
		}
		if assistants >= provenanceNoteTurns {
			break
		}
	}
	if len(found) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("What the recent turns ran, from the record of those runs:\n")
	for i := len(found) - 1; i >= 0; i-- {
		where := fmt.Sprintf("%d turns back", found[i].back)
		if found[i].back == 1 {
			where = "the turn before this one"
		}
		fmt.Fprintf(&b, "- %s: %s\n", where, found[i].tools)
	}
	b.WriteString("A turn not listed is one nothing is recorded for. That is not evidence it ran nothing, " +
		"so do not describe it either way. These are other turns' actions, never this one's: you have no tools here.")
	return b.String()
}

// provenanceNoteTurns is how many recent assistant turns the note looks back over.
// Three covers the turn being replied to and the work behind it without listing a
// whole session.
const provenanceNoteTurns = 3
