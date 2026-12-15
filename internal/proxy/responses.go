// The /v1/responses endpoint (OpenAI Responses API): auth, cache, budget,
// then a pass-through to OpenAI or Groq and cost logging. The upstream
// calls are in responses_openai.go.

package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"

	"github.com/Oluiy/ai-cost-guard/internal/budget"
	"github.com/Oluiy/ai-cost-guard/internal/cache"
	"github.com/Oluiy/ai-cost-guard/internal/cost"
)

// Responses handles POST /v1/responses. It passes the request through to
// OpenAI or Groq, the providers that serve this API. There is no fallback:
// a response has server-side state (ids, conversations) another provider
// can't continue.
//
// Refused rather than priced wrongly: background:true, which returns
// before any usage exists. The retrieve, cancel, delete and input_items
// endpoints aren't routed: they carry a response id, not a model.
func (h *Handler) Responses(c *fiber.Ctx) error {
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
	if bg, _ := parsed["background"].(bool); bg {
		return c.Status(fiber.StatusBadRequest).JSON(errorJSON(
			"background responses are not supported through FitGuard: the call returns before any token usage exists, so it could not be priced or budgeted. Send the request without background:true", "invalid_request_error"))
	}

	providerName := RouteProvider(model)
	provider, ok := h.Providers[providerName]
	if !ok {
		h.logRequest(userID, model, 0, 0, 0, time.Since(start), false, "", fiber.StatusBadGateway)
		return c.Status(fiber.StatusBadGateway).JSON(errorJSON(
			"no provider configured for model \""+model+"\"", "upstream_error"))
	}
	rp, ok := provider.(ResponsesProvider)
	if !ok || !providerServesResponses(provider) {
		return c.Status(fiber.StatusBadRequest).JSON(errorJSON(
			"the Responses API is only available for OpenAI and Groq models; use /v1/chat/completions for "+providerName, "invalid_request_error"))
	}

	// Only cache what the body alone decides. A request that continues
	// earlier state (previous_response_id, conversation) or runs server
	// tools can answer differently each time.
	toolsRequested := serverToolsRequested(model, parsed)
	cacheKey := ""
	if !toolsRequested && parsed["previous_response_id"] == nil && parsed["conversation"] == nil {
		payload := map[string]any{}
		for k, v := range parsed {
			if k == "user" || k == "stream" {
				continue
			}
			payload[k] = v
		}
		cacheKey = cache.Key(userID, "responses:"+model, payload)
	}
	stream, _ := parsed["stream"].(bool)

	if cacheKey != "" && !stream && h.Settings.CacheEnabled() && h.Cache != nil {
		if cached, ok := h.Cache.Get(c.Context(), cacheKey); ok {
			h.logRequest(userID, model, 0, 0, 0, time.Since(start), true, "", fiber.StatusOK)
			c.Set("X-Cache", "HIT")
			c.Set("Content-Type", "application/json")
			return c.Status(fiber.StatusOK).Send(cached)
		}
	}

	release := budget.Release(func(float64) {})
	if h.Budget != nil {
		result, rel, err := h.Budget.Reserve(c.Context(), userID, cost.EstimateResponsesCost(model, parsed))
		if err != nil {
			warnf("budget check failed for %s: %v", userID, err)
		} else if !result.Allowed {
			return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{
				"error": fiber.Map{"message": budgetDenialMessage(result), "type": "budget_exceeded"},
			})
		} else {
			release = rel
		}
	}

	if stream {
		return h.responsesStream(c, rp, providerName, userID, model, rawBody, parsed, toolsRequested, release, start)
	}

	respBody, usage, finish, status, err := rp.Responses(c.Context(), cost.StripProvider(model), rawBody)
	if err != nil || status >= 400 {
		release(0)
		logUpstreamFailure(providerName, model, "responses", status, err, respBody)
		h.logRequest(userID, model, 0, 0, 0, time.Since(start), false, "", loggedStatus(status))
		return failUpstream(c, providerName, status, err, respBody)
	}

	bd := cost.Compute(model, usage.tokenUsage())
	// Released after the row is logged, below, so the spend is never
	// counted neither as reserved nor as logged.
	defer func() { release(bd.Total()) }()
	toolUses := serverToolUses(providerName, toolsRequested, usage.ToolUses)
	if toolUses > 0 {
		warnHeader(c, "server-side tool fees are not included in the logged cost")
	}
	if finish == "length" {
		warnf("model %s hit max_output_tokens for user %s (possible truncation/runaway loop)", model, userID)
		warnHeader(c, "max_output_tokens reached: response was truncated")
	}
	rec := chatRecord(userID, model, usage, bd, toolUses, time.Since(start), finish, status)
	rec.Kind = "response"
	h.logRecord(rec)

	if cacheKey != "" && finish == "completed" && h.Settings.CacheEnabled() && h.Cache != nil {
		ttl := time.Duration(h.Settings.CacheTTLSeconds()) * time.Second
		setCtx, cancel := context.WithTimeout(context.Background(), backgroundOpTimeout)
		if err := h.Cache.Set(setCtx, cacheKey, respBody, ttl); err != nil {
			warnf("failed to write cache entry: %v", err)
		}
		cancel()
	}

	c.Set("X-Cache", "MISS")
	c.Set("Content-Type", "application/json")
	return c.Status(status).Send(respBody)
}

// responsesStream relays a streamed response verbatim. Cost is settled and
// logged inside the stream writer, from the final response.* event.
// Streams are not cached.
func (h *Handler) responsesStream(c *fiber.Ctx, rp ResponsesProvider, providerName, userID, model string, rawBody []byte, parsed map[string]any, toolsRequested bool, release budget.Release, start time.Time) error {
	session, status, err := rp.OpenResponsesStream(c.Context(), cost.StripProvider(model), rawBody)
	if err != nil {
		release(0)
		logUpstreamFailure(providerName, model, "responses-stream", status, err, nil)
		h.logRequest(userID, model, 0, 0, 0, time.Since(start), false, "", loggedStatus(status))
		return failUpstream(c, providerName, status, err, nil)
	}

	setSSEHeaders(c)
	c.Set("X-Cache", "MISS")
	c.Status(fiber.StatusOK)
	c.Context().SetBodyStreamWriter(fasthttp.StreamWriter(func(w *bufio.Writer) {
		usage, finish, err := session.Relay(w)
		if err != nil {
			warnf("responses stream for %s (model %s) ended early: %v", userID, model, err)
		}
		bd := cost.Compute(model, usage.tokenUsage())
		if finish == "" && bd.Total() == 0 {
			// Usage only arrives in the final event. A stream cut before it
			// is still billed by the provider, and this stream doesn't keep
			// the text to estimate from, so the reserved worst case is
			// charged instead of $0.
			bd = cost.Breakdown{OutputUSD: cost.EstimateResponsesCost(model, parsed)}
			finish = "cut_off_estimated"
		}
		rec := chatRecord(userID, model, usage, bd, serverToolUses(providerName, toolsRequested, usage.ToolUses), time.Since(start), finish, fiber.StatusOK)
		rec.Kind = "response"
		h.logRecord(rec)
		release(bd.Total())
	}))
	return nil
}

// providerServesResponses rules out Together: it uses the OpenAI adapter
// but has no /responses endpoint.
func providerServesResponses(p Provider) bool {
	oc, ok := p.(*OpenAICompatProvider)
	return !ok || oc.supportsResponses()
}
