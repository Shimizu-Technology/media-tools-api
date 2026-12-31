package database

import (
	"context"
	"fmt"
	"os"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

// These pre-061 writers exist only to exercise compatibility and rollback.
// Production workers must present the lease issued for the current claim.
// FailAudioTranscriptionAfterProcessingError gives clients a terminal,
// retriable state when the worker cannot persist its final result. The durable
// job and audio row transition together: either this worker still owns the job
// and fails both, or a replacement has claimed it and this worker changes
// neither. The source recording remains in durable storage for a safe retry.
func (db *DB) FailAudioTranscriptionAfterProcessingError(
	ctx context.Context,
	id, backgroundJobID, workerID, message string,
) (bool, error) {
	return db.FailAudioTranscriptionAfterProcessingErrorWithLease(
		ctx, JobLease{JobID: backgroundJobID, Owner: workerID}, id, message,
	)
}

// UpdateAudioProcessing updates processing stage/progress without changing transcript payload.
func (db *DB) UpdateAudioProcessing(ctx context.Context, id, stage string, progress int) error {
	if progress < 0 {
		progress = 0
	}
	if progress > 100 {
		progress = 100
	}
	_, err := db.ExecContext(ctx,
		`UPDATE audio_transcriptions SET processing_stage = $2, processing_progress = $3 WHERE id = $1`,
		id, stage, progress,
	)
	return err
}

// CompleteAudioTranscriptionWithSegments atomically saves the final transcript
// and its seekable evidence while respecting user cancellation.
func (db *DB) CompleteAudioTranscriptionWithSegments(ctx context.Context, audio *models.AudioTranscription, segments []models.MediaSegment) (bool, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin audio completion: %w", err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		UPDATE audio_transcriptions
		SET duration = $2, language = $3, transcript_text = $4, word_count = $5,
			status = $6, error_message = $7,
			processing_stage = $8, processing_progress = $9, retry_count = $10,
			quality_warning = $11, omitted_ranges = $12,
			formatted_transcript_text = $13, formatting_status = $14,
			formatting_model = $15, formatting_version = $16,
			formatting_error_message = $17,
			source_revision = source_revision + 1
		WHERE id = $1 AND status IN ('pending', 'processing')`,
		audio.ID,
		audio.Duration,
		audio.Language,
		audio.TranscriptText,
		audio.WordCount,
		audio.Status,
		audio.ErrorMessage,
		audio.ProcessingStage,
		audio.ProcessingProgress,
		audio.RetryCount,
		audio.QualityWarning,
		audio.OmittedRanges,
		audio.FormattedTranscript,
		audio.FormattingStatus,
		audio.FormattingModel,
		audio.FormattingVersion,
		audio.FormattingError,
	)
	if err != nil {
		return false, fmt.Errorf("complete audio transcription: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if rows == 0 {
		return false, nil
	}
	if err := replaceMediaSegmentsTx(ctx, tx, "audio", audio.ID, segments); err != nil {
		return false, err
	}
	if audio.FormattingStatus == "pending" {
		payload, err := marshalAudioTranscriptFormattingPayload(audio.ID)
		if err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO background_jobs (job_type, resource_id, payload)
			VALUES ('audio_transcript_formatting', $1, $2::jsonb)
			ON CONFLICT (job_type, resource_id)
				WHERE status IN ('queued', 'running')
			DO UPDATE SET payload = EXCLUDED.payload, updated_at = NOW()
			WHERE background_jobs.status = 'queued'`, audio.ID, payload)
		if err != nil {
			return false, fmt.Errorf("queue transcript formatting: %w", err)
		}
	}
	// A replacement transcript invalidates old chat only after successful save.
	if _, err := tx.ExecContext(ctx, `DELETE FROM transcript_chat_sessions WHERE item_type='audio' AND item_id=$1`, audio.ID); err != nil {
		return false, err
	}
	// Checkpoints only exist to resume this run. Dropping them here means a later
	// deliberate re-transcribe gets a fresh result and no extra transcript copy lingers.
	if _, err := tx.ExecContext(ctx, `DELETE FROM audio_chunk_checkpoints WHERE audio_id=$1`, audio.ID); err != nil {
		return false, err
	}
	// Waveforms are local processing, independent of AI preferences or billing.
	if _, err := tx.ExecContext(ctx, `
 WITH ready AS (UPDATE audio_transcriptions SET waveform_status='pending'
 WHERE id=$1 AND status='completed' AND audio_s3_status='uploaded' AND audio_s3_key<>'' AND waveform IS NULL
 RETURNING id)
 INSERT INTO background_jobs(job_type,resource_id,priority,max_attempts)
 SELECT 'audio_waveform',id,5,3 FROM ready
 ON CONFLICT(job_type,resource_id) WHERE status IN ('queued','running') DO NOTHING`, audio.ID); err != nil {
		return false, err
	}
	if os.Getenv("AUTOMATIC_AUDIO_ENRICHMENT_ENABLED") == "true" {

		// Preserve the old summary through failures, then mark its replacement pending.
		if _, err := tx.ExecContext(ctx, `UPDATE audio_transcriptions a SET summary_status='pending' WHERE a.id=$1 AND COALESCE((SELECT automatic_summaries FROM processing_preferences p WHERE p.user_id=a.user_id),true)`, audio.ID); err != nil {
			return false, err
		}

		// The existing job type keeps rolling deployments compatible. Older workers
		// still produce summaries; upgraded workers additionally generate a title.
		_, err = tx.ExecContext(ctx, `INSERT INTO background_jobs(job_type,resource_id,payload)
 SELECT 'audio_summary', a.id, jsonb_build_object('audio_id',a.id,'length','medium','content_type',a.content_type,'automatic',true,'title_source',CASE WHEN a.title_manually_set THEN '' ELSE a.original_name END,'title_only',NOT COALESCE(p.automatic_summaries,true))
 FROM audio_transcriptions a LEFT JOIN processing_preferences p ON p.user_id=a.user_id
 WHERE a.id=$1
 ON CONFLICT (job_type,resource_id) WHERE status IN ('queued','running') DO UPDATE SET payload=EXCLUDED.payload WHERE background_jobs.status='queued'`, audio.ID)
		if err != nil {
			return false, err
		}

	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit audio completion: %w", err)
	}
	return true, nil
}
