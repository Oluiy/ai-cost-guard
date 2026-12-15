// Package logging stores the request log, runtime settings and batch
// ownership in SQLite (the default) or Postgres. This file opens the
// database and holds the request-log queries the budget and dashboard
// use. Tables are created in migrations.go. Write SQL with "?"
// placeholders; rebind turns them into $1, $2 on Postgres.
package logging

import (
	"context"
	"database/sql"
	"fmt"
	neturl "net/url"
	"os"
	"regexp"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
	"github.com/pterm/pterm"
	_ "modernc.org/sqlite"
)

// timeLayout is SQLite's datetime format, so strftime() works on the
// column and fixed-width TEXT sorts in time order. Always UTC: a time in
// another zone would compare wrongly as text.
const timeLayout = "2006-01-02 15:04:05.000"

func toDBTime(t time.Time) string {
	return t.UTC().Format(timeLayout)
}

func fromDBTime(s string) (time.Time, error) {
	return time.ParseInLocation(timeLayout, s, time.UTC)
}

// modelInClause builds " AND model IN (?,?,...)" and its args, or ("", nil)
// when providerModels is empty. This is how a provider filter reaches SQL:
// see requestFilterWhere.
func modelInClause(providerModels []string) (string, []any) {
	if len(providerModels) == 0 {
		return "", nil
	}
	placeholders := strings.Repeat("?,", len(providerModels))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(providerModels))
	for i, m := range providerModels {
		args[i] = m
	}
	return ` AND model IN (` + placeholders + `)`, args
}

// Record is one logged proxy request.
type Record struct {
	ID               int64
	Timestamp        time.Time
	UserID           string
	Model            string
	PromptTokens     int
	CompletionTokens int
	CostUSD          float64
	LatencyMS        int64
	CacheHit         bool
	FinishReason     string
	StatusCode       int

	// Detail that lets the dashboard explain a cost. The parts are priced
	// at log time and add up to CostUSD, so they stay right after prices
	// change. Rows logged before these columns existed have zeros.
	CachedTokens      int
	CacheWriteTokens  int
	InputCostUSD      float64 // uncached input
	CachedCostUSD     float64
	CacheWriteCostUSD float64
	OutputCostUSD     float64
	// ToolUses counts provider-side tool runs. Their fees are not in
	// CostUSD.
	ToolUses int
	// Kind is "chat", "response", "embedding", "image", "speech" or "transcription".
	// Units is the billing unit for image, speech and transcription:
	// images, characters or seconds. Token kinds use the token columns.
	Kind  string
	Units float64
}

// Store is FitGuard's database: SQLite by default, or Postgres for hosts
// with no persistent disk or more than one instance. The two differ only
// in rebind, requestsTable, the DDL in migrations.go, the time bucket in
// TimeSeriesSince, and how Insert gets the new id.
type Store struct {
	db *sql.DB
	pg bool
}

// requestsTable is the request log's table name. A Postgres database may
// be shared with the operator's app, which could own a "requests" table
// that CREATE TABLE IF NOT EXISTS would quietly reuse. A SQLite file is
// FitGuard's alone, so it keeps the name existing fitguard.db files have.
func (s *Store) requestsTable() string {
	if s.pg {
		return "fitguard_requests"
	}
	return "requests"
}

// rebind rewrites "?" placeholders to Postgres's "$1, $2, ...". A plain
// scan is safe only because no query here has a literal "?" in it.
func (s *Store) rebind(q string) string {
	if !s.pg {
		return q
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(q); i++ {
		if q[i] == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteByte(q[i])
	}
	return b.String()
}

func (s *Store) query(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return s.db.QueryContext(ctx, s.rebind(q), args...)
}

func (s *Store) queryRow(ctx context.Context, q string, args ...any) *sql.Row {
	return s.db.QueryRowContext(ctx, s.rebind(q), args...)
}

func (s *Store) exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return s.db.ExecContext(ctx, s.rebind(q), args...)
}

// DB returns the underlying handle, so other tables share this pool
// instead of opening a second one.
func (s *Store) DB() *sql.DB { return s.db }

// Postgres reports whether this store is backed by Postgres.
func (s *Store) Postgres() bool { return s.pg }

// OpenPostgres connects to Postgres at url (postgres://user:pass@host/db)
// and brings the tables up to date. The pool is small because these are
// often free-tier databases with few connections.
func OpenPostgres(url string) (*Store, error) {
	db, err := sql.Open("pgx", NormalizePostgresURL(url))
	if err != nil {
		return nil, fmt.Errorf("opening postgres: %w", err)
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(30 * time.Minute)

	// sql.Open doesn't connect. Fail now with a useful message, not on the
	// first request.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connecting to postgres: %w (check the URL, that the database is reachable from here, and sslmode)", err)
	}

	// FitGuard's own schema (storage.postgres_schema, sent as search_path)
	// must exist before tables go in it. Check first: CREATE SCHEMA IF NOT
	// EXISTS needs CREATE permission even when the schema exists, and a
	// read-write user set up by `fitguard migrate` doesn't have it.
	if schema := searchPathSchema(url); schema != "" {
		var exists bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, schema).Scan(&exists); err != nil {
			db.Close()
			return nil, err
		}
		if !exists {
			// When several instances start at once, all but one get a
			// duplicate-key error (23505) despite IF NOT EXISTS. It means
			// another instance created it.
			if _, err := db.ExecContext(ctx, `CREATE SCHEMA IF NOT EXISTS "`+schema+`"`); err != nil && !strings.Contains(err.Error(), "23505") {
				db.Close()
				return nil, permissionHint(fmt.Errorf("creating schema %q: %w", schema, err))
			}
		}
	}

	s := &Store{db: db, pg: true}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// NormalizePostgresURL accepts URL forms other stacks use, so FitGuard can
// share an app's DATABASE_URL as is:
//
//   - postgresql+psycopg2:// and postgresql+asyncpg:// (SQLAlchemy) lose
//     the driver suffix, which the Go driver can't parse.
//   - ?ssl=require (asyncpg) becomes ?sslmode=require. Otherwise it is
//     sent to the server as an unknown setting and refused.
func NormalizePostgresURL(raw string) string {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return raw
	}
	if base, _, hasDriver := strings.Cut(scheme, "+"); hasDriver {
		scheme = base
	}
	u, err := neturl.Parse(scheme + "://" + rest)
	if err != nil {
		return scheme + "://" + rest
	}
	q := u.Query()
	if v := q.Get("ssl"); v != "" {
		if q.Get("sslmode") == "" {
			if v == "true" {
				v = "require"
			}
			q.Set("sslmode", v)
		}
		q.Del("ssl")
		u.RawQuery = q.Encode()
	}
	return u.String()
}

var plainSchema = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)

// searchPathSchema is the first schema in raw's search_path. It is "" for
// none, for public, and for anything that isn't a plain name, such as
// "$user" or a quoted name, which are left to the database.
func searchPathSchema(raw string) string {
	u, err := neturl.Parse(NormalizePostgresURL(raw))
	if err != nil {
		return ""
	}
	first, _, _ := strings.Cut(u.Query().Get("search_path"), ",")
	first = strings.TrimSpace(first)
	if !plainSchema.MatchString(first) || strings.EqualFold(first, "public") {
		return ""
	}
	return first
}

// Open opens the SQLite database at path, creating it if needed, and
// brings the tables up to date.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite db %s: %w", path, err)
	}
	// SQLite allows one writer at a time. One connection avoids "database
	// is locked" errors under load.
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	restrictDBPermissions(path)
	return s, nil
}

// restrictDBPermissions makes the database file owner-only, since SQLite
// creates it world-readable. It only warns on failure: some filesystems
// have no Unix permissions.
func restrictDBPermissions(path string) {
	if err := os.Chmod(path, 0o600); err != nil && !os.IsNotExist(err) {
		pterm.Warning.Printfln("could not restrict permissions on %s (%v); "+
			"other local users may be able to read your request log", path, err)
	}
}

// recordColumns is the SELECT list scanRecord expects, in order.
const recordColumns = `id, timestamp, user_id, model, prompt_tokens, completion_tokens,
	cost_usd, latency_ms, cache_hit, finish_reason, status_code,
	cached_tokens, cache_write_tokens, input_cost_usd, cached_cost_usd,
	cache_write_cost_usd, output_cost_usd, tool_uses, kind, units`

// scanRecord reads one row selected with recordColumns.
func scanRecord(rows *sql.Rows) (Record, error) {
	var r Record
	var cacheHit int
	var finishReason sql.NullString
	var timestampStr string
	if err := rows.Scan(&r.ID, &timestampStr, &r.UserID, &r.Model, &r.PromptTokens,
		&r.CompletionTokens, &r.CostUSD, &r.LatencyMS, &cacheHit, &finishReason, &r.StatusCode,
		&r.CachedTokens, &r.CacheWriteTokens, &r.InputCostUSD, &r.CachedCostUSD,
		&r.CacheWriteCostUSD, &r.OutputCostUSD, &r.ToolUses, &r.Kind, &r.Units); err != nil {
		return Record{}, err
	}
	if t, err := fromDBTime(timestampStr); err == nil {
		r.Timestamp = t
	}
	r.CacheHit = cacheHit != 0
	r.FinishReason = finishReason.String
	return r, nil
}

// Insert writes a request record and returns its assigned ID.
func (s *Store) Insert(ctx context.Context, r Record) (int64, error) {
	if r.Timestamp.IsZero() {
		r.Timestamp = time.Now().UTC()
	}
	insert := `INSERT INTO ` + s.requestsTable() + `
			(timestamp, user_id, model, prompt_tokens, completion_tokens, cost_usd, latency_ms, cache_hit, finish_reason, status_code,
			 cached_tokens, cache_write_tokens, input_cost_usd, cached_cost_usd, cache_write_cost_usd, output_cost_usd, tool_uses, kind, units)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	args := []any{
		toDBTime(r.Timestamp), r.UserID, r.Model, r.PromptTokens, r.CompletionTokens,
		r.CostUSD, r.LatencyMS, boolToInt(r.CacheHit), r.FinishReason, r.StatusCode,
		r.CachedTokens, r.CacheWriteTokens, r.InputCostUSD, r.CachedCostUSD,
		r.CacheWriteCostUSD, r.OutputCostUSD, r.ToolUses, r.Kind, r.Units,
	}
	if s.pg {
		// pgx has no LastInsertId, so ask Postgres to return the id.
		var id int64
		if err := s.queryRow(ctx, insert+` RETURNING id`, args...).Scan(&id); err != nil {
			return 0, fmt.Errorf("inserting request record: %w", err)
		}
		return id, nil
	}
	res, err := s.exec(ctx, insert, args...)
	if err != nil {
		return 0, fmt.Errorf("inserting request record: %w", err)
	}
	return res.LastInsertId()
}

// SpendSince returns userID's total cost_usd since since. The budget
// check calls it on every request, so it takes ctx to avoid hanging a
// request on a stalled query.
func (s *Store) SpendSince(ctx context.Context, userID string, since time.Time) (float64, error) {
	var total sql.NullFloat64
	err := s.queryRow(ctx,
		`SELECT SUM(cost_usd) FROM `+s.requestsTable()+` WHERE user_id = ? AND timestamp >= ?`,
		userID, toDBTime(since),
	).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("querying spend for %s: %w", userID, err)
	}
	return total.Float64, nil
}

// Summary is one user's spend and request counts.
type Summary struct {
	UserID       string
	TotalCostUSD float64
	Requests     int64
	CacheHits    int64
}

// SummarySince returns per-user totals since since, most expensive
// first. A non-empty userID limits it to that user; providerModels is an
// optional provider filter (see requestFilterWhere).
func (s *Store) SummarySince(ctx context.Context, since time.Time, userID string, providerModels ...string) ([]Summary, error) {
	query := `SELECT user_id, SUM(cost_usd), COUNT(*), SUM(cache_hit)
		 FROM ` + s.requestsTable() + ` WHERE timestamp >= ?`
	args := []any{toDBTime(since)}
	if userID != "" {
		query += ` AND user_id = ?`
		args = append(args, userID)
	}
	if clause, clauseArgs := modelInClause(providerModels); clause != "" {
		query += clause
		args = append(args, clauseArgs...)
	}
	query += ` GROUP BY user_id ORDER BY SUM(cost_usd) DESC`

	rows, err := s.query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying summary: %w", err)
	}
	defer rows.Close()

	var out []Summary
	for rows.Next() {
		var sm Summary
		if err := rows.Scan(&sm.UserID, &sm.TotalCostUSD, &sm.Requests, &sm.CacheHits); err != nil {
			return nil, err
		}
		out = append(out, sm)
	}
	return out, rows.Err()
}

// DistinctUsers returns every user_id with a request since since, sorted.
// It fills the dashboard's user filter.
func (s *Store) DistinctUsers(ctx context.Context, since time.Time) ([]string, error) {
	rows, err := s.query(ctx,
		`SELECT DISTINCT user_id FROM `+s.requestsTable()+` WHERE timestamp >= ? ORDER BY user_id ASC`,
		toDBTime(since),
	)
	if err != nil {
		return nil, fmt.Errorf("querying distinct users: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// HourBucket is the spend and request count for one hour or one day.
type HourBucket struct {
	Hour     time.Time
	CostUSD  float64
	Requests int64
}

// Granularity is how TimeSeriesSince buckets time. The dashboard uses
// days for ranges longer than a day, so the chart doesn't get hundreds of
// bars.
type Granularity string

const (
	GranularityHour Granularity = "hour"
	GranularityDay  Granularity = "day"
)

// TimeSeriesSince returns UTC buckets from since to now, with empty
// buckets filled in so the chart has no gaps. userID and providerModels
// filter as in SummarySince.
func (s *Store) TimeSeriesSince(ctx context.Context, since time.Time, granularity Granularity, userID string, providerModels ...string) ([]HourBucket, error) {
	format := "%Y-%m-%dT%H:00:00Z"
	pgFormat := `YYYY-MM-DD"T"HH24:00:00"Z"`
	step := time.Hour
	if granularity == GranularityDay {
		format = "%Y-%m-%dT00:00:00Z"
		pgFormat = `YYYY-MM-DD"T"00:00:00"Z"`
		step = 24 * time.Hour
	}
	bucket := `strftime('` + format + `', timestamp)`
	if s.pg {
		bucket = `to_char(timestamp::timestamp, '` + pgFormat + `')`
	}

	query := `SELECT ` + bucket + ` AS bucket, SUM(cost_usd), COUNT(*)
		 FROM ` + s.requestsTable() + ` WHERE timestamp >= ?`
	args := []any{toDBTime(since)}
	if userID != "" {
		query += ` AND user_id = ?`
		args = append(args, userID)
	}
	if clause, clauseArgs := modelInClause(providerModels); clause != "" {
		query += clause
		args = append(args, clauseArgs...)
	}
	query += ` GROUP BY bucket ORDER BY bucket ASC`

	rows, err := s.query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying time series: %w", err)
	}
	defer rows.Close()

	byBucket := make(map[string]HourBucket)
	for rows.Next() {
		var bucketStr sql.NullString
		var cost float64
		var requests int64
		if err := rows.Scan(&bucketStr, &cost, &requests); err != nil {
			return nil, err
		}
		if !bucketStr.Valid {
			continue
		}
		t, err := time.Parse(time.RFC3339, bucketStr.String)
		if err != nil {
			continue
		}
		byBucket[bucketStr.String] = HourBucket{Hour: t, CostUSD: cost, Requests: requests}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	start := since.UTC().Truncate(step)
	end := time.Now().UTC().Truncate(step)
	var out []HourBucket
	for t := start; !t.After(end); t = t.Add(step) {
		key := t.Format(time.RFC3339)
		if b, ok := byBucket[key]; ok {
			out = append(out, b)
		} else {
			out = append(out, HourBucket{Hour: t})
		}
	}
	return out, nil
}

// TopExpensive returns up to limit of the most expensive requests since
// since. userID and providerModels filter as in SummarySince.
func (s *Store) TopExpensive(ctx context.Context, since time.Time, limit int, userID string, providerModels ...string) ([]Record, error) {
	query := `SELECT ` + recordColumns + `
		 FROM ` + s.requestsTable() + ` WHERE timestamp >= ?`
	args := []any{toDBTime(since)}
	if userID != "" {
		query += ` AND user_id = ?`
		args = append(args, userID)
	}
	if clause, clauseArgs := modelInClause(providerModels); clause != "" {
		query += clause
		args = append(args, clauseArgs...)
	}
	query += ` ORDER BY cost_usd DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("querying top expensive: %w", err)
	}
	defer rows.Close()

	var out []Record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// requestFilterWhere builds the WHERE clause shared by ListRequests and
// PeriodSummary. A zero until means no upper bound. Rows have no provider
// column, so the dashboard turns a provider into the model names that
// route to it (cost.ProviderFor) and passes them as providerModels. An
// empty providerModels means no provider filter at all.
func requestFilterWhere(since, until time.Time, userID, model, status string, providerModels []string) (string, []any) {
	where := ` WHERE timestamp >= ?`
	args := []any{toDBTime(since)}
	if !until.IsZero() {
		where += ` AND timestamp <= ?`
		args = append(args, toDBTime(until))
	}
	if userID != "" {
		where += ` AND user_id = ?`
		args = append(args, userID)
	}
	if model != "" {
		where += ` AND model = ?`
		args = append(args, model)
	}
	if clause, clauseArgs := modelInClause(providerModels); clause != "" {
		where += clause
		args = append(args, clauseArgs...)
	}
	switch status {
	case "success":
		where += ` AND status_code < 400`
	case "error":
		where += ` AND status_code >= 400`
	}
	return where, args
}

// ListRequests returns one page of matching rows and the total count.
// userID and model are optional. status is "", "success" (status_code
// below 400) or "error". sortBy is "time" (default) or "cost".
// providerModels is described at requestFilterWhere.
func (s *Store) ListRequests(ctx context.Context, since, until time.Time, userID, model, status, sortBy string, limit, offset int, providerModels ...string) ([]Record, int64, error) {
	where, args := requestFilterWhere(since, until, userID, model, status, providerModels)

	var total int64
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM `+s.requestsTable()+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting requests: %w", err)
	}

	orderBy := ` ORDER BY timestamp DESC`
	if sortBy == "cost" {
		orderBy = ` ORDER BY cost_usd DESC, timestamp DESC`
	}

	query := `SELECT ` + recordColumns + `
		 FROM ` + s.requestsTable() + where + orderBy + ` LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	rows, err := s.query(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("querying requests: %w", err)
	}
	defer rows.Close()

	var out []Record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}

// PeriodSummary is the totals for one date range and filter set, used by
// the dashboard report.
type PeriodSummary struct {
	TotalCostUSD float64
	Requests     int64
	CacheHits    int64
}

// PeriodSummary computes totals for since to until (zero until means up
// to now), with the same filters as ListRequests.
func (s *Store) PeriodSummary(ctx context.Context, since, until time.Time, userID, model, status string, providerModels ...string) (PeriodSummary, error) {
	where, args := requestFilterWhere(since, until, userID, model, status, providerModels)

	var out PeriodSummary
	err := s.queryRow(ctx,
		`SELECT COALESCE(SUM(cost_usd), 0), COUNT(*), COALESCE(SUM(cache_hit), 0) FROM `+s.requestsTable()+where,
		args...,
	).Scan(&out.TotalCostUSD, &out.Requests, &out.CacheHits)
	if err != nil {
		return PeriodSummary{}, fmt.Errorf("querying period summary: %w", err)
	}
	return out, nil
}

// DistinctModels returns every model with a request since since, sorted.
// It fills the requests page's model filter.
func (s *Store) DistinctModels(ctx context.Context, since time.Time) ([]string, error) {
	rows, err := s.query(ctx,
		`SELECT DISTINCT model FROM `+s.requestsTable()+` WHERE timestamp >= ? ORDER BY model ASC`,
		toDBTime(since),
	)
	if err != nil {
		return nil, fmt.Errorf("querying distinct models: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Close closes the underlying database.
func (s *Store) Close() error {
	return s.db.Close()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// CountRequests returns how many request rows the store holds.
func (s *Store) CountRequests(ctx context.Context) (int64, error) {
	var n int64
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM `+s.requestsTable()).Scan(&n)
	return n, err
}

// RecordsAfter returns up to limit rows with id above afterID, lowest id
// first, for copying history to another store page by page.
func (s *Store) RecordsAfter(ctx context.Context, afterID int64, limit int) ([]Record, error) {
	rows, err := s.query(ctx, `SELECT `+recordColumns+` FROM `+s.requestsTable()+` WHERE id > ? ORDER BY id LIMIT ?`, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
