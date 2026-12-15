// Live settings endpoints: read and replace the settings the dashboard
// may change (cache, budgets, fallbacks). What is editable is defined by
// config.Editable; validation lives in config.Settings.Apply.

package dashboard

import (
	"github.com/gofiber/fiber/v2"

	"github.com/Oluiy/ai-cost-guard/internal/config"
)

// Settings returns the editable settings. It sends config.Editable, not
// *config.Config, so provider keys and the session secret never leave
// the server.
func (h *Handler) Settings(c *fiber.Ctx) error {
	if h.Live == nil {
		return c.Status(fiber.StatusNotImplemented).JSON(fiber.Map{
			"error": fiber.Map{
				"message": "live settings are unavailable in this build",
				"type":    "unsupported",
			},
		})
	}
	return c.JSON(h.Live.Snapshot())
}

// UpdateSettings validates and applies a settings change. The client sends
// the full editable set, not a patch, so "left out" and "set to zero"
// can't be confused. It answers with what was applied.
func (h *Handler) UpdateSettings(c *fiber.Ctx) error {
	if h.Live == nil {
		return c.Status(fiber.StatusNotImplemented).JSON(fiber.Map{
			"error": fiber.Map{
				"message": "live settings are unavailable in this build",
				"type":    "unsupported",
			},
		})
	}

	var req config.Editable
	if err := c.BodyParser(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": fiber.Map{"message": "invalid request body", "type": "invalid_request_error"},
		})
	}

	// Apply validates first, so a rejected update changes nothing.
	issuedKeys, err := h.Live.Apply(req)
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": fiber.Map{"message": err.Error(), "type": "invalid_request_error"},
		})
	}

	resp := h.Live.Snapshot()
	if len(issuedKeys) > 0 {
		return c.JSON(fiber.Map{
			"cache_enabled":     resp.CacheEnabled,
			"cache_ttl_seconds": resp.CacheTTLSeconds,
			"fallback":          resp.Fallback,
			"users":             resp.Users,
			"providers":         resp.Providers,
			"available_models":  resp.AvailableModels,
			// Shown once: the keys can't be read back later.
			"issued_keys": issuedKeys,
		})
	}
	return c.JSON(resp)
}
