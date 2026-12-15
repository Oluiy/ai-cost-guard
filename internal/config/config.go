// Package config loads and validates FitGuard's configuration: a YAML file,
// the same YAML in FITGUARD_CONFIG, or plain environment variables when there
// is no file (envmode.go).
//
// This file holds the Config types, Load, Validate, Warnings and Save. A new
// setting needs a field here, a default in Validate, and an environment
// variable in envmode.go if hosted setups need it.
package config

import (
	"fmt"
	"os"
	"regexp"

	"gopkg.in/yaml.v3"
)

// Config is the root configuration for fitguard.
type Config struct {
	Port      int                 `yaml:"port"`
	DataDir   string              `yaml:"data_dir"`
	Providers map[string]Provider `yaml:"providers"`
	Cache     CacheConfig         `yaml:"cache"`
	// BudgetBackend selects where budget state is tracked: "local"
	// (default, single instance only) or "redis" (shared across instances).
	BudgetBackend BudgetBackendConfig `yaml:"budget"`
	Users         map[string]Budget   `yaml:"users"`
	// Keys maps a virtual API key to the user_id its budget is tracked
	// under. Empty means single-tenant mode: every request is "default"
	// with no auth.
	Keys     map[string]string `yaml:"keys"`
	Fallback []string          `yaml:"fallback"`
	Default  RouteConfig       `yaml:"default"`
	// Dashboard gates /dashboard behind a login, separate from Keys.
	Dashboard DashboardConfig `yaml:"dashboard"`
	// TrustedProxies lists reverse proxies allowed to set
	// X-Forwarded-For/-Proto. Empty (default) uses the real peer address;
	// set it when running behind nginx/Caddy/a load balancer.
	TrustedProxies []string `yaml:"trusted_proxies"`
	// Pricing corrects or adds model prices, keyed by model name. The
	// built-in table in internal/cost goes stale when a provider changes
	// its prices; this fixes it without waiting for a release.
	Pricing map[string]PricingOverride `yaml:"pricing"`
	// Storage picks the request-log backend and where runtime-mutable
	// settings live. Omitted means SQLite, with settings kept in this file.
	Storage StorageConfig `yaml:"storage,omitempty"`

	// FromEnv is true when the config came from the environment
	// (FITGUARD_CONFIG or environment-only mode), not a file. Anything
	// written back to a file would not survive a restart.
	FromEnv bool `yaml:"-"`

	// Pinned is set in environment-only mode: the settings the environment
	// gives, applied whenever their variable changes. See envmode.go.
	Pinned *Pinned `yaml:"-"`
	// EnvApplied is State.EnvApplied, carried with the rest of the state.
	EnvApplied map[string]string `yaml:"-"`

	// source is the text this config was loaded from, before ${VAR}
	// expansion, so Save can keep the references. See envrefs.go.
	source []byte
}

// PricingOverride replaces (for a model already in the built-in table) or
// defines (for one that isn't) a single model's pricing.
type PricingOverride struct {
	InputPer1K  float64 `yaml:"input_per_1k"`
	OutputPer1K float64 `yaml:"output_per_1k"`
	// Provider and Embedding are only needed for a model the built-in
	// table doesn't have. Correcting a price needs just the two above.
	Provider  string `yaml:"provider,omitempty"`
	Embedding bool   `yaml:"embedding,omitempty"`
	// Per-unit prices, for image, speech and transcription models.
	PerImage        float64 `yaml:"per_image,omitempty"`
	PerMinuteAudio  float64 `yaml:"per_minute_audio,omitempty"`
	Per1KCharsAudio float64 `yaml:"per_1k_chars_audio,omitempty"`
}

// Provider holds credentials/config for an upstream LLM provider.
type Provider struct {
	APIKey  string `yaml:"api_key"`
	BaseURL string `yaml:"base_url"`
}

// CacheConfig controls response caching.
type CacheConfig struct {
	Enabled  bool   `yaml:"enabled"`
	TTL      int    `yaml:"ttl_seconds"`
	Backend  string `yaml:"backend"` // "memory" or "redis"
	RedisURL string `yaml:"redis_url"`
}

// Budget defines a per-user spending limit.
type Budget struct {
	DailyLimitUSD float64 `yaml:"daily_limit_usd" json:"daily_limit_usd"`
}

// BudgetBackendConfig selects where budget-enforcement state lives.
type BudgetBackendConfig struct {
	Backend  string `yaml:"backend"` // "local" or "redis"
	RedisURL string `yaml:"redis_url"`
	// FailClosed rejects a key whose user_id has no `users:` entry
	// instead of treating it as unlimited. Off by default. An explicit
	// daily_limit_usd: 0 still means unlimited either way.
	FailClosed bool `yaml:"fail_closed"`
}

// RouteConfig sets default routing behavior.
type RouteConfig struct {
	Model string `yaml:"model"`
}

// DashboardConfig protects the /dashboard UI with a login. Users is a
// list so more accounts can be added later without a config migration;
// `fitguard init` creates one.
type DashboardConfig struct {
	// SessionSecret signs session cookies. Generated once by `fitguard
	// init` so sessions survive restarts.
	SessionSecret string          `yaml:"session_secret" json:"session_secret"`
	Users         []DashboardUser `yaml:"users" json:"users"`
	// SessionTTLHours is how long a login stays valid. Defaults to 168
	// (7 days). Sessions can't be revoked one by one: rotating
	// SessionSecret (`fitguard reset-dashboard-password` does) signs
	// everyone out.
	SessionTTLHours int `yaml:"session_ttl_hours" json:"session_ttl_hours"`
}

// DashboardUser is one dashboard login. Only the bcrypt hash is stored,
// never the password itself.
type DashboardUser struct {
	Username     string `yaml:"username" json:"username"`
	PasswordHash string `yaml:"password_hash" json:"password_hash"`
}

// DefaultPort is where FitGuard listens when no port is set.
const DefaultPort = 8787

var bracedEnvVarPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandBracedEnvVars replaces ${VAR} with os.Getenv("VAR"). Unlike
// os.ExpandEnv, bare $VAR is left untouched so bcrypt hashes
// ($2a$10$...) survive unmangled.
func expandBracedEnvVars(s string) string {
	return bracedEnvVarPattern.ReplaceAllStringFunc(s, func(m string) string {
		name := bracedEnvVarPattern.FindStringSubmatch(m)[1]
		return os.Getenv(name)
	})
}

// Load reads and parses a YAML config. If FITGUARD_CONFIG is set, its value
// is used as the file's content instead of reading path: hosts that build
// from git (Render, Railway, Heroku) have no file to mount. With no file and
// a provider key in the environment, the config is built from environment
// variables instead (see FromEnvironment).
func Load(path string) (*Config, error) {
	var data []byte
	fromEnv := false
	if env := os.Getenv("FITGUARD_CONFIG"); env != "" {
		data = []byte(env)
		fromEnv = true
	} else {
		var err error
		data, err = os.ReadFile(path)
		if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
			// Docker creates a directory when a bind-mounted file doesn't
			// exist on the host yet. ReadFile's "is a directory" error
			// doesn't say why, so name the cause.
			return nil, fmt.Errorf("%s is a directory, not a file — if you're running in Docker, this "+
				"usually means the config bind-mount's host file didn't exist before the container first "+
				"started, so Docker created a directory there instead; see docs/guide/deployment-docker.html", path)
		}
		if os.IsNotExist(err) && environmentConfigured() {
			cfg, envErr := FromEnvironment()
			if envErr != nil {
				return nil, envErr
			}
			if err := cfg.Validate(); err != nil {
				return nil, fmt.Errorf("configuration from environment variables: %w", err)
			}
			return cfg, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading config %s: %w (or configure FitGuard with environment variables instead; see the deployment guide)", path, err)
		}
	}

	source := data
	data = []byte(expandBracedEnvVars(string(data)))

	cfg := &Config{
		Port:    DefaultPort,
		DataDir: ".",
	}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parsing config %s: %w", path, err)
	}

	cfg.FromEnv = fromEnv
	cfg.source = source
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Validate rejects configs that are unsafe or broken to start with. See
// Warnings for problems that don't block startup.
func (c *Config) Validate() error {
	if c.Port == 0 {
		c.Port = DefaultPort
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535, got %d", c.Port)
	}
	if c.DataDir == "" {
		c.DataDir = "."
	}
	for id, b := range c.Users {
		if err := CheckDailyLimit(id, b.DailyLimitUSD); err != nil {
			return fmt.Errorf("users: %w", err)
		}
	}
	if len(c.Providers) == 0 {
		return fmt.Errorf("config must define at least one provider under `providers:`")
	}
	if err := c.Storage.validate(); err != nil {
		return err
	}
	if c.Cache.TTL <= 0 {
		c.Cache.TTL = 300
	}
	if c.Cache.Backend == "" {
		c.Cache.Backend = "memory"
	}
	if c.Cache.Backend != "memory" && c.Cache.Backend != "redis" {
		return fmt.Errorf(`cache.backend must be "memory" or "redis", got %q`, c.Cache.Backend)
	}
	if c.Cache.Enabled && c.Cache.Backend == "redis" && c.Cache.RedisURL == "" {
		return fmt.Errorf("cache.backend is \"redis\" but cache.redis_url is not set")
	}

	if c.BudgetBackend.Backend == "" {
		c.BudgetBackend.Backend = "local"
	}
	if c.BudgetBackend.Backend != "local" && c.BudgetBackend.Backend != "redis" {
		return fmt.Errorf(`budget.backend must be "local" or "redis", got %q`, c.BudgetBackend.Backend)
	}
	if c.BudgetBackend.Backend == "redis" && c.BudgetRedisURL() == "" {
		return fmt.Errorf("budget.backend is \"redis\" but budget.redis_url is not set")
	}

	if err := ValidateFallback(c.Fallback, c.Providers); err != nil {
		return err
	}

	// A dashboard user with no session_secret would sign cookies with an
	// empty key. init/reset-dashboard-password always write both
	// together, so this only fires on a hand-edited config.
	if len(c.Dashboard.Users) > 0 && c.Dashboard.SessionSecret == "" {
		return fmt.Errorf("dashboard.users is set but dashboard.session_secret is empty — " +
			"run `fitguard reset-dashboard-password` instead of hand-editing dashboard.users, " +
			"it generates both together")
	}
	return nil
}

// Warnings returns non-fatal problems worth surfacing at startup, such as
// a budget that's silently unlimited due to a typo.
func (c *Config) Warnings() []string {
	var warnings []string

	for name, p := range c.Providers {
		if p.APIKey == "" {
			warnings = append(warnings, fmt.Sprintf(
				"provider %q has no api_key set — requests routed to it will fail upstream", name))
		}
	}

	for token, userID := range c.Keys {
		if _, ok := c.Users[userID]; !ok {
			warnings = append(warnings, fmt.Sprintf(
				"key %s maps to user_id %q, which has no entry under `users:` — that key has an UNLIMITED daily budget",
				maskKey(token), userID))
		}
	}

	if len(c.Keys) == 0 {
		warnings = append(warnings, "no keys configured — running in single-tenant mode: "+
			"every request is unauthenticated and shares one \"default\" budget")
	}

	if c.FromEnv && !c.Storage.StateInDatabase() {
		warnings = append(warnings, "config comes from FITGUARD_CONFIG but settings are stored in it, and an "+
			"environment variable can't be written back: dashboard changes (budgets, keys, password) are lost on "+
			"every restart. Set `storage: {state: database}` (or use the postgres backend) to keep them")
	}

	if c.Pinned != nil && !c.Storage.IsPostgres() && IsPostgresURL(os.Getenv("DATABASE_URL")) {
		warnings = append(warnings, "DATABASE_URL is set but FitGuard is not using it: that is usually your app's "+
			"database, and migration tools like Alembic or Prisma would try to delete FitGuard's tables there. "+
			"History and settings are going to a local SQLite file instead, which is lost on every redeploy on "+
			"hosts without a permanent disk. Give FitGuard its own database with FITGUARD_DATABASE_URL")
	}

	if len(c.Dashboard.Users) == 0 {
		warnings = append(warnings, "no dashboard users configured — the /dashboard UI has no login "+
			"and is visible to anyone who can reach it; run `fitguard reset-dashboard-password` to set one up")
	}

	return warnings
}

// maskKey shortens a virtual API key for display in warnings, so it stays
// identifiable without leaking the full secret to logs.
func maskKey(key string) string {
	if len(key) <= 12 {
		return key
	}
	return key[:12] + "..."
}

// Save writes the config to path as YAML, restricting file permissions to
// owner-only regardless of how the file existed before. Values that came
// from ${VAR} are written back as ${VAR}, not as the secret itself.
func Save(path string, cfg *Config) error {
	data, err := marshalKeepingEnvRefs(cfg)
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("writing config %s: %w", path, err)
	}
	// os.WriteFile only applies its mode on creation; an existing file
	// keeps its prior permissions. Tighten explicitly so a config that
	// arrived as 0644 doesn't stay world-readable.
	if err := restrictPermissions(path); err != nil {
		return err
	}
	return nil
}

// restrictPermissions clears group/other access on path. No-op if
// already stricter.
func restrictPermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("checking permissions on %s: %w", path, err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		if err := os.Chmod(path, perm&^0o077); err != nil {
			return fmt.Errorf("restricting permissions on %s: %w", path, err)
		}
	}
	return nil
}

// BudgetRedisURL is the Redis the budget counters use: budget.redis_url,
// or the cache's Redis when that is unset, so it needn't be given twice.
// It is worked out here rather than copied into the config, because a
// copied value has no ${VAR} reference behind it and saving the config
// would write the expanded password into the file.
func (c *Config) BudgetRedisURL() string {
	if c.BudgetBackend.RedisURL != "" {
		return c.BudgetBackend.RedisURL
	}
	if c.Cache.Backend == "redis" {
		return c.Cache.RedisURL
	}
	return ""
}
