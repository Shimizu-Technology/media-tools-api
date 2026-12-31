// batches.go handles batch-related database operations (MTA-8).
//
// Go Pattern: We split database operations into multiple files for
// organization. Each file handles one "domain" — transcripts, summaries,
// API keys, and now batches. They all use the same *DB receiver.
package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

// CreateBatch inserts a new batch record.
// The batch starts in "pending" status with the given total count.
func (db *DB) CreateBatch(ctx context.Context, b *models.Batch) error {
	query := `
		INSERT INTO batches (status, total_count, completed_count, failed_count, user_id, api_key_id)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING id, created_at, updated_at`

	return db.QueryRowContext(ctx, query,
		b.Status, b.TotalCount, b.CompletedCount, b.FailedCount, b.UserID, b.APIKeyID,
	).Scan(&b.ID, &b.CreatedAt, &b.UpdatedAt)
}

// GetBatch retrieves a batch by ID.
func (db *DB) GetBatch(ctx context.Context, id string) (*models.Batch, error) {
	var b models.Batch
	err := db.GetContext(ctx, &b, `SELECT * FROM batches WHERE id = $1`, id)
	if err != nil {
		return nil, fmt.Errorf("batch not found: %w", err)
	}
	return &b, nil
}

// GetTranscriptsByBatch returns all transcripts belonging to a batch.
// Go Pattern: This is a simple query with a WHERE clause on the foreign key.
// We order by created_at so the results are in the same order they were submitted.
func (db *DB) GetTranscriptsByBatch(ctx context.Context, batchID string) ([]models.Transcript, error) {
	var transcripts []models.Transcript
	err := db.SelectContext(ctx, &transcripts,
		`SELECT * FROM transcripts WHERE batch_id = $1 ORDER BY created_at ASC`, batchID)
	if err != nil {
		return nil, fmt.Errorf("failed to list batch transcripts: %w", err)
	}
	return transcripts, nil
}

// CreateTranscriptWithBatch inserts a transcript linked to a batch.
// Go Pattern: This is similar to CreateTranscript but includes the batch_id column.
// We could combine them into one function with an optional parameter, but having
// two explicit functions makes the intent clearer and avoids nil-pointer issues.
func (db *DB) CreateTranscriptWithBatch(ctx context.Context, t *models.Transcript) error {
	query := `
		INSERT INTO transcripts (youtube_url, youtube_id, title, channel_name, duration, language, transcript_text, word_count, status, error_message, batch_id, user_id, api_key_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		RETURNING id, created_at, updated_at`

	return db.QueryRowContext(ctx, query,
		t.YouTubeURL, t.YouTubeID, t.Title, t.ChannelName,
		t.Duration, t.Language, t.TranscriptText, t.WordCount,
		t.Status, t.ErrorMessage, t.BatchID, t.UserID, t.APIKeyID,
	).Scan(&t.ID, &t.CreatedAt, &t.UpdatedAt)
}

// Reads refresh the counters but never consume the completion notification.
func (db *DB) UpdateBatchCounts(ctx context.Context, batchID string) error {
	_, err := db.refreshBatch(ctx, batchID, false)
	return err
}

// ClaimBatchCompletion returns the payload to exactly one finishing worker.
// Readers may already have advanced the status, so status alone cannot decide
// which worker owns the notification.
func (db *DB) ClaimBatchCompletion(ctx context.Context, batchID string) (*models.Batch, error) {
	return db.refreshBatch(ctx, batchID, true)
}

func (db *DB) refreshBatch(ctx context.Context, batchID string, notify bool) (*models.Batch, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Use a fresh snapshot after the lock, so a slower count cannot regress
	// a completed batch to processing.
	var id string
	if err = tx.GetContext(ctx, &id, `SELECT id FROM batches WHERE id=$1 FOR UPDATE`, batchID); err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `WITH totals AS (
		SELECT count(*) FILTER (WHERE status='completed') AS done,
		       count(*) FILTER (WHERE status='failed') AS failed,
		       count(*) FILTER (WHERE status IN ('pending','processing')) AS active
		FROM transcripts WHERE batch_id=$1
	)
	UPDATE batches SET completed_count=totals.done,failed_count=totals.failed,
		status=CASE WHEN totals.active>0 THEN 'processing'
		            WHEN totals.failed>0 AND totals.done=0 THEN 'failed'
		            ELSE 'completed' END,
		updated_at=NOW() FROM totals WHERE id=$1`, batchID)
	if err != nil {
		return nil, fmt.Errorf("update batch counts: %w", err)
	}
	var batch *models.Batch
	if notify {
		var b models.Batch
		err = tx.GetContext(ctx, &b, `UPDATE batches SET completion_claimed=true
			WHERE id=$1 AND status='completed' AND completed_count>0 AND NOT completion_claimed
			RETURNING *`, batchID)
		if err == nil {
			batch = &b
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return batch, nil
}

// GetBatchForActor retrieves a batch only when it belongs to the authenticated actor.
func (db *DB) GetBatchForActor(ctx context.Context, id string, userID, apiKeyID *string) (*models.Batch, error) {
	if userID == nil && apiKeyID == nil {
		return nil, fmt.Errorf("actor is required")
	}

	var b models.Batch
	err := db.GetContext(ctx, &b, `
		SELECT * FROM batches
		WHERE id = $1
		  AND (($2::uuid IS NOT NULL AND user_id = $2)
		    OR ($3::uuid IS NOT NULL AND api_key_id = $3))`,
		id, userID, apiKeyID,
	)
	if err != nil {
		return nil, fmt.Errorf("batch not found: %w", err)
	}
	return &b, nil
}

// GetTranscriptsByBatchForActor returns batch transcripts scoped to the owning actor.
func (db *DB) GetTranscriptsByBatchForActor(ctx context.Context, batchID string, userID, apiKeyID *string) ([]models.Transcript, error) {
	if userID == nil && apiKeyID == nil {
		return nil, fmt.Errorf("actor is required")
	}

	var transcripts []models.Transcript
	err := db.SelectContext(ctx, &transcripts, `
		SELECT * FROM transcripts
		WHERE batch_id = $1
		  AND (($2::uuid IS NOT NULL AND user_id = $2)
		    OR ($3::uuid IS NOT NULL AND api_key_id = $3))
		ORDER BY created_at ASC`,
		batchID, userID, apiKeyID,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list batch transcripts: %w", err)
	}
	if transcripts == nil {
		transcripts = []models.Transcript{}
	}
	return transcripts, nil
}
