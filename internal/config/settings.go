// Settings: the part of the config that changes while FitGuard runs
// (cache, fallback, budgets, keys, dashboard login), shared by request
// goroutines and the dashboard. Apply is the dashboard's write path. Where
// settings are stored is in settings_state.go and state.go.

package config

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"

	"github.com/Oluiy/ai-cost-guard/internal/cost"
)

// generateKey returns a random gateway-issued virtual API key.
func generateKey() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating key: %w", err)
	}
	return "sk-guard-" + hex.EncodeToString(b), nil
}

// Settings guards the parts of Config that change while FitGuard runs:
// cache on/off and TTL, the fallback list, budgets, virtual keys and the
// dashboard login. Provider keys, port and data_dir never change.
//
// Request goroutines read these while the dashboard writes them. Use the
// methods only: reading cfg.Cache.TTL directly while Apply runs is a data
// race.
type Settings struct {
	mu   sync.RWMutex
	path string
	cfg  *Config
	// store, when set, is where settings are saved instead of the
	// config file (see StorageConfig).
	store StateStore
	// saves counts persists. Reload compares it before and after reading
	// the store, so a read that started before a save can't undo it.
	saves uint64
}

// NewSettings wraps cfg for live updates, persisting to path on change.
// An empty path applies changes in memory only.
func NewSettings(path string, cfg *Config) *Settings {
	return &Settings{path: path, cfg: cfg}
}

// CacheEnabled reports whether response caching is currently on.
func (s *Settings) CacheEnabled() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Cache.Enabled
}

// CacheTTLSeconds is how long a cached response stays valid.
func (s *Settings) CacheTTLSeconds() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Cache.TTL
}

// Fallback returns a copy of the fallback model list.
func (s *Settings) Fallback() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, len(s.cfg.Fallback))
	copy(out, s.cfg.Fallback)
	return out
}

// Budget returns the daily limit for userID and whether one is configured.
// "No entry" and "a zero limit" differ to the budget enforcer: fail_closed
// refuses the first, while 0 always means unlimited.
func (s *Settings) Budget(userID string) (Budget, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.cfg.Users[userID]
	return b, ok
}

// Editable is the JSON the dashboard settings page reads and writes. It is
// separate from Config so the API can't start exposing credentials by
// accident.
type Editable struct {
	CacheEnabled    bool               `json:"cache_enabled"`
	CacheTTLSeconds int                `json:"cache_ttl_seconds"`
	Fallback        []string           `json:"fallback"`
	Users           map[string]float64 `json:"users"` // user_id -> daily_limit_usd

	// Providers and AvailableModels are read-only (ignored on write), so
	// the fallback picker only offers models a configured provider serves.
	Providers       []string `json:"providers,omitempty"`
	AvailableModels []string `json:"available_models,omitempty"`
}

// Snapshot returns the current editable settings, deep-copied.
func (s *Settings) Snapshot() Editable {
	s.mu.RLock()
	defer s.mu.RUnlock()

	users := make(map[string]float64, len(s.cfg.Users))
	for id, b := range s.cfg.Users {
		users[id] = b.DailyLimitUSD
	}
	fallback := make([]string, len(s.cfg.Fallback))
	copy(fallback, s.cfg.Fallback)

	providerNames := make([]string, 0, len(s.cfg.Providers))
	for name := range s.cfg.Providers {
		providerNames = append(providerNames, name)
	}
	sort.Strings(providerNames)

	return Editable{
		CacheEnabled:    s.cfg.Cache.Enabled,
		CacheTTLSeconds: s.cfg.Cache.TTL,
		Fallback:        fallback,
		Users:           users,
		Providers:       providerNames,
		AvailableModels: cost.ChatModelsFor(providerNames),
	}
}

// maxCacheTTLSeconds caps a cache entry at 30 days, so a mistyped value
// can't keep entries in memory forever.
const maxCacheTTLSeconds = 60 * 60 * 24 * 30

// ValidateEditable checks e without applying it. It needs no lock, so the
// checks that read live settings are in Apply.
func ValidateEditable(e Editable) error {
	if e.CacheTTLSeconds < 1 || e.CacheTTLSeconds > maxCacheTTLSeconds {
		return fmt.Errorf("cache_ttl_seconds must be between 1 and %d (30 days), got %d",
			maxCacheTTLSeconds, e.CacheTTLSeconds)
	}
	for id, limit := range e.Users {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("user id cannot be empty or whitespace")
		}
		if err := CheckDailyLimit(id, limit); err != nil {
			return err
		}
	}
	for i, model := range e.Fallback {
		if strings.TrimSpace(model) == "" {
			return fmt.Errorf("fallback[%d] cannot be empty or whitespace", i)
		}
	}
	return nil
}

// checkKeysStillBudgeted rejects an update that drops the budget of a
// user_id a virtual key still maps to: no budget entry means unlimited
// spend. A limit of 0 is the explicit way to make a key unmetered.
func (s *Settings) checkKeysStillBudgeted(next map[string]float64) error {
	orphaned := map[string]bool{}
	for _, userID := range s.cfg.Keys {
		if _, ok := next[userID]; !ok {
			orphaned[userID] = true
		}
	}
	if len(orphaned) == 0 {
		return nil
	}

	names := make([]string, 0, len(orphaned))
	for id := range orphaned {
		names = append(names, id)
	}
	sort.Strings(names)

	return fmt.Errorf("cannot remove the budget for %s: a virtual key still maps to %s, "+
		"and removing the limit would let that key spend without a cap. "+
		"Set the limit to 0 if you intend it to be unmetered, or remove the key from `keys:` first",
		strings.Join(names, ", "), pluralSubject(len(names)))
}

func pluralSubject(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

// Apply validates e, swaps it into live state, and saves it. A rejected
// update changes nothing, and a failed save rolls the memory change back,
// so the running process and the stored settings never disagree.
//
// A user in e.Users with no key gets a new one, or it would have a budget
// nobody can use. The new keys are returned by user_id so the caller can
// show them once.
func (s *Settings) Apply(e Editable) (issuedKeys map[string]string, err error) {
	if err := ValidateEditable(e); err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.checkKeysStillBudgeted(e.Users); err != nil {
		return nil, err
	}
	// Here, not in ValidateEditable: it reads s.cfg.Providers.
	if err := ValidateFallback(e.Fallback, s.cfg.Providers); err != nil {
		return nil, err
	}

	prevCache := s.cfg.Cache
	prevUsers := s.cfg.Users
	prevFallback := s.cfg.Fallback
	prevKeys := s.cfg.Keys

	hasKey := make(map[string]bool, len(s.cfg.Keys))
	for _, userID := range s.cfg.Keys {
		hasKey[userID] = true
	}

	users := make(map[string]Budget, len(e.Users))
	keys := make(map[string]string, len(s.cfg.Keys))
	for k, v := range s.cfg.Keys {
		keys[k] = v
	}
	issued := map[string]string{}
	for id, limit := range e.Users {
		users[id] = Budget{DailyLimitUSD: limit}
		if !hasKey[id] {
			key, kerr := generateKey()
			if kerr != nil {
				return nil, fmt.Errorf("issuing key for %q: %w", id, kerr)
			}
			keys[key] = id
			issued[id] = key
		}
	}
	fallback := make([]string, len(e.Fallback))
	copy(fallback, e.Fallback)

	s.cfg.Cache.Enabled = e.CacheEnabled
	s.cfg.Cache.TTL = e.CacheTTLSeconds
	s.cfg.Users = users
	s.cfg.Fallback = fallback
	s.cfg.Keys = keys

	if err := s.persistLocked(); err != nil {
		s.cfg.Cache = prevCache
		s.cfg.Users = prevUsers
		s.cfg.Fallback = prevFallback
		s.cfg.Keys = prevKeys
		return nil, fmt.Errorf("persisting settings: %w", err)
	}
	return issued, nil
}

// CheckDailyLimit rejects a daily limit that would quietly turn off the
// budget. A negative limit, NaN and Inf all slip past "limit <= 0 means
// unlimited" style checks (NaN compares false against every number), so
// every place a limit comes in (config file, environment, dashboard,
// `fitguard init`) goes through here. 0 is allowed: it means unlimited.
func CheckDailyLimit(user string, usd float64) error {
	if math.IsNaN(usd) || math.IsInf(usd, 0) {
		return fmt.Errorf("daily limit for %q must be a number, got %v", user, usd)
	}
	if usd < 0 {
		return fmt.Errorf("daily limit for %q cannot be negative, got %v", user, usd)
	}
	return nil
}
