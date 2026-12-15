// HTTP handlers for /v1/audio/speech and /v1/audio/transcriptions. Both
// authenticate, reserve budget, make one provider call, and log the cost
// in units (characters spoken, seconds transcribed) rather than tokens.
// Unit prices live in internal/cost.

package proxy

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/Oluiy/ai-cost-guard/internal/cost"
)

// AudioSpeech handles POST /v1/audio/speech (text to speech). No cache:
// the same text need not give the same audio. No fallback: another model
// would answer in a different voice.
func (h *Handler) AudioSpeech(c *fiber.Ctx) error {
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

	if !cost.HasUnitPrice(model, "speech") {
		// It would be logged as $0 and never count against a budget.
		return c.Status(fiber.StatusBadRequest).JSON(errorJSON(
			"FitGuard has no speech price for model \""+model+"\", so it can't keep it within budget. "+
				"Add one under pricing: in the config, or use a model FitGuard knows", "invalid_request_error"))
	}

	var actualCost float64
	if h.Budget != nil {
		estimatedCost := cost.EstimateAudioSpeechCost(model, parsed)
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

	respBody, charCount, statusCode, err := provider.AudioSpeech(c.Context(), cost.StripProvider(model), rawBody)
	var badReq *requestError
	if errors.As(err, &badReq) {
		return c.Status(fiber.StatusBadRequest).JSON(errorJSON(badReq.Error(), "invalid_request_error"))
	}
	if err != nil {
		logUpstreamFailure(providerName, model, "speech", statusCode, err, respBody)
		h.logRequest(userID, model, 0, 0, 0, time.Since(start), false, "", loggedStatus(statusCode))
		if !callerError(statusCode) {
			return failUpstream(c, providerName, statusCode, err, respBody)
		}
		msg := callerErrorMessage(providerName, statusCode, respBody, err)
		if providerName == "groq" && statusCode == fiber.StatusBadRequest {
			// The request passed FitGuard's own checks. Groq's Orpheus
			// models also need their terms accepted in the console first.
			msg += ". If your voice, format and input length are valid, the model may need its terms accepted in the Groq console (console.groq.com/playground)"
		}
		return c.Status(statusCode).JSON(errorJSON(msg, "invalid_request_error"))
	}

	requestCost := cost.CalculateAudioSpeechCost(model, charCount)
	actualCost = requestCost

	h.logRecord(unitRecord(userID, model, "speech", float64(charCount), requestCost, time.Since(start), statusCode))

	c.Set("Content-Type", speechContentType(providerName, parsed))
	return c.Status(fiber.StatusOK).Send(respBody)
}

// speechContentType labels the audio by the format that was asked for.
// Groq only makes wav, so that is its default; everyone else's is mp3.
func speechContentType(providerName string, req map[string]any) string {
	format, _ := req["response_format"].(string)
	if format == "" && providerName == "groq" {
		format = "wav"
	}
	switch format {
	case "wav":
		return "audio/wav"
	case "opus":
		return "audio/opus"
	case "aac":
		return "audio/aac"
	case "flac":
		return "audio/flac"
	case "pcm":
		return "audio/pcm"
	default:
		return "audio/mpeg"
	}
}

// AudioTranscriptions handles POST /v1/audio/transcriptions (speech to
// text). The body is multipart/form-data, not JSON. Budget is reserved
// from the file size (a high guess at its length), then settled to the
// duration the provider reports. A reply with no duration (any format but
// verbose_json) is charged the size-based estimate.
// No cache: uploads are rarely repeated.
// No fallback: another model would transcribe differently.
func (h *Handler) AudioTranscriptions(c *fiber.Ctx) error {
	start := time.Now()

	userID, authOK := h.authenticate(c)
	if !authOK {
		return c.Status(fiber.StatusUnauthorized).JSON(errorJSON(
			"missing or invalid API key; pass Authorization: Bearer <fitguard key> (see `fitguard init`)", "invalid_api_key"))
	}

	fileHeader, err := c.FormFile("file")
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(errorJSON("\"file\" is required (multipart/form-data)", "invalid_request_error"))
	}
	model := c.FormValue("model")
	if model == "" {
		return c.Status(fiber.StatusBadRequest).JSON(errorJSON("\"model\" is required", "invalid_request_error"))
	}

	formFields := map[string]string{}
	if form, err := c.MultipartForm(); err == nil {
		for k, vals := range form.Value {
			if len(vals) > 0 {
				formFields[k] = vals[0]
			}
		}
	}

	if !cost.HasUnitPrice(model, "transcription") {
		// It would be logged as $0 and never count against a budget.
		return c.Status(fiber.StatusBadRequest).JSON(errorJSON(
			"FitGuard has no transcription price for model \""+model+"\", so it can't keep it within budget. "+
				"Add one under pricing: in the config, or use a model FitGuard knows", "invalid_request_error"))
	}

	var actualCost float64
	if h.Budget != nil {
		estimatedCost := cost.EstimateAudioTranscriptionCost(model, fileHeader.Size)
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

	f, err := fileHeader.Open()
	if err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(errorJSON("could not read uploaded file", "invalid_request_error"))
	}
	defer f.Close()

	respBody, durationSeconds, statusCode, err := provider.AudioTranscription(c.Context(), cost.StripProvider(model), f, fileHeader.Filename, formFields)
	if err != nil {
		logUpstreamFailure(providerName, model, "transcription", statusCode, err, respBody)
		h.logRequest(userID, model, 0, 0, 0, time.Since(start), false, "", loggedStatus(statusCode))
		return failUpstream(c, providerName, statusCode, err, respBody)
	}

	requestCost := cost.CalculateAudioTranscriptionCost(model, durationSeconds)
	if durationSeconds == 0 {
		// Only verbose_json replies say how long the audio was. For json,
		// text, srt and vtt, charge the size-based estimate rather than $0.
		requestCost = cost.EstimateAudioTranscriptionCost(model, fileHeader.Size)
	}
	actualCost = requestCost

	h.logRecord(unitRecord(userID, model, "transcription", durationSeconds, requestCost, time.Since(start), statusCode))

	c.Set("Content-Type", "application/json")
	return c.Status(fiber.StatusOK).Send(respBody)
}
