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
