// OpenAI chat request shapes, shared by the Anthropic and Gemini adapters
// that translate them. Only the fields those adapters map are listed; add
// a field here first when a new request option needs translating.

package proxy

import (
	"encoding/json"
)

// openAIChatRequest is the part of an OpenAI chat request the translating
// adapters read. Fields not listed here are dropped by them.
type openAIChatRequest struct {
	Model       string          `json:"model"`
	Messages    []openAIMessage `json:"messages"`
	Temperature *float64        `json:"temperature,omitempty"`
	MaxTokens   *int            `json:"max_tokens,omitempty"`
	// MaxCompletionTokens is OpenAI's newer name for max_tokens. Current
	// OpenAI SDKs send it instead, so ignoring it cut Claude replies at
	// the 1024-token default.
	MaxCompletionTokens *int             `json:"max_completion_tokens,omitempty"`
	Tools               []openAITool     `json:"tools,omitempty"`
	ToolChoice          *json.RawMessage `json:"tool_choice,omitempty"`
}

// maxTokens is the caller's output limit under either name, or nil.
func (r openAIChatRequest) maxTokens() *int {
	if r.MaxCompletionTokens != nil {
		return r.MaxCompletionTokens
	}
	return r.MaxTokens
}

// openAIMessage keeps Content raw because OpenAI allows either a string
// or an array of parts. See parseOpenAIContent.
type openAIMessage struct {
	Role       string           `json:"role"`
	Content    *json.RawMessage `json:"content,omitempty"`
	ToolCalls  []openAIToolCall `json:"tool_calls,omitempty"`
	ToolCallID string           `json:"tool_call_id,omitempty"`
}

type openAIContentPart struct {
	Type     string `json:"type"` // "text" or "image_url"
	Text     string `json:"text,omitempty"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url,omitempty"`
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAITool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters,omitempty"`
	} `json:"function"`
}

// parseOpenAIContent returns a message's content as plain text if it is a
// JSON string, or as parts if it is an array. At most one is set.
func parseOpenAIContent(raw *json.RawMessage) (text string, parts []openAIContentPart) {
	if raw == nil {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(*raw, &s); err == nil {
		return s, nil
	}
	var arr []openAIContentPart
	if err := json.Unmarshal(*raw, &arr); err == nil {
		return "", arr
	}
	return "", nil
}
