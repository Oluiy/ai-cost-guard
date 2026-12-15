// Package proxy implements FitGuard's OpenAI-compatible /v1 API: routing,
// provider translation, caching, budgets, fallback and cost logging.
//
// This file defines the Provider interface each upstream adapter
// implements, and Usage, the normalised token counts they all return.
package proxy

import (
	"bufio"
	"context"
	"io"

	"github.com/Oluiy/ai-cost-guard/internal/cost"
)

// Usage is normalized token usage for a single completion.
type Usage struct {
	// PromptTokens is the total input, cached and cache-write tokens
	// included. Anthropic reports those apart, so its adapter adds them.
	PromptTokens     int
	CompletionTokens int
	// CachedTokens and CacheWriteTokens are the parts of PromptTokens
	// billed at prompt-cache rates.
	CachedTokens     int
	CacheWriteTokens int
	// ToolUses counts server-side tool runs (web search, code execution).
	// They are billed per use and not priced yet, so when this is non-zero
	// the logged cost is a floor, not the full bill.
	ToolUses int
}

func (u Usage) tokenUsage() cost.TokenUsage {
	return cost.TokenUsage{Prompt: u.PromptTokens, Cached: u.CachedTokens, CacheWrite: u.CacheWriteTokens, Completion: u.CompletionTokens}
}

// Provider sends OpenAI-shaped requests to one upstream API and returns
// OpenAI-shaped responses. A provider without an endpoint returns an error
// for it, never a silent no-op. Every method returns an error for an
// upstream status of 400 or more.
type Provider interface {
	// ChatCompletion sends rawBody, an OpenAI chat/completions request,
	// with its model set to model. It returns the response body and the
	// normalised usage and finish_reason.
	ChatCompletion(ctx context.Context, model string, rawBody []byte) (respBody []byte, usage Usage, finishReason string, statusCode int, err error)

	// OpenStream starts a stream and returns once the status is known,
	// before anything reaches the client, so the caller can still fall
	// back to another provider.
	OpenStream(ctx context.Context, model string, rawBody []byte) (StreamSession, int, error)

	// Embeddings returns the response and its token usage.
	Embeddings(ctx context.Context, model string, rawBody []byte) (respBody []byte, usage Usage, statusCode int, err error)

	// ImageGeneration returns an OpenAI-shaped {"data":[...]} response and
	// n, the number of images, which is what the cost is based on.
	ImageGeneration(ctx context.Context, model string, rawBody []byte) (respBody []byte, n int, statusCode int, err error)

	// AudioSpeech returns the audio bytes and the input character count,
	// which is what the cost is based on.
	AudioSpeech(ctx context.Context, model string, rawBody []byte) (respBody []byte, charCount int, statusCode int, err error)

	// AudioTranscription uploads an audio file and returns the transcript
	// and the audio length in seconds for pricing (0 if not reported).
	AudioTranscription(ctx context.Context, model string, audio io.Reader, filename string, formFields map[string]string) (respBody []byte, durationSeconds float64, statusCode int, err error)
}

// StreamSession is an open, successful stream from a provider, ready to be
// relayed to the client.
type StreamSession interface {
	// Relay copies the stream to w as OpenAI chunks, translating if the
	// provider speaks another format. When it ends it returns the full
	// text, tool calls, usage and finish_reason. On error, the usage is
	// whatever had arrived so far, which can be zero.
	Relay(w *bufio.Writer) (text string, toolCalls []map[string]any, usage Usage, finishReason string, err error)
	// Close releases the connection. Safe to call with or without Relay.
	Close() error
}
