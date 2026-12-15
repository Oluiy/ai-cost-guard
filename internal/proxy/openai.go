// Adapter for OpenAI and the providers that speak its API (Groq, Together,
// custom endpoints). Requests pass through almost untouched: only the
// model is rewritten, and usage is read back for cost. Per-provider
// differences for images and audio are switched on Kind; look for
// p.Kind checks when one of those providers changes its API.

package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Oluiy/ai-cost-guard/internal/cost"
)

// OpenAICompatProvider talks to any provider that implements the OpenAI
// API shape (OpenAI itself, Groq, Together, etc).
type OpenAICompatProvider struct {
	BaseURL string // e.g. "https://api.openai.com/v1"
	APIKey  string
	Client  *http.Client
	// Kind is "openai" (or empty), "groq" or "together". Chat and
	// embeddings are the same on all three; images and audio are not, so
	// those methods check Kind.
	Kind string
}

// NewOpenAICompatProvider builds a provider for an OpenAI-compatible
// endpoint. kind is "openai", "groq", or "together". Note the client
// timeout covers the whole response, including the body of a stream.
func NewOpenAICompatProvider(baseURL, apiKey, kind string) *OpenAICompatProvider {
	return &OpenAICompatProvider{
		BaseURL: baseURL,
		APIKey:  apiKey,
		Client:  newUpstreamClient(),
		Kind:    kind,
	}
}

// openAIUsage is the usage block of a response or of the last stream
// chunk. prompt_tokens already INCLUDES cached tokens; cached_tokens says
// how many of them were cache hits.
type openAIUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u openAIUsage) toUsage() Usage {
	return Usage{PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens, CachedTokens: u.PromptTokensDetails.CachedTokens}
}

type openAIResponse struct {
	Choices []struct {
		FinishReason string `json:"finish_reason"`
		Message      struct {
			// Groq lists each built-in tool it ran (browser_search,
			// code_execution...) here. They are billed per use.
			ExecutedTools []json.RawMessage `json:"executed_tools"`
		} `json:"message"`
	} `json:"choices"`
	Usage openAIUsage `json:"usage"`
}

type openAIEmbeddingsResponse struct {
	Usage struct {
		PromptTokens int `json:"prompt_tokens"`
	} `json:"usage"`
}

// Embeddings forwards to /embeddings with the model rewritten.
func (p *OpenAICompatProvider) Embeddings(ctx context.Context, model string, rawBody []byte) ([]byte, Usage, int, error) {
	body, err := setModel(rawBody, model)
	if err != nil {
		return nil, Usage{}, 0, fmt.Errorf("rewriting model in request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, Usage{}, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.APIKey)

	resp, err := p.Client.Do(req)
	if err != nil {
		return nil, Usage{}, 0, err
	}
	defer resp.Body.Close()

	respBody, err := readUpstreamBody(resp.Body)
	if err != nil {
		return nil, Usage{}, resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		return respBody, Usage{}, resp.StatusCode, fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}

	var parsed openAIEmbeddingsResponse
	usage := Usage{}
	if err := json.Unmarshal(respBody, &parsed); err == nil {
		usage = Usage{PromptTokens: parsed.Usage.PromptTokens}
	}

	return respBody, usage, resp.StatusCode, nil
}

// ChatCompletion forwards to /chat/completions with the model rewritten
// and returns the upstream body unchanged.
func (p *OpenAICompatProvider) ChatCompletion(ctx context.Context, model string, rawBody []byte) ([]byte, Usage, string, int, error) {
	body, err := setModel(rawBody, model)
	if err != nil {
		return nil, Usage{}, "", 0, fmt.Errorf("rewriting model in request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, Usage{}, "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.APIKey)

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

	var parsed openAIResponse
	finishReason := ""
	usage := Usage{}
	if err := json.Unmarshal(respBody, &parsed); err == nil {
		usage = parsed.Usage.toUsage()
		if len(parsed.Choices) > 0 {
			finishReason = parsed.Choices[0].FinishReason
			usage.ToolUses = len(parsed.Choices[0].Message.ExecutedTools)
		}
	}

	return respBody, usage, finishReason, resp.StatusCode, nil
}

// ImageGeneration forwards to /images/generations for OpenAI and Together.
// Groq has no image API. Together's response fields have not been checked
// against a live key yet.
func (p *OpenAICompatProvider) ImageGeneration(ctx context.Context, model string, rawBody []byte) ([]byte, int, int, error) {
	if p.Kind == "groq" {
		return nil, 0, 0, fmt.Errorf("groq has no image generation API; route image requests to an openai/gemini/together model instead")
	}
	body, err := setModel(rawBody, model)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("rewriting model in request: %w", err)
	}
	if p.Kind == "together" {
		// Together spells some image options differently and rejects
		// OpenAI's spelling (for example "b64_json").
		body, err = translateTogetherImageRequest(body)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("translating request for together: %w", err)
		}
	}
	n := requestedImageCount(body)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/images/generations", bytes.NewReader(body))
	if err != nil {
		return nil, 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.APIKey)

	resp, err := p.Client.Do(req)
	if err != nil {
		return nil, 0, 0, err
	}
	defer resp.Body.Close()

	respBody, err := readUpstreamBody(resp.Body)
	if err != nil {
		return nil, 0, resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		return respBody, 0, resp.StatusCode, fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}
	return respBody, n, resp.StatusCode, nil
}

// translateTogetherImageRequest rewrites the two OpenAI image options
// Together spells differently. Everything else passes through.
//
//   - response_format: OpenAI's "b64_json" is Together's "base64".
//   - size: OpenAI's "1024x1024" becomes Together's width and height.
//     Together ignores `size` without an error, so an untranslated size
//     silently gives an image of the wrong dimensions.
func translateTogetherImageRequest(body []byte) ([]byte, error) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if payload["response_format"] == "b64_json" {
		payload["response_format"] = "base64"
	}
	if size, ok := payload["size"].(string); ok {
		w, h, err := parseImageSize(size)
		if err != nil {
			return nil, err
		}
		delete(payload, "size")
		payload["width"], payload["height"] = w, h
	}
	return json.Marshal(payload)
}

// parseImageSize splits OpenAI's "<width>x<height>" size string.
func parseImageSize(size string) (int, int, error) {
	wStr, hStr, ok := strings.Cut(size, "x")
	if !ok {
		return 0, 0, fmt.Errorf("size %q is not in <width>x<height> form", size)
	}
	w, err := strconv.Atoi(wStr)
	if err != nil {
		return 0, 0, fmt.Errorf("size %q has a non-numeric width", size)
	}
	h, err := strconv.Atoi(hStr)
	if err != nil {
		return 0, 0, fmt.Errorf("size %q has a non-numeric height", size)
	}
	return w, h, nil
}

// requestedImageCount is the request's "n", or 1. Cost is billed on it.
func requestedImageCount(body []byte) int {
	var payload map[string]any
	if json.Unmarshal(body, &payload) != nil {
		return 1
	}
	if v, ok := payload["n"].(float64); ok && v > 0 {
		return int(v)
	}
	return 1
}

// AudioSpeech forwards to /audio/speech and returns the audio plus the
// input length, which speech is billed on. Groq requests are checked
// first (see validateGroqSpeech).
func (p *OpenAICompatProvider) AudioSpeech(ctx context.Context, model string, rawBody []byte) ([]byte, int, int, error) {
	// GROQ-TTS-PREVIEW: Groq's Orpheus TTS (canopylabs/orpheus-*) is
	// allowed through, though Groq calls it preview, for evaluation only.
	// To turn it off, restore the block below.
	//
	// if p.Kind == "groq" {
	// 	return nil, 0, 0, fmt.Errorf("groq's text-to-speech models are preview/evaluation-only and not wired into this gateway; route audio/speech requests to an openai/gemini/together model instead")
	// }
	body, err := setModel(rawBody, model)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("rewriting model in request: %w", err)
	}
	if p.Kind == "groq" {
		if err := validateGroqSpeech(model, body); err != nil {
			return nil, 0, 0, err
		}
	}
	var payload map[string]any
	charCount := 0
	if json.Unmarshal(body, &payload) == nil {
		if s, ok := payload["input"].(string); ok {
			charCount = len(s)
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/audio/speech", bytes.NewReader(body))
	if err != nil {
		return nil, 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.APIKey)

	resp, err := p.Client.Do(req)
	if err != nil {
		return nil, 0, 0, err
	}
	defer resp.Body.Close()

	// On success this is audio, not JSON.
	respBody, err := readUpstreamBody(resp.Body)
	if err != nil {
		return nil, 0, resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		return respBody, 0, resp.StatusCode, fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}
	return respBody, charCount, resp.StatusCode, nil
}

// groqSpeechVoices are the voices each Groq Orpheus model accepts, from
// console.groq.com/docs/text-to-speech/orpheus. They are not OpenAI's
// (alloy, echo...), and `voice` is required.
var groqSpeechVoices = map[string][]string{
	"canopylabs/orpheus-v1-english":   {"autumn", "diana", "hannah", "austin", "daniel", "troy"},
	"canopylabs/orpheus-arabic-saudi": {"abdullah", "fahad", "sultan", "lulwa", "noura", "aisha"},
}

// groqSpeechMaxChars is Groq's per-request input limit for Orpheus.
const groqSpeechMaxChars = 200

// validateGroqSpeech catches the three common reasons Groq rejects an
// OpenAI-style speech request (an OpenAI voice name, a format other than
// wav, input over 200 characters) and returns a clear 400. Otherwise the
// caller only sees "HTTP 400" from Groq.
func validateGroqSpeech(model string, body []byte) error {
	var req struct {
		Input  string `json:"input"`
		Voice  string `json:"voice"`
		Format string `json:"response_format"`
	}
	if json.Unmarshal(body, &req) != nil {
		return nil // not our job to second-guess a body we can't read
	}
	if voices, known := groqSpeechVoices[model]; known {
		ok := false
		for _, v := range voices {
			ok = ok || v == req.Voice
		}
		if !ok {
			return &requestError{fmt.Sprintf("voice %q is not available on %s; Groq's voices for it are: %s (\"voice\" is required)",
				req.Voice, model, strings.Join(voices, ", "))}
		}
	}
	if req.Format != "" && req.Format != "wav" {
		return &requestError{fmt.Sprintf("Groq's speech models only produce wav; response_format %q is not supported (omit it or use \"wav\")", req.Format)}
	}
	if n := utf8.RuneCountInString(req.Input); n > groqSpeechMaxChars {
		return &requestError{fmt.Sprintf("input is %d characters; Groq's speech models accept at most %d per request", n, groqSpeechMaxChars)}
	}
	return nil
}

// AudioTranscription forwards a multipart upload to /audio/transcriptions.
// OpenAI, Groq and Together all accept the same form. The returned
// duration comes from the response's "duration" field, which only some
// response formats (verbose_json) include; otherwise it is 0.
func (p *OpenAICompatProvider) AudioTranscription(ctx context.Context, model string, audio io.Reader, filename string, formFields map[string]string) ([]byte, float64, int, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		return nil, 0, 0, err
	}
	if _, err := io.Copy(part, audio); err != nil {
		return nil, 0, 0, err
	}
	if err := mw.WriteField("model", togetherUpstreamModel(p.Kind, model)); err != nil {
		return nil, 0, 0, err
	}
	for k, v := range formFields {
		if k == "model" || k == "file" {
			continue // both were written above
		}
		if err := mw.WriteField(k, v); err != nil {
			return nil, 0, 0, err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, 0, 0, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/audio/transcriptions", &buf)
	if err != nil {
		return nil, 0, 0, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+p.APIKey)

	resp, err := p.Client.Do(req)
	if err != nil {
		return nil, 0, 0, err
	}
	defer resp.Body.Close()

	respBody, err := readUpstreamBody(resp.Body)
	if err != nil {
		return nil, 0, resp.StatusCode, err
	}
	if resp.StatusCode >= 400 {
		return respBody, 0, resp.StatusCode, fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}

	var parsed struct {
		Duration float64 `json:"duration"`
	}
	json.Unmarshal(respBody, &parsed) // best effort: a missing duration stays 0
	return respBody, parsed.Duration, resp.StatusCode, nil
}

// togetherUpstreamModel maps the alias "together/whisper-large-v3" to
// Together's real id, "openai/whisper-large-v3". The alias exists because
// the real id would route to the openai provider (see internal/cost).
// The handler strips the "together/" prefix first, so the bare name is
// matched too. Every other model name passes through unchanged.
func togetherUpstreamModel(kind, model string) string {
	if kind == "together" && (model == "together/whisper-large-v3" || model == "whisper-large-v3") {
		return "openai/whisper-large-v3"
	}
	return model
}

// setModel returns rawBody with its top-level "model" field replaced.
func setModel(rawBody []byte, model string) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(rawBody, &m); err != nil {
		return nil, err
	}
	m["model"] = model
	return json.Marshal(m)
}

// streamChunkView is the part of a stream chunk Relay reads for cost,
// finish_reason and tool calls. The chunk itself is relayed unchanged.
type streamChunkView struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage"`
}

// toolCallAccumulator rebuilds one tool call from streamed deltas. The id
// and name arrive once; arguments arrive in pieces that must be joined.
type toolCallAccumulator struct {
	id, name string
	args     strings.Builder
}

// prepareStreamBody rewrites the model, forces stream:true, and asks for
// a final usage chunk so cost uses real token counts, not a guess.
// A caller-set stream_options is left alone.
func prepareStreamBody(rawBody []byte, model string) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(rawBody, &m); err != nil {
		return nil, err
	}
	m["model"] = model
	m["stream"] = true
	if _, exists := m["stream_options"]; !exists {
		m["stream_options"] = map[string]any{"include_usage": true}
	}
	return json.Marshal(m)
}

// writeSSELine relays one SSE line as is, adding back the blank line that
// separates events (the scanner strips it).
func writeSSELine(w *bufio.Writer, line string) error {
	if _, err := w.Write([]byte(line)); err != nil {
		return err
	}
	if _, err := w.Write([]byte("\n\n")); err != nil {
		return err
	}
	return w.Flush()
}

// openAIStreamSession is an open, successful stream waiting for Relay.
type openAIStreamSession struct {
	resp        *http.Response
	requestBody []byte // for the prompt-token estimate fallback in Relay
}

// OpenStream starts a streaming chat request. An upstream error status is
// returned before anything reaches the client, so fallback still works.
func (p *OpenAICompatProvider) OpenStream(ctx context.Context, model string, rawBody []byte) (StreamSession, int, error) {
	body, err := prepareStreamBody(rawBody, model)
	if err != nil {
		return nil, 0, fmt.Errorf("rewriting model in request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.APIKey)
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
	return &openAIStreamSession{resp: resp, requestBody: body}, resp.StatusCode, nil
}

func (s *openAIStreamSession) Close() error {
	return s.resp.Body.Close()
}

// Relay copies the upstream stream to the client unchanged, reading each
// chunk on the way for text, tool calls, finish_reason and usage.
func (s *openAIStreamSession) Relay(w *bufio.Writer) (string, []map[string]any, Usage, string, error) {
	defer s.resp.Body.Close()

	var (
		usage          Usage
		finishReason   string
		text           strings.Builder
		haveExactUsage bool
		toolCallOrder  []int
		toolCalls      = map[int]*toolCallAccumulator{}
	)

	scanner := bufio.NewScanner(s.resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		if err := writeSSELine(w, line); err != nil {
			// Client disconnected. Return what we have so it is still logged.
			return text.String(), finalizeToolCalls(toolCallOrder, toolCalls), usage, finishReason, err
		}

		payload, isData := strings.CutPrefix(line, "data: ")
		if !isData || payload == "[DONE]" {
			continue
		}
		var chunk streamChunkView
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			continue
		}
		if chunk.Usage != nil {
			usage = chunk.Usage.toUsage()
			haveExactUsage = true
		}
		if len(chunk.Choices) > 0 {
			text.WriteString(chunk.Choices[0].Delta.Content)
			if chunk.Choices[0].FinishReason != nil {
				finishReason = *chunk.Choices[0].FinishReason
			}
			for _, tc := range chunk.Choices[0].Delta.ToolCalls {
				acc, seen := toolCalls[tc.Index]
				if !seen {
					acc = &toolCallAccumulator{}
					toolCalls[tc.Index] = acc
					toolCallOrder = append(toolCallOrder, tc.Index)
				}
				if tc.ID != "" {
					acc.id = tc.ID
				}
				if tc.Function.Name != "" {
					acc.name = tc.Function.Name
				}
				acc.args.WriteString(tc.Function.Arguments)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return text.String(), finalizeToolCalls(toolCallOrder, toolCalls), usage, finishReason, err
	}

	if !haveExactUsage {
		// No usage chunk came. Estimate (about 4 characters per token)
		// rather than log the request as free.
		var payload map[string]any
		if err := json.Unmarshal(s.requestBody, &payload); err == nil {
			usage.PromptTokens = cost.EstimatePromptTokens(payload)
		}
		usage.CompletionTokens = len(text.String()) / 4
	}

	return text.String(), finalizeToolCalls(toolCallOrder, toolCalls), usage, finishReason, nil
}

// finalizeToolCalls returns the collected tool calls in OpenAI's
// tool_calls shape. Arguments that are not valid JSON become "{}".
func finalizeToolCalls(order []int, calls map[int]*toolCallAccumulator) []map[string]any {
	if len(order) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(order))
	for _, idx := range order {
		acc := calls[idx]
		args := acc.args.String()
		if !json.Valid([]byte(args)) {
			args = "{}"
		}
		out = append(out, map[string]any{
			"id":   acc.id,
			"type": "function",
			"function": map[string]any{
				"name":      acc.name,
				"arguments": args,
			},
		})
	}
	return out
}
