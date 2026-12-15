// Pre-call cost estimates, used to reserve budget before the upstream
// call. They are rough on purpose (about 4 characters per token) and
// aim high, because the real cost replaces them once the call finishes.
// To change how a request kind is sized, edit its Estimate* function.

package cost

// DefaultMaxTokensEstimate is the reply length assumed when a request sets
// no output limit. It is high on purpose: reasoning models often write
// more than 4096 tokens, and the old 4096 guess let one request run past
// the budget. A caller who sets max_tokens reserves only that much.
const DefaultMaxTokensEstimate = 16384

// AnthropicDefaultMaxTokens is the max_tokens FitGuard sends to Anthropic
// when the caller sets none (Anthropic requires one). It is therefore the
// exact worst case for Claude, so the estimate uses it instead.
const AnthropicDefaultMaxTokens = 1024

// imageTokenCeiling is a high flat token count per input image. Real
// image cost depends on pixel size (roughly 85 to 2000+ tokens), and
// decoding every image just to reserve budget isn't worth it.
const imageTokenCeiling = 1600

// EstimatePromptTokens sizes a chat prompt from its message text plus
// imageTokenCeiling per image_url part. Tools and other fields are not
// counted.
func EstimatePromptTokens(payload map[string]any) int {
	messages, _ := payload["messages"].([]any)
	total := 0
	for _, m := range messages {
		msgMap, ok := m.(map[string]any)
		if !ok {
			continue
		}
		switch content := msgMap["content"].(type) {
		case string:
			total += len(content) / 4
		case []any:
			for _, part := range content {
				partMap, ok := part.(map[string]any)
				if !ok {
					continue
				}
				if text, ok := partMap["text"].(string); ok {
					total += len(text) / 4
				}
				if partMap["type"] == "image_url" {
					total += imageTokenCeiling
				}
			}
		}
	}
	if total == 0 {
		total = 1
	}
	return total
}

// maxTokensCeiling caps a caller's max_tokens. A huge value such as 1e300
// would overflow when turned into an int and come out negative, which
// makes the reservation negative and frees budget instead of holding it.
const maxTokensCeiling = 1_000_000

// EstimateMaxTokens returns the request's max_completion_tokens or
// max_tokens (OpenAI's newer and older names), or DefaultMaxTokensEstimate
// when neither is set.
func EstimateMaxTokens(payload map[string]any) int {
	for _, field := range []string{"max_completion_tokens", "max_tokens"} {
		if v, ok := payload[field].(float64); ok && v > 0 {
			return int(min(v, maxTokensCeiling))
		}
	}
	return DefaultMaxTokensEstimate
}

// EstimateWorstCaseCost returns the most a chat request is likely to cost,
// for the budget reservation. "n" asks for several replies, each up to
// the output limit.
func EstimateWorstCaseCost(model string, payload map[string]any) float64 {
	choices := 1.0
	if n, ok := payload["n"].(float64); ok && n > 1 {
		choices = min(n, 128) // OpenAI's own cap on n
	}
	out := EstimateMaxTokens(payload)
	if payload["max_tokens"] == nil && payload["max_completion_tokens"] == nil {
		if provider, _ := ProviderFor(model); provider == "anthropic" {
			out = AnthropicDefaultMaxTokens
		}
	}
	return Calculate(model, EstimatePromptTokens(payload), int(float64(out)*choices))
}

// EstimateEmbeddingTokens sizes an embeddings "input", a string or an
// array of strings. Other shapes, such as token-id arrays, count as 1.
func EstimateEmbeddingTokens(payload map[string]any) int {
	total := 0
	switch input := payload["input"].(type) {
	case string:
		total = len(input) / 4
	case []any:
		for _, item := range input {
			if s, ok := item.(string); ok {
				total += len(s) / 4
			}
		}
	}
	if total == 0 {
		total = 1
	}
	return total
}

// EstimateEmbeddingCost returns the cost of an embeddings request. There
// is no output to guess, so only the token count is approximate.
func EstimateEmbeddingCost(model string, payload map[string]any) float64 {
	return Calculate(model, EstimateEmbeddingTokens(payload), 0)
}

// EstimateImageCost returns the cost of an image request: "n" images,
// default 1, at the model's PerImage rate.
func EstimateImageCost(model string, payload map[string]any) float64 {
	n := 1
	if v, ok := payload["n"].(float64); ok && v > 0 {
		n = int(v)
	}
	return CalculateImageCost(model, n)
}

// EstimateAudioSpeechCost returns the cost of a speech request. The input
// text is known up front, so this is exact.
func EstimateAudioSpeechCost(model string, payload map[string]any) float64 {
	text, _ := payload["input"].(string)
	return CalculateAudioSpeechCost(model, len(text))
}

// minAudioBytesPerSecond is a very low bitrate (8 kbps), so file size
// divided by it overestimates the duration. The real duration is unknown
// without decoding the audio.
const minAudioBytesPerSecond = 1000

// EstimateAudioTranscriptionCost returns a high estimate for a
// transcription from the upload's size, the only thing known before the
// call. The provider's reported duration sets the real cost afterwards.
func EstimateAudioTranscriptionCost(model string, fileSizeBytes int64) float64 {
	durationSeconds := float64(fileSizeBytes) / minAudioBytesPerSecond
	return CalculateAudioTranscriptionCost(model, durationSeconds)
}

// EstimateResponsesPromptTokens sizes a /v1/responses request from its
// "instructions" and "input". Input is a string or a list of items, each
// with string content or a list of parts (input_text, input_image).
func EstimateResponsesPromptTokens(payload map[string]any) int {
	total := 0
	if s, ok := payload["instructions"].(string); ok {
		total += len(s) / 4
	}
	switch input := payload["input"].(type) {
	case string:
		total += len(input) / 4
	case []any:
		for _, item := range input {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch content := m["content"].(type) {
			case string:
				total += len(content) / 4
			case []any:
				for _, part := range content {
					pm, ok := part.(map[string]any)
					if !ok {
						continue
					}
					if text, ok := pm["text"].(string); ok {
						total += len(text) / 4
					}
					if pm["type"] == "input_image" {
						total += imageTokenCeiling
					}
				}
			}
		}
	}
	if total == 0 {
		total = 1
	}
	return total
}

// EstimateResponsesCost is the reservation for a /v1/responses request:
// the sized prompt plus max_output_tokens, or DefaultMaxTokensEstimate.
func EstimateResponsesCost(model string, payload map[string]any) float64 {
	out := DefaultMaxTokensEstimate
	if v, ok := payload["max_output_tokens"].(float64); ok && v > 0 {
		out = int(v)
	}
	return Calculate(model, EstimateResponsesPromptTokens(payload), out)
}
