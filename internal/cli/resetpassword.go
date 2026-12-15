// `fitguard reset-dashboard-password`: the recovery path for the dashboard
// login. It needs neither the old password nor a running server, and
// writes to the config file or the database, wherever settings live.

package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/pterm/pterm"

	"github.com/Oluiy/ai-cost-guard/internal/auth"
	"github.com/Oluiy/ai-cost-guard/internal/config"
	"github.com/Oluiy/ai-cost-guard/internal/logging"
)

// RunResetDashboardPassword sets or resets the dashboard admin account in
// configPath, or in the database when settings live there (postgres, or
// storage.state: database). It also works as first-time setup when init
// skipped the login. Other dashboard accounts are removed.
func RunResetDashboardPassword(configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("run 'fitguard init' first, or check your config: %w", err)
	}

	defaultUsername := "admin"
	if len(cfg.Dashboard.Users) > 0 {
		defaultUsername = cfg.Dashboard.Users[0].Username
	}

	username, err := pterm.DefaultInteractiveTextInput.
		WithDefaultValue(defaultUsername).
		Show("Dashboard username")
	if err != nil {
		return err
	}

	password, err := promptNewPassword(fmt.Sprintf("New password for %q", username))
	if err != nil {
		return err
	}

	passwordHash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}

	// A new secret on every reset, so the change also signs out every
	// existing session.
	sessionSecret, err := auth.GenerateSecret()
	if err != nil {
		return err
	}

	cfg.Dashboard = config.DashboardConfig{
		SessionSecret:   sessionSecret,
		SessionTTLHours: cfg.Dashboard.SessionTTLHours,
		Users:           []config.DashboardUser{{Username: username, PasswordHash: passwordHash}},
	}

	if cfg.Storage.StateInDatabase() {
		if err := saveDashboardToDatabase(configPath, cfg); err != nil {
			return err
		}
	} else if err := config.Save(configPath, cfg); err != nil {
		return err
	}

	pterm.Success.Printfln("Dashboard password set for %q. Any previous password no longer works.", username)
	return nil
}

// saveDashboardToDatabase writes the new login into the stored settings. A
// running server picks it up on its next reload, within 30 seconds.
func saveDashboardToDatabase(configPath string, cfg *config.Config) error {
	var store *logging.Store
	var err error
	if cfg.Storage.IsPostgres() {
		store, err = logging.OpenPostgres(cfg.Storage.PostgresDSN())
		if err != nil {
			return fmt.Errorf("connecting to postgres at %s: %w", maskDBURL(cfg.Storage.PostgresURL), err)
		}
	} else {
		if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
			return fmt.Errorf("creating data_dir %q: %w", cfg.DataDir, err)
		}
		store, err = logging.Open(filepath.Join(cfg.DataDir, "fitguard.db"))
		if err != nil {
			return err
		}
	}
	defer store.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Attach first, so the stored budgets and keys are loaded rather than
	// overwritten by the config file's copy. Attaching can replace
	// cfg's login too, so set the new one again afterwards.
	want := cfg.Dashboard
	settings := config.NewSettings(configPath, cfg)
	if _, err := settings.AttachStore(ctx, store); err != nil {
		return err
	}
	return settings.ReplaceDashboard(want)
}
