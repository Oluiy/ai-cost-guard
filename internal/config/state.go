// The storage: section (which database, where settings live) and State,
// the settings as one value that can be saved to the database. A new
// runtime setting needs a field on State plus a line in State() and in
// applyState.

package config

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// StorageConfig says where FitGuard keeps its data. It covers two
// separate things:
//
//   - Backend: where the request log (what the dashboard charts) is kept.
//     "sqlite" is a local file; "postgres" survives redeploys on hosts
//     with no persistent disk and is shared by every instance.
//   - State: where the settings that change at runtime live (dashboard
//     logins, virtual keys, budgets, fallback list, cache settings).
//     "database" keeps them next to the request log, because a hosting
//     platform can't write config.yaml and a change saved there would be
//     lost on the next deploy. config.yaml then only seeds them once.
type StorageConfig struct {
	Backend     string `yaml:"backend,omitempty"`      // "sqlite" (default) or "postgres"
	PostgresURL string `yaml:"postgres_url,omitempty"` // postgres://user:pass@host/db; reference it as ${DATABASE_URL}
	State       string `yaml:"state,omitempty"`        // "config" (default with sqlite) or "database" (always with postgres)
	// PostgresSchema puts FitGuard's tables in their own schema, for a
	// database shared with an app. The app's migration tools (Alembic,
	// Django, Prisma) only look at the default schema, so they never see
	// or drop FitGuard's tables.
	PostgresSchema string `yaml:"postgres_schema,omitempty"`
}

// PostgresDSN is PostgresURL with PostgresSchema added as its search_path,
// which is how the connection selects the schema. It assumes a URL, not a
// "host=... dbname=..." keyword string.
func (s StorageConfig) PostgresDSN() string {
	if s.PostgresSchema == "" {
		return s.PostgresURL
	}
	sep := "?"
	if strings.Contains(s.PostgresURL, "?") {
		sep = "&"
	}
	return s.PostgresURL + sep + "search_path=" + s.PostgresSchema
}

// schemaName is an unquoted Postgres identifier (at most 63 bytes), which
// is also safe to paste into the DSN without escaping.
var schemaName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)

const (
	BackendSQLite   = "sqlite"
	BackendPostgres = "postgres"
	StateConfig     = "config"
	StateDatabase   = "database"
)

// IsPostgres reports whether the request log lives in Postgres.
func (s StorageConfig) IsPostgres() bool { return s.Backend == BackendPostgres }

// StateInDatabase reports whether runtime settings live in the database
// rather than config.yaml. Postgres always implies it: the reasons to use
// Postgres (several instances, no disk) are the reasons a file can't work.
func (s StorageConfig) StateInDatabase() bool {
	return s.IsPostgres() || s.State == StateDatabase
}

func (s StorageConfig) validate() error {
	switch s.Backend {
	case "", BackendSQLite, BackendPostgres:
	default:
		return fmt.Errorf("storage.backend must be %q or %q, got %q", BackendSQLite, BackendPostgres, s.Backend)
	}
	switch s.State {
	case "", StateConfig, StateDatabase:
	default:
		return fmt.Errorf("storage.state must be %q or %q, got %q", StateConfig, StateDatabase, s.State)
	}
	if s.PostgresSchema != "" {
		if !s.IsPostgres() {
			return fmt.Errorf("storage.postgres_schema is set but storage.backend is not postgres")
		}
		if !schemaName.MatchString(s.PostgresSchema) {
			return fmt.Errorf("storage.postgres_schema must be letters, digits and underscores, starting with a letter or underscore (at most 63), got %q", s.PostgresSchema)
		}
		if strings.Contains(s.PostgresURL, "search_path=") {
			return fmt.Errorf("storage.postgres_schema and a search_path in storage.postgres_url both choose a schema; use one")
		}
	}
	if s.IsPostgres() {
		if strings.TrimSpace(s.PostgresURL) == "" {
			return fmt.Errorf("storage.backend is postgres but storage.postgres_url is empty; set it to ${DATABASE_URL} and provide that environment variable")
		}
		if s.State == StateConfig {
			return fmt.Errorf("storage.state: config can't be used with the postgres backend: a config file can't be shared between instances or written on a host with no disk. Remove the line (postgres keeps this state in the database)")
		}
	}
	return nil
}

// State is every setting that can change while FitGuard runs, as one
// value. It is what the database stores, seeded from config.yaml on the
// first start. Saves replace the whole value, so the last writer wins.
type State struct {
	Dashboard       DashboardConfig   `json:"dashboard"`
	Users           map[string]Budget `json:"users"`
	Keys            map[string]string `json:"keys"`
	Fallback        []string          `json:"fallback"`
	CacheEnabled    bool              `json:"cache_enabled"`
	CacheTTLSeconds int               `json:"cache_ttl_seconds"`

	// EnvApplied records, per environment-configured setting, the value
	// last applied from the environment. A variable only overrides the
	// stored setting when it differs from this, so dashboard edits survive
	// restarts until the variable itself is changed. See envmode.go.
	EnvApplied map[string]string `json:"env_applied,omitempty"`
}

// StateStore persists State somewhere that outlives a redeploy.
// LoadState reports ok=false when nothing has been stored yet.
type StateStore interface {
	LoadState(ctx context.Context) (st State, ok bool, err error)
	SaveState(ctx context.Context, st State) error
}

// State returns a deep copy of c's runtime settings.
func (c *Config) State() State {
	st := State{
		Dashboard:       c.Dashboard,
		Users:           make(map[string]Budget, len(c.Users)),
		Keys:            make(map[string]string, len(c.Keys)),
		Fallback:        append([]string(nil), c.Fallback...),
		CacheEnabled:    c.Cache.Enabled,
		CacheTTLSeconds: c.Cache.TTL,
	}
	st.Dashboard.Users = append([]DashboardUser(nil), c.Dashboard.Users...)
	if len(c.EnvApplied) > 0 {
		st.EnvApplied = make(map[string]string, len(c.EnvApplied))
		for k, v := range c.EnvApplied {
			st.EnvApplied[k] = v
		}
	}
	for k, v := range c.Users {
		st.Users[k] = v
	}
	for k, v := range c.Keys {
		st.Keys[k] = v
	}
	return st
}

// applyState overwrites c's runtime settings with st. It takes st's maps
// as they are, without copying.
func (c *Config) applyState(st State) {
	c.Dashboard = st.Dashboard
	c.Users = st.Users
	c.Keys = st.Keys
	c.Fallback = st.Fallback
	c.Cache.Enabled = st.CacheEnabled
	c.Cache.TTL = st.CacheTTLSeconds
	c.EnvApplied = st.EnvApplied
	if c.Users == nil {
		c.Users = map[string]Budget{}
	}
	if c.Keys == nil {
		c.Keys = map[string]string{}
	}
}
