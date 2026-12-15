// Environment-only mode: with no config file, FitGuard is configured from
// environment variables. Hosting platforms and app containers keep secrets
// in the environment and often have no writable disk, so settings always
// live in the database in this mode.
//
// A new variable is read in FromEnvironment. If the dashboard can also
// change the setting, read it in pinnedFromEnvironment and apply it in
// applyPinned instead, so dashboard edits survive restarts.

package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

// envProviders maps provider names to the environment variable that holds
// their key. A FITGUARD_-prefixed variable wins over the common name, so an
// app sharing FitGuard's environment can use OPENAI_API_KEY for something
// else (often its FitGuard key).
var envProviders = []struct{ name, env string }{
	{"openai", "OPENAI_API_KEY"},
	{"anthropic", "ANTHROPIC_API_KEY"},
	{"gemini", "GEMINI_API_KEY"},
	{"groq", "GROQ_API_KEY"},
	{"together", "TOGETHER_API_KEY"},
}

// Pinned is every setting the environment gives a value for. Each one is
// applied only when its variable is new or changed since the last start;
// otherwise the stored value is kept. That way dashboard edits survive a
// restart, and changing a variable still takes effect.
type Pinned struct {
	Keys          map[string]string // key -> user
	Users         map[string]Budget
	Admin         *DashboardUser
	AdminPassword string // kept to recognise an unchanged password; never stored
	SessionSecret string
	CacheEnabled  *bool
	CacheTTL      *int
	Fallback      []string
	FallbackSet   bool
}

// envFirst returns the first of names with a non-blank value, trimmed. A
// variable set to "" or spaces counts as unset.
func envFirst(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}
	return ""
}

// envList splits a comma-separated variable, dropping blank entries.
func envList(name string) []string {
	var out []string
	for _, part := range strings.Split(os.Getenv(name), ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// environmentConfigured reports whether the environment holds enough to
// run without a file: at least one provider key.
func environmentConfigured() bool {
	for _, p := range envProviders {
		if envFirst("FITGUARD_"+p.env, p.env) != "" {
			return true
		}
	}
	return false
}

// FromEnvironment builds a Config from environment variables. It is used by
// Load when there is no config file and FITGUARD_CONFIG is unset.
func FromEnvironment() (*Config, error) {
	cfg := &Config{
		Port:      DefaultPort,
		DataDir:   envFirst("FITGUARD_DATA_DIR"),
		Providers: map[string]Provider{},
		Users:     map[string]Budget{},
		Keys:      map[string]string{},
		Cache:     CacheConfig{Enabled: true, TTL: 300},
		Storage:   StorageConfig{State: StateDatabase},
		FromEnv:   true,
	}
	for _, p := range envProviders {
		key := envFirst("FITGUARD_"+p.env, p.env)
		if key == "" {
			continue
		}
		upper := strings.ToUpper(p.name)
		cfg.Providers[p.name] = Provider{APIKey: key, BaseURL: envFirst("FITGUARD_" + upper + "_BASE_URL")}
	}
	if len(cfg.Providers) == 0 {
		return nil, fmt.Errorf("no config file and no provider key in the environment: set at least one of " +
			"OPENAI_API_KEY, ANTHROPIC_API_KEY, GEMINI_API_KEY, GROQ_API_KEY or TOGETHER_API_KEY " +
			"(or the same name prefixed with FITGUARD_), or create a config with `fitguard init`")
	}

	// FITGUARD_PORT first: inside an app's container, PORT belongs to the app.
	if v := envFirst("FITGUARD_PORT", "PORT"); v != "" {
		port, err := strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("FITGUARD_PORT/PORT must be a number, got %q", v)
		}
		cfg.Port = port
	}

	// Only FITGUARD_DATABASE_URL, never the app's DATABASE_URL: migration
	// tools that compare the database with the app's models (Alembic
	// autogenerate, Prisma) see FitGuard's tables as strays and drop them.
	// With only DATABASE_URL set, FitGuard uses SQLite and Warnings says so.
	// To share on purpose, set FITGUARD_DATABASE_URL to the same address,
	// ideally with FITGUARD_DATABASE_SCHEMA, a schema those tools ignore.
	if url := envFirst("FITGUARD_DATABASE_URL"); url != "" {
		cfg.Storage.Backend, cfg.Storage.PostgresURL = BackendPostgres, url
		cfg.Storage.PostgresSchema = envFirst("FITGUARD_DATABASE_SCHEMA")
	} else if envFirst("FITGUARD_DATABASE_SCHEMA") != "" {
		return nil, fmt.Errorf("FITGUARD_DATABASE_SCHEMA is set but FITGUARD_DATABASE_URL is not")
	}

	if url := envFirst("FITGUARD_REDIS_URL", "REDIS_URL"); url != "" {
		cfg.Cache.Backend, cfg.Cache.RedisURL = "redis", url
		cfg.BudgetBackend = BudgetBackendConfig{Backend: "redis", RedisURL: url}
	}
	cfg.TrustedProxies = envList("FITGUARD_TRUSTED_PROXIES")

	pin, err := pinnedFromEnvironment()
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(envFirst("FITGUARD_CACHE")) {
	case "":
	case "on", "true", "1":
		pin.CacheEnabled = boolPtr(true)
	case "off", "false", "0":
		pin.CacheEnabled = boolPtr(false)
	default:
		return nil, fmt.Errorf(`FITGUARD_CACHE must be "on" or "off", got %q`, os.Getenv("FITGUARD_CACHE"))
	}
	if v := envFirst("FITGUARD_CACHE_TTL_SECONDS"); v != "" {
		ttl, err := strconv.Atoi(v)
		if err != nil || ttl <= 0 || ttl > maxCacheTTLSeconds {
			return nil, fmt.Errorf("FITGUARD_CACHE_TTL_SECONDS must be between 1 and %d, got %q", maxCacheTTLSeconds, v)
		}
		pin.CacheTTL = &ttl
	}
	if _, set := os.LookupEnv("FITGUARD_FALLBACK"); set {
		pin.Fallback, pin.FallbackSet = envList("FITGUARD_FALLBACK"), true
	}
	if pin.CacheEnabled != nil {
		cfg.Cache.Enabled = *pin.CacheEnabled
	}
	if pin.CacheTTL != nil {
		cfg.Cache.TTL = *pin.CacheTTL
	}
	cfg.Fallback = pin.Fallback
	cfg.Pinned = pin
	for k, u := range pin.Keys {
		cfg.Keys[k] = u
	}
	for u, b := range pin.Users {
		cfg.Users[u] = b
	}
	if pin.Admin != nil {
		cfg.Dashboard.Users = []DashboardUser{*pin.Admin}
		cfg.Dashboard.SessionSecret = pin.SessionSecret
		if cfg.Dashboard.SessionSecret == "" {
			// Only a first start keeps this: once the database is
			// attached, the stored secret replaces it.
			secret, err := generateKey()
			if err != nil {
				return nil, err
			}
			cfg.Dashboard.SessionSecret = secret
		}
	}
	return cfg, nil
}

// pinnedFromEnvironment reads the keys and dashboard login.
//
//	FITGUARD_KEY=sk-guard-...          one key, for one app
//	FITGUARD_KEY_USER=app              who it belongs to (default "app")
//	FITGUARD_DAILY_LIMIT_USD=5         its daily budget (required with a key)
//	FITGUARD_KEYS=user:limit:key,...   several at once
//	FITGUARD_ADMIN_USER=admin          dashboard login (default "admin")
//	FITGUARD_ADMIN_PASSWORD=...
//	FITGUARD_SESSION_SECRET=...        optional; keeps logins across instances
func pinnedFromEnvironment() (*Pinned, error) {
	pin := &Pinned{Keys: map[string]string{}, Users: map[string]Budget{}}
	add := func(user, limit, key, where string) error {
		if user == "" || key == "" {
			return fmt.Errorf("%s: user and key must not be empty", where)
		}
		usd, err := strconv.ParseFloat(limit, 64)
		if err != nil || CheckDailyLimit(user, usd) != nil || usd == 0 {
			// A key with no budget would be unlimited, which is the
			// one thing FitGuard exists to prevent.
			return fmt.Errorf("%s: a daily limit in USD greater than 0 is required, got %q", where, limit)
		}
		if prev, dup := pin.Keys[key]; dup && prev != user {
			return fmt.Errorf("%s: the same key is given to both %q and %q", where, prev, user)
		}
		pin.Keys[key] = user
		pin.Users[user] = Budget{DailyLimitUSD: usd}
		return nil
	}
	if key := envFirst("FITGUARD_KEY"); key != "" {
		user := envFirst("FITGUARD_KEY_USER")
		if user == "" {
			user = "app"
		}
		if err := add(user, envFirst("FITGUARD_DAILY_LIMIT_USD"), key, "FITGUARD_KEY (with FITGUARD_DAILY_LIMIT_USD)"); err != nil {
			return nil, err
		}
	}
	for i, entry := range envList("FITGUARD_KEYS") {
		parts := strings.SplitN(entry, ":", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("FITGUARD_KEYS entry %d must be user:daily_limit_usd:key", i+1)
		}
		if err := add(strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2]), fmt.Sprintf("FITGUARD_KEYS entry %d", i+1)); err != nil {
			return nil, err
		}
	}
	if pw := os.Getenv("FITGUARD_ADMIN_PASSWORD"); pw != "" {
		// Same minimum as `fitguard init` and the password reset, so a
		// password either accepts is never refused here.
		if len(pw) < 8 {
			return nil, fmt.Errorf("FITGUARD_ADMIN_PASSWORD must be at least 8 characters")
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
		if err != nil {
			return nil, fmt.Errorf("hashing FITGUARD_ADMIN_PASSWORD: %w", err)
		}
		user := envFirst("FITGUARD_ADMIN_USER")
		if user == "" {
			user = "admin"
		}
		pin.Admin = &DashboardUser{Username: user, PasswordHash: string(hash)}
		pin.AdminPassword = pw
	}
	pin.SessionSecret = envFirst("FITGUARD_SESSION_SECRET")
	return pin, nil
}

func boolPtr(b bool) *bool { return &b }

// AllowOpenEnv is the variable that lets environment-only mode start
// without a key or without a dashboard login.
const AllowOpenEnv = "FITGUARD_ALLOW_OPEN"

// ListenAddr is the address to serve on. A setup with no FitGuard key or
// no dashboard login is open to anyone who can reach it, so it only
// listens on this machine (127.0.0.1) unless FITGUARD_ALLOW_OPEN=true.
// Local use keeps working; a VPS set up that way is not exposed by
// accident. localOnly reports whether that restriction applied. Call it
// after the stored settings are attached.
func (c *Config) ListenAddr() (addr string, localOnly bool) {
	open := len(c.Keys) == 0 || len(c.Dashboard.Users) == 0
	if open && !strings.EqualFold(os.Getenv(AllowOpenEnv), "true") {
		return fmt.Sprintf("127.0.0.1:%d", c.Port), true
	}
	return fmt.Sprintf(":%d", c.Port), false
}

// CheckEnvAccess refuses an environment-only start that anyone could use.
// Hosting platforms put the service on a public address, and an app's
// container often already holds OPENAI_API_KEY and PORT, so with no key
// FitGuard would be a free, unlimited proxy to that key, and with no login
// anyone could open the dashboard and issue themselves a key. Call it after
// the stored settings are attached: keys issued from the dashboard count.
func (c *Config) CheckEnvAccess() error {
	if c.Pinned == nil || strings.EqualFold(os.Getenv(AllowOpenEnv), "true") {
		return nil
	}
	if len(c.Keys) == 0 {
		return fmt.Errorf("no FitGuard key is set, so anyone who can reach this server could use your provider " +
			"keys with no limit. Set FITGUARD_KEY and FITGUARD_DAILY_LIMIT_USD (or FITGUARD_KEYS). " +
			"If this server is only reachable from a private network and that is what you want, set " + AllowOpenEnv + "=true")
	}
	if len(c.Dashboard.Users) == 0 {
		return fmt.Errorf("no dashboard login is set, so anyone who can reach this server could open the dashboard " +
			"and issue themselves a key. Set FITGUARD_ADMIN_PASSWORD (at least 8 characters). " +
			"If this server is only reachable from a private network and that is what you want, set " + AllowOpenEnv + "=true")
	}
	return nil
}

// applyPinned applies each environment setting that is new or changed
// since the last start (per c.EnvApplied) and records what it applied.
func (c *Config) applyPinned() error {
	pin := c.Pinned
	if pin == nil {
		return nil
	}
	if c.EnvApplied == nil {
		c.EnvApplied = map[string]string{}
	}
	if c.Keys == nil {
		c.Keys = map[string]string{}
	}
	if c.Users == nil {
		c.Users = map[string]Budget{}
	}
	// apply runs set only when the variable's value differs from what was
	// applied last time. A missing entry reads as "", so a variable whose
	// value is "" never applies on its first start.
	apply := func(name, value string, set func()) {
		if c.EnvApplied[name] == value {
			return
		}
		set()
		c.EnvApplied[name] = value
	}

	if pin.CacheEnabled != nil {
		apply("FITGUARD_CACHE", strconv.FormatBool(*pin.CacheEnabled), func() { c.Cache.Enabled = *pin.CacheEnabled })
	}
	if pin.CacheTTL != nil {
		apply("FITGUARD_CACHE_TTL_SECONDS", strconv.Itoa(*pin.CacheTTL), func() { c.Cache.TTL = *pin.CacheTTL })
	}
	if pin.FallbackSet {
		apply("FITGUARD_FALLBACK", strings.Join(pin.Fallback, ","), func() {
			c.Fallback = append([]string(nil), pin.Fallback...)
		})
	}

	keysByUser := map[string][]string{}
	for key, user := range pin.Keys {
		keysByUser[user] = append(keysByUser[user], key)
	}
	for user, budget := range pin.Users {
		keys := keysByUser[user]
		sort.Strings(keys)
		name := "key:" + user
		prev := c.EnvApplied[name]
		apply(name, strconv.FormatFloat(budget.DailyLimitUSD, 'f', -1, 64)+"|"+strings.Join(keys, ","), func() {
			// A key the environment used to give this user, and no
			// longer does, is revoked. Keys of a user the environment
			// no longer names at all are not touched.
			if _, oldKeys, ok := strings.Cut(prev, "|"); ok {
				for _, old := range strings.Split(oldKeys, ",") {
					if c.Keys[old] == user && pin.Keys[old] != user {
						delete(c.Keys, old)
					}
				}
			}
			for _, k := range keys {
				c.Keys[k] = user
			}
			c.Users[user] = budget
		})
	}
	// A user the environment named before and no longer does loses the
	// keys the environment gave them. Otherwise a leaked key could never be
	// revoked: replacing FITGUARD_KEY with FITGUARD_KEYS would leave it
	// working. Their budget stays, in case the dashboard manages them now.
	for name, prev := range c.EnvApplied {
		user, ok := strings.CutPrefix(name, "key:")
		if !ok {
			continue
		}
		if _, still := pin.Users[user]; still {
			continue
		}
		if _, oldKeys, ok := strings.Cut(prev, "|"); ok {
			for _, old := range strings.Split(oldKeys, ",") {
				if c.Keys[old] == user {
					delete(c.Keys, old)
				}
			}
		}
		delete(c.EnvApplied, name)
	}

	if pin.Admin != nil {
		// Recorded as username plus a bcrypt hash, so the stored state can
		// tell an unchanged password without holding it.
		prevUser, hash, _ := strings.Cut(c.EnvApplied["FITGUARD_ADMIN_PASSWORD"], "|")
		unchanged := prevUser == pin.Admin.Username && hash != "" &&
			bcrypt.CompareHashAndPassword([]byte(hash), []byte(pin.AdminPassword)) == nil
		if !unchanged {
			users := []DashboardUser{*pin.Admin}
			for _, u := range c.Dashboard.Users {
				// Renaming FITGUARD_ADMIN_USER replaces the old account,
				// rather than leaving it working with the old password.
				if u.Username != pin.Admin.Username && u.Username != prevUser {
					users = append(users, u)
				}
			}
			c.Dashboard.Users = users
			c.EnvApplied["FITGUARD_ADMIN_PASSWORD"] = pin.Admin.Username + "|" + pin.Admin.PasswordHash
			if prevUser != "" && pin.SessionSecret == "" {
				// A new password should end the sessions the old one
				// opened. Clearing the secret makes a new one below.
				// With FITGUARD_SESSION_SECRET set, the operator rotates it.
				c.Dashboard.SessionSecret = ""
			}
		}
	}
	if pin.SessionSecret != "" {
		// Recorded as a SHA-256 fingerprint, not a second copy of the
		// secret. A plain hash is enough for a long random secret, and
		// bcrypt would refuse one over 72 bytes.
		sum := sha256.Sum256([]byte(pin.SessionSecret))
		apply("FITGUARD_SESSION_SECRET", hex.EncodeToString(sum[:]), func() { c.Dashboard.SessionSecret = pin.SessionSecret })
	}
	if c.Dashboard.SessionSecret == "" && len(c.Dashboard.Users) > 0 {
		secret, err := generateKey()
		if err != nil {
			return err
		}
		c.Dashboard.SessionSecret = secret
	}
	return nil
}

// IsPostgresURL reports whether url names a Postgres database, including
// the driver-qualified forms SQLAlchemy apps use (postgresql+psycopg2://).
func IsPostgresURL(url string) bool {
	scheme, _, ok := strings.Cut(url, "://")
	if !ok {
		return false
	}
	scheme, _, _ = strings.Cut(strings.ToLower(scheme), "+")
	return scheme == "postgres" || scheme == "postgresql"
}
