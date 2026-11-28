package llm

import (
	"strings"
	"testing"
)

// A note put before the current message must not be gathered into the system
// block, ahead of the conversation: it changes each turn, and the prompt cache
// is read only up to the first thing that changed.
func TestLaterSystemMessageStaysInPlace(t *testing.T) {
	msgs := []Message{
		{Role: "system", Content: "persona"},
		{Role: "system", Content: "summary"},
		{Role: "user", Content: "q1"},
		{Role: "assistant", Content: "a1"},
		{Role: "system", Content: "recalled this turn"},
		{Role: "user", Content: "q2"},
	}

	a := buildAnthropicRequest("m", &ChatRequest{Messages: msgs})
	if a.System != "persona\n\nsummary" {
		t.Errorf("system block = %q, want only the leading system messages", a.System)
	}
	if n := len(a.Messages); n != 3 {
		t.Fatalf("anthropic messages = %d, want 3 (the note joined to the last user turn)", n)
	}
	last := anthropicBlocks(a.Messages[2].Content)
	if len(last) != 2 || !strings.HasPrefix(last[0].Text, systemNoteLabel) || last[1].Text != "q2" {
		t.Errorf("last user turn = %+v, want the note then q2", last)
	}

	c := buildConverseRequest(&ChatRequest{Messages: msgs})
	if len(c.System) != 2 || len(c.Messages) != 3 || len(c.Messages[2].Content) != 2 {
		t.Errorf("converse: system %d, messages %d", len(c.System), len(c.Messages))
	}

	o := laterSystemAsUser(msgs)
	if o[1].Role != "system" || o[4].Role != "user" || !strings.HasPrefix(o[4].Content, systemNoteLabel) {
		t.Errorf("openai shape: %+v", o)
	}
	if msgs[4].Role != "system" {
		t.Error("the caller's messages were changed in place")
	}
}
