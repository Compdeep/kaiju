package memory

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Compdeep/kaiju/agent/llm"
	"github.com/Compdeep/kaiju/internal/db"
)

func newTestManager(t *testing.T) (*Manager, *db.DB) {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	if err := d.CreateSession("s1", "web", "u1", "t"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	return New(d, nil, "u1"), d
}

// A long conversation must hand the planner its RECENT turns, not its opening.
func TestLoadHistoryKeepsTheTail(t *testing.T) {
	src := readSourceFile(t, "manager.go")
	fn := funcBody(t, src, "func (m *Manager) LoadHistory(")
	if strings.Contains(fn, "m.db.GetMessages(") {
		t.Error("LoadHistory windows to the OLDEST N again — a long chat loses the turn the user is replying to")
	}
}

// The conversation is sent whole and uncut, so each turn's request starts with
// the one before it and the provider's prompt cache is read. A window that slid
// or a message cut short changed that start on every turn.
func TestHistoryIsWholeAndUncut(t *testing.T) {
	m, d := newTestManager(t)
	long := strings.Repeat("a", 5000) + "MIDDLE" + strings.Repeat("z", 5000)
	for i := 0; i < 120; i++ {
		role, content := "user", "question"
		if i%2 == 1 {
			role, content = "assistant", long
		}
		if _, err := d.AddMessage("s1", role, content); err != nil {
			t.Fatalf("add: %v", err)
		}
	}
	planner, err := m.LoadHistory(context.Background(), "s1", 0)
	if err != nil {
		t.Fatal(err)
	}
	chat, err := m.LoadChatHistory(context.Background(), "s1", 0)
	if err != nil {
		t.Fatal(err)
	}
	for name, h := range map[string][]llm.Message{"planner": planner, "chat": chat} {
		if len(h) != 120 {
			t.Errorf("%s history has %d messages, want all 120", name, len(h))
			continue
		}
		if !strings.Contains(h[len(h)-1].Content, "MIDDLE") {
			t.Errorf("%s history cut a long message", name)
		}
	}
}

// Compaction waits until the live messages near the model's window. It used to
// count messages already summarised, so past 30 it ran on every turn.
func TestShouldCompactMeasuresLiveMessagesAgainstTheWindow(t *testing.T) {
	m, d := newTestManager(t)
	for i := 0; i < 200; i++ {
		d.AddMessage("s1", "user", "short")
	}
	if due, _ := m.ShouldCompact("s1", ""); due {
		t.Error("200 short messages compacted, far below the window")
	}
	big := strings.Repeat("x", defaultContextTok*bytesPerToken)
	d.AddMessage("s1", "assistant", big)
	if due, _ := m.ShouldCompact("s1", ""); !due {
		t.Error("a conversation past the window was not compacted")
	}
	// Once that message is stood for by a summary it no longer counts.
	sum, _ := d.PrependMessage("s1", "system", "[Conversation summary]: s", 1)
	if err := d.MarkCompacted("s1", 0, sum); err != nil {
		t.Fatalf("mark: %v", err)
	}
	if due, _ := m.ShouldCompact("s1", ""); due {
		t.Error("compacted messages still counted, so it would compact every turn")
	}
}

// Compaction must read every live message. GetMessages stops at 1000, and the
// newest past that cut were marked compacted without being in the summary.
func TestCompactReadsEveryLiveMessage(t *testing.T) {
	src := readSourceFile(t, "compact.go")
	fn := funcBody(t, src, "func (m *Manager) Compact(")
	if strings.Contains(fn, "m.db.GetMessages(") {
		t.Error("Compact loads messages through GetMessages, which stops at 1000")
	}
	_, d := newTestManager(t)
	for i := 0; i < 1100; i++ {
		d.AddMessage("s1", "user", "short")
	}
	all, err := d.GetRecentMessages("s1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1100 {
		t.Errorf("read %d live messages, want all 1100", len(all))
	}
}
