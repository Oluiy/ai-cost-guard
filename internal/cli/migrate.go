// `fitguard migrate`: create or upgrade FitGuard's tables without starting
// the server, or print the Postgres SQL for a database administrator. The
// migrations themselves live in internal/logging.

package cli

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/pterm/pterm"

	"github.com/Oluiy/ai-cost-guard/internal/config"
	"github.com/Oluiy/ai-cost-guard/internal/logging"
)

// RunMigrate creates or upgrades FitGuard's tables without starting the
// server. `fitguard run` does the same on every start, so this is only for
// a database user that may not create tables: run it once as a user that
// can, or hand the --print-sql output to the database administrator.
// schema and grantTo only apply with printSQL.
func RunMigrate(configPath string, printSQL bool, schema, grantTo string) error {
	if printSQL {
		// Works without a config, for an administrator who only has the
		// binary: the schema comes from the flag, else from the config if
		// it loads.
		if schema == "" {
			if cfg, err := config.Load(configPath); err == nil && cfg.Storage.IsPostgres() {
				schema = cfg.Storage.PostgresSchema
			}
		}
		script, err := logging.PostgresMigrationSQL(schema, grantTo)
		if err != nil {
			return err
		}
		// Plain stdout, no styling, so it can be piped into psql.
		fmt.Print(script)
		return nil
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("run 'fitguard init' first, or check your config: %w", err)
	}
	var store *logging.Store
	where := ""
	if cfg.Storage.IsPostgres() {
		where = "postgres @ " + maskDBURL(cfg.Storage.PostgresDSN())
		store, err = logging.OpenPostgres(cfg.Storage.PostgresDSN())
	} else {
		path := filepath.Join(cfg.DataDir, "fitguard.db")
		where = path
		store, err = logging.Open(path)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", where, err)
	}
	defer store.Close()
	v, err := store.AppliedSchemaVersion(context.Background())
	if err != nil {
		return err
	}
	pterm.Success.Printfln("%s is up to date (schema step %d of %d).", where, v, logging.SchemaVersion)
	return nil
}
