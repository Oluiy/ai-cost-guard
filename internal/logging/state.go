// Runtime settings (dashboard logins, virtual keys, budgets, fallbacks,
// cache settings) saved in the fitguard_state table, so a PaaS deploy
// needs one connection string and a redeploy loses nothing. See
// config.StorageConfig. The table is created in migrations.go.

package logging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Oluiy/ai-cost-guard/internal/config"
)

// stateName is the one row that holds all settings as a JSON document.
// One row is always read and written whole, so it can't be half updated
// (a budget saved without its key), and a new setting needs no migration.
// The last save wins: two instances saving at once can overwrite each
// other.
const stateName = "operational"

// The store is what Settings persists through.
var _ config.StateStore = (*Store)(nil)

// LoadState implements config.StateStore. ok is false when nothing has been
// saved yet (a fresh database).
func (s *Store) LoadState(ctx context.Context) (config.State, bool, error) {
	var raw string
	err := s.queryRow(ctx, `SELECT value FROM fitguard_state WHERE name = ?`, stateName).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return config.State{}, false, nil
	}
	if err != nil {
		return config.State{}, false, fmt.Errorf("reading settings: %w", err)
	}
	var st config.State
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return config.State{}, false, fmt.Errorf("settings in the database are not valid JSON (was the row edited by hand?): %w", err)
	}
	return st, true, nil
}

// SaveState implements config.StateStore.
func (s *Store) SaveState(ctx context.Context, st config.State) error {
	b, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("encoding settings: %w", err)
	}
	// SQLite (3.24+) and Postgres share this upsert syntax.
	_, err = s.exec(ctx,
		`INSERT INTO fitguard_state (name, value, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT (name) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		stateName, string(b), toDBTime(time.Now()))
	if err != nil {
		return fmt.Errorf("saving settings: %w", err)
	}
	return nil
}
