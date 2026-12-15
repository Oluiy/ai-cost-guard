package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/Oluiy/ai-cost-guard/internal/cache"
	"github.com/Oluiy/ai-cost-guard/internal/config"
	"github.com/Oluiy/ai-cost-guard/internal/logging"
)

// The provider sends part of an answer and then the connection drops:
// no finish_reason, no usage chunk, no [DONE]. The provider still bills
// it, so it must be charged, and the partial answer must never be cached
// and served to the next caller.
func TestChatStream_CutOffIsChargedAndNotCached(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"id":"c","object":"chat.completion.chunk","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"Hel"}}]}`+"\n\n")
	}))
	defer srv.Close()

	store, err := logging.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cfg := &config.Config{
		Providers: map[string]config.Provider{"openai": {APIKey: "k", BaseURL: srv.URL}},
		Cache:     config.CacheConfig{Enabled: true, TTL: 60},
	}
	h := New(cfg, config.NewSettings("", cfg), cache.NewMemoryCache(), nil, store)
	app := fiber.New()
	app.Post("/v1/chat/completions", h.ChatCompletions)

	send := func(stream bool) *http.Response {
		body := `{"model":"gpt-4o","messages":[{"role":"user","content":"say hello to everyone in the room"}]`
		if stream {
			body += `,"stream":true`
		}
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body+"}"))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req, 5000)
		if err != nil {
			t.Fatal(err)
		}
		io.ReadAll(resp.Body)
		return resp
	}

	send(true)
	if resp := send(true); resp.Header.Get("X-Cache") == "HIT" {
		t.Fatal("a cut-off stream was cached and replayed")
	}
	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Fatalf("upstream calls = %d, want 2 (nothing served from cache)", got)
	}

	rows, _, err := store.ListRequests(context.Background(), time.Now().Add(-time.Hour), time.Time{}, "", "", "", "time", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("nothing logged")
	}
	for _, r := range rows {
		if r.CostUSD <= 0 || r.PromptTokens == 0 {
			t.Fatalf("cut-off stream logged as free: %+v", r)
		}
	}
}
