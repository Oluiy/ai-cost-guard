// The Handler and the /v1/chat/completions endpoint: auth, cache, budget,
// fallback across providers, then cost logging. Streaming lives in
// chatCompletionsStream below. Provider base URLs default in New. Every log
// row goes through logRecord.

package proxy

import (
	"bufio"
	"bytes"
	"context"

	"encoding/json"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"

	"github.com/Oluiy/ai-cost-guard/internal/budget"
	"github.com/Oluiy/ai-cost-guard/internal/cache"
	"github.com/Oluiy/ai-cost-guard/internal/config"
	"github.com/Oluiy/ai-cost-guard/internal/cost"
	"github.com/Oluiy/ai-cost-guard/internal/logging"
)

// backgroundOpTimeout bounds cache writes and log inserts, so a stuck disk
// or Redis can't hang a request.
const backgroundOpTimeout = 5 * time.Second

// Handler serves every /v1 endpoint. It holds the config, the cache, the
// budget enforcer, the log store and one Provider per configured provider.
type Handler struct {
	Cfg *config.Config
	// Settings holds what the dashboard can change at runtime (keys,
	// cache, fallback, budgets). Read those through Settings only: the
	// copies in Cfg go stale and reading them races with updates.
	Settings  *config.Settings
	Cache     cache.Cache
	Budget    budget.Enforcer
	Store     *logging.Store
	Providers map[string]Provider
}

// New builds a Handler with one Provider per entry in cfg.Providers. A
// provider name it doesn't recognise is treated as OpenAI-compatible.
func New(cfg *config.Config, settings *config.Settings, c cache.Cache, enforcer budget.Enforcer, store *logging.Store) *Handler {
	providers := make(map[string]Provider, len(cfg.Providers))
	for name, p := range cfg.Providers {
		baseURL := p.BaseURL
		switch name {
		case "anthropic":
			if baseURL == "" {
				baseURL = "https://api.anthropic.com/v1"
			}
			providers[name] = NewAnthropicProvider(baseURL, p.APIKey)
		case "gemini":
			if baseURL == "" {
				baseURL = "https://generativelanguage.googleapis.com/v1beta"
			}
			providers[name] = NewGeminiProvider(baseURL, p.APIKey)
		case "groq":
			if baseURL == "" {
				baseURL = "https://api.groq.com/openai/v1"
			}
			providers[name] = NewOpenAICompatProvider(baseURL, p.APIKey, "groq")
		case "together":
			if baseURL == "" {
				baseURL = "https://api.together.xyz/v1"
			}
			providers[name] = NewOpenAICompatProvider(baseURL, p.APIKey, "together")
		default: // "openai" and any custom OpenAI-compatible provider
			if baseURL == "" {
				baseURL = "https://api.openai.com/v1"
			}
			providers[name] = NewOpenAICompatProvider(baseURL, p.APIKey, "openai")
		}
	}
	return &Handler{Cfg: cfg, Settings: settings, Cache: c, Budget: enforcer, Store: store, Providers: providers}
}

func errorJSON(message, typ string) fiber.Map {
	return fiber.Map{"error": fiber.Map{"message": message, "type": typ}}
}

// authenticate maps the Bearer key to a user_id. With no keys configured,
// FitGuard is single-tenant and every caller is "default".
func (h *Handler) authenticate(c *fiber.Ctx) (userID string, ok bool) {
	// Keys change at runtime (the dashboard issues them), so read them
	// through Settings, never h.Cfg.
	if !h.Settings.HasKeys() {
		return "default", true
	}
	auth := c.Get("Authorization")
	token, hasBearer := strings.CutPrefix(auth, "Bearer ")
	if !hasBearer || token == "" {
		return "", false
	}
	return h.Settings.UserForKey(token)
}

// ChatCompletions handles POST /v1/chat/completions.
func (h *Handler) ChatCompletions(c *fiber.Ctx) error {
	start := time.Now()
	rawBody := c.Body()

	userID, authOK := h.authenticate(c)
	if !authOK {
		return c.Status(fiber.StatusUnauthorized).JSON(errorJSON(
			"missing or invalid API key; pass Authorization: Bearer <fitguard key> (see `fitguard init`)", "invalid_api_key"))
	}

	var parsed map[string]any
	if err := json.Unmarshal(rawBody, &parsed); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(errorJSON("invalid JSON body", "invalid_request_error"))
	}

	model, _ := parsed["model"].(string)
	if model == "" {
		return c.Status(fiber.StatusBadRequest).JSON(errorJSON("\"model\" is required", "invalid_request_error"))
	}

	// "user" and "stream" don't change the answer, so they are left out of
	// the key: a streamed and a plain request for the same prompt share
	// one cache entry.
	cacheKeyPayload := map[string]any{}
	for k, v := range parsed {
		if k == "user" || k == "stream" {
			continue
		}
		cacheKeyPayload[k] = v
	}
	cacheKey := cache.Key(userID, model, cacheKeyPayload)
	// A request that runs a provider-side tool (web search, code
	// execution) can't be cached: a cached web search is old results
	// served as current. An empty key means "skip the cache".
	toolsRequested := serverToolsRequested(model, parsed)
	if toolsRequested {
		cacheKey = ""
	}

	if stream, _ := parsed["stream"].(bool); stream {
		return h.chatCompletionsStream(c, userID, model, rawBody, parsed, cacheKey, toolsRequested, start)
	}

	// 1. Cache before budget: a hit costs nothing, so there is nothing to
	// gate.
	if cacheKey != "" && h.Settings.CacheEnabled() && h.Cache != nil {
		if cached, ok := h.Cache.Get(c.Context(), cacheKey); ok {
			h.logRequest(userID, model, 0, 0, 0, time.Since(start), true, "", fiber.StatusOK)
			c.Set("X-Cache", "HIT")
			c.Set("Content-Type", "application/json")
			return c.Status(fiber.StatusOK).Send(cached)
		}
	}

	// 2. Reserve the worst-case cost before calling upstream. Checking
	// logged spend alone would let ten parallel requests all see the same
	// room. actualCost stays 0 if every attempt fails.
	var actualCost float64
	if h.Budget != nil {
		estimatedCost := cost.EstimateWorstCaseCost(model, parsed)
		result, release, err := h.Budget.Reserve(c.Context(), userID, estimatedCost)
		if err != nil {
			warnf("budget check failed for %s: %v", userID, err)
		} else if !result.Allowed {
			return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{
				"error": fiber.Map{
					"message": budgetDenialMessage(result),
					"type":    "budget_exceeded",
				},
			})
		} else {
			defer func() { release(actualCost) }()
		}
	}

	// 3. Try the requested model, then each fallback in order. Models
	// whose provider isn't configured are skipped.
	attempts := append([]string{model}, h.Settings.Fallback()...)
	var (
		respBody     []byte
		usage        Usage
		finishReason string
		statusCode   int
		usedModel    string
		lastErr      error
		lastFailure  string
	)
	for _, attemptModel := range attempts {
		providerName := RouteProvider(attemptModel)
		provider, ok := h.Providers[providerName]
		if !ok {
			continue
		}
		b, u, fr, sc, err := provider.ChatCompletion(c.Context(), cost.StripProvider(attemptModel), rawBody)
		if callerError(sc) {
			// The request itself is wrong; a fallback would fail the same way.
			logUpstreamFailure(providerName, attemptModel, "request", sc, err, b)
			h.logRequest(userID, model, 0, 0, 0, time.Since(start), false, "", sc)
			return failUpstream(c, providerName, sc, err, b)
		}
		if err != nil || sc >= 400 {
			lastErr = err
			lastFailure = describeFailure(providerName, sc)
			logUpstreamFailure(providerName, attemptModel, "request", sc, err, b)
			continue
		}
		respBody, usage, finishReason, statusCode, usedModel = b, u, fr, sc, attemptModel
		lastErr = nil
		break
	}

	if lastErr != nil || usedModel == "" {
		h.logRequest(userID, model, 0, 0, 0, time.Since(start), false, "", fiber.StatusBadGateway)
		return c.Status(fiber.StatusBadGateway).JSON(errorJSON(allFailedMessage(lastFailure), "upstream_error"))
	}

	// 4. finish_reason "length" means the answer was cut off at max_tokens.
	if finishReason == "length" {
		warnf("model %s hit finish_reason=length for user %s (possible truncation/runaway loop)", usedModel, userID)
		c.Set("X-AI-Guard-Warning", "finish_reason=length: response was truncated, check max_tokens")
	}

	bd := cost.Compute(usedModel, usage.tokenUsage())
	requestCost := bd.Total()
	actualCost = requestCost

	toolUses := serverToolUses(RouteProvider(usedModel), toolsRequested, usage.ToolUses)
	if toolUses > 0 {
		warnHeader(c, "server-side tool fees are not included in the logged cost")
	}

	// 5. Log, then cache the answer.
	h.logRecord(chatRecord(userID, usedModel, usage, bd, toolUses, time.Since(start), finishReason, statusCode))

	if cacheKey != "" && h.Settings.CacheEnabled() && h.Cache != nil {
		ttl := time.Duration(h.Settings.CacheTTLSeconds()) * time.Second
		setCtx, cancel := context.WithTimeout(context.Background(), backgroundOpTimeout)
		err := h.Cache.Set(setCtx, cacheKey, respBody, ttl)
		cancel()
		if err != nil {
			warnf("failed to write cache entry: %v", err)
		}
	}

	c.Set("X-Cache", "MISS")
	c.Set("X-AI-Guard-Model-Used", usedModel)
	c.Set("Content-Type", "application/json")
	return c.Status(fiber.StatusOK).Send(respBody)
}

func setSSEHeaders(c *fiber.Ctx) {
	c.Set("Content-Type", "text/event-stream")
	c.Set("Cache-Control", "no-cache")
	c.Set("Connection", "keep-alive")
}

// chatCompletionsStream is the stream:true path. Same cache, budget and
// fallback steps as ChatCompletions, with these differences:
//
//  1. A cache hit is replayed as a stream (streamFromCached).
//  2. Fallback happens before the first byte reaches the client. Once a
//     stream has started it can't move to another provider.
//  3. So if every attempt fails, the client still gets a plain 502.
//  4. Cost is settled, logged and cached inside the stream writer, after
//     the handler has returned.
func (h *Handler) chatCompletionsStream(c *fiber.Ctx, userID, model string, rawBody []byte, parsed map[string]any, cacheKey string, toolsRequested bool, start time.Time) error {
	if cacheKey != "" && h.Settings.CacheEnabled() && h.Cache != nil {
		if cached, ok := h.Cache.Get(c.Context(), cacheKey); ok {
			h.logRequest(userID, model, 0, 0, 0, time.Since(start), true, "", fiber.StatusOK)
			var buf bytes.Buffer
			if err := streamFromCached(bufio.NewWriter(&buf), cached); err != nil {
				warnf("failed to synthesize cached stream for %s: %v", userID, err)
			} else {
				setSSEHeaders(c)
				c.Set("X-Cache", "HIT")
				return c.Status(fiber.StatusOK).Send(buf.Bytes())
			}
		}
	}

	// Same reservation as the non-streaming path. release runs inside the
	// stream writer once the real cost is known.
	release := budget.Release(func(float64) {})
	if h.Budget != nil {
		estimatedCost := cost.EstimateWorstCaseCost(model, parsed)
		result, rel, err := h.Budget.Reserve(c.Context(), userID, estimatedCost)
		if err != nil {
			warnf("budget check failed for %s: %v", userID, err)
		} else if !result.Allowed {
			return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{
				"error": fiber.Map{
					"message": budgetDenialMessage(result),
					"type":    "budget_exceeded",
				},
			})
		} else {
			release = rel
		}
	}

	attempts := append([]string{model}, h.Settings.Fallback()...)
	var session StreamSession
	var usedModel string
	var lastErr error
	var lastFailure string
	for _, attemptModel := range attempts {
		providerName := RouteProvider(attemptModel)
		provider, ok := h.Providers[providerName]
		if !ok {
			continue
		}
		s, sc, err := provider.OpenStream(c.Context(), cost.StripProvider(attemptModel), rawBody)
		if callerError(sc) {
			logUpstreamFailure(providerName, attemptModel, "stream", sc, err, nil)
			release(0)
			h.logRequest(userID, model, 0, 0, 0, time.Since(start), false, "", sc)
			return failUpstream(c, providerName, sc, err, nil)
		}
		if err != nil || sc >= 400 {
			lastErr = err
			lastFailure = describeFailure(providerName, sc)
			// The upstream body is already inside err's text, and
			// logUpstreamFailure masks it there.
			logUpstreamFailure(providerName, attemptModel, "stream", sc, err, nil)
			continue
		}
		session, usedModel, lastErr = s, attemptModel, nil
		break
	}

	if lastErr != nil || session == nil {
		release(0)
		h.logRequest(userID, model, 0, 0, 0, time.Since(start), false, "", fiber.StatusBadGateway)
		return c.Status(fiber.StatusBadGateway).JSON(errorJSON(allFailedMessage(lastFailure), "upstream_error"))
	}

	setSSEHeaders(c)
	c.Set("X-Cache", "MISS")
	c.Set("X-AI-Guard-Model-Used", usedModel)
	c.Status(fiber.StatusOK)

	c.Context().SetBodyStreamWriter(fasthttp.StreamWriter(func(w *bufio.Writer) {
		defer session.Close()

		text, toolCalls, usage, finishReason, err := session.Relay(w)
		if err != nil {
			warnf("streaming relay for %s (model %s) ended early: %v", userID, usedModel, err)
		}
		// A stream that stopped early (client left, upstream dropped) never
		// got its final usage, but the provider still bills what it sent.
		complete := err == nil && (finishReason == "stop" || finishReason == "tool_calls")
		// No output tokens on a reply that has output means the provider
		// sent no usage (a caller can turn the usage chunk off), so count it.
		noUsage := usage.CompletionTokens == 0 && (text != "" || len(toolCalls) > 0)
		if !complete || noUsage {
			usage = estimateCutStreamUsage(usage, parsed, text, toolCalls)
		}

		// Headers are already sent, so truncation can only be logged here,
		// not flagged in X-AI-Guard-Warning.
		if finishReason == "length" {
			warnf("model %s hit finish_reason=length for user %s (possible truncation/runaway loop)", usedModel, userID)
		}

		bd := cost.Compute(usedModel, usage.tokenUsage())
		toolUses := serverToolUses(RouteProvider(usedModel), toolsRequested, usage.ToolUses)
		// Log before releasing: in between, the spend would be counted
		// neither as reserved nor as logged, and a parallel request could
		// slip past the budget.
		h.logRecord(chatRecord(userID, usedModel, usage, bd, toolUses, time.Since(start), finishReason, fiber.StatusOK))
		release(bd.Total())

		// Only a finished answer is cached. A cut-off one would be served
		// to everyone who asks the same thing until it expires. n>1 is
		// skipped too: Relay keeps only one choice's text.
		n, _ := parsed["n"].(float64)
		if complete && n <= 1 && cacheKey != "" && h.Settings.CacheEnabled() && h.Cache != nil {
			reconstructed := nonStreamOpenAIResponse("chatcmpl-"+randomSuffix(), usedModel, text, finishReason, usage, toolCalls)
			ttl := time.Duration(h.Settings.CacheTTLSeconds()) * time.Second
			setCtx, cancel := context.WithTimeout(context.Background(), backgroundOpTimeout)
			cacheErr := h.Cache.Set(setCtx, cacheKey, reconstructed, ttl)
			cancel()
			if cacheErr != nil {
				warnf("failed to write cache entry: %v", cacheErr)
			}
		}
	}))
	return nil
}

// estimateCutStreamUsage fills in usage for a stream that ended without a
// trustworthy usage report, at about 4 characters per token. Reported
// numbers are kept when they are larger: Anthropic, for example, reports
// the prompt at the start but the output only at the very end.
func estimateCutStreamUsage(u Usage, parsed map[string]any, text string, toolCalls []map[string]any) Usage {
	if u.PromptTokens == 0 {
		u.PromptTokens = cost.EstimatePromptTokens(parsed)
	}
	chars := len(text)
	if len(toolCalls) > 0 {
		if b, err := json.Marshal(toolCalls); err == nil {
			chars += len(b)
		}
	}
	if est := chars / 4; est > u.CompletionTokens {
		u.CompletionTokens = est
	}
	return u
}

// logRequest logs a request with plain token counts: cache hits and
// failures, where there is no cost breakdown.
func (h *Handler) logRequest(userID, model string, promptTokens, completionTokens int, costUSD float64, latency time.Duration, cacheHit bool, finishReason string, statusCode int) {
	h.logRecord(logging.Record{
		UserID:           userID,
		Model:            model,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		CostUSD:          costUSD,
		LatencyMS:        latency.Milliseconds(),
		CacheHit:         cacheHit,
		FinishReason:     finishReason,
		StatusCode:       statusCode,
	})
}

// logRecord saves one log row. Every endpoint logs through here. It uses
// its own context so a row is still written after the client has gone.
func (h *Handler) logRecord(rec logging.Record) {
	if h.Store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), backgroundOpTimeout)
	defer cancel()
	if _, err := h.Store.Insert(ctx, rec); err != nil {
		warnf("failed to log request: %v", err)
	}
}

// chatRecord builds the log row for a token-billed request. The cost is
// itemised so the dashboard can show what each part was charged for.
func chatRecord(userID, model string, u Usage, bd cost.Breakdown, toolUses int, latency time.Duration, finishReason string, statusCode int) logging.Record {
	return logging.Record{
		UserID:            userID,
		Model:             model,
		PromptTokens:      u.PromptTokens,
		CompletionTokens:  u.CompletionTokens,
		CachedTokens:      u.CachedTokens,
		CacheWriteTokens:  u.CacheWriteTokens,
		CostUSD:           bd.Total(),
		InputCostUSD:      bd.InputUSD,
		CachedCostUSD:     bd.CachedUSD,
		CacheWriteCostUSD: bd.CacheWriteUSD,
		OutputCostUSD:     bd.OutputUSD,
		ToolUses:          toolUses,
		Kind:              "chat",
		LatencyMS:         latency.Milliseconds(),
		FinishReason:      finishReason,
		StatusCode:        statusCode,
	}
}

// unitRecord builds the log row for a request billed per unit rather than
// per token: images generated, characters spoken, seconds transcribed.
func unitRecord(userID, model, kind string, units, costUSD float64, latency time.Duration, statusCode int) logging.Record {
	return logging.Record{
		UserID:     userID,
		Model:      model,
		CostUSD:    costUSD,
		Kind:       kind,
		Units:      units,
		LatencyMS:  latency.Milliseconds(),
		StatusCode: statusCode,
	}
}

// warnHeader adds msg to X-AI-Guard-Warning, keeping any warning already
// set there.
func warnHeader(c *fiber.Ctx, msg string) {
	if prev := string(c.Response().Header.Peek("X-AI-Guard-Warning")); prev != "" {
		msg = prev + "; " + msg
	}
	c.Set("X-AI-Guard-Warning", msg)
}
