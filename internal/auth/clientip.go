// The caller's real address behind reverse proxies, for the login rate
// limiter. To change which proxies are believed, set trusted_proxies.

package auth

import (
	"net/netip"
	"strings"

	"github.com/gofiber/fiber/v2"
)

// TrustedProxies is a parsed trusted_proxies list: addresses and CIDR
// ranges of the reverse proxies in front of FitGuard.
type TrustedProxies []netip.Prefix

// ParseTrustedProxies turns "10.0.0.1" and "10.0.0.0/8" style entries
// into ranges. Entries that don't parse are skipped; config validation
// reports them.
func ParseTrustedProxies(entries []string) TrustedProxies {
	var out TrustedProxies
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if p, err := netip.ParsePrefix(e); err == nil {
			out = append(out, p.Masked())
		} else if a, err := netip.ParseAddr(e); err == nil {
			out = append(out, netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen()))
		}
	}
	return out
}

func (t TrustedProxies) contains(raw string) bool {
	a, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	a = a.Unmap()
	for _, p := range t {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// ClientIP returns the address to rate-limit a request by.
//
// A proxy like nginx appends to X-Forwarded-For whatever the caller sent,
// so the leftmost entry (what Fiber's c.IP() returns) is the caller's own
// choice: sending a new fake one per request would give unlimited login
// attempts. The rightmost entry that is not one of our proxies is the
// first address a trusted proxy actually saw, so that is the one used.
// With no trusted proxies, or a direct connection, it is the peer address.
func ClientIP(c *fiber.Ctx, trusted TrustedProxies) string {
	peer := c.Context().RemoteIP().String()
	if len(trusted) == 0 || !trusted.contains(peer) {
		return peer
	}
	hops := strings.Split(c.Get(fiber.HeaderXForwardedFor), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(hops[i])
		if _, err := netip.ParseAddr(hop); err != nil {
			// A garbled entry can't be trusted or skipped past.
			return peer
		}
		if !trusted.contains(hop) {
			return hop
		}
	}
	return peer
}
