package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func loadText(t *testing.T, text string) (string, *Config) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, cfg
}

func readText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const envRefConfig = `port: ${T_PORT}
providers:
  openai: {api_key: ${T_OPENAI}}
  groq:
    api_key: "${T_GROQ}"
    base_url: https://${T_HOST}/v1
keys:
  ${T_VKEY}: alice
users:
  alice: {daily_limit_usd: 1}
dashboard:
  session_secret: ${T_SESSION}
  users:
    - username: first
      password_hash: ${T_HASH1}
    - username: second
      password_hash: ${T_HASH2}
trusted_proxies: [10.0.0.1, "${T_PROXY}"]
`

var envRefSecrets = map[string]string{
	"T_OPENAI": "SECRET-openai", "T_GROQ": "SECRET-groq", "T_HOST": "SECRET.example.com",
	"T_VKEY": "SECRET-vkey", "T_SESSION": "SECRET-session",
	"T_HASH1": "$2a$10$SECRETone", "T_HASH2": "$2a$10$SECRETtwo", "T_PROXY": "10.9.9.9",
}

func setEnvRefSecrets(t *testing.T) {
	t.Helper()
	t.Setenv("T_PORT", "9999")
	for k, v := range envRefSecrets {
		t.Setenv(k, v)
	}
}

// A dashboard save must never turn ${VAR} into the secret it stands for,
// and the saved file must still follow the environment afterwards.
func TestSave_KeepsEnvReferencesAcrossADashboardSave(t *testing.T) {
	setEnvRefSecrets(t)
	path, cfg := loadText(t, envRefConfig)
	s := NewSettings(path, cfg)
	for _, limit := range []float64{5, 7} { // twice: the second save must hold too
		e := s.Snapshot()
		e.Users["alice"] = limit
		if _, err := s.Apply(e); err != nil {
			t.Fatal(err)
		}
	}
	out := readText(t, path)
	if strings.Contains(out, "SECRET") {
		t.Fatalf("a secret was written to config.yaml:\n%s", out)
	}
	for name := range envRefSecrets {
		if !strings.Contains(out, "${"+name+"}") {
			t.Errorf("${%s} was lost:\n%s", name, out)
		}
	}

	t.Setenv("T_OPENAI", "rotated")
	t.Setenv("T_PORT", "1234")
	again, err := Load(path)
	if err != nil {
		t.Fatalf("saved config does not load: %v\n%s", err, out)
	}
	if again.Providers["openai"].APIKey != "rotated" || again.Port != 1234 {
		t.Errorf("saved config ignores the environment: key=%q port=%d", again.Providers["openai"].APIKey, again.Port)
	}
	if again.Users["alice"].DailyLimitUSD != 7 || again.Keys["SECRET-vkey"] != "alice" {
		t.Errorf("saved values lost: %+v %+v", again.Users, again.Keys)
	}
	if again.Dashboard.Users[1].PasswordHash != envRefSecrets["T_HASH2"] {
		t.Errorf("password hash did not round-trip: %q", again.Dashboard.Users[1].PasswordHash)
	}
}

// add-provider is run from a shell that usually lacks the service's
// environment, so references expand to nothing. They must survive.
func TestSave_KeepsReferencesThatAreUnsetHere(t *testing.T) {
	path, cfg := loadText(t, "providers:\n  openai:\n    api_key: ${T_NOT_SET_ANYWHERE}\n")
	cfg.Providers["groq"] = Provider{APIKey: "typed-in"}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	out := readText(t, path)
	if !strings.Contains(out, "${T_NOT_SET_ANYWHERE}") || !strings.Contains(out, "typed-in") {
		t.Fatalf("got:\n%s", out)
	}
}

// Changed values must win; unchanged neighbours keep their references even
// when an earlier list entry is removed.
func TestSave_ChangedValuesReplaceReferences(t *testing.T) {
	setEnvRefSecrets(t)
	path, cfg := loadText(t, envRefConfig)
	cfg.Dashboard.SessionSecret = "brand-new"
	cfg.Dashboard.Users = cfg.Dashboard.Users[1:]
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	out := readText(t, path)
	if strings.Contains(out, "${T_SESSION}") || !strings.Contains(out, "brand-new") {
		t.Errorf("new session secret not saved:\n%s", out)
	}
	if !strings.Contains(out, "${T_HASH2}") || strings.Contains(out, "T_HASH1") {
		t.Errorf("list entry lost its reference:\n%s", out)
	}
}

func TestSave_FromEnvConfigKeepsReferences(t *testing.T) {
	setEnvRefSecrets(t)
	t.Setenv("FITGUARD_CONFIG", envRefConfig)
	path := filepath.Join(t.TempDir(), "config.yaml")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	if out := readText(t, path); strings.Contains(out, "SECRET") {
		t.Fatalf("a secret was written:\n%s", out)
	}
}

// The budget reuses the cache's Redis when budget.redis_url is unset. That
// reuse must not put the expanded password into the file on Save.
func TestSave_BudgetReusingCacheRedisKeepsThePasswordOut(t *testing.T) {
	t.Setenv("FG_TEST_REDIS", "redis://:hunter2secret@cache:6379/0")
	path := filepath.Join(t.TempDir(), "config.yaml")
	yaml := "providers:\n  openai:\n    api_key: x\n" +
		"cache:\n  backend: redis\n  redis_url: ${FG_TEST_REDIS}\n" +
		"budget:\n  backend: redis\n"
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BudgetRedisURL() != "redis://:hunter2secret@cache:6379/0" {
		t.Fatalf("budget redis = %q", cfg.BudgetRedisURL())
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	out, _ := os.ReadFile(path)
	if strings.Contains(string(out), "hunter2secret") {
		t.Fatalf("Save wrote the Redis password into the file:\n%s", out)
	}
}
