// The upstream side of the Responses API for OpenAI-compatible providers:
// the plain call, the stream relay, and reading usage out of a response
// object. To count a new server-side tool, add its item type to
// serverToolItems.

package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// ResponsesProvider is implemented by providers that serve the OpenAI
// Responses API natively. It is not part of Provider because most
// providers lack the API, and translating its server-side state and
// built-in tools would be guesswork.
type ResponsesProvider interface {
	Responses(ctx context.Context, model string, rawBody []byte) (respBody []byte, usage Usage, finishReason string, statusCode int, err error)
	OpenResponsesStream(ctx context.Context, model string, rawBody []byte) (ResponsesStream, int, error)
}

// ResponsesStream is an established streaming Responses connection.
type ResponsesStream interface {
	// Relay copies the event stream to w unchanged and returns the usage
	// from its final response.* event.
	Relay(w *bufio.Writer) (usage Usage, finishReason string, err error)
	Close() error
}

// supportsResponses is true for OpenAI and Groq. Together has no
// /responses endpoint.
func (p *OpenAICompatProvider) supportsResponses() bool {
	return p.Kind != "together"
}

// serverToolItems are the output item types that mean the provider ran a
// tool on its side, billed per use rather than per token.
var serverToolItems = map[string]bool{
	"web_search_call":       true,
	"file_search_call":      true,
	"code_interpreter_call": true,
	"image_generation_call": true,
	"mcp_call":              true,
}

// responsesObject is the part of a Responses API response that pricing
// needs.
type responsesObject struct {
	Status            string `json:"status"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Usage *struct {
		InputTokens        int `json:"input_tokens"`
		OutputTokens       int `json:"output_tokens"`
		InputTokensDetails struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"input_tokens_details"`
	} `json:"usage"`
	Output []struct {
		Type string `json:"type"`
	} `json:"output"`
}

// view returns the normalised usage and finish reason. A response cut off
// by max_output_tokens reports "length", like chat. output_tokens already
// includes reasoning tokens, which are billed as output.
func (r responsesObject) view() (Usage, string) {
	var u Usage
	if r.Usage != nil {
		u = Usage{
			PromptTokens:     r.Usage.InputTokens,
			CompletionTokens: r.Usage.OutputTokens,
			CachedTokens:     r.Usage.InputTokensDetails.CachedTokens,
		}
	}
	for _, o := range r.Output {
		if serverToolItems[o.Type] {
			u.ToolUses++
		}
	}
	finish := ""
	switch {
	case r.Status == "incomplete" && r.IncompleteDetails != nil && r.IncompleteDetails.Reason == "max_output_tokens":
		finish = "length"
	case r.Status != "":
		finish = r.Status
	}
	return u, finish
}

func (p *OpenAICompatProvider) responsesRequest(ctx context.Context, model string, rawBody []byte, stream bool) (*http.Request, error) {
	body, err := setModel(rawBody, model)
	if err != nil {
		return nil, fmt.Errorf("rewriting model in request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/responses", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.APIKey)
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	return req, nil
}

// Responses sends one non-streaming /responses request. A body that isn't
// a response object is passed back with zero usage.
func (p *OpenAICompatProvider) Responses(ctx context.Context, model string, rawBody []byte) ([]byte, Usage, string, int, error) {
	req, err := p.responsesRequest(ctx, model, rawBody, false)
	if err != nil {
		return nil, Usage{}, "", 0, err
	}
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
	var obj responsesObject
	if err := json.Unmarshal(respBody, &obj); err != nil {
		return respBody, Usage{}, "", resp.StatusCode, nil
	}
	u, finish := obj.view()
	return respBody, u, finish, resp.StatusCode, nil
}

type openAIResponsesStream struct{ resp *http.Response }

// OpenResponsesStream starts a streaming /responses request and returns
// once the status is known. On an error status the body is read and put in
// the error, for the server log.
func (p *OpenAICompatProvider) OpenResponsesStream(ctx context.Context, model string, rawBody []byte) (ResponsesStream, int, error) {
	req, err := p.responsesRequest(ctx, model, rawBody, true)
	if err != nil {
		return nil, 0, err
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		errBody, _ := readUpstreamBody(resp.Body)
		return nil, resp.StatusCode, &streamOpenError{resp.StatusCode, errBody}
	}
	return &openAIResponsesStream{resp: resp}, resp.StatusCode, nil
}

func (s *openAIResponsesStream) Close() error { return s.resp.Body.Close() }

// Relay forwards every line unchanged. It only parses the final events
// (response.completed, .incomplete, .failed), the one place usage appears.
// If the stream ends before one of them, usage is zero.
func (s *openAIResponsesStream) Relay(w *bufio.Writer) (Usage, string, error) {
	defer s.resp.Body.Close()
	var (
		usage  Usage
		finish string
	)
	r := bufio.NewReaderSize(s.resp.Body, 64*1024)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			if _, werr := w.Write(line); werr != nil {
				return usage, finish, werr
			}
			if len(bytes.TrimSpace(line)) == 0 {
				if ferr := w.Flush(); ferr != nil {
					return usage, finish, ferr
				}
			}
			if data, ok := bytes.CutPrefix(line, []byte("data:")); ok && bytes.Contains(data, []byte(`"response.`)) && bytes.Contains(data, []byte(`"usage"`)) {
				var ev struct {
					Type     string          `json:"type"`
					Response responsesObject `json:"response"`
				}
				if json.Unmarshal(bytes.TrimSpace(data), &ev) == nil {
					switch ev.Type {
					case "response.completed", "response.incomplete", "response.failed":
						usage, finish = ev.Response.view()
					}
				}
			}
		}
		if err != nil {
			_ = w.Flush()
			if err == io.EOF {
				return usage, finish, nil
			}
			return usage, finish, err
		}
	}
}
