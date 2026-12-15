// Package dashboard serves the cost dashboard: embedded HTML, JS and CSS
// from static/, plus JSON, CSV and SSE endpoints. Routes are listed in
// Register. With no dashboard login configured, every route is open.
// Overview data is in snapshot.go, the request log and report in
// requests.go, live settings in settings.go.
package dashboard

import (
	"embed"
	"io/fs"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/limiter"

	"github.com/Oluiy/ai-cost-guard/internal/auth"
	"github.com/Oluiy/ai-cost-guard/internal/config"
	"github.com/Oluiy/ai-cost-guard/internal/logging"
)

//go:embed static
var staticFS embed.FS

// Handler serves the dashboard UI and its JSON/SSE data feeds.
type Handler struct {
	Store *logging.Store
	// Cfg is the dashboard login at startup. It is only used when Live is
	// nil.
	Cfg config.DashboardConfig
	// Live enables the settings endpoints. When nil they answer 501.
	Live *config.Settings
	// Proxies are the trusted_proxies, used to find the caller's real
	// address for the login rate limiter.
	Proxies auth.TrustedProxies
}

// New returns a Handler with no live settings. See WithSettings.
func New(store *logging.Store, cfg config.DashboardConfig) *Handler {
	return &Handler{Store: store, Cfg: cfg}
}

// dash returns the current dashboard login settings. It reads the live
// copy when there is one, so a password reset or a new operator takes
// effect without a restart.
func (h *Handler) dash() config.DashboardConfig {
	if h.Live != nil {
		return h.Live.Dashboard()
	}
	return h.Cfg
}

func usernameSet(d config.DashboardConfig) map[string]bool {
	valid := make(map[string]bool, len(d.Users))
	for _, u := range d.Users {
		valid[u.Username] = true
	}
	return valid
}

// WithSettings enables the live-settings endpoints on h.
func (h *Handler) WithSettings(live *config.Settings) *Handler {
	h.Live = live
	return h
}

// requiresLogin reports whether a dashboard login is set up. If not,
// anyone who can reach the port can use the dashboard, settings included.
func (h *Handler) requiresLogin() bool {
	return len(h.dash().Users) > 0
}

// Register mounts the dashboard routes on app.
func (h *Handler) Register(app *fiber.App) {
	app.Get("/dashboard", h.Index)
	app.Get("/dashboard/api/data", h.requireAuth, h.Data)
	app.Get("/dashboard/api/requests", h.requireAuth, h.Requests)
	app.Get("/dashboard/api/report", h.requireAuth, h.Report)
	app.Get("/dashboard/api/whoami", h.requireAuth, h.Whoami)
	app.Get("/dashboard/api/settings", h.requireAuth, h.Settings)
	app.Put("/dashboard/api/settings", h.requireAuth, h.UpdateSettings)
	app.Get("/dashboard/events", h.requireAuth, h.Events)

	// 5 attempts a minute per source IP, so the public login page isn't a
	// free password-guessing endpoint.
	app.Post("/dashboard/login", limiter.New(limiter.Config{
		Max:          5,
		Expiration:   time.Minute,
		KeyGenerator: func(c *fiber.Ctx) string { return auth.ClientIP(c, h.Proxies) },
	}), h.Login)
	app.Post("/dashboard/logout", h.Logout)

	assets, err := fs.Sub(staticFS, "static")
	if err == nil {
		app.Get("/dashboard/css/*", staticHandler(assets, "css"))
		app.Get("/dashboard/js/*", staticHandler(assets, "js"))
	}
}

// requireAuth answers 401, not a redirect, because its routes are called
// by scripts. It stores the username in c.Locals for Whoami. For SSE it
// only checks at connect time.
func (h *Handler) requireAuth(c *fiber.Ctx) error {
	if !h.requiresLogin() {
		return c.Next()
	}
	d := h.dash()
	username, ok := auth.VerifySessionToken(d.SessionSecret, c.Cookies(auth.CookieName))
	if !ok || !usernameSet(d)[username] {
		return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
			"error": fiber.Map{"message": "login required", "type": "unauthorized"},
		})
	}
	c.Locals("dashboard_user", username)
	return c.Next()
}

// staticHandler serves one folder of embedded assets under
// /dashboard/<dir>/. It is public: CSS and JS hold no secrets, and the
// login page needs them before anyone has logged in.
func staticHandler(assets fs.FS, dir string) fiber.Handler {
	return func(c *fiber.Ctx) error {
		name := dir + "/" + c.Params("*")
		b, err := fs.ReadFile(assets, name)
		if err != nil {
			return c.SendStatus(fiber.StatusNotFound)
		}
		switch {
		case dir == "css":
			c.Set("Content-Type", "text/css; charset=utf-8")
		case dir == "js":
			c.Set("Content-Type", "text/javascript; charset=utf-8")
		}
		return c.Send(b)
	}
}

// Index serves the login page when a login is configured and the caller
// isn't logged in, and the dashboard otherwise.
func (h *Handler) Index(c *fiber.Ctx) error {
	page := "static/index.html"
	if d := h.dash(); len(d.Users) > 0 && !auth.Authenticated(c, d.SessionSecret, usernameSet(d)) {
		page = "static/login.html"
	}
	b, err := staticFS.ReadFile(page)
	if err != nil {
		return err
	}
	c.Set("Content-Type", "text/html; charset=utf-8")
	return c.Send(b)
}

// snapshotQueryTimeout bounds each dashboard query, so a stuck database
// can't hang a request or the SSE loop.
const snapshotQueryTimeout = 5 * time.Second
