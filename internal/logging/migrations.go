// Schema creation and upgrades for both databases. To change the schema,
// append a step to steps and raise SchemaVersion. Never edit a step that
// has shipped: a database that recorded step N has exactly what step N
// said when it ran. Postgres runs pending steps in one transaction under
// an advisory lock; SQLite re-runs its idempotent DDL on every start.

package logging

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/pterm/pterm"
)

// FitGuard manages its own tables, apart from any migration tool the
// operator's app uses (EF Core, Alembic, Prisma). Those tools should
// never see these tables, so give FitGuard its own database or schema.
//
// Applied steps are recorded in fitguard_schema_migrations. When none are
// pending, no DDL runs at all, so after `fitguard migrate` (or an admin
// running its --print-sql output) FitGuard can run as a user that may
// read and write but not create tables.

// SchemaVersion is the newest step this build knows. It must equal the
// last entry in steps.
const SchemaVersion = 1

// migrationsTable records which steps have been applied.
const migrationsTable = "fitguard_schema_migrations"

const migrationsDDL = `CREATE TABLE IF NOT EXISTS ` + migrationsTable + ` (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at TEXT NOT NULL
)`

type step struct {
	version int
	name    string
	// postgres is the step's SQL on Postgres, one statement per entry.
	// SQLite has no per-step SQL: see migrateSQLite.
	postgres func() []string
}

var steps = []step{
	{1, "baseline: request log, settings, batches", postgresBaseline},
}

// requestsDDL is the request log. timestamp is TEXT (UTC, fixed width) on
// both databases: it sorts correctly as a string, and one format means one
// code path for every time filter.
func requestsDDL(table, idCol, realType string) string {
	return `CREATE TABLE IF NOT EXISTS ` + table + ` (
	id ` + idCol + `,
	timestamp TEXT NOT NULL,
	user_id TEXT NOT NULL,
	model TEXT NOT NULL,
	prompt_tokens INTEGER NOT NULL,
	completion_tokens INTEGER NOT NULL,
	cost_usd ` + realType + ` NOT NULL,
	latency_ms BIGINT NOT NULL,
	cache_hit INTEGER NOT NULL,
	finish_reason TEXT,
	status_code INTEGER NOT NULL
)`
}

// requestsIndexes serve the per-user budget lookup and the dashboard's
// time filters. SQLite keeps its original index names, which existing
// fitguard.db files already have.
func requestsIndexes(table string) []string {
	prefix := "idx_requests"
	if table != "requests" {
		prefix = "idx_" + table
	}
	return []string{
		`CREATE INDEX IF NOT EXISTS ` + prefix + `_user_ts ON ` + table + `(user_id, timestamp)`,
		`CREATE INDEX IF NOT EXISTS ` + prefix + `_ts ON ` + table + `(timestamp)`,
	}
}

const stateDDL = `CREATE TABLE IF NOT EXISTS fitguard_state (
	name TEXT PRIMARY KEY,
	value TEXT NOT NULL,
	updated_at TEXT NOT NULL
)`

func batchesDDL(realType string) []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS fitguard_files (
	file_id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL,
	provider TEXT NOT NULL,
	models TEXT NOT NULL,
	estimated_usd ` + realType + ` NOT NULL,
	created_at TEXT NOT NULL
)`,
		`CREATE TABLE IF NOT EXISTS fitguard_batches (
	batch_id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL,
	provider TEXT NOT NULL,
	endpoint TEXT NOT NULL,
	status TEXT NOT NULL,
	output_file_id TEXT NOT NULL,
	error_file_id TEXT NOT NULL,
	estimated_usd ` + realType + ` NOT NULL,
	settled INTEGER NOT NULL,
	cost_usd ` + realType + ` NOT NULL,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
)`,
		`CREATE INDEX IF NOT EXISTS idx_fitguard_batches_pending ON fitguard_batches(settled)`,
	}
}

// detailColumns were added to the request log after the first release.
// Old rows read back as zero.
var detailColumns = []struct{ name, ddl string }{
	{"cached_tokens", "INTEGER NOT NULL DEFAULT 0"},
	{"cache_write_tokens", "INTEGER NOT NULL DEFAULT 0"},
	{"input_cost_usd", "REAL NOT NULL DEFAULT 0"},
	{"cached_cost_usd", "REAL NOT NULL DEFAULT 0"},
	{"cache_write_cost_usd", "REAL NOT NULL DEFAULT 0"},
	{"output_cost_usd", "REAL NOT NULL DEFAULT 0"},
	{"tool_uses", "INTEGER NOT NULL DEFAULT 0"},
	{"kind", "TEXT NOT NULL DEFAULT ''"},
	{"units", "REAL NOT NULL DEFAULT 0"},
}

func postgresBaseline() []string {
	const table, real = "fitguard_requests", "DOUBLE PRECISION"
	out := []string{requestsDDL(table, "BIGSERIAL PRIMARY KEY", real)}
	out = append(out, requestsIndexes(table)...)
	// Adds the detail columns to a table created before steps were
	// recorded. A no-op on a fresh table.
	for _, c := range detailColumns {
		out = append(out, `ALTER TABLE `+table+` ADD COLUMN IF NOT EXISTS `+c.name+` `+strings.ReplaceAll(c.ddl, "REAL", real))
	}
	out = append(out, stateDDL)
	return append(out, batchesDDL(real)...)
}

// migrate brings the store's tables up to SchemaVersion.
func (s *Store) migrate() error {
	if s.pg {
		return s.migratePostgres()
	}
	return s.migrateSQLite()
}

// appliedVersion is the newest recorded step, or 0 when there is none or
// the table doesn't exist yet.
func appliedVersion(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, pg bool) (int, error) {
	var exists bool
	if pg {
		if err := q.QueryRowContext(ctx, `SELECT to_regclass('`+migrationsTable+`') IS NOT NULL`).Scan(&exists); err != nil {
			return 0, err
		}
	} else {
		var n int
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = '`+migrationsTable+`'`).Scan(&n); err != nil {
			return 0, err
		}
		exists = n > 0
	}
	if !exists {
		return 0, nil
	}
	var v sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT MAX(version) FROM `+migrationsTable).Scan(&v); err != nil {
		return 0, err
	}
	return int(v.Int64), nil
}

// AppliedSchemaVersion is the newest schema step recorded in this database.
func (s *Store) AppliedSchemaVersion(ctx context.Context) (int, error) {
	return appliedVersion(ctx, s.db, s.pg)
}

func warnIfNewer(applied int) {
	if applied > SchemaVersion {
		pterm.Warning.Printfln("the database was set up by a newer FitGuard (schema step %d; this version knows up to %d). "+
			"It should keep working, but upgrade FitGuard to match.", applied, SchemaVersion)
	}
}

// advisoryLockKey makes instances that start at once against the same
// Postgres migrate one at a time. Any fixed number works.
const advisoryLockKey = 7_461_783_201

func (s *Store) migratePostgres() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	applied, err := appliedVersion(ctx, s.db, true)
	if err != nil {
		return fmt.Errorf("reading the schema version: %w", err)
	}
	warnIfNewer(applied)
	if applied >= SchemaVersion {
		return nil // nothing to do, and no DDL attempted
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, advisoryLockKey); err != nil {
		return fmt.Errorf("waiting for other FitGuard instances to finish upgrading the database: %w", err)
	}
	defer conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, advisoryLockKey)

	// Postgres DDL is transactional, so a failed step leaves nothing half
	// done.
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, migrationsDDL); err != nil {
		return permissionHint(fmt.Errorf("creating %s: %w", migrationsTable, err))
	}
	// Read again under the lock: another instance may have just finished.
	if applied, err = appliedVersion(ctx, tx, true); err != nil {
		return err
	}
	for _, st := range steps {
		if st.version <= applied {
			continue
		}
		for _, stmt := range st.postgres() {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return permissionHint(fmt.Errorf("schema step %d (%s): %w", st.version, st.name, err))
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+migrationsTable+` (version, name, applied_at) VALUES ($1, $2, $3)`,
			st.version, st.name, toDBTime(time.Now())); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// permissionHint adds what to do when err is Postgres refusing DDL.
func permissionHint(err error) error {
	if strings.Contains(err.Error(), "permission denied") || strings.Contains(err.Error(), "42501") {
		return fmt.Errorf("%w. This database user may not create tables: have an administrator run "+
			"`fitguard migrate --print-sql` output once, or run `fitguard migrate` with a user that can", err)
	}
	return err
}

// migrateSQLite creates the same tables on SQLite. The file is FitGuard's
// own, so the idempotent DDL simply runs on every start, then the steps
// are recorded. New SQLite changes go here, not in a step.
func (s *Store) migrateSQLite() error {
	ctx := context.Background()
	applied, err := appliedVersion(ctx, s.db, false)
	if err != nil {
		return err
	}
	warnIfNewer(applied)

	stmts := []string{requestsDDL("requests", "INTEGER PRIMARY KEY AUTOINCREMENT", "REAL")}
	stmts = append(stmts, requestsIndexes("requests")...)
	stmts = append(stmts, stateDDL)
	stmts = append(stmts, batchesDDL("REAL")...)
	stmts = append(stmts, migrationsDDL)
	for _, stmt := range stmts {
		if _, err := s.db.Exec(stmt); err != nil {
			return err
		}
	}
	if err := s.addMissingSQLiteColumns(); err != nil {
		return err
	}
	for _, st := range steps {
		if st.version <= applied {
			continue
		}
		if _, err := s.db.Exec(`INSERT OR IGNORE INTO `+migrationsTable+` (version, name, applied_at) VALUES (?, ?, ?)`,
			st.version, st.name, toDBTime(time.Now())); err != nil {
			return err
		}
	}
	return nil
}

// addMissingSQLiteColumns adds detailColumns to an older requests table.
// SQLite has no ADD COLUMN IF NOT EXISTS, so it checks what is there.
func (s *Store) addMissingSQLiteColumns() error {
	rows, err := s.db.Query(`PRAGMA table_info(requests)`)
	if err != nil {
		return fmt.Errorf("reading requests schema: %w", err)
	}
	have := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, c := range detailColumns {
		if have[c.name] {
			continue
		}
		if _, err := s.db.Exec(`ALTER TABLE requests ADD COLUMN ` + c.name + ` ` + c.ddl); err != nil {
			return fmt.Errorf("adding requests.%s: %w", c.name, err)
		}
	}
	return nil
}

var sqlIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)

// PostgresMigrationSQL is every step as one script, for an administrator
// to run when FitGuard's own user may not create tables. It is safe to
// run again after an upgrade. schema is FitGuard's schema ("" for
// public). grantTo, if set, is the user FitGuard runs as; it gets read
// and write access to every table in that schema, not only FitGuard's.
func PostgresMigrationSQL(schema, grantTo string) (string, error) {
	for what, v := range map[string]string{"schema": schema, "user": grantTo} {
		if v != "" && !sqlIdentifier.MatchString(v) {
			return "", fmt.Errorf("%s %q must be letters, digits and underscores", what, v)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "-- FitGuard database setup, schema steps 1 to %d. Safe to run more than once.\n", SchemaVersion)
	b.WriteString("BEGIN;\n\n")
	target := "public"
	if schema != "" {
		target = schema
		fmt.Fprintf(&b, "CREATE SCHEMA IF NOT EXISTS %s;\nSET LOCAL search_path TO %s;\n\n", schema, schema)
	}
	b.WriteString(migrationsDDL + ";\n\n")
	for _, st := range steps {
		fmt.Fprintf(&b, "-- step %d: %s\n", st.version, st.name)
		for _, stmt := range st.postgres() {
			b.WriteString(stmt + ";\n")
		}
		fmt.Fprintf(&b, "INSERT INTO %s (version, name, applied_at) VALUES (%d, '%s', to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS.MS')) ON CONFLICT (version) DO NOTHING;\n\n",
			migrationsTable, st.version, strings.ReplaceAll(st.name, "'", "''"))
	}
	if grantTo != "" {
		fmt.Fprintf(&b, "-- read and write access for the user FitGuard runs as\n")
		fmt.Fprintf(&b, "GRANT USAGE ON SCHEMA %s TO %s;\n", target, grantTo)
		// FitGuard's own tables only. "ALL TABLES IN SCHEMA" would also
		// hand FitGuard's user the app's tables when both share a schema.
		fmt.Fprintf(&b, "GRANT SELECT, INSERT, UPDATE, DELETE ON fitguard_requests, fitguard_state, fitguard_files, fitguard_batches, %s TO %s;\n",
			migrationsTable, grantTo)
		fmt.Fprintf(&b, "GRANT USAGE, SELECT ON SEQUENCE fitguard_requests_id_seq TO %s;\n\n", grantTo)
	}
	b.WriteString("COMMIT;\n")
	return b.String(), nil
}
