// The dashboard session cookie: setting, clearing and checking it. The
// cookie is HttpOnly, SameSite=Lax and limited to /dashboard. Lax keeps it
// off POST and PUT requests started by other sites, which is the CSRF
// protection for dashboard writes.

package auth

import (
	"time"

	"github.com/gofiber/fiber/v2"
)

// CookieName is the session cookie the dashboard reads/writes.
const CookieName = "fitguard_session"

// secureCookies reports whether the session cookie should carry Secure.
// c.Protocol() follows X-Forwarded-Proto, so behind a TLS-terminating
// proxy it says "https" although FitGuard itself speaks plain HTTP. With
// no trusted proxies set, any caller can claim https. That is harmless: it
// only makes the caller's own cookie stricter.
func secureCookies(c *fiber.Ctx) bool {
	return c.Protocol() == "https"
}

// SetSessionCookie logs username in on the response. ttl controls how
// long the session lasts; use SessionTTL to resolve it from config.
func SetSessionCookie(c *fiber.Ctx, secret, username string, ttl time.Duration) {
	c.Cookie(&fiber.Cookie{
		Name:     CookieName,
		Value:    NewSessionToken(secret, username, ttl),
		Expires:  time.Now().Add(ttl),
		HTTPOnly: true,
		Secure:   secureCookies(c),
		SameSite: fiber.CookieSameSiteLaxMode,
		Path:     "/dashboard",
	})
}

// ClearSessionCookie logs the caller out. The attributes must match
// SetSessionCookie's, or the browser sees a different cookie and the
// session survives the logout.
func ClearSessionCookie(c *fiber.Ctx) {
	c.Cookie(&fiber.Cookie{
		Name:     CookieName,
		Value:    "",
		Expires:  time.Now().Add(-time.Hour),
		HTTPOnly: true,
		Secure:   secureCookies(c),
		SameSite: fiber.CookieSameSiteLaxMode,
		Path:     "/dashboard",
	})
}

// Authenticated reports whether the request carries a valid, unexpired
// session cookie for one of validUsernames. Checking the name means a
// deleted account's sessions stop working even with the same secret.
func Authenticated(c *fiber.Ctx, secret string, validUsernames map[string]bool) bool {
	username, ok := VerifySessionToken(secret, c.Cookies(CookieName))
	return ok && validUsernames[username]
}

// RequireJSON guards JSON and SSE data routes: an unauthenticated request
// gets a JSON 401 rather than a redirect to the login page.
func RequireJSON(secret string, validUsernames map[string]bool) fiber.Handler {
	return func(c *fiber.Ctx) error {
		if !Authenticated(c, secret, validUsernames) {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
				"error": fiber.Map{"message": "login required", "type": "unauthorized"},
			})
		}
		return c.Next()
	}
}
