// HTTP handler for /v1/images/generations: authenticate, reserve budget,
// make one provider call, and log the cost per image. Per-image prices
// live in internal/cost.

package proxy

import (
	"encoding/json"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/Oluiy/ai-cost-guard/internal/cost"
)

// ImageGenerations handles POST /v1/images/generations. No cache: a
// repeated prompt should give a new image, not the same one again. No
// fallback: another model would give a different picture.
func (h *Handler) ImageGenerations(c *fiber.Ctx) error {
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

	if !cost.HasUnitPrice(model, "image") {
		// It would be logged as $0 and never count against a budget.
		return c.Status(fiber.StatusBadRequest).JSON(errorJSON(
			"FitGuard has no per-image price for model \""+model+"\", so it can't keep it within budget. "+
				"Add one under pricing: in the config, or use a model FitGuard knows", "invalid_request_error"))
	}

	var actualCost float64
	if h.Budget != nil {
		estimatedCost := cost.EstimateImageCost(model, parsed)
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

	providerName := RouteProvider(model)
	provider, ok := h.Providers[providerName]
	if !ok {
		h.logRequest(userID, model, 0, 0, 0, time.Since(start), false, "", fiber.StatusBadGateway)
		return c.Status(fiber.StatusBadGateway).JSON(errorJSON(
			"no provider configured for model \""+model+"\"", "upstream_error"))
	}

	respBody, n, statusCode, err := provider.ImageGeneration(c.Context(), cost.StripProvider(model), rawBody)
	if err != nil {
		logUpstreamFailure(providerName, model, "image generation", statusCode, err, respBody)
		h.logRequest(userID, model, 0, 0, 0, time.Since(start), false, "", loggedStatus(statusCode))
		return failUpstream(c, providerName, statusCode, err, respBody)
	}

	requestCost := cost.CalculateImageCost(model, n)
	actualCost = requestCost

	h.logRecord(unitRecord(userID, model, "image", float64(n), requestCost, time.Since(start), statusCode))

	c.Set("Content-Type", "application/json")
	return c.Status(fiber.StatusOK).Send(respBody)
}
