package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

func (db *DB) GetTranscriptForActor(ctx context.Context, id string, userID, apiKeyID *string) (*models.Transcript, error) {
	if userID == nil && apiKeyID == nil {
		return nil, fmt.Errorf("actor is required")
	}
	var t models.Transcript
	err := db.GetContext(ctx, &t, `
		SELECT * FROM transcripts
		WHERE id = $1
		  AND (($2::uuid IS NOT NULL AND user_id = $2)
		    OR ($3::uuid IS NOT NULL AND api_key_id = $3))`,
		id, userID, apiKeyID,
	)
	if err != nil {
		return nil, fmt.Errorf("transcript not found: %w", err)
	}
	return &t, nil
}

func (db *DB) GetTranscriptByYouTubeIDForActor(ctx context.Context, youtubeID string, userID, apiKeyID *string) (*models.Transcript, error) {
	if userID == nil && apiKeyID == nil {
		return nil, fmt.Errorf("actor is required")
	}
	var t models.Transcript
	err := db.GetContext(ctx, &t, `
		SELECT * FROM transcripts
		WHERE youtube_id = $1
		  AND (($2::uuid IS NOT NULL AND user_id = $2)
		    OR ($3::uuid IS NOT NULL AND api_key_id = $3))
		ORDER BY created_at DESC
		LIMIT 1`,
		youtubeID, userID, apiKeyID,
	)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (db *DB) DeleteTranscriptForActor(ctx context.Context, id string, userID, apiKeyID *string) error {
	if userID == nil && apiKeyID == nil {
		return fmt.Errorf("actor is required")
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transcript delete: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_control', 'delete', true)`); err != nil {
		return fmt.Errorf("configure transcript delete control: %w", err)
	}
	// Lock and revoke active jobs before deleting the resource (canonical lock order).
	if _, err := tx.ExecContext(ctx, `
		UPDATE background_jobs
		SET status = 'failed',
			completed_at = NOW(),
			locked_by = NULL,
			locked_at = NULL,
			lease_expires_at = NULL,
			lease_token = NULL,
			last_error = 'Resource was deleted.'
		WHERE status IN ('queued', 'running')
		  AND (
			(job_type = 'transcript_extraction' AND resource_id = $1)
			OR (job_type = 'summary_generation' AND resource_id IN (SELECT id FROM summaries WHERE transcript_id = $1))
		  )
		  AND EXISTS (
			SELECT 1 FROM transcripts
			WHERE id = $1
			  AND (($2::uuid IS NOT NULL AND user_id = $2)
			    OR ($3::uuid IS NOT NULL AND api_key_id = $3))
		  )`, id, userID, apiKeyID); err != nil {
		return fmt.Errorf("revoke transcript jobs on delete: %w", err)
	}
	result, err := tx.ExecContext(ctx, `
		DELETE FROM transcripts
		WHERE id = $1
		  AND (($2::uuid IS NOT NULL AND user_id = $2)
		    OR ($3::uuid IS NOT NULL AND api_key_id = $3))`,
		id, userID, apiKeyID,
	)
	if err != nil {
		return fmt.Errorf("failed to delete transcript: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("transcript not found")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM media_segments WHERE item_type = 'transcript' AND item_id = $1`, id); err != nil {
		return fmt.Errorf("delete transcript segments: %w", err)
	}
	return tx.Commit()
}

func (db *DB) GetAudioTranscriptionForActor(ctx context.Context, id string, userID, apiKeyID *string) (*models.AudioTranscription, error) {
	if userID == nil && apiKeyID == nil {
		return nil, fmt.Errorf("actor is required")
	}
	var at models.AudioTranscription
	query := fmt.Sprintf(`SELECT %s FROM audio_transcriptions a
		WHERE id = $1
		  AND (($2::uuid IS NOT NULL AND a.user_id = $2)
		    OR ($3::uuid IS NOT NULL AND api_key_id = $3))`, audioTranscriptionSelectColumns)
	err := db.GetContext(ctx, &at, query, id, userID, apiKeyID)
	if err != nil {
		return nil, fmt.Errorf("audio transcription not found: %w", err)
	}
	return &at, nil
}

func (db *DB) DeleteAudioTranscriptionForActor(ctx context.Context, id string, userID, apiKeyID *string) error {
	if userID == nil && apiKeyID == nil {
		return fmt.Errorf("actor is required")
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin audio transcription delete: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_control', 'delete', true)`); err != nil {
		return fmt.Errorf("configure audio delete control: %w", err)
	}
	// Revoke all active jobs for this item before deleting it so late workers
	// cannot publish, checkpoint, schedule derivative work, or notify.
	if _, err := tx.ExecContext(ctx, `
		UPDATE background_jobs
		SET status = 'failed',
			completed_at = NOW(),
			locked_by = NULL,
			locked_at = NULL,
			lease_expires_at = NULL,
			lease_token = NULL,
			last_error = 'Resource was deleted.'
		WHERE resource_id = $1
		  AND job_type IN ('audio_transcription', 'audio_summary', 'audio_transcript_formatting', 'audio_waveform')
		  AND status IN ('queued', 'running')
		  AND EXISTS (
			SELECT 1 FROM audio_transcriptions
			WHERE id = $1
			  AND (($2::uuid IS NOT NULL AND user_id = $2)
			    OR ($3::uuid IS NOT NULL AND api_key_id = $3))
		  )`, id, userID, apiKeyID); err != nil {
		return fmt.Errorf("revoke audio jobs on delete: %w", err)
	}
	result, err := tx.ExecContext(ctx, `
		DELETE FROM audio_transcriptions
		WHERE id = $1
		  AND (($2::uuid IS NOT NULL AND user_id = $2)
		    OR ($3::uuid IS NOT NULL AND api_key_id = $3))`,
		id, userID, apiKeyID,
	)
	if err != nil {
		return fmt.Errorf("failed to delete audio transcription: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("audio transcription not found")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM media_segments WHERE item_type = 'audio' AND item_id = $1`, id); err != nil {
		return fmt.Errorf("delete audio media segments: %w", err)
	}
	return tx.Commit()
}

func (db *DB) RenameAudioTranscriptionForActor(ctx context.Context, id string, userID, apiKeyID *string, name string) (*models.AudioTranscription, error) {
	if userID == nil && apiKeyID == nil {
		return nil, fmt.Errorf("actor is required")
	}
	query := fmt.Sprintf(`
		UPDATE audio_transcriptions
		SET original_name = $4, title_manually_set = true
		WHERE id = $1
		  AND (($2::uuid IS NOT NULL AND user_id = $2)
		    OR ($3::uuid IS NOT NULL AND api_key_id = $3))
		RETURNING %s`, audioTranscriptionSelectColumns)

	var at models.AudioTranscription
	if err := db.GetContext(ctx, &at, query, id, userID, apiKeyID, name); err != nil {
		return nil, fmt.Errorf("audio transcription not found: %w", err)
	}
	return &at, nil
}

func (db *DB) CancelAudioTranscriptionForActor(ctx context.Context, id string, userID, apiKeyID *string, message string) (*models.AudioTranscription, error) {
	if userID == nil && apiKeyID == nil {
		return nil, fmt.Errorf("actor is required")
	}

	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin cancel audio transcription: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_control', 'cancel', true)`); err != nil {
		return nil, fmt.Errorf("configure cancel control: %w", err)
	}
	// Revoke active audio_transcription job ownership FIRST (canonical lock order)
	// so any running worker immediately loses its lease and cannot publish later.
	// Accepted audio storage and prior usable transcript/summary/segments remain intact.
	if _, err := tx.ExecContext(ctx, `
		UPDATE background_jobs
		SET status = 'failed',
			completed_at = NOW(),
			locked_by = NULL,
			locked_at = NULL,
			lease_expires_at = NULL,
			lease_token = NULL,
			last_error = $4
		WHERE resource_id = $1
		  AND job_type = 'audio_transcription'
		  AND status IN ('queued', 'running')
		  AND EXISTS (
			SELECT 1 FROM audio_transcriptions
			WHERE id = $1
			  AND status IN ('pending', 'processing')
			  AND (($2::uuid IS NOT NULL AND user_id = $2)
			    OR ($3::uuid IS NOT NULL AND api_key_id = $3))
		  )`, id, userID, apiKeyID, message); err != nil {
		return nil, fmt.Errorf("revoke audio transcription job on cancel: %w", err)
	}

	query := fmt.Sprintf(`
		UPDATE audio_transcriptions
		SET status = 'failed',
			error_message = $4,
			processing_stage = 'failed',
			processing_progress = 100
		WHERE id = $1
		  AND status IN ('pending', 'processing')
		  AND (($2::uuid IS NOT NULL AND user_id = $2)
		    OR ($3::uuid IS NOT NULL AND api_key_id = $3))
		RETURNING %s`, audioTranscriptionSelectColumns)

	var at models.AudioTranscription
	err = tx.GetContext(ctx, &at, query, id, userID, apiKeyID, message)
	if err == nil {
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit cancel audio transcription: %w", err)
		}
		return &at, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("failed to cancel audio transcription: %w", err)
	}
	_ = tx.Rollback()

	// No rows updated can mean not found, already failed, or completed in a race.
	// Return the latest row so the handler can respond without overwriting payload fields.
	return db.GetAudioTranscriptionForActor(ctx, id, userID, apiKeyID)
}

func (db *DB) GetPDFExtractionForActor(ctx context.Context, id string, userID, apiKeyID *string) (*models.PDFExtraction, error) {
	if userID == nil && apiKeyID == nil {
		return nil, fmt.Errorf("actor is required")
	}
	var pe models.PDFExtraction
	err := db.GetContext(ctx, &pe, `
		SELECT * FROM pdf_extractions
		WHERE id = $1
		  AND (($2::uuid IS NOT NULL AND user_id = $2)
		    OR ($3::uuid IS NOT NULL AND api_key_id = $3))`,
		id, userID, apiKeyID,
	)
	if err != nil {
		return nil, fmt.Errorf("pdf extraction not found: %w", err)
	}
	return &pe, nil
}

func (db *DB) DeletePDFExtractionForActor(ctx context.Context, id string, userID, apiKeyID *string) error {
	if userID == nil && apiKeyID == nil {
		return fmt.Errorf("actor is required")
	}
	result, err := db.ExecContext(ctx, `
		DELETE FROM pdf_extractions
		WHERE id = $1
		  AND (($2::uuid IS NOT NULL AND user_id = $2)
		    OR ($3::uuid IS NOT NULL AND api_key_id = $3))`,
		id, userID, apiKeyID,
	)
	if err != nil {
		return fmt.Errorf("failed to delete PDF extraction: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("PDF extraction not found")
	}
	return nil
}
