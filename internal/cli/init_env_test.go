package cli

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Oluiy/ai-cost-guard/internal/config"
)

// The file init writes must start FitGuard as-is: what it writes and what
// environment-only mode reads can't drift apart.
func TestEnvFileContent_LoadsBackAsTheSameSetup(t *testing.T) {
	cfg := &config.Config{
		Port:      8787,
		Providers: map[string]config.Provider{"openai": {APIKey: "sk-real-openai"}, "groq": {APIKey: "gsk-real"}},
		Cache:     config.CacheConfig{Enabled: true, TTL: 21600, Backend: "memory"},
	}
	for name, users := range map[string][]issuedKey{
		"one user":   {{userID: "Israel", key: "sk-guard-one", dailyUSD: 10}},
		"many users": {{userID: "a", key: "sk-guard-a", dailyUSD: 1.5}, {userID: "b", key: "sk-guard-b", dailyUSD: 20}},
	} {
		t.Run(name, func(t *testing.T) {
			content := envFileContent(cfg, users, "admin", "a-password-1")
			for _, n := range []string{"OPENAI_API_KEY", "GROQ_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY", "TOGETHER_API_KEY"} {
				t.Setenv(n, "")
				t.Setenv("FITGUARD_"+n, "")
			}
			for _, n := range []string{"FITGUARD_CONFIG", "PORT", "DATABASE_URL", "REDIS_URL", "FITGUARD_KEY", "FITGUARD_KEYS", "FITGUARD_KEY_USER", "FITGUARD_DAILY_LIMIT_USD", "FITGUARD_CACHE", "FITGUARD_CACHE_TTL_SECONDS"} {
				t.Setenv(n, "")
			}
			for _, line := range strings.Split(content, "\n") {
				if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
					t.Setenv(k, v)
				}
			}
			got, err := config.Load(filepath.Join(t.TempDir(), "config.yaml"))
			if err != nil {
				t.Fatalf("%v\n%s", err, content)
			}
			if got.Providers["openai"].APIKey != "sk-real-openai" || got.Providers["groq"].APIKey != "gsk-real" || got.Port != 8787 || got.Cache.TTL != 21600 {
				t.Fatalf("got %+v", got)
			}
			for _, u := range users {
				if got.Keys[u.key] != u.userID || got.Users[u.userID].DailyLimitUSD != u.dailyUSD {
					t.Errorf("%s lost: keys=%v users=%v", u.userID, got.Keys, got.Users)
				}
			}
			if len(got.Dashboard.Users) != 1 || got.Dashboard.Users[0].Username != "admin" {
				t.Errorf("dashboard login lost")
			}
		})
	}
}

func TestEnsureGitignored(t *testing.T) {
	plain := t.TempDir()
	if added, _ := ensureGitignored(plain, "fitguard.env"); added != nil {
		t.Fatal("outside a git repo, nothing should be written")
	}

	repo := t.TempDir()
	os.Mkdir(filepath.Join(repo, ".git"), 0o755)
	sub := filepath.Join(repo, "backend")
	os.Mkdir(sub, 0o755)
	os.WriteFile(filepath.Join(sub, ".gitignore"), []byte("*.pyc\nconfig.yaml"), 0o644)
	added, err := ensureGitignored(sub, "config.yaml", "fitguard.db*")
	if err != nil || len(added) != 1 || added[0] != "fitguard.db*" {
		t.Fatalf("added %v err %v", added, err)
	}
	b, _ := os.ReadFile(filepath.Join(sub, ".gitignore"))
	if !strings.Contains(string(b), "config.yaml\n# FitGuard") || !strings.HasSuffix(string(b), "fitguard.db*\n") {
		t.Fatalf("got:\n%s", b)
	}
	if again, _ := ensureGitignored(sub, "config.yaml", "fitguard.db*"); again != nil {
		t.Fatalf("second run added %v", again)
	}
}

func TestPortWarnings(t *testing.T) {
	if w := portWarnings(8000); len(w) == 0 || !strings.Contains(w[0], "uvicorn") {
		t.Errorf("8000: %v", w)
	}
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	busy := l.Addr().(*net.TCPAddr).Port
	if w := portWarnings(busy); len(w) == 0 || !strings.Contains(w[len(w)-1], "already using") {
		t.Errorf("busy port %s: %v", strconv.Itoa(busy), w)
	}
}
