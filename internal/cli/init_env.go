// The parts of `fitguard init` that decide where FitGuard runs and, for a
// server or platform, write fitguard.env instead of a config file. Also
// port and .gitignore checks shared by both setups. The variable names
// written here must match what internal/config/envmode.go reads.

package cli

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/pterm/pterm"

	"github.com/Oluiy/ai-cost-guard/internal/config"
)

// Where FitGuard will run decides what init writes. A config file is wrong
// on a hosting platform (no writable disk, secrets belong in its settings)
// and inside an app repo (one `git add .` from being published).
const (
	modeFile = "On this machine (writes a config file)"
	modeEnv  = "On a server, hosting platform or inside my app's container (writes environment variables, no config file)"
)

// askDeployMode reports whether init should write environment variables
// rather than a config file.
func askDeployMode() (envMode bool, err error) {
	choice, err := pterm.DefaultInteractiveSelect.
		WithOptions([]string{modeFile, modeEnv}).
		WithDefaultOption(modeFile).
		Show("Where will FitGuard run?")
	if err != nil {
		return false, err
	}
	return choice == modeEnv, nil
}

// commonAppPorts are ports other servers default to. FitGuard on one of
// them collides with the app it sits in front of.
var commonAppPorts = map[int]string{
	3000: "Node/Next.js/Rails", 5000: "Flask", 8000: "uvicorn/Django/FastAPI", 8080: "many Java and Go servers",
}

// portWarnings explains why a chosen port may not work. The "in use" check
// only looks at this machine.
func portWarnings(port int) []string {
	var out []string
	if who, ok := commonAppPorts[port]; ok {
		out = append(out, fmt.Sprintf("Port %d is the default for %s. If your app uses it too, the two will collide; "+
			"FitGuard's own default, %d, avoids that.", port, who, config.DefaultPort))
	}
	if l, err := net.Listen("tcp", ":"+strconv.Itoa(port)); err != nil {
		out = append(out, fmt.Sprintf("Something on this machine is already using port %d right now.", port))
	} else {
		l.Close()
	}
	return out
}

// ensureGitignored adds names to the .gitignore next to them, when that
// directory is inside a git repository. It reports what it added. Only
// exact lines count as present, so a wider pattern like *.env still gets
// the name added.
func ensureGitignored(dir string, names ...string) ([]string, error) {
	if !insideGitRepo(dir) {
		return nil, nil
	}
	path := filepath.Join(dir, ".gitignore")
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	have := map[string]bool{}
	for _, line := range strings.Split(string(existing), "\n") {
		have[strings.TrimSpace(line)] = true
	}
	var add []string
	for _, n := range names {
		if !have[n] && !have["/"+n] {
			add = append(add, n)
		}
	}
	if len(add) == 0 {
		return nil, nil
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	prefix := ""
	if len(existing) > 0 && !strings.HasSuffix(string(existing), "\n") {
		prefix = "\n"
	}
	_, err = fmt.Fprintf(f, "%s# FitGuard: holds secrets and request history\n%s\n", prefix, strings.Join(add, "\n"))
	return add, err
}

// insideGitRepo looks for a .git entry in dir and every parent.
func insideGitRepo(dir string) bool {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	for {
		if _, err := os.Stat(filepath.Join(abs, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return false
		}
		abs = parent
	}
}

// envFileContent renders the answers as environment variables for
// environment-only mode. Every budget is above 0: that format has no
// unlimited keys. Values are written unquoted, as Docker's --env-file
// expects.
func envFileContent(cfg *config.Config, users []issuedKey, adminUser, adminPassword string) string {
	var b strings.Builder
	line := func(k, v string) { fmt.Fprintf(&b, "%s=%s\n", k, v) }

	b.WriteString("# FitGuard configuration. Paste these into your platform's environment settings\n")
	b.WriteString("# (Render: Environment; Railway: Variables; Docker: --env-file fitguard.env).\n")
	b.WriteString("# Keep this file secret: it holds your provider keys.\n\n")

	names := make([]string, 0, len(cfg.Providers))
	for n := range cfg.Providers {
		names = append(names, n)
	}
	sort.Strings(names)
	b.WriteString("# Provider keys\n")
	for _, n := range names {
		line("FITGUARD_"+strings.ToUpper(n)+"_API_KEY", cfg.Providers[n].APIKey)
	}

	b.WriteString("\n# Where FitGuard listens. Your app calls FITGUARD_URL; if FitGuard runs as its own\n")
	b.WriteString("# service, change it to that service's address.\n")
	line("FITGUARD_PORT", strconv.Itoa(cfg.Port))
	line("FITGUARD_URL", fmt.Sprintf("http://127.0.0.1:%d/v1", cfg.Port))

	b.WriteString("\n# Who may call FitGuard, and their daily budget in USD\n")
	if len(users) == 1 {
		line("FITGUARD_KEY", users[0].key)
		line("FITGUARD_KEY_USER", users[0].userID)
		line("FITGUARD_DAILY_LIMIT_USD", strconv.FormatFloat(users[0].dailyUSD, 'f', -1, 64))
	} else if len(users) > 1 {
		entries := make([]string, len(users))
		for i, u := range users {
			entries[i] = fmt.Sprintf("%s:%s:%s", u.userID, strconv.FormatFloat(u.dailyUSD, 'f', -1, 64), u.key)
		}
		line("FITGUARD_KEYS", strings.Join(entries, ","))
	}

	b.WriteString("\n# Cache\n")
	if !cfg.Cache.Enabled {
		line("FITGUARD_CACHE", "off")
	} else {
		line("FITGUARD_CACHE_TTL_SECONDS", strconv.Itoa(cfg.Cache.TTL))
		if cfg.Cache.Backend == "redis" {
			line("FITGUARD_REDIS_URL", cfg.Cache.RedisURL)
		}
	}

	if adminPassword != "" {
		b.WriteString("\n# Dashboard login\n")
		line("FITGUARD_ADMIN_USER", adminUser)
		line("FITGUARD_ADMIN_PASSWORD", adminPassword)
	}

	b.WriteString("\n# Where FitGuard keeps history and settings. Without this, a local file is used,\n")
	b.WriteString("# which most platforms wipe on every redeploy. Give FitGuard its own Postgres\n")
	b.WriteString("# database, not your app's: your app's migration tool could delete FitGuard's tables.\n")
	b.WriteString("# FITGUARD_DATABASE_URL=postgres://user:password@host:5432/fitguard\n")
	return b.String()
}
