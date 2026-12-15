// Saving and loading Settings: to the config file, or to a StateStore (the
// database) when storage.state is "database". Also the lookups the request
// path uses for keys and the dashboard login.

package config

import (
	"context"
	"crypto/subtle"
	"fmt"
	"time"
)

const stateTimeout = 10 * time.Second

// persistLocked saves the current settings: to the store when one is
// attached, else to the config file, else (no path, as in tests) nowhere.
// The caller holds s.mu.
func (s *Settings) persistLocked() error {
	s.saves++
	if s.store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
		defer cancel()
		return s.store.SaveState(ctx, s.cfg.State())
	}
	if s.path != "" {
		return Save(s.path, s.cfg)
	}
	return nil
}

// AttachStore makes store the home of the settings.
//
// On the first start (nothing stored yet) the config's settings seed the
// store and seeded is true. After that the store wins and the config's
// copy is ignored, so a dashboard edit or password reset survives a
// redeploy from the same config. Environment settings that changed are
// then applied on top (applyPinnedLocked).
func (s *Settings) AttachStore(ctx context.Context, store StateStore) (seeded bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	st, ok, err := store.LoadState(ctx)
	if err != nil {
		return false, fmt.Errorf("loading settings from the database: %w", err)
	}
	if !ok {
		if err := store.SaveState(ctx, s.cfg.State()); err != nil {
			return false, fmt.Errorf("seeding settings into the database: %w", err)
		}
		seeded = true
	} else {
		s.cfg.applyState(st)
	}
	s.store = store
	if err := s.applyPinnedLocked(); err != nil {
		return seeded, fmt.Errorf("applying keys and login from the environment: %w", err)
	}
	return seeded, nil
}

// applyPinnedLocked applies environment settings that are new or changed
// since the last start (environment-only mode) and saves the result.
// Unchanged variables leave stored values, dashboard edits included,
// alone. See Config.applyPinned.
func (s *Settings) applyPinnedLocked() error {
	if s.cfg.Pinned == nil {
		return nil
	}
	if err := s.cfg.applyPinned(); err != nil {
		return err
	}
	return s.persistLocked()
}

// Reload re-reads the settings from the store, so a change made through
// another instance (or by `fitguard reset-dashboard-password`) takes
// effect here without a restart. No-op without a store.
//
// The store is read without holding the lock. A save made here during that
// read is undone in memory until the next Reload.
func (s *Settings) Reload(ctx context.Context) error {
	s.mu.RLock()
	store, savesBefore := s.store, s.saves
	s.mu.RUnlock()
	if store == nil {
		return nil
	}
	st, ok, err := store.LoadState(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A save landed while we were reading, so st may be older than memory.
	// The next Reload picks up whatever is newest.
	if s.saves == savesBefore {
		s.cfg.applyState(st)
	}
	return nil
}

// Dashboard returns a copy of the live dashboard login settings.
func (s *Settings) Dashboard() DashboardConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d := s.cfg.Dashboard
	d.Users = append([]DashboardUser(nil), d.Users...)
	return d
}

// ReplaceDashboard swaps the dashboard login settings and persists them,
// rolling back in memory if the write fails.
func (s *Settings) ReplaceDashboard(d DashboardConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.cfg.Dashboard
	s.cfg.Dashboard = d
	if err := s.persistLocked(); err != nil {
		s.cfg.Dashboard = prev
		return err
	}
	return nil
}

// HasKeys reports whether any virtual key is configured. With none, the
// gateway runs with no authentication (single-tenant mode).
func (s *Settings) HasKeys() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.cfg.Keys) > 0
}

// UserForKey resolves a virtual key to its user_id. It compares against
// every key with a constant-time compare and doesn't stop at a match, so
// timing can't reveal how close a guess was.
func (s *Settings) UserForKey(token string) (userID string, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tokenBytes := []byte(token)
	for key, uid := range s.cfg.Keys {
		if len(key) == len(token) && subtle.ConstantTimeCompare([]byte(key), tokenBytes) == 1 {
			userID, ok = uid, true
		}
	}
	return userID, ok
}
