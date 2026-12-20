package api

import (
	"path/filepath"
	"testing"

	"github.com/Compdeep/kaiju/internal/db"
)

// The record round-trips through the session: what the person said since it
// was last folded in is handed over, what the tools did is added from the
// trace, and Through moves to this turn's message only when preflight folded
// the messages in, so nothing unread is skipped.
func TestTheTaskRecordIsKeptOnTheSession(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.CreateSession("s1", "web", "u1", ""); err != nil {
		t.Fatal(err)
	}
	a := &API{db: database}
	first, _ := database.AddMessage("s1", "user", "pick a random subject for each email")
	database.AddMessage("s1", "assistant", "I have no editor.")

	rec := a.loadTaskRecord("s1", 0)
	if rec == nil || len(rec.Since) != 1 || rec.Since[0] != "pick a random subject for each email" {
		t.Fatalf("first load: %+v", rec)
	}
	turn, _ := database.AddMessage("s1", "user", "make a change with your tools")

	// Nothing folded (preflight failed or the turn was chat), nothing ran:
	// nothing stored, so the messages are offered again next time.
	a.saveTaskRecord("s1", rec, nil, turn)
	if stored, _ := database.TaskRecord("s1"); stored != "" {
		t.Fatalf("stored with nothing folded or run: %s", stored)
	}

	rec.Objective, rec.Folded = "random subject per email", true
	trace := []byte(`[{"type":"executive","state":"resolved"},{"type":"tool","tool":"edit_file","state":"resolved","payload":{"code_path":"/w/ces_sender.py"}}]`)
	a.saveTaskRecord("s1", rec, trace, turn)

	again := a.loadTaskRecord("s1", 0)
	if again.Objective != "random subject per email" || again.Through != turn || len(again.Since) != 0 {
		t.Errorf("reloaded: %+v (first message id %d, turn %d)", again, first, turn)
	}
	if len(again.Done) != 1 || again.Done[0] != "edit_file ces_sender.py: done" {
		t.Errorf("done = %v, want what the trace shows the tools did", again.Done)
	}
}
