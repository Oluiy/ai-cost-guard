// GET /v1/models and /v1/models/{id}: the priced models of the providers
// configured here. The list itself comes from the price table in
// internal/cost.

package proxy

import (
	"strings"

	"github.com/gofiber/fiber/v2"

	"github.com/Oluiy/ai-cost-guard/internal/cost"
)

// modelObject is one entry of the OpenAI /v1/models response. Clients such
// as LibreChat, Open WebUI, Cursor and Continue fill their model picker
// from it, and show an empty list or fail without it.
type modelObject struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
}

// servedModels is every priced model whose provider has a block in the
// config. It does not check that the block has an api_key.
//
// This is what FitGuard can price, not a limit on what it forwards. An
// unlisted model still works if its provider serves it, priced at a
// conservative default rate, so a brand-new model works on day one.
func (h *Handler) servedModels() []modelObject {
	providers := make([]string, 0, len(h.Cfg.Providers))
	for name := range h.Cfg.Providers {
		providers = append(providers, name)
	}
	names := cost.ModelsFor(providers)
	out := make([]modelObject, 0, len(names))
	for _, n := range names {
		out = append(out, toModelObject(n))
	}
	return out
}

func toModelObject(id string) modelObject {
	provider, _ := cost.ProviderFor(id)
	// The SDK types require created, but FitGuard has no release dates.
	// 0 is honest, and clients that sort on it fall back to name order.
	return modelObject{ID: id, Object: "model", Created: 0, OwnedBy: provider}
}

// Models handles GET /v1/models.
func (h *Handler) Models(c *fiber.Ctx) error {
	if _, ok := h.authenticate(c); !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(errorJSON(
			"missing or invalid API key; pass Authorization: Bearer <fitguard key> (see `fitguard init`)", "invalid_api_key"))
	}
	return c.JSON(fiber.Map{"object": "list", "data": h.servedModels()})
}

// Model handles GET /v1/models/{model}. The route uses a wildcard because
// ids can contain slashes, e.g. "meta-llama/Llama-3.3-70B-Instruct-Turbo".
func (h *Handler) Model(c *fiber.Ctx) error {
	if _, ok := h.authenticate(c); !ok {
		return c.Status(fiber.StatusUnauthorized).JSON(errorJSON(
			"missing or invalid API key; pass Authorization: Bearer <fitguard key> (see `fitguard init`)", "invalid_api_key"))
	}
	id := strings.TrimPrefix(c.Params("*"), "/")
	for _, m := range h.servedModels() {
		if m.ID == id {
			return c.JSON(m)
		}
	}
	return c.Status(fiber.StatusNotFound).JSON(errorJSON(
		"The model '"+id+"' is not in FitGuard's catalogue for the providers configured here. "+
			"It may still work if its provider serves it: the catalogue lists priced models, not every model a provider offers.",
		"invalid_request_error"))
}
