// Batch and file ownership, plus batch cost settlement. Every FitGuard key
// shares one upstream account, so without these tables any key could
// read, cancel or list another user's batches by id. A file or batch
// exists for a caller only if FitGuard recorded it as theirs. The tables
// are created in migrations.go.

package logging

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// BatchFile is an uploaded batch input file and who owns it.
type BatchFile struct {
	FileID       string
	UserID       string
	Provider     string
	Models       string // JSON array of model names found in the file
	EstimatedUSD float64
}

// Batch is a batch job FitGuard is tracking for cost settlement.
type Batch struct {
	BatchID      string
	UserID       string
	Provider     string
	Endpoint     string
	Status       string
	OutputFileID string
	ErrorFileID  string
	EstimatedUSD float64
	Settled      bool
	CostUSD      float64
}

// SaveBatchFile records an uploaded file. A repeat of the same id is
// ignored.
func (s *Store) SaveBatchFile(ctx context.Context, f BatchFile) error {
	_, err := s.exec(ctx,
		`INSERT INTO fitguard_files (file_id, user_id, provider, models, estimated_usd, created_at) VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT (file_id) DO NOTHING`,
		f.FileID, f.UserID, f.Provider, f.Models, f.EstimatedUSD, toDBTime(time.Now()))
	return err
}

// GetBatchFile returns the file only when userID owns it.
func (s *Store) GetBatchFile(ctx context.Context, fileID, userID string) (BatchFile, bool, error) {
	var f BatchFile
	err := s.queryRow(ctx,
		`SELECT file_id, user_id, provider, models, estimated_usd FROM fitguard_files WHERE file_id = ? AND user_id = ?`,
		fileID, userID).Scan(&f.FileID, &f.UserID, &f.Provider, &f.Models, &f.EstimatedUSD)
	if errors.Is(err, sql.ErrNoRows) {
		return BatchFile{}, false, nil
	}
	return f, err == nil, err
}

// SaveBatch records a new, unsettled batch. A repeat of the same id is
// ignored.
func (s *Store) SaveBatch(ctx context.Context, b Batch) error {
	now := toDBTime(time.Now())
	_, err := s.exec(ctx,
		`INSERT INTO fitguard_batches (batch_id, user_id, provider, endpoint, status, output_file_id, error_file_id, estimated_usd, settled, cost_usd, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?)
		 ON CONFLICT (batch_id) DO NOTHING`,
		b.BatchID, b.UserID, b.Provider, b.Endpoint, b.Status, b.OutputFileID, b.ErrorFileID, b.EstimatedUSD, now, now)
	return err
}

const batchColumns = `batch_id, user_id, provider, endpoint, status, output_file_id, error_file_id, estimated_usd, settled, cost_usd`

func scanBatch(row interface{ Scan(...any) error }) (Batch, error) {
	var b Batch
	var settled int
	err := row.Scan(&b.BatchID, &b.UserID, &b.Provider, &b.Endpoint, &b.Status, &b.OutputFileID, &b.ErrorFileID, &b.EstimatedUSD, &settled, &b.CostUSD)
	b.Settled = settled != 0
	return b, err
}

// GetBatch returns the batch only when userID owns it. An empty userID
// skips the check, for the settler, which works across all users.
func (s *Store) GetBatch(ctx context.Context, batchID, userID string) (Batch, bool, error) {
	q, args := `SELECT `+batchColumns+` FROM fitguard_batches WHERE batch_id = ?`, []any{batchID}
	if userID != "" {
		q, args = q+` AND user_id = ?`, append(args, userID)
	}
	b, err := scanBatch(s.queryRow(ctx, q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Batch{}, false, nil
	}
	return b, err == nil, err
}

// PendingBatches lists up to 200 unsettled batches, oldest first.
func (s *Store) PendingBatches(ctx context.Context) ([]Batch, error) {
	rows, err := s.query(ctx, `SELECT `+batchColumns+` FROM fitguard_batches WHERE settled = 0 ORDER BY created_at LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Batch
	for rows.Next() {
		b, err := scanBatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// UnsettledBatchEstimate totals the estimates of userID's batches that
// have not settled, created in the last 48 hours. Batches finish within
// 24 hours upstream, so an older unsettled one is stuck, not running, and
// should not hold the user's budget forever.
func (s *Store) UnsettledBatchEstimate(ctx context.Context, userID string) (float64, error) {
	var total float64
	err := s.queryRow(ctx,
		`SELECT COALESCE(SUM(estimated_usd), 0) FROM fitguard_batches WHERE user_id = ? AND settled = 0 AND created_at >= ?`,
		userID, toDBTime(time.Now().Add(-48*time.Hour))).Scan(&total)
	return total, err
}

// UpdateBatchStatus records the latest status and output file ids.
func (s *Store) UpdateBatchStatus(ctx context.Context, batchID, status, outputFileID, errorFileID string) error {
	_, err := s.exec(ctx,
		`UPDATE fitguard_batches SET status = ?, output_file_id = ?, error_file_id = ?, updated_at = ? WHERE batch_id = ?`,
		status, outputFileID, errorFileID, toDBTime(time.Now()), batchID)
	return err
}

// SettleBatch marks the batch settled and reports whether this call did
// it. Only the winner logs the cost, so two instances settling the same
// batch can't both charge for it.
func (s *Store) SettleBatch(ctx context.Context, batchID string, costUSD float64) (bool, error) {
	res, err := s.exec(ctx,
		`UPDATE fitguard_batches SET settled = 1, cost_usd = ?, updated_at = ? WHERE batch_id = ? AND settled = 0`,
		costUSD, toDBTime(time.Now()), batchID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// BatchByOutputFile finds userID's batch that produced fileID as its
// output or error file, which is what makes that file theirs to read.
func (s *Store) BatchByOutputFile(ctx context.Context, fileID, userID string) (Batch, bool, error) {
	b, err := scanBatch(s.queryRow(ctx,
		`SELECT `+batchColumns+` FROM fitguard_batches WHERE user_id = ? AND (output_file_id = ? OR error_file_id = ?)`,
		userID, fileID, fileID))
	if errors.Is(err, sql.ErrNoRows) {
		return Batch{}, false, nil
	}
	return b, err == nil, err
}
