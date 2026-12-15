package logging

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSQLite_RecordsTheSchemaVersionAndReopens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.db")
	for i := 0; i < 2; i++ {
		s, err := Open(path)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		v, err := s.AppliedSchemaVersion(context.Background())
		s.Close()
		if err != nil || v != SchemaVersion {
			t.Fatalf("open %d: version %d err %v, want %d", i, v, err, SchemaVersion)
		}
	}
}

// pgAdmin connects as the test superuser. Every test below gets its own
// schema and, where needed, its own role, removed afterwards.
func pgAdmin(t *testing.T) (*sql.DB, string) {
	t.Helper()
	base := os.Getenv("FITGUARD_TEST_POSTGRES_URL")
	if base == "" {
		t.Skip("FITGUARD_TEST_POSTGRES_URL not set")
	}
	db, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, base
}

func withParams(t *testing.T, base string, user, password, schema string) string {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	if user != "" {
		u.User = url.UserPassword(user, password)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String()
}

func uniqueName(prefix string) string {
	return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
}

// The locked-down setup: FitGuard's database user may read and write but
// not create anything. Before an administrator runs the printed SQL,
// FitGuard refuses with a message saying what to do; after, it starts and
// works without attempting any DDL.
func TestPostgres_LockedDownUserAfterPrintedSQL(t *testing.T) {
	admin, base := pgAdmin(t)
	schema, role := uniqueName("fg_locked"), uniqueName("fg_app")
	for _, q := range []string{
		`CREATE ROLE ` + role + ` LOGIN PASSWORD 'pw-for-test'`,
		`REVOKE CREATE ON SCHEMA public FROM PUBLIC`,
	} {
		if _, err := admin.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		admin.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`)
		admin.Exec(`DROP OWNED BY ` + role)
		admin.Exec(`DROP ROLE IF EXISTS ` + role)
	})
	app := withParams(t, base, role, "pw-for-test", schema)

	if _, err := OpenPostgres(app); err == nil || !strings.Contains(err.Error(), "fitguard migrate") {
		t.Fatalf("before setup: got %v, want a refusal pointing at `fitguard migrate`", err)
	}

	script, err := PostgresMigrationSQL(schema, role)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // the script must be safe to run twice
		if _, err := admin.Exec(script); err != nil {
			t.Fatalf("running the printed SQL (pass %d): %v\n%s", i+1, err, script)
		}
	}

	s, err := OpenPostgres(app)
	if err != nil {
		t.Fatalf("after setup, the locked-down user can't start: %v", err)
	}
	defer s.Close()
	ctx := context.Background()
	if _, err := s.Insert(ctx, Record{UserID: "a", Model: "gpt-4o", CostUSD: 1, StatusCode: 200}); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := s.SaveBatchFile(ctx, BatchFile{FileID: "file-1", UserID: "a", Provider: "openai"}); err != nil {
		t.Fatalf("batch tables: %v", err)
	}
	if v, err := s.AppliedSchemaVersion(ctx); err != nil || v != SchemaVersion {
		t.Fatalf("version %d err %v", v, err)
	}
}

// Several instances starting together on a fresh database apply each step
// once, and all start.
func TestPostgres_ConcurrentStartsMigrateOnce(t *testing.T) {
	admin, base := pgAdmin(t)
	schema := uniqueName("fg_race")
	t.Cleanup(func() { admin.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`) })
	dsn := withParams(t, base, "", "", schema)

	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := OpenPostgres(dsn)
			if err == nil {
				s.Close()
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("an instance failed to start: %v", err)
		}
	}
	var rows int
	if err := admin.QueryRow(`SELECT COUNT(*) FROM ` + schema + `.` + migrationsTable).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != SchemaVersion {
		t.Fatalf("%d step rows, want %d", rows, SchemaVersion)
	}
}

// What --print-sql gives an administrator must build exactly the tables
// FitGuard builds itself.
func TestPostgres_PrintedSQLMatchesWhatFitGuardBuilds(t *testing.T) {
	admin, base := pgAdmin(t)
	byFitGuard, byScript := uniqueName("fg_self"), uniqueName("fg_script")
	t.Cleanup(func() {
		admin.Exec(`DROP SCHEMA IF EXISTS ` + byFitGuard + ` CASCADE`)
		admin.Exec(`DROP SCHEMA IF EXISTS ` + byScript + ` CASCADE`)
	})
	s, err := OpenPostgres(withParams(t, base, "", "", byFitGuard))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	script, _ := PostgresMigrationSQL(byScript, "")
	if _, err := admin.Exec(script); err != nil {
		t.Fatal(err)
	}

	describe := func(schema string) string {
		rows, err := admin.Query(`SELECT table_name, column_name, data_type, is_nullable, COALESCE(column_default, '')
			FROM information_schema.columns WHERE table_schema = $1 ORDER BY table_name, column_name`, schema)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var b strings.Builder
		for rows.Next() {
			var tbl, col, typ, null, def string
			rows.Scan(&tbl, &col, &typ, &null, &def)
			def = strings.ReplaceAll(def, schema+".", "") // sequence names carry the schema
			fmt.Fprintf(&b, "%s.%s %s %s %s\n", tbl, col, typ, null, def)
		}
		return b.String()
	}
	self, scripted := describe(byFitGuard), describe(byScript)
	if self == "" || self != scripted {
		t.Fatalf("tables differ.\nFitGuard built:\n%s\nscript built:\n%s", self, scripted)
	}
}

// A database created before steps were recorded (an early Postgres setup
// whose request log lacks the later columns) is upgraded and recorded.
func TestPostgres_UpgradesAnUnrecordedDatabase(t *testing.T) {
	admin, base := pgAdmin(t)
	schema := uniqueName("fg_old")
	t.Cleanup(func() { admin.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`) })
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema + `; SET search_path TO ` + schema + `; ` +
		requestsDDL("fitguard_requests", "BIGSERIAL PRIMARY KEY", "DOUBLE PRECISION") + `;
		INSERT INTO fitguard_requests (timestamp, user_id, model, prompt_tokens, completion_tokens, cost_usd, latency_ms, cache_hit, status_code)
		VALUES ('2026-12-01 10:00:00.000', 'old', 'gpt-4o', 1, 1, 0.5, 1, 0, 200); SET search_path TO public`); err != nil {
		t.Fatal(err)
	}
	s, err := OpenPostgres(withParams(t, base, "", "", schema))
	if err != nil {
		t.Fatalf("upgrade failed: %v", err)
	}
	defer s.Close()
	rows, err := s.RecordsAfter(context.Background(), 0, 10)
	if err != nil || len(rows) != 1 || rows[0].UserID != "old" {
		t.Fatalf("old row lost or unreadable: %v %+v", err, rows)
	}
	if v, _ := s.AppliedSchemaVersion(context.Background()); v != SchemaVersion {
		t.Fatalf("version %d", v)
	}
}
