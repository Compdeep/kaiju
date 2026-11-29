package agent

import (
	"context"
	"log"
	"strings"
	"time"

	"github.com/Compdeep/kaiju/agent/llm"
)

/*
 * writeDirectAnswerAsChat writes the reply to a turn the planner answered
 * without running anything, as the chat lane would have.
 * desc: Used when Config.DirectAnswerAsChat is on. The planner's own line is
 *       not passed on: it was written while planning, for the stage after it,
 *       and a request for a piece of writing came back as that one sentence
 *       reworded. The chat lane gets the conversation and the request, the
 *       turn's model, and the aggregator's thinking setting, and streams its
 *       reply to the session.
 * param: ctx - the answer's context (the caller's, not the work's wall clock)
 * param: trigger - the turn
 * param: graph - the run's graph, for the trace row
 * return: the reply, and false when it could not be written, in which case the
 *         caller re-voices the planner's line as before.
 */
func (a *Agent) writeDirectAnswerAsChat(ctx context.Context, trigger Trigger, graph *Graph) (string, bool) {
	query := chatQuery(trigger)
	if strings.TrimSpace(query) == "" {
		return "", false
	}
	started := time.Now()
	a.broadcastDAGEvent(graph, DAGEvent{Type: "node", NodeID: "aggregator", Node: &NodeInfo{
		ID: "aggregator", Type: "aggregator", State: "running", Tag: "write reply"}})

	res, err := a.Converse(ctx, ChatTurn{
		Provider:  trigger.Provider,
		Model:     trigger.Model,
		History:   withCurrentTurn(trigger.History, query),
		Query:     query,
		TriggerID: trigger.ID,
		SessionID: trigger.SessionID,
		Thinking:  wantOf(a.cfg.AggregatorReasoning),
		System:    a.directAnswerSystem(ctx, graph),
	})
	reply := strings.TrimSpace(res.Content)
	if err != nil || reply == "" {
		why := "empty reply"
		if err != nil {
			why = err.Error()
		}
		log.Printf("[dag] writing the direct answer as chat failed, re-voicing the planner's line instead: %s", why)
		a.broadcastDAGEvent(graph, DAGEvent{Type: "node", NodeID: "aggregator", Node: &NodeInfo{
			ID: "aggregator", Type: "aggregator", State: "failed", Tag: "write reply", Error: why}})
		return "", false
	}
	a.broadcastDAGEvent(graph, DAGEvent{Type: "node", NodeID: "aggregator", Node: &NodeInfo{
		ID: "aggregator", Type: "aggregator", State: "resolved", Tag: "write reply",
		Summary: "written as chat: the planner ran nothing", Ms: time.Since(started).Milliseconds()}})
	log.Printf("[dag] direct answer written as chat: %s", Text.TruncateLog(reply, 200))
	return res.Content, true
}

/*
 * directAnswerSystem is what the writer of a direct answer is told.
 * desc: The soul, the guidance the preflight chose, and the output format —
 *       not the CHAT section. That section is for a turn with no tools, and
 *       nearly all of it is about holding back: say what you lack, an
 *       incomplete answer is fine. This turn had every tool and the planner
 *       needed none, and a model that follows its prompt closely read those
 *       rules as "write the least" — a request for copy came back as one
 *       line. The soul carries the honesty rule on its own. The guidance is
 *       what says what kind of request this is (general_assistant: drafting,
 *       creative writing); the planner had it and the writer did not. Matches
 *       the direct reply in RunDAGSync's empty-plan path.
 * param: ctx - the answer's context
 * param: graph - the run's graph, whose context gate holds the guidance
 * return: the system prompt
 */
func (a *Agent) directAnswerSystem(ctx context.Context, graph *Graph) string {
	system := a.soulPrompt
	if graph != nil && graph.Context != nil {
		resp, err := graph.Context.Get(ctx, ContextRequest{
			ReturnSources: Sources(SkillGuidance(nil)),
			MaxBudget:     4000,
		})
		if err != nil {
			log.Printf("[dag] direct answer: skill guidance fetch failed: %v", err)
		} else if sg := resp.Sources[SourceSkillGuidance]; sg != "" {
			system += "\n\n## Active Skill Guidance\n\n" + sg
		}
	}
	return system + "\n\n## Output format\n" + a.FormatRule()
}

/*
 * withCurrentTurn is history ending with the person's current message.
 * desc: Converse takes the history as ending with it. A turn routed by the
 *       chat front door loaded its history after storing the message, so it is
 *       there; a turn planned from the start loaded it before, so it is not,
 *       and anything injected after the conversation (recalled memory) may
 *       come last. The message is appended unless it is already the last turn.
 * param: history - the turn's history
 * param: query - the current message
 * return: a new slice; history is not changed
 */
func withCurrentTurn(history []llm.Message, query string) []llm.Message {
	if n := len(history); n > 0 && history[n-1].Role == "user" && strings.TrimSpace(history[n-1].Content) == strings.TrimSpace(query) {
		return history
	}
	out := make([]llm.Message, 0, len(history)+1)
	out = append(out, history...)
	return append(out, llm.Message{Role: "user", Content: query})
}
