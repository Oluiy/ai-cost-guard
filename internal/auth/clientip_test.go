package auth

import (
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v2"
)

// Behind nginx ($proxy_add_x_forwarded_for appends), the caller controls
// everything left of what nginx added. Rotating a fake leftmost address
// must not give a fresh rate-limit bucket.
func TestClientIP_IgnoresCallerChosenForwardedEntries(t *testing.T) {
	// The test request's peer is 0.0.0.0, so trusting it makes it "nginx".
	trusted := ParseTrustedProxies([]string{"10.0.0.0/8", "0.0.0.0"})
	app := fiber.New()
	var got []string
	app.Get("/", func(c *fiber.Ctx) error {
		got = append(got, ClientIP(c, trusted))
		return nil
	})
	for _, xff := range []string{"6.6.6.6, 203.0.113.9", "7.7.7.7, 203.0.113.9"} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("X-Forwarded-For", xff)
		if _, err := app.Test(req); err != nil {
			t.Fatal(err)
		}
	}
	if got[0] != "203.0.113.9" || got[1] != "203.0.113.9" {
		t.Fatalf("got %v, want 203.0.113.9 both times whatever the caller sent first", got)
	}
}

func TestClientIP_NoTrustedProxiesUsesThePeer(t *testing.T) {
	app := fiber.New()
	var got string
	app.Get("/", func(c *fiber.Ctx) error { got = ClientIP(c, nil); return nil })
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Forwarded-For", "6.6.6.6")
	if _, err := app.Test(req); err != nil {
		t.Fatal(err)
	}
	if got == "6.6.6.6" {
		t.Fatal("a forwarded header was believed with no trusted proxies")
	}
}
