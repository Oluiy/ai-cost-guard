// `fitguard run`: load the config, open storage, cache and the budget
// enforcer, register the routes and serve until SIGINT or SIGTERM. A new
// API route is added in RunServer next to the others.

package cli

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/recover"
	"github.com/pterm/pterm"
	"github.com/valyala/fasthttp"

	"github.com/Oluiy/ai-cost-guard/internal/auth"
	"github.com/Oluiy/ai-cost-guard/internal/budget"
	"github.com/Oluiy/ai-cost-guard/internal/cache"
	"github.com/Oluiy/ai-cost-guard/internal/config"
	"github.com/Oluiy/ai-cost-guard/internal/cost"
	"github.com/Oluiy/ai-cost-guard/internal/dashboard"
	"github.com/Oluiy/ai-cost-guard/internal/logging"
	"github.com/Oluiy/ai-cost-guard/internal/proxy"
)

// RunServer loads configPath and starts the proxy server. It blocks until
// the server fails to start or is shut down by SIGINT/SIGTERM.
func RunServer(configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("run 'fitguard init' first, or check your config: %w", err)
	}
	if cfg.Pinned != nil {
		pterm.Info.Printfln("config: from environment variables (no config file at %s); %d key(s) and %s set by the environment",
			configPath, len(cfg.Pinned.Keys), map[bool]string{true: "the dashboard login", false: "no dashboard login"}[cfg.Pinned.Admin != nil])
	}

	if len(cfg.Pricing) > 0 {
		overrides := make(map[string]cost.Price, len(cfg.Pricing))
		for model, o := range cfg.Pricing {
			overrides[model] = cost.Price{
				InputPer1K: o.InputPer1K, OutputPer1K: o.OutputPer1K,
				Provider: o.Provider, Embedding: o.Embedding,
				PerImage: o.PerImage, PerMinuteAudio: o.PerMinuteAudio, Per1KCharsAudio: o.Per1KCharsAudio,
			}
		}
		cost.ApplyOverrides(overrides)
		pterm.Info.Printfln("pricing: %d model price override(s) applied from config", len(cfg.Pricing))
	}

	var store *logging.Store
	if cfg.Storage.IsPostgres() {
		store, err = logging.OpenPostgres(cfg.Storage.PostgresDSN())
		if err != nil {
			return fmt.Errorf("connecting to postgres at %s: %w (is it running and reachable?)",
				maskDBURL(cfg.Storage.PostgresDSN()), err)
		}
		pterm.Info.Printfln("storage: postgres @ %s", maskDBURL(cfg.Storage.PostgresDSN()))
	} else {
		if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
			return fmt.Errorf("creating data_dir %q: %w", cfg.DataDir, err)
		}
		dbPath := filepath.Join(cfg.DataDir, "fitguard.db")
		store, err = logging.Open(dbPath)
		if err != nil {
			return fmt.Errorf("opening request log %q: %w", dbPath, err)
		}
	}
	defer store.Close()

	var c cache.Cache
	if cfg.Cache.Enabled {
		switch cfg.Cache.Backend {
		case "redis":
			rc, err := cache.NewRedisCache(cfg.Cache.RedisURL)
			if err != nil {
				return fmt.Errorf("connecting to redis at %s: %w (is Redis running and reachable?)", maskRedisURL(cfg.Cache.RedisURL), err)
			}
			c = rc
			pterm.Info.Printfln("cache: redis @ %s", maskRedisURL(cfg.Cache.RedisURL))
		default:
			mc := cache.NewMemoryCache()
			defer mc.Close()
			c = mc
			pterm.Info.Println("cache: in-memory")
		}
	}

	// One Settings shared by the proxy, the budget enforcer and the
	// dashboard, so a dashboard change applies at once.
	settings := config.NewSettings(configPath, cfg)
	if cfg.Storage.StateInDatabase() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		seeded, err := settings.AttachStore(ctx, store)
		cancel()
		if err != nil {
			return err
		}
		if seeded {
			pterm.Info.Println("settings: stored in the database (seeded once from the config; the database is the source of truth from now on)")
		} else if cfg.Pinned != nil {
			pterm.Info.Println("settings: loaded from the database; keys and the dashboard login set by environment variables were re-applied over them")
		} else {
			pterm.Info.Println("settings: loaded from the database (budgets, keys and dashboard login there override the config file)")
		}
		// Pick up changes made through another instance, or by
		// `fitguard reset-dashboard-password`.
		reloadCtx, stopReload := context.WithCancel(context.Background())
		defer stopReload()
		go func() {
			t := time.NewTicker(30 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-reloadCtx.Done():
					return
				case <-t.C:
					rc, cancel := context.WithTimeout(reloadCtx, 10*time.Second)
					if err := settings.Reload(rc); err != nil {
						pterm.Warning.Printfln("settings reload failed (keeping current values): %v", err)
					}
					cancel()
				}
			}
		}()
	}

	// After the attach: the database may hold keys or a dashboard login
	// the config file doesn't, which changes the warnings.
	if err := cfg.CheckEnvAccess(); err != nil {
		return err
	}
	for _, w := range cfg.Warnings() {
		pterm.Warning.Println(w)
	}

	var enforcer budget.Enforcer
	switch cfg.BudgetBackend.Backend {
	case "redis":
		re, err := budget.NewRedisEnforcer(cfg.BudgetRedisURL(), settings)
		if err != nil {
			return fmt.Errorf("connecting budget backend to redis at %s: %w (is Redis running and reachable?)",
				maskRedisURL(cfg.BudgetRedisURL()), err)
		}
		re.SetFailClosed(cfg.BudgetBackend.FailClosed)
		enforcer = re
		pterm.Info.Printfln("budget backend: redis @ %s (correct across multiple fitguard instances)", maskRedisURL(cfg.BudgetRedisURL()))
	default:
		enforcer = budget.NewFailClosed(store, settings, cfg.BudgetBackend.FailClosed)
		pterm.Info.Println("budget backend: local (correct for a single fitguard instance only)")
	}
	if cfg.BudgetBackend.FailClosed {
		pterm.Info.Println("budget enforcement: fail-closed (a key with no configured budget is refused)")
	}
	handler := proxy.New(cfg, settings, c, enforcer, store)
	settleCtx, stopSettling := context.WithCancel(context.Background())
	defer stopSettling()
	handler.StartBatchSettler(settleCtx, 2*time.Minute)

	app := fiber.New(fiber.Config{
		AppName:               "fitguard",
		DisableStartupMessage: true,
		// Fiber's 4MB default rejects ordinary audio uploads (a 3-minute
		// mp3 is 5 to 12MB). 25MB matches the OpenAI and Groq cap on
		// /audio/transcriptions, so FitGuard is never the tighter limit.
		BodyLimit: 25 * 1024 * 1024,
		// Only honor X-Forwarded-For/-Proto from a trusted proxy, or a
		// caller could fake its address to get past the login rate
		// limiter. Fiber's c.IP() takes the leftmost X-Forwarded-For entry,
		// which the caller chooses, so the limiter uses auth.ClientIP.
		EnableTrustedProxyCheck: len(cfg.TrustedProxies) > 0,
		TrustedProxies:          cfg.TrustedProxies,
		ProxyHeader:             proxyHeader(cfg.TrustedProxies),
		// Without this, Fiber returns the forwarded header even when it is
		// empty or invalid, and every direct request shares one rate-limit
		// bucket keyed on "".
		EnableIPValidation: true,
		// Guards against slowloris-style connection exhaustion. No
		// WriteTimeout: a streamed completion can take minutes.
		ReadTimeout: 30 * time.Second,
		IdleTimeout: 60 * time.Second,
	})
	app.Server().HeaderReceived = uploadTimeouts
	// Turns a panic in a handler into a 500 for that request instead of
	// crashing the process.
	app.Use(recover.New())

	app.Get("/healthz", func(c *fiber.Ctx) error {
		return c.JSON(fiber.Map{"status": "ok"})
	})
	app.Post("/v1/chat/completions", handler.ChatCompletions)
	app.Post("/v1/responses", handler.Responses)
	app.Post("/v1/files", handler.UploadFile)
	app.Get("/v1/files/:id", handler.GetFile)
	app.Get("/v1/files/:id/content", handler.GetFile)
	app.Post("/v1/batches", handler.CreateBatch)
	app.Get("/v1/batches", handler.ListBatches)
	app.Get("/v1/batches/:id", handler.GetBatch)
	app.Post("/v1/batches/:id/cancel", handler.CancelBatch)
	app.Get("/v1/models", handler.Models)
	app.Get("/v1/models/*", handler.Model)
	app.Post("/v1/embeddings", handler.Embeddings)
	app.Post("/v1/images/generations", handler.ImageGenerations)
	app.Post("/v1/audio/speech", handler.AudioSpeech)
	app.Post("/v1/audio/transcriptions", handler.AudioTranscriptions)
	dash := dashboard.New(store, settings.Dashboard()).WithSettings(settings)
	dash.Proxies = auth.ParseTrustedProxies(cfg.TrustedProxies)
	dash.Register(app)

	printBanner(cfg)
	listenAddr, localOnly := cfg.ListenAddr()
	if localOnly {
		pterm.Warning.Printfln("no FitGuard key or no dashboard login is set, so FitGuard only accepts connections "+
			"from this machine (127.0.0.1:%d). Add keys and a login (`fitguard init`, the dashboard, or "+
			"`fitguard reset-dashboard-password`) and restart to serve other machines, or set %s=true if this "+
			"network is private. In Docker this makes the port unreachable from outside the container.", cfg.Port, config.AllowOpenEnv)
	}

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- app.Listen(listenAddr)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-serveErr:
		if err != nil {
			return fmt.Errorf("starting server on port %d: %w (is another process already using this port? "+
				"set a different `port:` in %s)", cfg.Port, err, configPath)
		}
		return nil
	case sig := <-sigCh:
		pterm.Println()
		pterm.Info.Printfln("received %s, shutting down (waiting up to 10s for in-flight requests)...", sig)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := app.ShutdownWithContext(ctx); err != nil {
			pterm.Warning.Printfln("error during shutdown: %v", err)
		}
		pterm.Success.Println("stopped")
		return nil
	}
}

// proxyHeader returns the header Fiber reads a client's real address
// from, or "" to use the raw peer address when no proxy is trusted.
func proxyHeader(trustedProxies []string) string {
	if len(trustedProxies) == 0 {
		return ""
	}
	return fiber.HeaderXForwardedFor
}

// maskRedisURL and maskDBURL make a connection address safe to log.
func maskRedisURL(raw string) string { return maskURL(raw, "[redis url]") }
func maskDBURL(raw string) string    { return maskURL(raw, "[database url]") }

// maskURL drops the user and password from a URL and blanks any query
// value whose name mentions a password or secret (?password=,
// ?sslpassword=). Anything that isn't a scheme://... URL, such as a
// Postgres "host=... password=..." keyword string, is replaced whole: it
// can't be masked reliably, so none of it is printed.
// uploadReadTimeout is how long an upload may take to arrive. A 25MB
// audio or batch file over a slow connection needs more than the 30
// seconds every other request gets.
const uploadReadTimeout = 10 * time.Minute

// uploadTimeouts gives the two upload endpoints uploadReadTimeout. Every
// other request keeps the short ReadTimeout that guards against slow
// senders holding connections open. A zero RequestConfig keeps the
// server's defaults, including the body limit.
func uploadTimeouts(h *fasthttp.RequestHeader) fasthttp.RequestConfig {
	path := string(h.RequestURI())
	if strings.HasPrefix(path, "/v1/audio/transcriptions") || strings.HasPrefix(path, "/v1/files") {
		return fasthttp.RequestConfig{ReadTimeout: uploadReadTimeout}
	}
	return fasthttp.RequestConfig{}
}

func maskURL(raw, placeholder string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return placeholder
	}
	u.User = nil
	if q := u.Query(); len(q) > 0 {
		for name := range q {
			lower := strings.ToLower(name)
			if strings.Contains(lower, "pass") || strings.Contains(lower, "secret") {
				q.Set(name, "xxxxx")
			}
		}
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// printBanner shows what is configured and where to connect.
func printBanner(cfg *config.Config) {
	pterm.DefaultBigText.WithLetters(pterm.NewLettersFromStringWithStyle("FitGuard", pterm.NewStyle(pterm.FgCyan))).Render()
	providers := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		providers = append(providers, name)
	}
	pterm.Info.Printfln("providers: %v", providers)
	pterm.Info.Printfln("cache: enabled=%v backend=%s", cfg.Cache.Enabled, cfg.Cache.Backend)
	if len(cfg.Users) > 0 {
		pterm.Info.Printfln("budgets configured for %d user(s)", len(cfg.Users))
	}
	pterm.Success.Printfln("listening on http://localhost:%d/v1", cfg.Port)
	pterm.Success.Printfln("dashboard at http://localhost:%d/dashboard", cfg.Port)
	pterm.Println()
}
