package proxy

// Requests written for current OpenAI SDKs and the documented
// "provider/model" routing prefix, checked end to end.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gofiber/fiber/v2"

	"github.com/Oluiy/ai-cost-guard/internal/cache"
	"github.com/Oluiy/ai-cost-guard/internal/config"
)

// The docs tell callers to write "groq/my-model" to force a provider.
// Groq must receive "my-model"; it has no model called "groq/my-model".
func TestChat_ProviderPrefixIsNotSentUpstream(t *testing.T) {
	var gotModel string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		gotModel, _ = body["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`)
	}))
	defer srv.Close()

	cfg := &config.Config{Providers: map[string]config.Provider{"groq": {APIKey: "k", BaseURL: srv.URL}}}
	h := New(cfg, config.NewSettings("", cfg), nil, nil, nil)
	app := fiber.New()
	app.Post("/v1/chat/completions", h.ChatCompletions)

	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"groq/llama-3.1-8b-instant","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req, 5000)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if gotModel != "llama-3.1-8b-instant" {
		t.Fatalf("upstream got model %q, want the prefix removed", gotModel)
	}
}

// Current OpenAI SDKs send max_completion_tokens and a "developer" message.
// Claude and Gemini have no "developer" role and would reject the request.
func TestTranslate_NewerOpenAIFields(t *testing.T) {
	body := []byte(`{"model":"x","max_completion_tokens":5000,"messages":[{"role":"developer","content":"be brief"},{"role":"user","content":"hi"}]}`)

	a, err := buildAnthropicRequest(body, "claude-sonnet-4-5", false)
	if err != nil {
		t.Fatal(err)
	}
	if a.MaxTokens != 5000 {
		t.Errorf("anthropic max_tokens = %d, want 5000", a.MaxTokens)
	}
	if a.System != "be brief" || len(a.Messages) != 1 {
		t.Errorf("developer message not sent as system: system=%q messages=%d", a.System, len(a.Messages))
	}

	g, err := buildGeminiRequest(body, "gemini-2.5-flash")
	if err != nil {
		t.Fatal(err)
	}
	if g.GenerationConfig == nil || g.GenerationConfig.MaxOutputTokens == nil || *g.GenerationConfig.MaxOutputTokens != 5000 {
		t.Errorf("gemini maxOutputTokens not set from max_completion_tokens")
	}
	if g.SystemInstruction == nil || len(g.Contents) != 1 {
		t.Errorf("developer message not sent as gemini systemInstruction")
	}
}

// A 400 is the caller's mistake. It must come back as a 400 with the
// provider's reason, and must not be retried on the fallback model, which
// would fail the same way and could cost money.
func TestChat_ProviderBadRequestIsPassedThroughNotFailedOver(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"message":"temperature must be at most 2","type":"invalid_request_error"}}`)
	}))
	defer srv.Close()

	cfg := &config.Config{
		Providers: map[string]config.Provider{"openai": {APIKey: "k", BaseURL: srv.URL}},
		Fallback:  []string{"gpt-4o-mini"},
	}
	h := New(cfg, config.NewSettings("", cfg), nil, nil, nil)
	app := fiber.New()
	app.Post("/v1/chat/completions", h.ChatCompletions)

	for _, stream := range []bool{false, true} {
		atomic.StoreInt32(&calls, 0)
		body := `{"model":"gpt-4o","temperature":9,"messages":[{"role":"user","content":"hi"}]`
		if stream {
			body += `,"stream":true`
		}
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body+"}"))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req, 5000)
		if err != nil {
			t.Fatal(err)
		}
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("stream=%v: status = %d, want 400", stream, resp.StatusCode)
		}
		if !strings.Contains(string(out), "temperature must be at most 2") {
			t.Errorf("stream=%v: provider's reason missing: %s", stream, out)
		}
		if got := atomic.LoadInt32(&calls); got != 1 {
			t.Errorf("stream=%v: upstream calls = %d, want 1 (no fallback on a 400)", stream, got)
		}
	}
}

// Two users sending the same prompt must not share a cache entry.
func TestChat_CacheIsPerUser(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`)
	}))
	defer srv.Close()

	cfg := &config.Config{
		Providers: map[string]config.Provider{"openai": {APIKey: "k", BaseURL: srv.URL}},
		Keys:      map[string]string{"fg-alice-key": "alice", "fg-bob-key": "bob"},
		Cache:     config.CacheConfig{Enabled: true, TTL: 60},
	}
	h := New(cfg, config.NewSettings("", cfg), cache.NewMemoryCache(), nil, nil)
	app := fiber.New()
	app.Post("/v1/chat/completions", h.ChatCompletions)

	send := func(key string) string {
		req := httptest.NewRequest("POST", "/v1/chat/completions",
			strings.NewReader(`{"model":"gpt-4o","messages":[{"role":"user","content":"same prompt"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := app.Test(req, 5000)
		if err != nil {
			t.Fatal(err)
		}
		io.ReadAll(resp.Body)
		return resp.Header.Get("X-Cache")
	}

	if got := send("fg-alice-key"); got != "MISS" {
		t.Fatalf("alice first call X-Cache = %q, want MISS", got)
	}
	if got := send("fg-alice-key"); got != "HIT" {
		t.Fatalf("alice repeat X-Cache = %q, want HIT", got)
	}
	if got := send("fg-bob-key"); got != "MISS" {
		t.Fatalf("bob got alice's cached answer (X-Cache = %q)", got)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("upstream calls = %d, want 2 (one per user)", got)
	}
}
