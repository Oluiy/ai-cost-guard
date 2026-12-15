// Package cli implements the fitguard commands. cmd/fitguard wires them to
// cobra; each command lives in its own file here.
//
// This file is the `fitguard init` wizard and `fitguard add-provider`.
// init_env.go holds what init writes for environment-variable setups, and
// prompt.go the input checks shared by the prompts.
package cli

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pterm/pterm"

	"github.com/Oluiy/ai-cost-guard/internal/auth"
	"github.com/Oluiy/ai-cost-guard/internal/config"
	"github.com/Oluiy/ai-cost-guard/internal/cost"
)

// generateKey returns a random virtual API key, in the same format as the
// keys the dashboard issues (config's generateKey).
func generateKey() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating key: %w", err)
	}
	return "sk-guard-" + hex.EncodeToString(b), nil
}

var providerDefaults = map[string]string{
	"openai":    "https://api.openai.com/v1",
	"anthropic": "https://api.anthropic.com/v1",
	"gemini":    "https://generativelanguage.googleapis.com/v1beta",
	"groq":      "https://api.groq.com/openai/v1",
	"together":  "https://api.together.xyz/v1",
}

// supportedProviders is the list offered by the setup wizard and
// `add-provider`, in the order shown.
var supportedProviders = []string{"openai", "anthropic", "gemini", "groq", "together"}

// promptForProviders asks which of options to add and reads an API key for
// each into cfg. init offers every provider; add-provider offers only the
// ones not configured yet.
func promptForProviders(cfg *config.Config, options []string) error {
	if len(options) == 0 {
		return fmt.Errorf("every supported provider is already configured")
	}

	selected, err := pterm.DefaultInteractiveMultiselect.
		WithOptions(options).
		WithDefaultText("Which providers do you want to route through fitguard?").
		Show()
	if err != nil {
		return err
	}
	if len(selected) == 0 {
		return fmt.Errorf("select at least one provider")
	}

	if cfg.Providers == nil {
		cfg.Providers = map[string]config.Provider{}
	}
	for _, name := range selected {
		key, err := pterm.DefaultInteractiveTextInput.
			WithMask("*").
			Show(fmt.Sprintf("API key for %s", name))
		if err != nil {
			return err
		}
		cfg.Providers[name] = config.Provider{APIKey: key, BaseURL: providerDefaults[name]}
	}
	return nil
}

// RunAddProvider adds one or more providers to an existing config,
// leaving everything else (keys, budgets, dashboard login) untouched.
func RunAddProvider(configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("run 'fitguard init' first, or check your config: %w", err)
	}
	if cfg.Pinned != nil {
		return fmt.Errorf("FitGuard is configured from environment variables here, so there is no file to add to: " +
			"set the provider's key (e.g. GROQ_API_KEY) in the environment and restart")
	}

	var available []string
	var existing []string
	for _, name := range supportedProviders {
		if _, ok := cfg.Providers[name]; ok {
			existing = append(existing, name)
			continue
		}
		available = append(available, name)
	}

	if len(existing) > 0 {
		pterm.Info.Printfln("Already configured: %s", strings.Join(existing, ", "))
	}
	if len(available) == 0 {
		pterm.Info.Println("Every supported provider is already configured. " +
			"To rotate a key, edit `providers:` in your config directly.")
		return nil
	}

	if err := promptForProviders(cfg, available); err != nil {
		return err
	}

	if err := config.Save(configPath, cfg); err != nil {
		return err
	}

	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)

	pterm.Success.Printfln("Wrote %s", configPath)
	pterm.Info.Printfln("Providers now configured: %s", strings.Join(names, ", "))
	pterm.Info.Printfln("Models you can now use as fallback: %s",
		strings.Join(cost.ChatModelsFor(names), ", "))
	pterm.Info.Println("Restart `fitguard run` for the new provider to take effect.")
	return nil
}

// RunInit walks the user through setup. It writes configPath, or
// fitguard.env next to it when FitGuard will run from environment
// variables.
func RunInit(configPath string) error {
	pterm.DefaultBigText.WithLetters(pterm.NewLettersFromStringWithStyle("FitGuard", pterm.NewStyle(pterm.FgCyan))).Render()
	pterm.Info.Println("Let's set up your cost-protected AI gateway.")
	pterm.Println()

	envMode, err := askDeployMode()
	if err != nil {
		return err
	}
	envPath := filepath.Join(filepath.Dir(configPath), "fitguard.env")
	existing := configPath
	if envMode {
		existing = envPath
	}

	if _, err := os.Stat(existing); err == nil {
		overwrite, err := pterm.DefaultInteractiveConfirm.
			WithDefaultValue(false).
			Show(fmt.Sprintf("%s already exists and will be overwritten, including any virtual API keys "+
				"in it, note that those aren't stored anywhere else, so copy them out first if you still need them. Continue?", existing))
		if err != nil {
			return err
		}
		if !overwrite {
			pterm.Info.Println("Cancelled — existing config left untouched.")
			return nil
		}
	}

	cfg := &config.Config{
		Port:      config.DefaultPort,
		DataDir:   ".",
		Providers: map[string]config.Provider{},
		Users:     map[string]config.Budget{},
		Keys:      map[string]string{},
	}

	if err := promptForProviders(cfg, supportedProviders); err != nil {
		return err
	}

	port, err := promptValidatedInt("Port to run fitguard on", config.DefaultPort, 1, 65535)
	if err != nil {
		return err
	}
	cfg.Port = port
	for _, w := range portWarnings(port) {
		pterm.Warning.Println(w)
	}

	enableCache, err := pterm.DefaultInteractiveConfirm.
		WithDefaultValue(true).
		Show("Enable response caching (saves ~40% on repeated prompts)?")
	if err != nil {
		return err
	}
	cfg.Cache.Enabled = enableCache
	cfg.Cache.Backend = "memory"
	cfg.Cache.TTL = 300

	if enableCache {
		// Explained on its own line so the question stays one line
		// long, like the others.
		pterm.Info.Println("Cached responses expire after a set time. The default 300s (5 min) suits " +
			"interactive apps; a scheduled job that repeats the same prompt hours apart needs a TTL " +
			"at least as long as its interval (6 hours = 21600) or it will never hit the cache.")
		ttl, err := promptValidatedInt("Cache TTL in seconds", 300, 1, 60*60*24*30)
		if err != nil {
			return err
		}
		cfg.Cache.TTL = ttl

		useRedis, err := pterm.DefaultInteractiveConfirm.
			WithDefaultValue(false).
			Show("Use Redis for the cache (recommended for multi-instance deployments)?")
		if err != nil {
			return err
		}
		if useRedis {
			redisURL, err := pterm.DefaultInteractiveTextInput.
				WithDefaultValue("redis://localhost:6379/0").
				Show("Redis URL")
			if err != nil {
				return err
			}
			cfg.Cache.Backend = "redis"
			cfg.Cache.RedisURL = redisURL
		}
	}

	pterm.Println()
	pterm.Info.Println("Now let's add budgeted users. Each one gets their own daily spend limit " +
		"and a virtual API key — callers authenticate to fitguard with that key (never your real " +
		"provider keys), so budgets can't be evaded just by sending a different name in a header.")

	var issued []issuedKey

	for {
		addUser, err := pterm.DefaultInteractiveConfirm.
			WithDefaultValue(len(issued) == 0).
			Show("Add a budgeted user?")
		if err != nil {
			return err
		}
		if !addUser && envMode && len(issued) == 0 {
			// FitGuard refuses to start from the environment with no key,
			// so don't write a file that can't run.
			pterm.Warning.Println("A server setup needs at least one key, or anyone who can reach it could use your provider keys with no limit. Add one now.")
			continue
		}
		if !addUser {
			break
		}

		userID, err := pterm.DefaultInteractiveTextInput.
			WithDefaultValue(fmt.Sprintf("user_%d", len(issued)+1)).
			Show("User id (for your own reference, e.g. a customer or service name)")
		if err != nil {
			return err
		}
		if envMode && strings.ContainsAny(userID, ":, ") {
			// FITGUARD_KEYS is "user:limit:key,..." so these would split it.
			pterm.Warning.Println("For a server setup the user id can't contain ':', ',' or spaces. Try again.")
			continue
		}

		limit, err := promptNonNegativeUSD(fmt.Sprintf("Daily budget in USD for %q (0 = unlimited)", userID), 5)
		if err != nil {
			return err
		}
		if limit == 0 && envMode {
			pterm.Warning.Println("Environment-variable setups need a daily budget above 0, so a key can never spend without limit. Try again.")
			continue
		}
		if limit == 0 {
			confirmUnlimited, err := pterm.DefaultInteractiveConfirm.
				WithDefaultValue(false).
				Show(fmt.Sprintf("You entered 0 — %q will have an UNLIMITED daily budget. Is that what you want?", userID))
			if err != nil {
				return err
			}
			if !confirmUnlimited {
				pterm.Info.Println("Skipped — try again with a non-zero amount.")
				continue
			}
		}

		key, err := generateKey()
		if err != nil {
			return err
		}

		cfg.Users[userID] = config.Budget{DailyLimitUSD: limit}
		cfg.Keys[key] = userID
		issued = append(issued, issuedKey{userID: userID, key: key, dailyUSD: limit})
	}

	if len(issued) == 0 {
		pterm.Warning.Println("No budgeted users configured — fitguard will run in single-tenant mode: " +
			"every caller shares one \"default\" identity with no authentication and no budget limit. " +
			"Fine for local/solo use; not for anything with multiple callers.")
	}

	if len(cfg.Providers) > 1 {
		pterm.Info.Println("You can configure automatic fallback models in config.yaml under `fallback:` " +
			"(e.g. try gpt-4o-mini or claude-haiku-4-5 if your primary model fails or rate-limits).")
	}

	pterm.Println()
	dashboardConfigured, adminPassword, err := setUpDashboardLogin(cfg, envMode)
	if err != nil {
		return err
	}

	if envMode {
		adminUser := ""
		if dashboardConfigured {
			adminUser = cfg.Dashboard.Users[0].Username
		}
		if err := os.WriteFile(envPath, []byte(envFileContent(cfg, issued, adminUser, adminPassword)), 0o600); err != nil {
			return fmt.Errorf("writing %s: %w", envPath, err)
		}
		// WriteFile keeps an existing file's mode, and this one holds keys.
		if err := os.Chmod(envPath, 0o600); err != nil {
			return fmt.Errorf("restricting %s to its owner: %w", envPath, err)
		}
		pterm.Success.Printfln("Wrote %s (no config file: FitGuard reads these variables at startup)", envPath)
		reportGitignore(filepath.Dir(envPath), filepath.Base(envPath), "fitguard.db*")
		pterm.DefaultBox.WithTitle("Next steps").Println(
			"1. Copy the variables in " + filepath.Base(envPath) + " into your platform's environment settings.\n" +
				"   Your app uses FITGUARD_URL and FITGUARD_KEY from the same list.\n\n" +
				"2. Run FitGuard there with:  fitguard run\n" +
				"   Inside your app's container, start it before your app (see the Docker guide).\n\n" +
				"3. To try it here first:  set -a; . ./" + filepath.Base(envPath) + "; set +a; fitguard run")
		return nil
	}

	if err := config.Save(configPath, cfg); err != nil {
		return err
	}

	pterm.Success.Printfln("Wrote %s", configPath)
	reportGitignore(filepath.Dir(configPath), filepath.Base(configPath), "fitguard.db*")
	pterm.Println()

	if len(issued) > 0 {
		pterm.Warning.Println("These virtual API keys won't be shown again — copy them now:")
		tableData := pterm.TableData{{"User", "Daily budget", "API key"}}
		for _, k := range issued {
			budgetLabel := fmt.Sprintf("$%.2f", k.dailyUSD)
			if k.dailyUSD == 0 {
				budgetLabel = "unlimited"
			}
			tableData = append(tableData, []string{k.userID, budgetLabel, k.key})
		}
		pterm.DefaultTable.WithHasHeader().WithData(tableData).Render()
		pterm.Println()
	}

	nextSteps := "fitguard run\n\nThen point your app at:\n" + fmt.Sprintf("  http://localhost:%d/v1", cfg.Port)
	if len(issued) > 0 {
		nextSteps += "\n\nAuthenticate with the issued key instead of your real provider key:\n" +
			fmt.Sprintf("  Authorization: Bearer %s", issued[0].key)
	}
	if dashboardConfigured {
		nextSteps += fmt.Sprintf("\n\nDashboard: http://localhost:%d/dashboard (log in with the account you just created)", cfg.Port)
	}
	pterm.DefaultBox.WithTitle("Next steps").Println(nextSteps)
	return nil
}

// setUpDashboardLogin optionally creates the one dashboard admin account.
// Skipping it leaves /dashboard open with no login, which every `fitguard
// run` warns about. With required set (server setups) it can't be skipped,
// because FitGuard refuses to start from the environment without a login.
// Returns whether an account was created, and its password.
func setUpDashboardLogin(cfg *config.Config, required bool) (bool, string, error) {
	pterm.Info.Println("Last step: protect the dashboard with a login, so spend and usage data " +
		"isn't visible to anyone who can reach the port — the same thing tools like Grafana and Coolify do.")

	setUp := true
	if !required {
		var err error
		setUp, err = pterm.DefaultInteractiveConfirm.
			WithDefaultValue(true).
			Show("Set up a dashboard login?")
		if err != nil {
			return false, "", err
		}
	}
	if !setUp {
		pterm.Warning.Println("Skipped — the dashboard will be reachable by anyone with no login. " +
			"Run `fitguard reset-dashboard-password` any time to add one.")
		return false, "", nil
	}

	username, err := pterm.DefaultInteractiveTextInput.
		WithDefaultValue("admin").
		Show("Dashboard username")
	if err != nil {
		return false, "", err
	}

	password, err := promptNewPassword(fmt.Sprintf("Password for %q", username))
	if err != nil {
		return false, "", err
	}

	passwordHash, err := auth.HashPassword(password)
	if err != nil {
		return false, "", err
	}
	sessionSecret, err := auth.GenerateSecret()
	if err != nil {
		return false, "", err
	}

	cfg.Dashboard = config.DashboardConfig{
		SessionSecret: sessionSecret,
		Users:         []config.DashboardUser{{Username: username, PasswordHash: passwordHash}},
	}
	// The plain password is only used by an environment-variable setup,
	// which has to carry it as FITGUARD_ADMIN_PASSWORD.
	return true, password, nil
}

// issuedKey is a virtual key created during init, shown once at the end.
type issuedKey struct {
	userID   string
	key      string
	dailyUSD float64
}

// reportGitignore keeps the files init just wrote out of git, and says so.
func reportGitignore(dir string, names ...string) {
	added, err := ensureGitignored(dir, names...)
	if err != nil {
		pterm.Warning.Printfln("Could not update .gitignore (%v). Make sure %s never gets committed: it holds secrets.", err, strings.Join(names, " and "))
		return
	}
	if len(added) > 0 {
		pterm.Info.Printfln("Added %s to %s, so these secrets can't be committed by accident.",
			strings.Join(added, " and "), filepath.Join(dir, ".gitignore"))
	}
}
