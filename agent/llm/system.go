package llm

// Where a system message goes, for a provider with one system block.
//
// Anthropic and Bedrock's Converse take the system prompt apart from the
// conversation, in a block read before every message. Every system message
// used to be gathered into it, wherever it stood — so a note put just before
// the current message (what was recalled for this turn, what the last turns
// ran) landed ahead of the whole conversation instead. Those notes differ from
// turn to turn, and a prompt cache is read only up to the first thing that
// differs, so every turn paid for the whole conversation again.
//
// The system messages at the start are the system prompt and stay in the
// block. One that comes after the conversation has begun stays where it was
// put, as a user turn marked as a note from the system.

// systemNoteLabel marks a system message carried as a user turn.
const systemNoteLabel = "[System note]\n"

/*
 * splitSystem separates the leading system messages from the rest.
 * desc: Leading system messages are returned as the system prompt's parts.
 *       A system message after the first other message is kept in its place,
 *       turned into a user message carrying systemNoteLabel.
 * param: msgs - the request's messages
 * return: the system prompt's parts, and the remaining messages in order
 */
func splitSystem(msgs []Message) ([]string, []Message) {
	var system []string
	rest := make([]Message, 0, len(msgs))
	started := false
	for _, m := range msgs {
		if m.Role != "system" {
			started = true
			rest = append(rest, m)
			continue
		}
		if !started {
			system = append(system, m.Content)
			continue
		}
		rest = append(rest, Message{Role: "user", Content: systemNoteLabel + m.Content})
	}
	return system, rest
}

// laterSystemAsUser is msgs with every system message after the start turned
// into a labelled user turn, for a model that caches its prompt and is reached
// in the OpenAI shape — OpenRouter, which gathers system messages for
// Anthropic models the same way.
func laterSystemAsUser(msgs []Message) []Message {
	var out []Message
	started := false
	for i, m := range msgs {
		if m.Role != "system" {
			started = true
			continue
		}
		if !started {
			continue
		}
		if out == nil {
			out = append(make([]Message, 0, len(msgs)), msgs...)
		}
		out[i] = Message{Role: "user", Content: systemNoteLabel + m.Content}
	}
	if out == nil {
		return msgs
	}
	return out
}
