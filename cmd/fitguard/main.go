// Command fitguard runs a self-hostable AI gateway that speaks the OpenAI
// API and enforces per-user daily budgets.
//
// This file only declares the commands, their flags and help text. Each
// command's work is in internal/cli; a new command is a cobra.Command here
// plus a Run function there.
package main

import (
	"os"

	"github.com/pterm/pterm"
	"github.com/spf13/cobra"

	"github.com/Oluiy/ai-cost-guard/internal/cli"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	var configPath string

	root := &cobra.Command{
		Use:     "fitguard",
		Short:   "Self-hostable AI gateway that prevents runaway LLM bills.",
		Version: version,
		Long: "fitguard is a self-hostable, OpenAI-compatible proxy that sits between your app and " +
			"OpenAI/Anthropic/Gemini/Groq/Together, adding response caching, per-user daily budgets, " +
			"automatic fallback, and cost logging. \n Point your OpenAI SDK's baseURL at fitguard " +
			"instead of the provider directly; nothing else about your client code changes.\n\n" +
			"Run `fitguard init` to set it up: it writes a config.yaml for this machine, or the environment " +
			"variables for a server, hosting platform or your app's container. Then `fitguard run` to start it.\n\n" +
			"Full documentation: https://ai-cost-guard-ruddy.vercel.app",
		// Runtime failures (bad config, port in use) aren't usage
		// mistakes, so don't print the usage text for them. Errors are
		// printed once, below.
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVarP(&configPath, "config", "c", "config.yaml", "path to config file")

	initCmd := &cobra.Command{
		Use:   "init",
		Short: "Interactively create a config.yaml",
		Long: "Walks you through setting up fitguard: which providers to route through it, real " +
			"provider API keys, cache settings, and one or more budgeted users. Each budgeted user " +
			"gets a generated virtual API key (config.yaml's `keys:` section) — that's what your " +
			"app authenticates to fitguard with, never your real provider key.\n\n" +
			"Safe to re-run: if config.yaml already exists, you'll be asked to confirm before it's " +
			"overwritten (existing virtual keys aren't recoverable once that happens).",
		Example: "  fitguard init\n  fitguard init --config prod.yaml",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cli.RunInit(configPath)
		},
	}

	runCmd := &cobra.Command{
		Use:   "run",
		Short: "Start the fitguard proxy server",
		Long: "Loads config.yaml (or the path given by --config), starts the HTTP proxy, and blocks " +
			"until it's stopped. Ctrl+C (SIGINT) or SIGTERM triggers a graceful shutdown: fitguard " +
			"stops accepting new connections, waits up to 10s for in-flight requests to finish, " +
			"then exits.\n\n" +
			"The dashboard (live spend, cache hit rate, top expensive requests) is served alongside " +
			"the proxy at /dashboard.",
		Example: "  fitguard run\n  fitguard run --config prod.yaml",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cli.RunServer(configPath)
		},
	}

	resetPasswordCmd := &cobra.Command{
		Use:   "reset-dashboard-password",
		Short: "Set or reset the dashboard login",
		Long: "Sets the single dashboard admin account's username/password in config.yaml. Works " +
			"whether or not one already exists — use it to set up the dashboard login for the first " +
			"time if you skipped it during `fitguard init`, or to recover if you've forgotten the " +
			"password. Doesn't require fitguard to be running, or the current password to be known; " +
			"that's the point, it's the recovery path. Invalidates any existing dashboard session.",
		Example: "  fitguard reset-dashboard-password\n  fitguard reset-dashboard-password --config prod.yaml",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cli.RunResetDashboardPassword(configPath)
		},
	}

	addProviderCmd := &cobra.Command{
		Use:   "add-provider",
		Short: "Add one or more providers to an existing config",
		Long: "Interactively adds providers (openai, anthropic, gemini, groq, together) to an " +
			"existing config.yaml, prompting for each API key. Everything else — virtual keys, " +
			"budgets, the dashboard login — is left untouched.\n\n" +
			"Adding a provider also widens which models are valid in `fallback:`, since a fallback " +
			"model is only accepted if the provider that serves it is configured.",
		Example: "  fitguard add-provider\n  fitguard add-provider --config prod.yaml",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cli.RunAddProvider(configPath)
		},
	}

	var importFrom string
	var importForce bool
	importCmd := &cobra.Command{
		Use:   "import-history",
		Short: "Copy request history from a SQLite file into the configured database",
		Long: "Copies the request log from a SQLite fitguard.db into the database the config points at " +
			"(normally Postgres), keeping every row's original timestamp, so switching to Postgres doesn't " +
			"reset your dashboard. The SQLite file is only read. Refuses to run into a database that already " +
			"has history, since a second run would double-count it.",
		Example: "  fitguard import-history --from ./data/fitguard.db --config prod.yaml",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cli.RunImportHistory(configPath, importFrom, importForce)
		},
	}
	importCmd.Flags().StringVar(&importFrom, "from", "", "path to the SQLite fitguard.db (default: <data_dir>/fitguard.db)")
	importCmd.Flags().BoolVar(&importForce, "force", false, "import even if the destination already has request rows")

	var migratePrintSQL bool
	var migrateSchema, migrateGrantTo string
	migrateCmd := &cobra.Command{
		Use:   "migrate",
		Short: "Create or upgrade FitGuard's database tables without starting it",
		Long: "FitGuard creates and upgrades its own tables on every start, whatever stack the application " +
			"around it uses, so this is rarely needed. Use it when FitGuard's database user may read and write " +
			"but not create tables: run it once with a user that can, or print the SQL with --print-sql for a " +
			"database administrator to run (Postgres). After that, FitGuard starts without needing to create anything.",
		Example: "  fitguard migrate\n" +
			"  fitguard migrate --print-sql --schema fitguard --grant-to fitguard_app > fitguard.sql",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cli.RunMigrate(configPath, migratePrintSQL, migrateSchema, migrateGrantTo)
		},
	}
	migrateCmd.Flags().BoolVar(&migratePrintSQL, "print-sql", false, "print the Postgres SQL instead of running it")
	migrateCmd.Flags().StringVar(&migrateSchema, "schema", "", "with --print-sql: FitGuard's schema (default: from the config, else the database default)")
	migrateCmd.Flags().StringVar(&migrateGrantTo, "grant-to", "", "with --print-sql: also give this database user read and write access")

	root.AddCommand(initCmd, runCmd, resetPasswordCmd, addProviderCmd, importCmd, migrateCmd)

	if err := root.Execute(); err != nil {
		pterm.Error.Println(err)
		os.Exit(1)
	}
}
