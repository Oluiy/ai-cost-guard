package config

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// clearFitGuardEnv blanks every variable environment-only mode reads, so a
// developer's own shell can't leak into these tests.
func clearFitGuardEnv(t *testing.T) {
	t.Helper()
	for _, p := range envProviders {
		t.Setenv(p.env, "")
		t.Setenv("FITGUARD_"+p.env, "")
	}
	for _, n := range []string{"FITGUARD_CONFIG", "FITGUARD_PORT", "PORT", "FITGUARD_DATABASE_URL", "DATABASE_URL",
		"FITGUARD_REDIS_URL", "REDIS_URL", "FITGUARD_CACHE", "FITGUARD_CACHE_TTL_SECONDS", "FITGUARD_FALLBACK",
		"FITGUARD_TRUSTED_PROXIES", "FITGUARD_KEY", "FITGUARD_KEY_USER", "FITGUARD_DAILY_LIMIT_USD", "FITGUARD_KEYS",
		"FITGUARD_ADMIN_USER", "FITGUARD_ADMIN_PASSWORD", "FITGUARD_SESSION_SECRET", "FITGUARD_DATA_DIR", "FITGUARD_DATABASE_SCHEMA", AllowOpenEnv} {
		t.Setenv(n, "")
	}
}

func missingConfig(t *testing.T) string {
	return filepath.Join(t.TempDir(), "config.yaml")
}

func TestEnvMode_RunsWithNoFileFromProviderKeysAlone(t *testing.T) {
	clearFitGuardEnv(t)
	t.Setenv("ANTHROPIC_API_KEY", "a-key")
	t.Setenv("FITGUARD_GROQ_API_KEY", "g-key")
	t.Setenv("GROQ_API_KEY", "the-apps-own-value")
	cfg, err := Load(missingConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Providers["anthropic"].APIKey != "a-key" || cfg.Providers["groq"].APIKey != "g-key" || len(cfg.Providers) != 2 {
		t.Fatalf("providers %+v (the FITGUARD_ name must win)", cfg.Providers)
	}
	if !cfg.Storage.StateInDatabase() || cfg.Port != DefaultPort || !cfg.Cache.Enabled {
		t.Fatalf("defaults wrong: %+v port=%d", cfg.Storage, cfg.Port)
	}
}

func TestEnvMode_NothingConfiguredStillSaysWhatToDo(t *testing.T) {
	clearFitGuardEnv(t)
	_, err := Load(missingConfig(t))
	if err == nil || !strings.Contains(err.Error(), "environment variables") {
		t.Fatalf("got %v", err)
	}
}

// Inside an app's container, PORT and DATABASE_URL belong to the app.
// FitGuard must take neither: the app's migration tool would delete
// FitGuard's tables from the app's database.
func TestEnvMode_NeverTakesTheAppsDatabaseOrPort(t *testing.T) {
	clearFitGuardEnv(t)
	t.Setenv("OPENAI_API_KEY", "k")
	t.Setenv("PORT", "10000")
	t.Setenv("FITGUARD_PORT", "8787")
	t.Setenv("DATABASE_URL", "postgresql+psycopg2://u:p@db/app")
	cfg, err := Load(missingConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 8787 {
		t.Errorf("FITGUARD_PORT must win over the app's PORT, got %d", cfg.Port)
	}
	if cfg.Storage.IsPostgres() {
		t.Errorf("used the app's DATABASE_URL: %+v", cfg.Storage)
	}
	warned := false
	for _, w := range cfg.Warnings() {
		warned = warned || strings.Contains(w, "FITGUARD_DATABASE_URL")
	}
	if !warned {
		t.Error("no warning that DATABASE_URL was ignored and history is going to a local file")
	}

	t.Setenv("FITGUARD_DATABASE_URL", "postgresql+psycopg2://u:p@db/fitguard")
	cfg, _ = Load(missingConfig(t))
	if !cfg.Storage.IsPostgres() || cfg.Storage.PostgresURL != "postgresql+psycopg2://u:p@db/fitguard" {
		t.Errorf("FITGUARD_DATABASE_URL ignored: %+v", cfg.Storage)
	}
	for _, w := range cfg.Warnings() {
		if strings.Contains(w, "DATABASE_URL is set") {
			t.Error("warned although FitGuard has its own database")
		}
	}
}

func TestEnvMode_KeysNeedABudget(t *testing.T) {
	for name, env := range map[string][2]string{
		"no limit":        {"FITGUARD_KEY", "sk-guard-x"},
		"bad keys entry":  {"FITGUARD_KEYS", "app:sk-guard-x"},
		"zero limit":      {"FITGUARD_KEYS", "app:0:sk-guard-x"},
		"short password":  {"FITGUARD_ADMIN_PASSWORD", "short"},
		"bad cache value": {"FITGUARD_CACHE", "maybe"},
	} {
		clearFitGuardEnv(t)
		t.Setenv("OPENAI_API_KEY", "k")
		t.Setenv(env[0], env[1])
		if _, err := Load(missingConfig(t)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The rule for every environment setting: the dashboard always works, and
// a variable only takes over again when the variable itself changes.
func TestEnvMode_DashboardEditsSurviveUntilTheVariableChanges(t *testing.T) {
	clearFitGuardEnv(t)
	t.Setenv("OPENAI_API_KEY", "k")
	t.Setenv("FITGUARD_KEY", "sk-guard-app")
	t.Setenv("FITGUARD_DAILY_LIMIT_USD", "5")
	t.Setenv("FITGUARD_KEYS", "bob:2:sk-guard-bob")
	t.Setenv("FITGUARD_CACHE_TTL_SECONDS", "300")
	t.Setenv("FITGUARD_ADMIN_PASSWORD", "first-password-123")
	store := &memStateStore{}

	start := func() *Settings {
		t.Helper()
		cfg, err := Load(missingConfig(t))
		if err != nil {
			t.Fatal(err)
		}
		s := NewSettings("", cfg)
		if _, err := s.AttachStore(context.Background(), store); err != nil {
			t.Fatal(err)
		}
		return s
	}
	passwordWorks := func(s *Settings, pw string) bool {
		for _, u := range s.Dashboard().Users {
			if u.Username == "admin" {
				return bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(pw)) == nil
			}
		}
		return false
	}
	edit := func(s *Settings, ttl int, budgets map[string]float64) map[string]string {
		t.Helper()
		e := s.Snapshot()
		e.CacheTTLSeconds = ttl
		for u, b := range budgets {
			e.Users[u] = b
		}
		issued, err := s.Apply(e)
		if err != nil {
			t.Fatal(err)
		}
		return issued
	}

	s := start()
	if u, ok := s.UserForKey("sk-guard-app"); !ok || u != "app" || s.CacheTTLSeconds() != 300 {
		t.Fatalf("first start: key user %q %v, ttl %d", u, ok, s.CacheTTLSeconds())
	}
	secret := s.Dashboard().SessionSecret

	// 1. Change things in the dashboard, restart with the same variables:
	// the dashboard's values stay.
	issued := edit(s, 900, map[string]float64{"app": 50, "carol": 9})
	if err := s.ReplaceDashboard(DashboardConfig{SessionSecret: secret,
		Users: []DashboardUser{{Username: "admin", PasswordHash: mustHash(t, "reset-in-cli-789")}}}); err != nil {
		t.Fatal(err)
	}
	s = start()
	if s.CacheTTLSeconds() != 900 {
		t.Errorf("dashboard TTL undone by an unchanged variable: %d", s.CacheTTLSeconds())
	}
	if b, _ := s.Budget("app"); b.DailyLimitUSD != 50 {
		t.Errorf("dashboard budget undone by an unchanged variable: %v", b)
	}
	if u, ok := s.UserForKey(issued["carol"]); !ok || u != "carol" {
		t.Error("a user added in the dashboard was lost")
	}
	if !passwordWorks(s, "reset-in-cli-789") {
		t.Error("a password reset was undone by an unchanged variable")
	}
	if s.Dashboard().SessionSecret != secret {
		t.Error("session secret changed on restart, signing everyone out")
	}

	// 2. Change the variables: they take effect, everything else stays.
	t.Setenv("FITGUARD_CACHE_TTL_SECONDS", "21600")
	t.Setenv("FITGUARD_DAILY_LIMIT_USD", "7")
	t.Setenv("FITGUARD_ADMIN_PASSWORD", "second-password-456")
	s = start()
	if s.CacheTTLSeconds() != 21600 {
		t.Errorf("changed FITGUARD_CACHE_TTL_SECONDS ignored: %d", s.CacheTTLSeconds())
	}
	if b, _ := s.Budget("app"); b.DailyLimitUSD != 7 {
		t.Errorf("changed FITGUARD_DAILY_LIMIT_USD ignored: %v", b)
	}
	if b, _ := s.Budget("bob"); b.DailyLimitUSD != 2 {
		t.Errorf("bob's unchanged entry was touched: %v", b)
	}
	if !passwordWorks(s, "second-password-456") {
		t.Error("changed FITGUARD_ADMIN_PASSWORD ignored")
	}
	if u, ok := s.UserForKey(issued["carol"]); !ok || u != "carol" {
		t.Error("carol lost when other variables changed")
	}

	// 3. And the dashboard can change them again afterwards.
	edit(s, 60, nil)
	s = start()
	if s.CacheTTLSeconds() != 60 {
		t.Errorf("dashboard edit after an env change was undone: %d", s.CacheTTLSeconds())
	}

	// 4. A new key in the environment replaces the old one.
	t.Setenv("FITGUARD_KEY", "sk-guard-app-rotated")
	s = start()
	if _, ok := s.UserForKey("sk-guard-app"); ok {
		t.Error("the old key still works after FITGUARD_KEY was rotated")
	}
	if u, ok := s.UserForKey("sk-guard-app-rotated"); !ok || u != "app" {
		t.Error("the rotated key doesn't work")
	}
}

func mustHash(t *testing.T, pw string) string {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return string(h)
}

type memStateStore struct {
	st State
	ok bool
}

func (m *memStateStore) LoadState(context.Context) (State, bool, error) { return m.st, m.ok, nil }
func (m *memStateStore) SaveState(_ context.Context, st State) error {
	m.st, m.ok = st, true
	return nil
}

// Sharing the app's database stays possible, on purpose: the same address
// in FITGUARD_DATABASE_URL, ideally with a schema of FitGuard's own.
func TestEnvMode_SharingTheAppsDatabaseIsAnExplicitChoice(t *testing.T) {
	clearFitGuardEnv(t)
	t.Setenv("FITGUARD_DATABASE_SCHEMA", "")
	t.Setenv("OPENAI_API_KEY", "k")
	shared := "postgresql+psycopg2://u:p@db/app?sslmode=require"
	t.Setenv("DATABASE_URL", shared)
	t.Setenv("FITGUARD_DATABASE_URL", shared)
	t.Setenv("FITGUARD_DATABASE_SCHEMA", "fitguard")
	cfg, err := Load(missingConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Storage.PostgresDSN(); got != shared+"&search_path=fitguard" {
		t.Fatalf("dsn %s", got)
	}
	for _, w := range cfg.Warnings() {
		if strings.Contains(w, "DATABASE_URL is set") {
			t.Error("warned about a deliberate choice")
		}
	}

	for name, env := range map[string][2]string{
		"bad schema name":   {"FITGUARD_DATABASE_SCHEMA", "fit-guard; drop"},
		"schema without db": {"FITGUARD_DATABASE_URL", ""},
	} {
		t.Setenv("FITGUARD_DATABASE_URL", shared)
		t.Setenv("FITGUARD_DATABASE_SCHEMA", "fitguard")
		t.Setenv(env[0], env[1])
		if _, err := Load(missingConfig(t)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// A provider key alone must not start a public, unlimited, unprotected
// proxy. A key and a login are both needed, unless the operator opts in.
func TestEnvMode_RefusesToStartOpen(t *testing.T) {
	clearFitGuardEnv(t)
	t.Setenv("OPENAI_API_KEY", "o-key")
	load := func() error {
		cfg, err := Load(missingConfig(t))
		if err != nil {
			t.Fatal(err)
		}
		return cfg.CheckEnvAccess()
	}
	if err := load(); err == nil || !strings.Contains(err.Error(), "FITGUARD_KEY") {
		t.Fatalf("no key: got %v", err)
	}
	t.Setenv("FITGUARD_KEY", "sk-guard-test")
	t.Setenv("FITGUARD_DAILY_LIMIT_USD", "5")
	if err := load(); err == nil || !strings.Contains(err.Error(), "FITGUARD_ADMIN_PASSWORD") {
		t.Fatalf("no login: got %v", err)
	}
	t.Setenv("FITGUARD_ADMIN_PASSWORD", "a-long-password")
	if err := load(); err != nil {
		t.Fatalf("key and login set: %v", err)
	}
	t.Setenv("FITGUARD_KEY", "")
	t.Setenv("FITGUARD_ADMIN_PASSWORD", "")
	t.Setenv(AllowOpenEnv, "true")
	if err := load(); err != nil {
		t.Fatalf("opted in: %v", err)
	}
}

// NaN, Inf and negative limits read as "no limit" to the enforcer, so
// they are refused wherever a limit comes in.
func TestBudgets_NaNInfNegativeAreRefused(t *testing.T) {
	for _, bad := range []string{"NaN", "Inf", "-inf", "-5", "0"} {
		clearFitGuardEnv(t)
		t.Setenv("OPENAI_API_KEY", "o-key")
		t.Setenv("FITGUARD_KEY", "sk-guard-test")
		t.Setenv("FITGUARD_DAILY_LIMIT_USD", bad)
		if _, err := Load(missingConfig(t)); err == nil {
			t.Errorf("FITGUARD_DAILY_LIMIT_USD=%s was accepted", bad)
		}
	}
	for _, bad := range []string{"-5", ".nan", ".inf"} {
		path := filepath.Join(t.TempDir(), "config.yaml")
		yaml := "providers:\n  openai:\n    api_key: x\nusers:\n  bob:\n    daily_limit_usd: " + bad + "\n"
		if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Errorf("daily_limit_usd: %s in config.yaml was accepted", bad)
		}
	}
}

// A key that leaks is revoked by taking it out of the environment, and a
// new admin password or name ends the old login.
func TestEnvMode_RemovingAKeyOrChangingTheLoginRevokesIt(t *testing.T) {
	start := func(prev *Config) *Config {
		t.Helper()
		cfg, err := Load(missingConfig(t))
		if err != nil {
			t.Fatal(err)
		}
		if prev != nil { // what the database would hand back
			cfg.Keys, cfg.Users, cfg.Dashboard, cfg.EnvApplied = prev.Keys, prev.Users, prev.Dashboard, prev.EnvApplied
		}
		if err := cfg.applyPinned(); err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	clearFitGuardEnv(t)
	t.Setenv("OPENAI_API_KEY", "o-key")
	t.Setenv("FITGUARD_KEY", "sk-guard-leaked")
	t.Setenv("FITGUARD_DAILY_LIMIT_USD", "5")
	t.Setenv("FITGUARD_ADMIN_PASSWORD", "first-password")
	first := start(nil)
	oldSecret := first.Dashboard.SessionSecret

	t.Setenv("FITGUARD_KEY", "")
	t.Setenv("FITGUARD_DAILY_LIMIT_USD", "")
	t.Setenv("FITGUARD_KEYS", "web:5:sk-guard-new")
	t.Setenv("FITGUARD_ADMIN_USER", "ops")
	t.Setenv("FITGUARD_ADMIN_PASSWORD", "second-password")
	second := start(first)

	if _, ok := second.Keys["sk-guard-leaked"]; ok {
		t.Fatal("the key removed from the environment still works")
	}
	if second.Keys["sk-guard-new"] != "web" {
		t.Fatal("the new key was not added")
	}
	if len(second.Dashboard.Users) != 1 || second.Dashboard.Users[0].Username != "ops" {
		t.Fatalf("dashboard users %+v, want only ops", second.Dashboard.Users)
	}
	if second.Dashboard.SessionSecret == "" || second.Dashboard.SessionSecret == oldSecret {
		t.Fatal("a new admin password must end the old sessions")
	}
}

// A setup anyone could use only listens on this machine, unless the
// operator says the network is private.
func TestListenAddr_OpenSetupsStayLocal(t *testing.T) {
	t.Setenv(AllowOpenEnv, "")
	cfg := &Config{Port: 8787}
	if addr, local := cfg.ListenAddr(); addr != "127.0.0.1:8787" || !local {
		t.Fatalf("no keys or login: got %s", addr)
	}
	cfg.Keys = map[string]string{"k": "u"}
	cfg.Dashboard.Users = []DashboardUser{{Username: "admin"}}
	if addr, local := cfg.ListenAddr(); addr != ":8787" || local {
		t.Fatalf("keys and login set: got %s", addr)
	}
	cfg.Keys = nil
	t.Setenv(AllowOpenEnv, "true")
	if addr, _ := cfg.ListenAddr(); addr != ":8787" {
		t.Fatalf("opted in: got %s", addr)
	}
}
