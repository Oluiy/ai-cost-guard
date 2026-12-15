// Picks which configured provider serves a model, from its name. To route a
// new model family, add its name prefix to RouteProvider.

package proxy

import "strings"

// RouteProvider maps a model name to the provider config key that serves
// it, by naming convention. A model the rules don't know can still be
// reached with a provider prefix, e.g. "groq/my-model".
func RouteProvider(model string) string {
	if idx := strings.Index(model, "/"); idx > 0 {
		prefix := model[:idx]
		switch prefix {
		case "openai", "anthropic", "gemini", "groq", "together":
			return prefix
		case "canopylabs": // GROQ-TTS-PREVIEW: Groq's Orpheus TTS model ids
			return "groq"
		}
		// Any other org prefix, e.g. "meta-llama/Llama-3-70b-chat-hf",
		// is a Together model id.
		return "together"
	}

	lower := strings.ToLower(model)
	switch {
	case strings.HasPrefix(lower, "gpt-"), strings.HasPrefix(lower, "o1"), strings.HasPrefix(lower, "o3"), strings.HasPrefix(lower, "text-"):
		return "openai"
	case strings.HasPrefix(lower, "claude"):
		return "anthropic"
	case strings.HasPrefix(lower, "gemini"):
		return "gemini"
	case strings.HasPrefix(lower, "llama"), strings.HasPrefix(lower, "mixtral"), strings.HasPrefix(lower, "gemma"), strings.HasPrefix(lower, "deepseek"):
		return "groq"
	// Image and audio models. Listed explicitly so the right provider is
	// chosen on purpose, not by the catch-all default.
	case strings.HasPrefix(lower, "dall-e"), strings.HasPrefix(lower, "gpt-image"), strings.HasPrefix(lower, "tts-"):
		return "openai"
	case strings.HasPrefix(lower, "whisper-1"):
		return "openai"
	case strings.HasPrefix(lower, "whisper-large-v3"):
		return "groq"
	case strings.HasPrefix(lower, "flux"), strings.HasPrefix(lower, "stable-diffusion"):
		return "together"
	default:
		return "openai"
	}
}
