package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"strings"

	"github.com/Compdeep/kaiju/agent"
	"github.com/Compdeep/kaiju/internal/memory"
)

// loadTaskRecord reads the session's task record and the person's messages it
// has not yet folded in, for a turn the agent may plan. Called before this
// turn's own message is stored, so Since holds only earlier ones; on a
// regenerate the message is stored already and is left out by turnID. A record
// that will not read starts again from the conversation rather than failing
// the turn.
func (a *API) loadTaskRecord(sessionID string, turnID int64) *agent.TaskRecord {
	if a.db == nil || sessionID == "" {
		return nil
	}
	rec := &agent.TaskRecord{}
	stored, err := a.db.TaskRecord(sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		stored, err = "", nil // a session not yet stored has no record yet
	}
	if err != nil {
		log.Printf("[task] session %s: reading the task record: %v", sessionID, err)
		return nil
	}
	if strings.TrimSpace(stored) != "" {
		if err := json.Unmarshal([]byte(stored), rec); err != nil {
			log.Printf("[task] session %s: task record unreadable, starting again: %v", sessionID, err)
			rec = &agent.TaskRecord{}
		}
	}
	msgs, err := a.db.UserMessagesAfter(sessionID, rec.Through, 0)
	if err != nil {
		log.Printf("[task] session %s: reading messages since the record: %v", sessionID, err)
	}
	since := make([]string, 0, len(msgs))
	for _, m := range msgs {
		if turnID == 0 || m.ID < turnID {
			since = append(since, m.Content)
		}
	}
	rec.SetSince(since)
	return rec
}

// saveTaskRecord stores what the run made of the record: what its tools did,
// read from its trace, goes on the done list, and when preflight folded the
// person's messages in, Through moves to this turn's message (turnID). A
// message sent while the run was going is above it and is folded in next time.
// A run that folded nothing and ran nothing stores nothing.
func (a *API) saveTaskRecord(sessionID string, rec *agent.TaskRecord, trace []byte, turnID int64) {
	if rec == nil || a.db == nil {
		return
	}
	ran := memory.Provenance(string(trace))
	if ran == "no tools ran" {
		ran = ""
	}
	if !rec.Folded && ran == "" {
		return
	}
	rec.AddDone(ran)
	if rec.Folded && turnID > rec.Through {
		rec.Through = turnID
	}
	body, err := json.Marshal(rec)
	if err == nil {
		err = a.db.SetTaskRecord(sessionID, string(body))
	}
	if err != nil {
		log.Printf("[task] session %s: storing the task record: %v", sessionID, err)
	}
}
