// Detects server-side tools (web search, code execution, MCP) in a request
// and counts their uses. These requests skip the cache, and their per-use
// fees are not priced yet.

package proxy

import "strings"

// serverToolsRequested reports whether a request asks the provider to run
// a tool on its own side, as opposed to a function the caller runs. Such a
// request matters twice:
//
//   - Its answer can change between calls (yesterday's web search is not
//     today's), so it must skip the cache.
//   - The provider bills each use apart from tokens (per search, per
//     container-hour), and FitGuard doesn't price those fees.
func serverToolsRequested(model string, parsed map[string]any) bool {
	if _, ok := parsed["web_search_options"]; ok {
		return true
	}
	lower := strings.ToLower(model)
	if strings.Contains(lower, "search-preview") || strings.Contains(lower, "compound") {
		return true
	}
	tools, _ := parsed["tools"].([]any)
	for _, t := range tools {
		m, _ := t.(map[string]any)
		if typ, _ := m["type"].(string); typ != "" && typ != "function" {
			return true
		}
	}
	return false
}

// serverToolUses is the tool-use count to log. The provider's own count
// wins. Otherwise a request that asked for server tools logs 1, meaning
// "used, count unknown". Anthropic and Gemini log 0: their adapters only
// forward function tools, so a server tool never runs there.
func serverToolUses(providerName string, requested bool, observed int) int {
	if observed > 0 {
		return observed
	}
	if requested && providerName != "anthropic" && providerName != "gemini" {
		return 1
	}
	return 0
}
