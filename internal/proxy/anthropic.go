// Anthropic adapter: turns OpenAI chat/completions requests into Anthropic
// Messages API calls and turns the answers (plain and streamed) back into
// OpenAI shape. Request mapping lives in buildAnthropicRequest, response
// mapping in ChatCompletion and Relay, token counts in anthropicUsage.
// Anthropic has no embeddings, image or audio API, so those methods refuse.

package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Oluiy/ai-cost-guard/internal/cost"
)

// AnthropicProvider sends OpenAI-shaped chat requests to Anthropic's
// Messages API, including images, tool calls and streaming.
type AnthropicProvider struct {
	BaseURL string // e.g. "https://api.anthropic.com/v1"
	APIKey  string
	Client  *http.Client
}

// NewAnthropicProvider builds a provider for baseURL. Note the client
// timeout covers the whole response, including the body of a stream.
func NewAnthropicProvider(baseURL, apiKey string) *AnthropicProvider {
	return &AnthropicProvider{
		BaseURL: baseURL,
		APIKey:  apiKey,
		Client:  newUpstreamClient(),
	}
}

// --- Anthropic-side request shapes ---
// (The OpenAI-side shapes are shared with Gemini, in openai_passage.go.)

type anthropicRequest struct {
	Model       string             `json:"model"`
	System      string             `json:"system,omitempty"`
	Messages    []anthropicMessage `json:"messages"`
	MaxTokens   int                `json:"max_tokens"`
	Temperature *float64           `json:"temperature,omitempty"`
	Tools       []anthropicTool    `json:"tools,omitempty"`
	ToolChoice  any                `json:"tool_choice,omitempty"`
	Stream      bool               `json:"stream,omitempty"`
}

type anthropicMessage struct {
	Role    string                  `json:"role"`
	Content []anthropicContentBlock `json:"content"`
}

type anthropicContentBlock struct {
	Type      string                `json:"type"` // "text", "image", "tool_use", "tool_result"
	Text      string                `json:"text,omitempty"`
	Source    *anthropicImageSource `json:"source,omitempty"`
	ID        string                `json:"id,omitempty"`          // tool_use
	Name      string                `json:"name,omitempty"`        // tool_use
	Input     json.RawMessage       `json:"input,omitempty"`       // tool_use
	ToolUseID string                `json:"tool_use_id,omitempty"` // tool_result
	Content   string                `json:"content,omitempty"`     // tool_result
}

type anthropicImageSource struct {
	Type      string `json:"type"` // "base64" or "url"
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// defaultAnthropicMaxTokens is sent when the caller sets no max_tokens.
// Anthropic requires the field; OpenAI does not.
// It lives in cost so the budget estimate uses the same number.
const defaultAnthropicMaxTokens = cost.AnthropicDefaultMaxTokens

// buildAnthropicRequest converts an OpenAI chat request to Anthropic's
// shape. System messages move to the top-level `system` field, image_url
// parts become image blocks, tool calls and results become tool_use and
// tool_result blocks, and tool definitions use input_schema.
func buildAnthropicRequest(rawBody []byte, model string, stream bool) (anthropicRequest, error) {
	var oaiReq openAIChatRequest
	if err := json.Unmarshal(rawBody, &oaiReq); err != nil {
		return anthropicRequest{}, fmt.Errorf("parsing request: %w", err)
	}

	aReq := anthropicRequest{
		Model:       model,
		Temperature: oaiReq.Temperature,
		MaxTokens:   defaultAnthropicMaxTokens,
		Stream:      stream,
	}
	if limit := oaiReq.maxTokens(); limit != nil {
		aReq.MaxTokens = *limit
	}

	var systemParts []string
	for _, m := range oaiReq.Messages {
		switch m.Role {
		case "system", "developer": // "developer" is OpenAI's newer name for system
			text, _ := parseOpenAIContent(m.Content)
			if text != "" {
				systemParts = append(systemParts, text)
			}
			continue
		case "tool":
			text, _ := parseOpenAIContent(m.Content)
			aReq.Messages = append(aReq.Messages, anthropicMessage{
				Role: "user",
				Content: []anthropicContentBlock{{
					Type: "tool_result", ToolUseID: m.ToolCallID, Content: text,
				}},
			})
			continue
		}

		var blocks []anthropicContentBlock
		text, parts := parseOpenAIContent(m.Content)
		if text != "" {
			blocks = append(blocks, anthropicContentBlock{Type: "text", Text: text})
		}
		for _, part := range parts {
			switch part.Type {
			case "text":
				blocks = append(blocks, anthropicContentBlock{Type: "text", Text: part.Text})
			case "image_url":
				if part.ImageURL == nil {
					continue
				}
				blocks = append(blocks, anthropicContentBlock{Type: "image", Source: parseImageSource(part.ImageURL.URL)})
			}
		}
		for _, tc := range m.ToolCalls {
			args := json.RawMessage(tc.Function.Arguments)
			if !json.Valid(args) {
				args = json.RawMessage("{}")
			}
			blocks = append(blocks, anthropicContentBlock{
				Type: "tool_use", ID: tc.ID, Name: tc.Function.Name, Input: args,
			})
		}
		if len(blocks) == 0 {
			continue
		}
		aReq.Messages = append(aReq.Messages, anthropicMessage{Role: m.Role, Content: blocks})
	}
	aReq.System = strings.Join(systemParts, "\n\n")

	// tool_choice "none" means the model must not call a tool. The safe
	// translation is to send no tools at all: sending them with "auto"
	// would still let the model call one.
	if !toolChoiceIsNone(oaiReq.ToolChoice) {
		for _, t := range oaiReq.Tools {
			if t.Type != "function" {
				continue
			}
			aReq.Tools = append(aReq.Tools, anthropicTool{
				Name: t.Function.Name, Description: t.Function.Description, InputSchema: t.Function.Parameters,
			})
		}
		if oaiReq.ToolChoice != nil {
			aReq.ToolChoice = translateToolChoice(*oaiReq.ToolChoice)
		}
	}

	return aReq, nil
}

// toolChoiceIsNone reports whether an OpenAI tool_choice value is the
// literal string "none".
func toolChoiceIsNone(raw *json.RawMessage) bool {
	if raw == nil {
		return false
	}
	var s string
	return json.Unmarshal(*raw, &s) == nil && s == "none"
}

// parseImageSource turns an OpenAI image_url.url into an Anthropic image
// source. A "data:<mime>;base64,<data>" URI becomes a base64 source;
// anything else is sent as a URL source for Anthropic to fetch.
func parseImageSource(url string) *anthropicImageSource {
	if mediaType, data, ok := strings.Cut(strings.TrimPrefix(url, "data:"), ";base64,"); ok && strings.Contains(url, "data:") {
		return &anthropicImageSource{Type: "base64", MediaType: mediaType, Data: data}
	}
	return &anthropicImageSource{Type: "url", URL: url}
}

// translateToolChoice maps OpenAI's tool_choice values to Anthropic's.
// Callers must handle "none" first (see toolChoiceIsNone): it has no
// Anthropic value and would come out here as "auto".
func translateToolChoice(raw json.RawMessage) any {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch s {
		case "required":
			return map[string]string{"type": "any"}
		default:
			return map[string]string{"type": "auto"}
		}
	}
	var obj struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.Type == "function" {
		return map[string]string{"type": "tool", "name": obj.Function.Name}
	}
	return map[string]string{"type": "auto"}
}

// --- Anthropic-side response shapes ---

type anthropicResponse struct {
	Content    []anthropicResponseBlock `json:"content"`
	Role       string                   `json:"role"`
	Model      string                   `json:"model"`
	StopReason string                   `json:"stop_reason"`
	Usage      anthropicUsage           `json:"usage"`
}

// anthropicUsage is Anthropic's token count. Unlike OpenAI, input_tokens
// is only the UNCACHED part; cache reads and writes come in their own
// fields. Reading input_tokens alone makes cached work look free.
type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

// toUsage sums all three input fields into PromptTokens, FitGuard's
// convention. Cache writes are priced at the 5-minute rate; 1-hour writes
// cost more and are not told apart, so they are under-reported.
func (u anthropicUsage) toUsage() Usage {
	return Usage{
		PromptTokens:     u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens,
		CompletionTokens: u.OutputTokens,
		CachedTokens:     u.CacheReadInputTokens,
		CacheWriteTokens: u.CacheCreationInputTokens,
	}
}

type anthropicResponseBlock struct {
	Type  string          `json:"type"` // "text" or "tool_use"
	Text  string          `json:"text,omitempty"`
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
}

// Embeddings always errors: Anthropic has no embeddings API.
func (p *AnthropicProvider) Embeddings(ctx context.Context, model string, rawBody []byte) ([]byte, Usage, int, error) {
	return nil, Usage{}, 0, fmt.Errorf("anthropic has no embeddings API; route embeddings requests to an openai/groq/together model instead")
}

// ImageGeneration, AudioSpeech and AudioTranscription always error:
// Anthropic has no image or audio API. These are permanent, not TODOs.
func (p *AnthropicProvider) ImageGeneration(ctx context.Context, model string, rawBody []byte) ([]byte, int, int, error) {
	return nil, 0, 0, fmt.Errorf("anthropic has no image generation API; route image requests to an openai/gemini/together model instead")
}

func (p *AnthropicProvider) AudioSpeech(ctx context.Context, model string, rawBody []byte) ([]byte, int, int, error) {
	return nil, 0, 0, fmt.Errorf("anthropic has no text-to-speech API; route audio/speech requests to an openai/gemini/together model instead")
}

func (p *AnthropicProvider) AudioTranscription(ctx context.Context, model string, audio io.Reader, filename string, formFields map[string]string) ([]byte, float64, int, error) {
	return nil, 0, 0, fmt.Errorf("anthropic has no speech-to-text API; route audio/transcriptions requests to an openai/groq/together model instead")
}

func (p *AnthropicProvider) ChatCompletion(ctx context.Context, model string, rawBody []byte) ([]byte, Usage, string, int, error) {
	aReq, err := buildAnthropicRequest(rawBody, model, false)
	if err != nil {
		return nil, Usage{}, "", 0, err
	}

	body, err := json.Marshal(aReq)
	if err != nil {
		return nil, Usage{}, "", 0, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/messages", bytes.NewReader(body))
	if err != nil {
		return nil, Usage{}, "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", p.APIKey)
	req.Header.Set("anthropic-version", "2023-06-01")

	resp, err := p.Client.Do(req)
	if err != nil {
		return nil, Usage{}, "", 0, err
	}
	defer resp.Body.Close()

	respBody, err := readUpstreamBody(resp.Body)
	if err != nil {
		return nil, Usage{}, "", resp.StatusCode, err
	}

	if resp.StatusCode >= 400 {
		return respBody, Usage{}, "", resp.StatusCode, fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}

	var aResp anthropicResponse
	if err := json.Unmarshal(respBody, &aResp); err != nil {
		return nil, Usage{}, "", resp.StatusCode, fmt.Errorf("parsing anthropic response: %w", err)
	}

	text, toolCalls := splitResponseBlocks(aResp.Content)
	finishReason := mapAnthropicStopReason(aResp.StopReason)
	usage := aResp.Usage.toUsage()

	message := map[string]any{"role": "assistant", "content": text}
	if len(toolCalls) > 0 {
		message["tool_calls"] = toolCalls
		if text == "" {
			message["content"] = nil
		}
	}

	openaiShaped := map[string]any{
		"id":      "chatcmpl-" + randomSuffix(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{
			{"index": 0, "message": message, "finish_reason": finishReason},
		},
		"usage": map[string]any{
			"prompt_tokens":     usage.PromptTokens,
			"completion_tokens": usage.CompletionTokens,
			"total_tokens":      usage.PromptTokens + usage.CompletionTokens,
		},
	}
	outBody, err := json.Marshal(openaiShaped)
	if err != nil {
		return nil, Usage{}, "", resp.StatusCode, err
	}

	return outBody, usage, finishReason, resp.StatusCode, nil
}

// splitResponseBlocks separates an Anthropic response's content blocks
// into accumulated text and OpenAI-shaped tool_calls.
func splitResponseBlocks(blocks []anthropicResponseBlock) (text string, toolCalls []map[string]any) {
	var sb strings.Builder
	for _, b := range blocks {
		switch b.Type {
		case "text":
			sb.WriteString(b.Text)
		case "tool_use":
			input := b.Input
			if len(input) == 0 {
				input = json.RawMessage("{}")
			}
			toolCalls = append(toolCalls, map[string]any{
				"id":   b.ID,
				"type": "function",
				"function": map[string]any{
					"name":      b.Name,
					"arguments": string(input),
				},
			})
		}
	}
	return sb.String(), toolCalls
}

// mapAnthropicStopReason turns Anthropic's stop_reason into OpenAI's
// finish_reason. Unknown reasons pass through unchanged.
func mapAnthropicStopReason(reason string) string {
	switch reason {
	case "end_turn", "stop_sequence":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	default:
		return reason
	}
}

// --- Streaming ---

// anthropicStreamEvent holds the fields Relay reads from any Anthropic
// stream event. Fields an event type does not use stay zero.
type anthropicStreamEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message struct {
		Usage anthropicUsage `json:"usage"`
	} `json:"message"`
	ContentBlock struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"content_block"`
	Delta struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage anthropicUsage `json:"usage"`
}

// streamToolCallState collects one tool_use block's partial_json deltas.
// seq is the OpenAI tool_calls[].index (0, 1, 2...). It is not Anthropic's
// block index: with blocks [text, tool_use], the tool is block 1 but seq 0.
type streamToolCallState struct {
	id, name string
	seq      int
	args     strings.Builder
}

// anthropicStreamSession is an open, successful stream waiting for Relay.
type anthropicStreamSession struct {
	resp  *http.Response
	model string
}

func (p *AnthropicProvider) OpenStream(ctx context.Context, model string, rawBody []byte) (StreamSession, int, error) {
	aReq, err := buildAnthropicRequest(rawBody, model, true)
	if err != nil {
		return nil, 0, err
	}
	body, err := json.Marshal(aReq)
	if err != nil {
		return nil, 0, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/messages", bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", p.APIKey)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("Accept", "text/event-stream")

	resp, err := p.Client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		errBody, _ := readUpstreamBody(resp.Body)
		return nil, resp.StatusCode, &streamOpenError{resp.StatusCode, errBody}
	}
	return &anthropicStreamSession{resp: resp, model: model}, resp.StatusCode, nil
}

func (s *anthropicStreamSession) Close() error {
	return s.resp.Body.Close()
}

func (s *anthropicStreamSession) Relay(w *bufio.Writer) (string, []map[string]any, Usage, string, error) {
	defer s.resp.Body.Close()

	id := "chatcmpl-" + randomSuffix()
	created := time.Now().Unix()
	usage := Usage{}
	finishReason := ""
	var text strings.Builder
	var toolCallOrder []int
	toolBlocks := map[int]*streamToolCallState{}

	scanner := bufio.NewScanner(s.resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var lastEventType string
	for scanner.Scan() {
		line := scanner.Text()
		if eventType, ok := strings.CutPrefix(line, "event: "); ok {
			lastEventType = eventType
			continue
		}
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok || payload == "" {
			continue
		}

		var evt anthropicStreamEvent
		if err := json.Unmarshal([]byte(payload), &evt); err != nil {
			continue
		}

		switch lastEventType {
		case "message_start":
			// Input and cache counts arrive only here; message_delta
			// later carries just the output count.
			usage = evt.Message.Usage.toUsage()

		case "content_block_start":
			if evt.ContentBlock.Type == "tool_use" {
				st := &streamToolCallState{id: evt.ContentBlock.ID, name: evt.ContentBlock.Name, seq: len(toolCallOrder)}
				toolBlocks[evt.Index] = st
				toolCallOrder = append(toolCallOrder, evt.Index)
				// Opening delta for this tool call (id, type, name), as
				// OpenAI sends it.
				chunk := openAIChunk(id, s.model, created, map[string]any{"tool_calls": []map[string]any{{
					"index": st.seq, "id": st.id, "type": "function",
					"function": map[string]any{"name": st.name, "arguments": ""},
				}}}, nil)
				if err := writeSSEChunk(w, chunk); err != nil {
					return text.String(), finalizeAnthropicToolCalls(toolCallOrder, toolBlocks), usage, finishReason, err
				}
			}

		case "content_block_delta":
			switch evt.Delta.Type {
			case "text_delta":
				text.WriteString(evt.Delta.Text)
				chunk := openAIChunk(id, s.model, created, map[string]any{"content": evt.Delta.Text}, nil)
				if err := writeSSEChunk(w, chunk); err != nil {
					return text.String(), finalizeAnthropicToolCalls(toolCallOrder, toolBlocks), usage, finishReason, err
				}
			case "input_json_delta":
				if st, ok := toolBlocks[evt.Index]; ok {
					st.args.WriteString(evt.Delta.PartialJSON)
					// Forwarded as each fragment arrives. Clients join the
					// `arguments` fragments and parse the result, so a
					// fragment need not be valid JSON on its own.
					if evt.Delta.PartialJSON != "" {
						chunk := openAIChunk(id, s.model, created, map[string]any{"tool_calls": []map[string]any{{
							"index":    st.seq,
							"function": map[string]any{"arguments": evt.Delta.PartialJSON},
						}}}, nil)
						if err := writeSSEChunk(w, chunk); err != nil {
							return text.String(), finalizeAnthropicToolCalls(toolCallOrder, toolBlocks), usage, finishReason, err
						}
					}
				}
			}

		case "message_delta":
			usage.CompletionTokens = evt.Usage.OutputTokens
			if evt.Delta.StopReason != "" {
				finishReason = mapAnthropicStopReason(evt.Delta.StopReason)
			}

		case "error":
			// For example overloaded_error mid-answer. Returning an error
			// keeps the partial answer out of the cache and ends the
			// client's stream without [DONE], which SDKs treat as a failure.
			return text.String(), finalizeAnthropicToolCalls(toolCallOrder, toolBlocks), usage, finishReason,
				fmt.Errorf("anthropic stream error: %s", payload)
		}
	}
	if err := scanner.Err(); err != nil {
		return text.String(), finalizeAnthropicToolCalls(toolCallOrder, toolBlocks), usage, finishReason, err
	}

	if finishReason == "" {
		// The connection closed before Anthropic said why it stopped, so
		// the answer may be cut off.
		return text.String(), finalizeAnthropicToolCalls(toolCallOrder, toolBlocks), usage, finishReason,
			fmt.Errorf("anthropic stream ended before its final message")
	}
	if err := writeSSEChunk(w, openAIChunk(id, s.model, created, map[string]any{}, &finishReason)); err != nil {
		return text.String(), finalizeAnthropicToolCalls(toolCallOrder, toolBlocks), usage, finishReason, err
	}
	if err := writeSSEDone(w); err != nil {
		return text.String(), finalizeAnthropicToolCalls(toolCallOrder, toolBlocks), usage, finishReason, err
	}

	return text.String(), finalizeAnthropicToolCalls(toolCallOrder, toolBlocks), usage, finishReason, nil
}

// finalizeAnthropicToolCalls returns the streamed tool calls in the same
// shape the non-streaming path uses, so cached replies look the same
// either way.
func finalizeAnthropicToolCalls(order []int, blocks map[int]*streamToolCallState) []map[string]any {
	if len(order) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(order))
	for _, idx := range order {
		st := blocks[idx]
		args := st.args.String()
		if !json.Valid([]byte(args)) {
			args = "{}"
		}
		out = append(out, map[string]any{
			"id":   st.id,
			"type": "function",
			"function": map[string]any{
				"name":      st.name,
				"arguments": args,
			},
		})
	}
	return out
}
