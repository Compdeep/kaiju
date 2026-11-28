package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// --- Anthropic Messages API types ---

type anthropicRequest struct {
	Model       string             `json:"model"`
	MaxTokens   int                `json:"max_tokens"`
	System      string             `json:"system,omitempty"`
	Messages    []anthropicMessage `json:"messages"`
	Tools       []anthropicTool    `json:"tools,omitempty"`
	ToolChoice  any                `json:"tool_choice,omitempty"`
	Temperature float64            `json:"temperature"`
	// Thinking is Anthropic's name for what everyone else calls reasoning, and
	// the shape differs too: an object with a type rather than an enabled flag.
	// Translated from ChatRequest.Reasoning in buildAnthropicRequest, so a
	// caller sets one field and does not learn which wire carried it.
	Thinking *anthropicThinking `json:"thinking,omitempty"`
	// CacheControl is ChatRequest.CacheControl, passed on.
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

// anthropicThinking is {"type":"disabled"} or {"type":"enabled",
// "budget_tokens":N}. Anthropic will not take "enabled" without a budget, and
// requires that budget to be under max_tokens, so the on value is built per
// request rather than shared.
type anthropicThinking struct {
	Type         string `json:"type"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

var anthropicThinkingOff = &anthropicThinking{Type: "disabled"}

// anthropicThinkingBudget is Anthropic's floor for a thinking budget. A request
// asking for less is refused outright.
const anthropicThinkingBudget = 1024

/*
 * anthropicThinkingOn builds the enabled value for a reply of the given size.
 * desc: Half the reply budget, which leaves the other half for the answer, and
 *       never below Anthropic's floor. A max_tokens too small to hold both
 *       returns nil: no thinking rather than a request the provider rejects,
 *       because the caller asked for reasoning and being refused the whole
 *       completion is the worse of the two failures.
 * param: maxTokens - the reply cap this request will carry.
 * return: the thinking value, or nil when there is no room for one.
 */
/*
 * anthropicThinkingAt builds the enabled value for a budget somebody chose.
 * desc: Anthropic refuses a budget below its floor and refuses one that is not
 *       under max_tokens, so a number that cannot be honoured falls back to the
 *       proportional rule rather than to a rejected request.
 * param: budget - the thinking budget asked for.
 * param: maxTokens - the reply cap this request will carry.
 * return: the thinking value, or nil when there is no room for one.
 */
func anthropicThinkingAt(budget, maxTokens int) *anthropicThinking {
	if budget < anthropicThinkingBudget || budget >= maxTokens {
		return anthropicThinkingOn(maxTokens)
	}
	return &anthropicThinking{Type: "enabled", BudgetTokens: budget}
}

func anthropicThinkingOn(maxTokens int) *anthropicThinking {
	budget := maxTokens / 2
	if budget < anthropicThinkingBudget {
		if maxTokens <= anthropicThinkingBudget {
			return nil
		}
		budget = anthropicThinkingBudget
	}
	return &anthropicThinking{Type: "enabled", BudgetTokens: budget}
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"` // string or []anthropicBlock
}

type anthropicBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type anthropicResponse struct {
	ID         string           `json:"id"`
	Content    []anthropicBlock `json:"content"`
	StopReason string           `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
		// Counted beside input_tokens, not inside it.
		CacheReadInputTokens     int `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

// completeAnthropic converts OpenAI-format request to Anthropic Messages API,
// sends the request, and converts the response back to OpenAI format.
func (c *Client) completeAnthropic(ctx context.Context, req *ChatRequest) (*ChatResponse, error) {
	// The same per-model deadline the OpenAI path applies — see timeoutFor.
	ctx, cancel := context.WithTimeout(ctx, c.timeoutFor(req))
	defer cancel()

	aReq := buildAnthropicRequest(c.model, req)

	body, err := json.Marshal(aReq)
	if err != nil {
		return nil, fmt.Errorf("marshal anthropic request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(c.endpoint, "/")+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-api-key", c.apiKey)
	httpReq.Header.Set("anthropic-version", "2023-06-01")

	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(data), 300))
	}

	var aResp anthropicResponse
	if err := json.Unmarshal(data, &aResp); err != nil {
		return nil, fmt.Errorf("parse anthropic response: %w", err)
	}

	return convertAnthropicResponse(&aResp), nil
}

// buildAnthropicRequest converts an OpenAI ChatRequest to an Anthropic request.
func buildAnthropicRequest(model string, req *ChatRequest) *anthropicRequest {
	aReq := &anthropicRequest{
		Model:        model,
		MaxTokens:    req.MaxTokens,
		Temperature:  req.Temperature,
		CacheControl: req.CacheControl,
	}
	if aReq.MaxTokens == 0 {
		aReq.MaxTokens = 4096
	}
	if req.Model != "" {
		aReq.Model = req.Model
	}
	// Same instruction, different spelling. A caller sets Think and does not
	// learn which provider it reached.
	//
	// Only where the resolved call says whether to think. Anthropic's thinking
	// is opt-in, so sending an enabled block to carry a budget would switch on
	// reasoning that nobody asked for — the opposite of "say nothing".
	if req.Reasoning != nil && req.Reasoning.Enabled != nil {
		switch {
		case !*req.Reasoning.Enabled:
			aReq.Thinking = anthropicThinkingOff
		case req.Reasoning.MaxTokens > 0:
			aReq.Thinking = anthropicThinkingAt(req.Reasoning.MaxTokens, aReq.MaxTokens)
		default:
			aReq.Thinking = anthropicThinkingOn(aReq.MaxTokens)
		}
	}

	// The system prompt is the system messages at the start; a later one stays
	// in its place as a note (system.go says why).
	systemParts, rest := splitSystem(req.Messages)
	if len(systemParts) > 0 {
		aReq.System = strings.Join(systemParts, "\n\n")
	}

	// Two user turns in a row — a note before the current message — are sent
	// as one, which is how the API reads them anyway.
	for _, m := range rest {
		am := convertMessageToAnthropic(m)
		if n := len(aReq.Messages); n > 0 && am.Role == "user" && aReq.Messages[n-1].Role == "user" {
			aReq.Messages[n-1].Content = append(anthropicBlocks(aReq.Messages[n-1].Content), anthropicBlocks(am.Content)...)
			continue
		}
		aReq.Messages = append(aReq.Messages, am)
	}

	// Convert tools
	for _, t := range req.Tools {
		aReq.Tools = append(aReq.Tools, anthropicTool{
			Name:        t.Function.Name,
			Description: t.Function.Description,
			InputSchema: t.Function.Parameters,
		})
	}

	// Convert tool_choice from the OpenAI shape to Anthropic's:
	//   "required"                                  → {"type":"any"}
	//   {"type":"function","function":{"name":X}}   → {"type":"tool","name":X}
	if req.ToolChoice == "required" {
		aReq.ToolChoice = map[string]string{"type": "any"}
	} else if fn := forcedToolName(req.ToolChoice); fn != "" {
		aReq.ToolChoice = map[string]string{"type": "tool", "name": fn}
	} else if req.ToolChoice != nil {
		aReq.ToolChoice = req.ToolChoice
	}

	return aReq
}

// convertMessageToAnthropic converts a single OpenAI message to Anthropic format.
// anthropicBlocks is a message's content as blocks, text made one block.
func anthropicBlocks(content any) []anthropicBlock {
	switch c := content.(type) {
	case []anthropicBlock:
		return c
	case string:
		if c == "" {
			return nil
		}
		return []anthropicBlock{{Type: "text", Text: c}}
	}
	return nil
}

func convertMessageToAnthropic(m Message) anthropicMessage {
	switch {
	// Assistant message with tool calls → content blocks
	case m.Role == "assistant" && len(m.ToolCalls) > 0:
		var blocks []anthropicBlock
		if m.Content != "" {
			blocks = append(blocks, anthropicBlock{Type: "text", Text: m.Content})
		}
		for _, tc := range m.ToolCalls {
			blocks = append(blocks, anthropicBlock{
				Type:  "tool_use",
				ID:    tc.ID,
				Name:  tc.Function.Name,
				Input: json.RawMessage(tc.Function.Arguments),
			})
		}
		return anthropicMessage{Role: "assistant", Content: blocks}

	// Tool result → user message with tool_result block
	case m.Role == "tool":
		blocks := []anthropicBlock{{
			Type:      "tool_result",
			ToolUseID: m.ToolCallID,
			Content:   m.Content,
		}}
		return anthropicMessage{Role: "user", Content: blocks}

	// Plain text message
	default:
		return anthropicMessage{Role: m.Role, Content: m.Content}
	}
}

// convertAnthropicResponse converts an Anthropic response to OpenAI ChatResponse format.
func convertAnthropicResponse(aResp *anthropicResponse) *ChatResponse {
	msg := Message{Role: "assistant"}
	var textParts []string

	for _, block := range aResp.Content {
		switch block.Type {
		case "text":
			textParts = append(textParts, block.Text)
		case "tool_use":
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{
				ID:   block.ID,
				Type: "function",
				Function: FunctionCall{
					Name:      block.Name,
					Arguments: string(block.Input),
				},
			})
		}
	}
	msg.Content = strings.Join(textParts, "")

	finishReason := "stop"
	if aResp.StopReason == "tool_use" {
		finishReason = "tool_calls"
	}

	return &ChatResponse{
		ID: aResp.ID,
		Choices: []Choice{{
			Index:        0,
			Message:      msg,
			FinishReason: finishReason,
		}},
		Usage: anthropicUsage(aResp.Usage.InputTokens, aResp.Usage.OutputTokens,
			aResp.Usage.CacheReadInputTokens, aResp.Usage.CacheCreationInputTokens),
	}
}

// anthropicUsage is Anthropic's usage in the shape every other provider uses.
// Anthropic counts cache reads and writes beside input_tokens rather than
// inside it, so the prompt is the three together: without that, a cached call
// would look smaller than an uncached one, and the cached share would read as
// more than all of it.
func anthropicUsage(input, output, cacheRead, cacheWrite int) Usage {
	prompt := input + cacheRead + cacheWrite
	u := Usage{PromptTokens: prompt, CompletionTokens: output, TotalTokens: prompt + output}
	if cacheRead > 0 || cacheWrite > 0 {
		u.Prompt = &PromptDetails{CachedTokens: cacheRead, CacheWriteTokens: cacheWrite}
	}
	return u
}
