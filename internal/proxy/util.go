// Shared helpers: reading upstream bodies, the error messages clients see,
// and the server-log warnings with key masking. To change what a caller is
// told about a failed provider, edit describeFailure.

package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/pterm/pterm"

	"github.com/google/uuid"

	"github.com/Oluiy/ai-cost-guard/internal/budget"
)

// newUpstreamClient is the HTTP client every provider uses.
//
// http.Client.Timeout covers reading the whole body too, so a short one
// cuts off long streams and slow reasoning answers midway. The provider
// still bills the cut answer, and a non-streamed one then falls back to
// another model and is billed twice. So the wait for the first response
// header is long (a non-streamed answer sends no header until it is
// done), and the overall limit is only a guard against a call that hangs
// forever.
func newUpstreamClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 10 * time.Minute
	return &http.Client{Transport: t, Timeout: 30 * time.Minute}
}

func randomSuffix() string {
	return uuid.NewString()
}

// maxUpstreamResponseBytes caps how much of a provider response is read
// into memory. base_url can point anywhere, including at an endpoint that
// never stops sending.
const maxUpstreamResponseBytes = 32 * 1024 * 1024

// readUpstreamBody reads body up to maxUpstreamResponseBytes (+1 byte).
// It does not report when the cap was hit: a longer body comes back cut
// short with a nil error.
func readUpstreamBody(body io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(body, maxUpstreamResponseBytes+1))
}

// budgetDenialMessage is the 429 message. A fail-closed refusal has no
// limit to quote, so it carries its own Reason.
func budgetDenialMessage(r budget.Result) string {
	if r.Reason != "" {
		return r.Reason
	}
	return fmt.Sprintf("daily budget of $%.2f exceeded or would be exceeded by this request (spent $%.2f today). "+
		"FitGuard holds back the most this request could cost; setting a lower max_tokens may let it through",
		r.LimitUSD, r.SpentUSD)
}

// secretShaped matches anything that looks like a credential: a known key
// prefix, or any long unbroken token. Upstream error text goes into a log
// that people paste into issues, so it is masked first. Providers mask the
// keys they echo too; this is a second line of defence.
var secretShaped = regexp.MustCompile(`(?i)\b(?:sk|gsk|tgp|xai|aiza|aq)[-_.][A-Za-z0-9_.-]{8,}|[A-Za-z0-9_-]{32,}`)

// upstreamDetail returns a short, one-line, masked excerpt of an upstream
// error body, or "". The status alone says little; the body says why,
// e.g. "model requires terms acceptance".
func upstreamDetail(body []byte) string {
	s := strings.Join(strings.Fields(string(body)), " ")
	if s == "" {
		return ""
	}
	s = secretShaped.ReplaceAllString(s, "[redacted]")
	const max = 300
	if r := []rune(s); len(r) > max {
		s = string(r[:max]) + "…"
	}
	return s
}

// logUpstreamFailure logs a failed provider call with the provider's own
// reason. Every endpoint uses it, so masking is applied in one place.
func logUpstreamFailure(provider, model, what string, status int, err error, body []byte) {
	detail := ""
	if d := upstreamDetail(body); d != "" {
		detail = ": " + d
	}
	// err can contain the upstream body too (stream-open errors do), so
	// it is masked the same way.
	errText := "unknown error"
	if err != nil {
		errText = upstreamDetail([]byte(err.Error()))
	}
	warnf("provider %s (model %s) %s failed: %s (status %d)%s", provider, model, what, errText, status, detail)
}

// describeFailure is what the caller is told about a failed provider call:
// the provider, the HTTP status, and for 401/403 which key to fix. The
// upstream body is left out on purpose; it stays in the server log.
func describeFailure(provider string, status int) string {
	switch {
	case status == 0:
		return fmt.Sprintf("%s could not be reached", provider)
	case status == 401 || status == 403:
		return fmt.Sprintf("%s rejected the API key (HTTP %d); check the %s api_key in your FitGuard config", provider, status, provider)
	default:
		return fmt.Sprintf("%s returned HTTP %d (see the FitGuard server log for the provider's message)", provider, status)
	}
}

// clientFailureMessage is the 502 message for endpoints with no fallback
// (embeddings, images, audio, responses, batches). An HTTP failure gets
// describeFailure. Any other error is FitGuard's own sentence, e.g. "groq
// has no image generation API", and is passed through.
func clientFailureMessage(provider string, status int, err error) string {
	if status >= 400 {
		return describeFailure(provider, status)
	}
	return err.Error()
}

// streamOpenError is a provider's error status when opening a stream. It
// keeps the body so the caller can be told the provider's reason.
type streamOpenError struct {
	status int
	body   []byte
}

func (e *streamOpenError) Error() string {
	return fmt.Sprintf("upstream returned status %d: %s", e.status, e.body)
}

// callerError reports whether a provider status means the request itself
// was wrong: 400, 404, 413, 422 and the like. Those go back to the caller
// with the provider's status and reason, and are not retried on fallback
// models, which would fail the same way. 401 and 403 (FitGuard's own
// provider key), 408 and 429 are not the caller's fault, so they still
// fail over and become a 502.
func callerError(status int) bool {
	return status >= 400 && status < 500 &&
		status != 401 && status != 403 && status != 408 && status != 429
}

// callerErrorMessage is the provider's own reason for a caller error,
// masked like the server log. OpenAI, Anthropic and Gemini all put it in
// error.message. A stream-open error carries the body inside err.
func callerErrorMessage(provider string, status int, body []byte, err error) string {
	var se *streamOpenError
	if len(body) == 0 && errors.As(err, &se) {
		body = se.body
	}
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Error.Message != "" {
		return fmt.Sprintf("%s rejected the request (HTTP %d): %s", provider, status, upstreamDetail([]byte(parsed.Error.Message)))
	}
	return fmt.Sprintf("%s rejected the request (HTTP %d)", provider, status)
}

// failUpstream answers a failed provider call: the caller's own mistake
// with the provider's status and reason, anything else with a 502.
func failUpstream(c *fiber.Ctx, provider string, status int, err error, body []byte) error {
	if callerError(status) {
		return c.Status(status).JSON(errorJSON(callerErrorMessage(provider, status, body, err), "invalid_request_error"))
	}
	return c.Status(fiber.StatusBadGateway).JSON(errorJSON(clientFailureMessage(provider, status, err), "upstream_error"))
}

// loggedStatus is the status failUpstream sends, for the request log.
func loggedStatus(status int) int {
	if callerError(status) {
		return status
	}
	return fiber.StatusBadGateway
}

// requestError is a problem with what the caller sent, found before any
// provider is called. Handlers answer it with a 400, not a 502.
type requestError struct{ msg string }

func (e *requestError) Error() string { return e.msg }

// allFailedMessage is the 502 message when the model and every fallback
// failed.
func allFailedMessage(lastFailure string) string {
	if lastFailure == "" {
		return "all providers/fallbacks failed"
	}
	return "all providers/fallbacks failed; last attempt: " + lastFailure
}

// warnLogMu serialises warnings. pterm's printers are shared globals that
// change state on each call, so concurrent calls would race.
var warnLogMu sync.Mutex

// warnf logs a warning. Safe from any goroutine.
func warnf(format string, a ...any) {
	warnLogMu.Lock()
	defer warnLogMu.Unlock()
	pterm.Warning.Printfln(format, a...)
}
