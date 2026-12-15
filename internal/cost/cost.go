// Package cost holds the model price table and turns usage into dollars.
// To add or correct a model, edit Table below; prices are USD per 1,000
// tokens (divide a provider's per-1M price by 1000). Operators can also
// override prices in config (ApplyOverrides). Pre-call estimates for
// budget reservations live in estimate.go.
package cost

import (
	"sort"
	"strings"
)

// Price is a model's rates and the provider that serves it. Provider lets
// fallback validation reject a model whose provider isn't configured.
type Price struct {
	InputPer1K  float64
	OutputPer1K float64
	Provider    string
	// Embedding marks models that only work on /v1/embeddings, so they
	// stay out of chat fallback lists.
	Embedding bool

	// CachedInputPer1K is the rate for input read from the provider's
	// prompt cache. CacheWritePer1K is the rate for input written to it,
	// which only Anthropic bills separately. Zero means "not verified":
	// those tokens are billed at InputPer1K, which can over-report but
	// never hide spend.
	CachedInputPer1K float64
	CacheWritePer1K  float64

	// PerImage is USD per generated image. gpt-image-1 is really billed in
	// image tokens; its PerImage is an approximation at default quality
	// and size.
	PerImage float64
	// PerMinuteAudio is USD per minute of audio, for transcription models.
	PerMinuteAudio float64
	// Per1KCharsAudio is USD per 1,000 input characters, for text-to-speech
	// models.
	Per1KCharsAudio float64
}

// isChatModel reports whether p is a chat model, so image, audio and
// embedding models stay out of the fallback picker.
func isChatModel(p Price) bool {
	return !p.Embedding && p.PerImage == 0 && p.PerMinuteAudio == 0 && p.Per1KCharsAudio == 0
}

// Table maps model name to price. Token prices are USD per 1,000 tokens.
// Source: each provider's pricing page, checked 2026-08-28
// (platform.claude.com/docs/en/about-claude/pricing,
// developers.openai.com/api/docs/pricing, ai.google.dev/gemini-api/docs/pricing,
// console.groq.com/docs/models, docs.together.ai/docs/serverless-models).
// Lookup also matches by prefix, so a new variant of a listed model (for
// example a "-pro" version) gets the base model's price unless it has its
// own entry here.
var Table = map[string]Price{
	// OpenAI
	"gpt-5":         {InputPer1K: 0.00125, OutputPer1K: 0.010, CachedInputPer1K: 0.000125, Provider: "openai"},
	"gpt-5-mini":    {InputPer1K: 0.00025, OutputPer1K: 0.002, CachedInputPer1K: 0.000025, Provider: "openai"},
	"gpt-5-nano":    {InputPer1K: 0.00005, OutputPer1K: 0.0004, CachedInputPer1K: 0.000005, Provider: "openai"},
	"gpt-4o":        {InputPer1K: 0.0025, OutputPer1K: 0.010, CachedInputPer1K: 0.00125, Provider: "openai"},
	"gpt-4o-mini":   {InputPer1K: 0.00015, OutputPer1K: 0.0006, CachedInputPer1K: 0.000075, Provider: "openai"},
	"gpt-4.1":       {InputPer1K: 0.002, OutputPer1K: 0.008, CachedInputPer1K: 0.0005, Provider: "openai"},
	"gpt-4.1-mini":  {InputPer1K: 0.0004, OutputPer1K: 0.0016, CachedInputPer1K: 0.0001, Provider: "openai"},
	"gpt-4.1-nano":  {InputPer1K: 0.0001, OutputPer1K: 0.0004, CachedInputPer1K: 0.000025, Provider: "openai"},
	"gpt-4-turbo":   {InputPer1K: 0.010, OutputPer1K: 0.030, Provider: "openai"},
	"gpt-4":         {InputPer1K: 0.030, OutputPer1K: 0.060, Provider: "openai"},
	"gpt-3.5-turbo": {InputPer1K: 0.0005, OutputPer1K: 0.0015, Provider: "openai"},
	"o1":            {InputPer1K: 0.015, OutputPer1K: 0.060, Provider: "openai"},
	"o1-mini":       {InputPer1K: 0.0011, OutputPer1K: 0.0044, Provider: "openai"},
	"o3":            {InputPer1K: 0.002, OutputPer1K: 0.008, CachedInputPer1K: 0.0005, Provider: "openai"},
	"o3-mini":       {InputPer1K: 0.0011, OutputPer1K: 0.0044, Provider: "openai"},
	"o4-mini":       {InputPer1K: 0.0011, OutputPer1K: 0.0044, CachedInputPer1K: 0.000275, Provider: "openai"},

	// Anthropic. Claude 3.x models are retired on the direct API, so they
	// are not listed: requests for them fail upstream.
	"claude-sonnet-5": {InputPer1K: 0.002, OutputPer1K: 0.010, CachedInputPer1K: 0.0002, CacheWritePer1K: 0.0025, Provider: "anthropic"},
	"claude-opus-5":   {InputPer1K: 0.005, OutputPer1K: 0.025, CachedInputPer1K: 0.0005, CacheWritePer1K: 0.00625, Provider: "anthropic"},
	"claude-fable-5":  {InputPer1K: 0.010, OutputPer1K: 0.050, CachedInputPer1K: 0.001, CacheWritePer1K: 0.0125, Provider: "anthropic"},
	// These need their own entries: without them they prefix-match an
	// older sibling whose cache-read rate is 2 to 4 times higher.
	"claude-opus-5-5":   {InputPer1K: 0.004, OutputPer1K: 0.020, CachedInputPer1K: 0.0002, CacheWritePer1K: 0.005, Provider: "anthropic"},
	"claude-sonnet-5-5": {InputPer1K: 0.002, OutputPer1K: 0.010, CachedInputPer1K: 0.0001, CacheWritePer1K: 0.0025, Provider: "anthropic"},
	"claude-fable-5-1":  {InputPer1K: 0.010, OutputPer1K: 0.050, CachedInputPer1K: 0.00025, CacheWritePer1K: 0.0125, Provider: "anthropic"},
	"claude-haiku-4-5":  {InputPer1K: 0.001, OutputPer1K: 0.005, CachedInputPer1K: 0.0001, CacheWritePer1K: 0.00125, Provider: "anthropic"},
	"claude-sonnet-4-5": {InputPer1K: 0.003, OutputPer1K: 0.015, CachedInputPer1K: 0.0003, CacheWritePer1K: 0.00375, Provider: "anthropic"},
	"claude-opus-4-5":   {InputPer1K: 0.005, OutputPer1K: 0.025, CachedInputPer1K: 0.0005, CacheWritePer1K: 0.00625, Provider: "anthropic"},

	// Google Gemini
	"gemini-3.5-flash":      {InputPer1K: 0.0015, OutputPer1K: 0.009, Provider: "gemini"},
	"gemini-3.5-flash-lite": {InputPer1K: 0.0003, OutputPer1K: 0.0025, Provider: "gemini"},
	"gemini-2.5-pro":        {InputPer1K: 0.00125, OutputPer1K: 0.010, CachedInputPer1K: 0.000125, Provider: "gemini"},
	"gemini-2.5-flash":      {InputPer1K: 0.0003, OutputPer1K: 0.0025, CachedInputPer1K: 0.00003, Provider: "gemini"},
	"gemini-2.5-flash-lite": {InputPer1K: 0.0001, OutputPer1K: 0.0004, CachedInputPer1K: 0.00001, Provider: "gemini"},
	"gemini-embedding-001":  {InputPer1K: 0.00015, Provider: "gemini", Embedding: true},

	// Groq. Groq's gpt-oss models are named "openai/gpt-oss-...", and an
	// "openai/" prefix routes to OpenAI (see proxy/route.go), which doesn't
	// serve them. So they are left out.
	"llama-3.1-8b-instant":    {InputPer1K: 0.00005, OutputPer1K: 0.00008, Provider: "groq"},
	"llama-3.3-70b-versatile": {InputPer1K: 0.00059, OutputPer1K: 0.00079, Provider: "groq"},

	// Together AI
	"meta-llama/Llama-3.3-70B-Instruct-Turbo": {InputPer1K: 0.00104, OutputPer1K: 0.00104, Provider: "together"},

	// OpenAI embeddings: input only.
	"text-embedding-3-small": {InputPer1K: 0.00002, Provider: "openai", Embedding: true},
	"text-embedding-3-large": {InputPer1K: 0.00013, Provider: "openai", Embedding: true},
	"text-embedding-ada-002": {InputPer1K: 0.0001, Provider: "openai", Embedding: true},

	// Images, speech and transcription, checked 2026-09-03 unless noted.
	// A few of these are flat approximations of a price the provider
	// bills on another unit. A per-unit model missing here is refused by
	// the proxy; add it with `pricing:` (per_image, per_minute_audio,
	// per_1k_chars_audio).
	"gpt-image-1": {PerImage: 0.04, Provider: "openai"}, // token-billed upstream; this is a default-quality/size approximation
	"tts-1":       {Per1KCharsAudio: 0.015, Provider: "openai"},
	"tts-1-hd":    {Per1KCharsAudio: 0.030, Provider: "openai"},
	"whisper-1":   {PerMinuteAudio: 0.006, Provider: "openai"},

	// Gemini (checked 2026-09). The image price is exact for 1K
	// resolution. TTS is really token-billed ($1 per 1M text tokens in,
	// $20 per 1M audio tokens out), so the per-character price is an
	// approximation.
	"gemini-3.1-flash-image":       {PerImage: 0.067, Provider: "gemini"},
	"gemini-3.1-flash-tts-preview": {Per1KCharsAudio: 0.015, Provider: "gemini"},

	// Groq: transcription, and Orpheus TTS (preview). No image models.
	"whisper-large-v3":       {PerMinuteAudio: 0.00185, Provider: "groq"},
	"whisper-large-v3-turbo": {PerMinuteAudio: 0.000667, Provider: "groq"},
	// GROQ-TTS-PREVIEW: $22 per 1M characters for the English model
	// (checked 2026-09). The Arabic price is assumed equal, not confirmed.
	"canopylabs/orpheus-v1-english":   {Per1KCharsAudio: 0.022, Provider: "groq"},
	"canopylabs/orpheus-arabic-saudi": {Per1KCharsAudio: 0.022, Provider: "groq"},

	// Together AI (checked 2026-09).
	"black-forest-labs/FLUX.1.1-pro":   {PerImage: 0.04, Provider: "together"},
	"black-forest-labs/FLUX.1-schnell": {PerImage: 0.0027, Provider: "together"},
	// Together calls this "openai/whisper-large-v3", but that prefix would
	// route to OpenAI. FitGuard uses this name, and togetherUpstreamModel
	// (proxy/openai.go) swaps in Together's id on the way out.
	"together/whisper-large-v3": {PerMinuteAudio: 0.0015, Provider: "together"},

	// Checked 2026-12-14 against developers.openai.com/api/docs/pricing and
	// platform.claude.com/docs/en/about-claude/pricing. Without these the
	// names fell through to a cheaper model's price, or to $0 for the image
	// and audio ones.
	"gpt-4o-transcribe":      {PerMinuteAudio: 0.006, Provider: "openai"},
	"gpt-4o-mini-transcribe": {PerMinuteAudio: 0.003, Provider: "openai"},
	// Billed $0.60 per 1M text tokens in and $12 per 1M audio tokens out;
	// about $0.015 a minute of speech, roughly 1K characters.
	"gpt-4o-mini-tts": {Per1KCharsAudio: 0.015, Provider: "openai"},
	"gpt-5.2-pro":     {InputPer1K: 0.021, OutputPer1K: 0.168, Provider: "openai"},
	"gpt-5.4-pro":     {InputPer1K: 0.030, OutputPer1K: 0.180, Provider: "openai"},
	"gpt-5.5-pro":     {InputPer1K: 0.030, OutputPer1K: 0.180, Provider: "openai"},
	// No longer on OpenAI's pricing page; these are their last list
	// prices, kept so a caller still using them is not under-charged.
	"dall-e-3":        {PerImage: 0.04, Provider: "openai"}, // standard 1024x1024; HD and larger sizes cost more
	"dall-e-2":        {PerImage: 0.02, Provider: "openai"},
	"o1-pro":          {InputPer1K: 0.150, OutputPer1K: 0.600, Provider: "openai"},
	"o3-pro":          {InputPer1K: 0.020, OutputPer1K: 0.080, Provider: "openai"},
	"gpt-5-pro":       {InputPer1K: 0.015, OutputPer1K: 0.120, Provider: "openai"},
	"gpt-4.5-preview": {InputPer1K: 0.075, OutputPer1K: 0.150, Provider: "openai"},
	// Retired by Anthropic except on some cloud platforms.
	"claude-opus-4":   {InputPer1K: 0.015, OutputPer1K: 0.075, CachedInputPer1K: 0.0015, CacheWritePer1K: 0.01875, Provider: "anthropic"},
	"claude-opus-4-1": {InputPer1K: 0.015, OutputPer1K: 0.075, CachedInputPer1K: 0.0015, CacheWritePer1K: 0.01875, Provider: "anthropic"},
	"claude-sonnet-4": {InputPer1K: 0.003, OutputPer1K: 0.015, CachedInputPer1K: 0.0003, CacheWritePer1K: 0.00375, Provider: "anthropic"},
}

// ApplyOverrides merges the operator's `pricing:` config into Table, so a
// stale price can be fixed without a release. For a known model only the
// input and output rates change; Provider and Embedding are kept unless
// set, and cached and per-unit rates are always kept. A new model is
// added as given, so it needs a Provider to route. Call it at startup
// only: Table is not locked.
func ApplyOverrides(overrides map[string]Price) {
	for name, o := range overrides {
		existing, known := Table[name]
		if !known {
			Table[name] = o
			continue
		}
		existing.InputPer1K = o.InputPer1K
		existing.OutputPer1K = o.OutputPer1K
		if o.PerImage > 0 {
			existing.PerImage = o.PerImage
		}
		if o.PerMinuteAudio > 0 {
			existing.PerMinuteAudio = o.PerMinuteAudio
		}
		if o.Per1KCharsAudio > 0 {
			existing.Per1KCharsAudio = o.Per1KCharsAudio
		}
		if o.Provider != "" {
			existing.Provider = o.Provider
		}
		if o.Embedding {
			existing.Embedding = o.Embedding
		}
		Table[name] = existing
	}
}

// defaultPrice prices unknown chat models. It is deliberately at the
// expensive end ($15 in, $75 out per 1M tokens): guessing low lets a user
// spend several times their budget on a dear model, guessing high only
// stops them early. Fix a model's real price with `pricing:` in the config.
// It has no per-unit rates: unknown image and audio models are refused by
// the proxy instead (see HasUnitPrice).
var defaultPrice = Price{InputPer1K: 0.015, OutputPer1K: 0.075}

// StripProvider removes a routing prefix such as "groq/" that a caller adds
// to pick a provider, so "groq/llama-3.1-8b-instant" becomes the id Groq
// knows. Only the five provider names count: "meta-llama/..." is a real
// Together id and is kept.
func StripProvider(model string) string {
	prefix, rest, ok := strings.Cut(model, "/")
	if !ok || rest == "" {
		return model
	}
	switch prefix {
	case "openai", "anthropic", "gemini", "groq", "together":
		return rest
	}
	return model
}

// Lookup returns the price for model, and false with defaultPrice when no
// entry matches. A routing prefix ("groq/...") is ignored unless the
// prefixed name is itself listed.
func Lookup(model string) (Price, bool) {
	if p, ok := lookupListed(model); ok {
		return p, true
	}
	if bare := StripProvider(model); bare != model {
		if p, ok := lookupListed(bare); ok {
			return p, true
		}
	}
	return defaultPrice, false
}

// lookupListed is Lookup without the prefix handling.
func lookupListed(model string) (Price, bool) {
	if p, ok := Table[model]; ok {
		return p, true
	}
	// The longest listed name that model starts with wins, so a dated name
	// like "gpt-4o-mini-2024-07-18" gets gpt-4o-mini, not gpt-4o. Only a
	// version-like ending counts: "o1-pro" must not get o1's price, which
	// is 10 times lower.
	best := ""
	for name := range Table {
		if len(name) > len(best) && strings.HasPrefix(model, name) && versionSuffix(model[len(name):]) {
			best = name
		}
	}
	if best != "" {
		return Table[best], true
	}
	return Price{}, false
}

// versionSuffix reports whether rest, what follows a table name in a model
// name, only marks a dated or pinned version of that model:
// "-2024-07-18", "-20250929", "-001", "-latest", "-preview-05-20".
func versionSuffix(rest string) bool {
	if rest == "" || rest == "-latest" {
		return true
	}
	rest, ok := strings.CutPrefix(rest, "-")
	if !ok || rest == "" {
		return false
	}
	rest = strings.TrimPrefix(rest, "preview")
	rest = strings.TrimPrefix(rest, "-")
	for _, r := range rest {
		if (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

// HasUnitPrice reports whether model has a price for unit ("image",
// "speech" or "transcription"). Without one a request would be logged as
// $0 and never count against a budget, so the proxy refuses it.
func HasUnitPrice(model, unit string) bool {
	p, _ := Lookup(model)
	switch unit {
	case "image":
		return p.PerImage > 0
	case "speech":
		return p.Per1KCharsAudio > 0
	case "transcription":
		return p.PerMinuteAudio > 0
	}
	return false
}

// ProviderFor returns the provider that serves model, and whether the
// model is known. An unknown model has no provider, which is what lets
// fallback validation reject it.
func ProviderFor(model string) (provider string, known bool) {
	// A "provider/model" name is how a caller names a model that is not in
	// the table, so its prefix counts as the provider.
	if idx := strings.Index(model, "/"); idx > 0 {
		if p, ok := Table[model]; ok {
			return p.Provider, true
		}
		return model[:idx], true
	}
	if p, ok := Lookup(model); ok {
		return p.Provider, true
	}
	// Lookup only matches version endings, so it doesn't price "o1-pro"
	// as o1. For finding the provider any listed prefix is fine, and it
	// keeps fallback names that 0.1.2 accepted valid.
	best := ""
	for name := range Table {
		if len(name) > len(best) && strings.HasPrefix(model, name) {
			best = name
		}
	}
	if best == "" {
		return "", false
	}
	return Table[best].Provider, true
}

// ChatModelsFor returns every known chat model served by one of providers,
// sorted. It fills the fallback picker.
func ChatModelsFor(providers []string) []string {
	allowed := make(map[string]bool, len(providers))
	for _, p := range providers {
		allowed[p] = true
	}
	var out []string
	for name, price := range Table {
		if !isChatModel(price) || !allowed[price.Provider] {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// TokenUsage is one request's token counts. Prompt is always the total
// input, cached and cache-write tokens included. OpenAI and Gemini count
// it that way already; Anthropic reports them separately, so its adapter
// adds them up first.
type TokenUsage struct {
	Prompt     int
	Cached     int // part of Prompt billed at the cached-read rate
	CacheWrite int // part of Prompt billed at the cache-write rate
	Completion int
}

// Breakdown is a request's cost split by what it was charged for. The
// parts add up to Total. They are stored with each request, so the
// dashboard explains a cost with the prices in force at the time.
type Breakdown struct {
	InputUSD      float64 // uncached input
	CachedUSD     float64
	CacheWriteUSD float64
	OutputUSD     float64
}

// Scaled multiplies every part by f, for example a batch discount, so the
// parts still add up to the total.
func (b Breakdown) Scaled(f float64) Breakdown {
	return Breakdown{InputUSD: b.InputUSD * f, CachedUSD: b.CachedUSD * f, CacheWriteUSD: b.CacheWriteUSD * f, OutputUSD: b.OutputUSD * f}
}

// Total is the sum of the parts.
func (b Breakdown) Total() float64 {
	return b.InputUSD + b.CachedUSD + b.CacheWriteUSD + b.OutputUSD
}

// Compute prices u for model. Cached and cache-write tokens use the full
// input rate when the model has no verified rate for them, so the cost
// can be too high but never too low.
func Compute(model string, u TokenUsage) Breakdown {
	p, _ := Lookup(model)
	cached, write := u.Cached, u.CacheWrite
	if cached < 0 {
		cached = 0
	}
	if write < 0 {
		write = 0
	}
	if cached+write > u.Prompt {
		// A bad upstream count must not make the uncached part, and so the
		// cost, negative.
		cached, write = min(cached, u.Prompt), 0
	}
	uncached := u.Prompt - cached - write

	cachedRate, writeRate := p.CachedInputPer1K, p.CacheWritePer1K
	if cachedRate == 0 {
		cachedRate = p.InputPer1K
	}
	if writeRate == 0 {
		writeRate = p.InputPer1K
	}
	return Breakdown{
		InputUSD:      float64(uncached) / 1000.0 * p.InputPer1K,
		CachedUSD:     float64(cached) / 1000.0 * cachedRate,
		CacheWriteUSD: float64(write) / 1000.0 * writeRate,
		OutputUSD:     float64(u.Completion) / 1000.0 * p.OutputPer1K,
	}
}

// ModelsFor returns every priced model of any kind served by one of
// providers, sorted. It backs GET /v1/models, where clients want the
// whole catalogue, not just chat models.
func ModelsFor(providers []string) []string {
	allowed := make(map[string]bool, len(providers))
	for _, p := range providers {
		allowed[p] = true
	}
	var out []string
	for name, price := range Table {
		if allowed[price.Provider] {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// Calculate returns the USD cost of a request from its token counts, at
// the full input rate.
func Calculate(model string, promptTokens, completionTokens int) float64 {
	p, _ := Lookup(model)
	return (float64(promptTokens)/1000.0)*p.InputPer1K + (float64(completionTokens)/1000.0)*p.OutputPer1K
}

// CalculateImageCost returns the USD cost of n images at model's PerImage
// rate. It is $0 for a model with no PerImage.
func CalculateImageCost(model string, n int) float64 {
	p, _ := Lookup(model)
	return float64(n) * p.PerImage
}

// CalculateAudioSpeechCost returns the USD cost of speaking charCount
// characters at model's Per1KCharsAudio rate.
func CalculateAudioSpeechCost(model string, charCount int) float64 {
	p, _ := Lookup(model)
	return (float64(charCount) / 1000.0) * p.Per1KCharsAudio
}

// CalculateAudioTranscriptionCost returns the USD cost of transcribing
// durationSeconds of audio with model.
func CalculateAudioTranscriptionCost(model string, durationSeconds float64) float64 {
	p, _ := Lookup(model)
	return (durationSeconds / 60.0) * p.PerMinuteAudio
}
