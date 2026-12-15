// Dashboard login, logout and "who am I". Sessions are signed cookies
// from internal/auth; accounts come from the live dashboard settings.

package dashboard

import (
	"crypto/subtle"

	"github.com/gofiber/fiber/v2"

	"github.com/Oluiy/ai-cost-guard/internal/auth"
)

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// Login checks a username and password against the dashboard accounts and
// sets a session cookie on success.
func (h *Handler) Login(c *fiber.Ctx) error {
	var req loginRequest
	if err := c.BodyParser(&req); err != nil {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": fiber.Map{"message": "invalid request", "type": "invalid_request_error"},
		})
	}

	// Always run one password comparison, even for an unknown username,
	// so response time doesn't reveal which usernames exist.
	var (
		hash     string
		username string
		found    bool
	)
	d := h.dash()
	for _, u := range d.Users {
		if subtle.ConstantTimeCompare([]byte(u.Username), []byte(req.Username)) == 1 {
			hash, username, found = u.PasswordHash, u.Username, true
		}
	}

	if auth.VerifyPasswordConstantTime(hash, found, req.Password) {
		auth.SetSessionCookie(c, d.SessionSecret, username, auth.SessionTTL(d.SessionTTLHours))
		return c.JSON(fiber.Map{"ok": true})
	}

	return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
		"error": fiber.Map{"message": "incorrect username or password", "type": "invalid_credentials"},
	})
}

// Logout clears the session cookie.
func (h *Handler) Logout(c *fiber.Ctx) error {
	auth.ClearSessionCookie(c)
	return c.JSON(fiber.Map{"ok": true})
}

// Whoami tells the dashboard who is logged in, or that no login is
// configured.
func (h *Handler) Whoami(c *fiber.Ctx) error {
	if !h.requiresLogin() {
		return c.JSON(fiber.Map{"auth_enabled": false})
	}
	username, _ := c.Locals("dashboard_user").(string)
	return c.JSON(fiber.Map{"auth_enabled": true, "username": username})
}
