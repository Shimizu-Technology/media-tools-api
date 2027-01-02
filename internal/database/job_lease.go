package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/jmoiron/sqlx"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

// ErrJobLeaseLost indicates that a worker no longer owns the active lease for
// a durable job (due to expiry, reclaim, cancellation, deletion, or completion).
var ErrJobLeaseLost = errors.New("background job lease is no longer owned")

// ErrAudioFormattingNotActive indicates that the target audio row is no longer
// eligible for a formatting transition (e.g. deleted, replaced, or already terminal).
var ErrAudioFormattingNotActive = errors.New("transcript formatting is no longer active")

// JobLease authenticates a single claimed processing attempt. Every claim gets
// a distinct database-generated lease_token even when the same worker pool
// reclaims a job or attempts reset.
type JobLease struct {
	JobID string
	Owner string
	Token string
}

// lockJobLeaseTx locks the background_jobs row FIRST (canonical lock order) and
// validates owner, lease token, status, and database clock before exposing the
// token via transaction-local session config for PostgreSQL fencing triggers.
func lockJobLeaseTx(ctx context.Context, tx *sqlx.Tx, lease JobLease, jobType, resourceID string) (string, error) {
	if lease.JobID == "" || lease.Owner == "" {
		return "", ErrJobLeaseLost
	}
	var row struct {
		Active bool           `db:"active"`
		Token  sql.NullString `db:"lease_token"`
	}
	err := tx.GetContext(ctx, &row, `
		SELECT COALESCE(lease_expires_at > clock_timestamp(), false) AS active,
		       lease_token::text AS lease_token
		FROM background_jobs
		WHERE id = $1
		  AND job_type = $2
		  AND resource_id = $3
		  AND status = 'running'
		  AND locked_by = $4
		FOR UPDATE`,
		lease.JobID, jobType, resourceID, lease.Owner,
	)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !row.Active) {
		return "", ErrJobLeaseLost
	}
	if err != nil {
		return "", err
	}
	if lease.Token != "" {
		if !row.Token.Valid || row.Token.String != lease.Token {
			return "", ErrJobLeaseLost
		}
	}
	token := lease.Token
	if token == "" && row.Token.Valid {
		token = row.Token.String
	}
	if token != "" {
		if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_lease_token', $1, true)`, token); err != nil {
			return "", err
		}
	}
	return token, nil
}

// verifyJobLeaseActiveTx re-checks the database clock right before commit so a
// write that waited on a row lock cannot commit after lease expiry.
func verifyJobLeaseActiveTx(ctx context.Context, tx *sqlx.Tx, lease JobLease) error {
	var active bool
	if err := tx.GetContext(ctx, &active, `
		SELECT COALESCE(lease_expires_at > clock_timestamp(), false)
		FROM background_jobs
		WHERE id = $1`,
		lease.JobID,
	); err != nil {
		return err
	}
	if !active {
		return ErrJobLeaseLost
	}
	return nil
}

// completeJobLeaseTx atomically closes the background_jobs row inside the same
// transaction that publishes the resource result.
func completeJobLeaseTx(ctx context.Context, tx *sqlx.Tx, lease JobLease) error {
	if err := verifyJobLeaseActiveTx(ctx, tx, lease); err != nil {
		return err
	}
	return completeClaim(ctx, tx, lease)
}

// StartAudioTranscription atomically verifies lease ownership, increments
// retry_count, and marks the audio row processing.
func (db *DB) StartAudioTranscription(ctx context.Context, lease JobLease, audioID string) (int, bool, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, false, fmt.Errorf("begin audio transcription start: %w", err)
	}
	defer tx.Rollback()

	if _, err := lockJobLeaseTx(ctx, tx, lease, "audio_transcription", audioID); err != nil {
		return 0, false, err
	}
	var retryCount int
	err = tx.QueryRowContext(ctx, `
		UPDATE audio_transcriptions
		SET status = 'processing',
			processing_stage = 'starting',
			processing_progress = 5,
			retry_count = retry_count + 1
		WHERE id = $1
		  AND status IN ('pending', 'processing')
		RETURNING retry_count`,
		audioID,
	).Scan(&retryCount)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("start audio transcription: %w", err)
	}
	if err := verifyJobLeaseActiveTx(ctx, tx, lease); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, fmt.Errorf("commit audio transcription start: %w", err)
	}
	return retryCount, true, nil
}

// UpdateAudioProcessingWithLease updates processing stage and progress only
// while the caller owns the live lease for this audio transcription.
func (db *DB) UpdateAudioProcessingWithLease(ctx context.Context, lease JobLease, audioID, stage string, progress int) error {
	if progress < 0 {
		progress = 0
	}
	if progress > 100 {
		progress = 100
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin audio processing progress update: %w", err)
	}
	defer tx.Rollback()

	if _, err := lockJobLeaseTx(ctx, tx, lease, "audio_transcription", audioID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE audio_transcriptions
		SET processing_stage = $2,
			processing_progress = $3
		WHERE id = $1
		  AND status IN ('pending', 'processing')`,
		audioID, stage, progress,
	)
	if err != nil {
		return fmt.Errorf("update audio processing progress: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrJobLeaseLost
	}
	if err := verifyJobLeaseActiveTx(ctx, tx, lease); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveAudioPieceWithLease saves one finished piece under its checkpoint key,
// together with the job's transcribing progress. When the caller no longer owns
// the lease or the audio item is no longer active, it writes neither. A caller
// saves only after rejecting whatever the key held, so the new result replaces
// it. An empty key updates only the progress. Progress never goes back, in
// whatever order parallel pieces arrive.
//
// One statement is one round trip, and its own transaction. The job row is
// locked only while the database runs it, never while we wait on the network,
// so neither other pieces nor lease renewal queue behind a distant server.
//
// Each step reads from the one before, which fixes the order:
//   - held takes the job lock first, as lockJobLeaseTx does. After waiting for
//     it, PostgreSQL checks a changed row again, so a takeover leaves no row.
//   - lease compares the clock only once we hold the lock. Before that, the
//     lease could still expire, or a renewal could still be on its way. It also
//     presents the token to the fencing triggers.
//   - unlocked leaves out an item that someone is changing, for example its
//     title. Then only the progress is skipped. The piece is paid for, and must
//     not wait or fail because of a percentage.
func (db *DB) SaveAudioPieceWithLease(
	ctx context.Context,
	lease JobLease,
	audioID string,
	progress int,
	checkpointKey string,
	encoded []byte,
) error {
	if lease.JobID == "" || lease.Owner == "" || lease.Token == "" {
		return ErrJobLeaseLost
	}
	if checkpointKey == "" {
		encoded = []byte("null") // Not saved, but it still has to be JSON.
	}
	var active bool
	err := db.GetContext(ctx, &active, `
		WITH held AS MATERIALIZED (
			SELECT lease_token, lease_expires_at
			FROM background_jobs
			WHERE id = $1
			  AND job_type = 'audio_transcription'
			  AND resource_id = $2
			  AND status = 'running'
			  AND locked_by = $3
			  AND lease_token = $4::uuid
			FOR UPDATE
		), lease AS MATERIALIZED (
			SELECT set_config('app.job_lease_token', lease_token::text, true) AS token
			FROM held
			WHERE lease_expires_at > clock_timestamp()
		), item AS MATERIALIZED (
			SELECT audio_transcriptions.id
			FROM lease, audio_transcriptions
			WHERE audio_transcriptions.id = $2
			  AND status IN ('pending', 'processing')
			  AND lease.token <> ''
		), unlocked AS MATERIALIZED (
			SELECT audio_transcriptions.id
			FROM item JOIN audio_transcriptions ON audio_transcriptions.id = item.id
			FOR NO KEY UPDATE OF audio_transcriptions SKIP LOCKED
		), progress AS (
			UPDATE audio_transcriptions
			SET processing_stage = 'transcribing',
				processing_progress = GREATEST(processing_progress, $5)
			FROM unlocked
			WHERE audio_transcriptions.id = unlocked.id
			  AND status IN ('pending', 'processing')
		), saved AS (
			INSERT INTO audio_chunk_checkpoints (audio_id, content_hash, result)
			SELECT id, $6::text, $7::jsonb FROM item WHERE $6::text <> ''
			ON CONFLICT (audio_id, content_hash) DO UPDATE SET result = EXCLUDED.result
		)
		SELECT EXISTS (SELECT 1 FROM item)`,
		lease.JobID, audioID, lease.Owner, lease.Token, progress, checkpointKey, string(encoded),
	)
	if err != nil {
		return fmt.Errorf("save audio piece: %w", failureWriteError(err))
	}
	if !active {
		return ErrJobLeaseLost
	}
	return nil
}

// AudioCompletionOutcome distinguishes an accepted publication from a coverage
// rejection that intentionally kept the earlier usable transcript intact.
type AudioCompletionOutcome struct {
	Published       bool
	Rejected        bool
	RejectionReason string
	Audio           *models.AudioTranscription
}

// CompleteAudioTranscriptionWithSegmentsWithLease atomically validates the
// active lease, verifies replacement coverage against any earlier usable
// transcript, publishes the transcript and seekable segments, invalidates
// stale derivatives, advances source_revision, cleans up checkpoints,
// schedules derivative jobs, and marks the durable background_jobs row
// completed in a single transaction.
//
// Results already in flight when this commits are refused when they try to
// save (#151). Summaries, titles and layouts check source_revision through
// requireAudioRevisionTx, and item and collection answers do in SaveChatTurn.
func (db *DB) CompleteAudioTranscriptionWithSegmentsWithLease(
	ctx context.Context,
	lease JobLease,
	audio *models.AudioTranscription,
	segments []models.MediaSegment,
) (bool, error) {
	outcome, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, lease, audio, segments)
	return outcome.Published, err
}

// CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome performs the same
// atomic replacement check and publication as
// CompleteAudioTranscriptionWithSegmentsWithLease and returns whether the
// candidate was published or rejected (with the committed row snapshot).
func (db *DB) CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(
	ctx context.Context,
	lease JobLease,
	audio *models.AudioTranscription,
	segments []models.MediaSegment,
) (AudioCompletionOutcome, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return AudioCompletionOutcome{}, fmt.Errorf("begin audio completion: %w", err)
	}
	defer tx.Rollback()

	lease.Token, err = lockJobLeaseTx(ctx, tx, lease, "audio_transcription", audio.ID)
	if err != nil {
		return AudioCompletionOutcome{}, err
	}

	// Read the earlier coverage without locking the audio row. Only this
	// publication path writes these columns, and it already holds the
	// transcription job lock, which also serializes it against Stop and Delete.
	// Taking the audio row lock here would sit outside revokeSourceJobs'
	// savepoint: a title or formatting writer holding its job lock while it
	// waits for this row could then never finish, and revocation would exhaust
	// its retries. The later UPDATEs keep their status predicates.
	var prior struct {
		TranscriptText string          `db:"transcript_text"`
		WordCount      int             `db:"word_count"`
		QualityWarning string          `db:"quality_warning"`
		OmittedRanges  json.RawMessage `db:"omitted_ranges"`
		SourceRevision int64           `db:"source_revision"`
	}
	err = tx.GetContext(ctx, &prior, `
		SELECT transcript_text, word_count, source_revision,
			COALESCE(quality_warning, '') AS quality_warning,
			COALESCE(omitted_ranges, '[]'::jsonb) AS omitted_ranges
		FROM audio_transcriptions
		WHERE id = $1 AND status IN ('pending', 'processing')`, audio.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return AudioCompletionOutcome{}, nil
	}
	if err != nil {
		return AudioCompletionOutcome{}, fmt.Errorf("load prior audio coverage: %w", err)
	}

	decision := models.EvaluateAudioReplacementCoverage(
		models.ReplacementCoverageSnapshot{
			TranscriptText: prior.TranscriptText,
			WordCount:      prior.WordCount,
			QualityWarning: prior.QualityWarning,
			OmittedRanges:  prior.OmittedRanges,
		},
		models.ReplacementCoverageSnapshot{
			TranscriptText: audio.TranscriptText,
			WordCount:      audio.WordCount,
			QualityWarning: audio.QualityWarning,
			OmittedRanges:  audio.OmittedRanges,
		},
	)
	if !decision.Accepted {
		return rejectAudioReplacementTx(ctx, tx, lease, audio.ID, decision.Reason)
	}
	// A candidate can look complete after repeated-segment cleanup while
	// covering far less speech than the earlier version, so compare the
	// speaking time and words too. Only this path writes these segments.
	if strings.TrimSpace(prior.TranscriptText) != "" {
		var priorSegments []models.MediaSegment
		if err := tx.SelectContext(ctx, &priorSegments, `
			SELECT start_ms, end_ms, text FROM media_segments
			WHERE item_type = 'audio' AND item_id = $1
			ORDER BY ordinal`, audio.ID); err != nil {
			return AudioCompletionOutcome{}, fmt.Errorf("load prior audio segments: %w", err)
		}
		retention := models.EvaluateSpeechRetention(prior.WordCount, priorSegments, audio.WordCount, segments)
		if !retention.Accepted {
			return rejectAudioReplacementTx(ctx, tx, lease, audio.ID, retention.Reason)
		}
	}

	// A live formatter or automatic title job may still hold the previous
	// words. Retire its claim before publishing the new source, so its late
	// writes fail and the unique active-job index admits a fresh derivative.
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_control','cancel',true)`); err != nil {
		return AudioCompletionOutcome{}, err
	}
	if err := revokeSourceJobs(ctx, tx, "audio_transcriptions",
		`resource_id=$1 AND job_type IN ('audio_transcript_formatting','audio_summary')`,
		"Transcript was replaced.", audio.ID); err != nil {
		return AudioCompletionOutcome{}, fmt.Errorf("retire previous transcript jobs: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_control','',true)`); err != nil {
		return AudioCompletionOutcome{}, err
	}

	// Count a transcript from before revisions were tracked. Then revision 1
	// always means a first result and 2 or more always means a replacement,
	// which is how an item answer without a recorded revision is judged.
	revisionStep := 1
	if prior.SourceRevision == 0 && strings.TrimSpace(prior.TranscriptText) != "" {
		revisionStep = 2
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE audio_transcriptions
		SET duration = $2, language = $3, transcript_text = $4, word_count = $5,
			status = $6, error_message = $7,
			processing_stage = $8, processing_progress = $9, retry_count = $10,
			quality_warning = $11, omitted_ranges = $12,
			formatted_transcript_text = $13, formatting_status = $14,
			formatting_model = $15, formatting_version = $16,
			formatting_error_message = $17,
			summary_text = '',
			key_points = '[]'::jsonb,
			action_items = '[]'::jsonb,
			decisions = '[]'::jsonb,
			summary_model = '',
			summary_status = 'none',
			summary_evidence = '{}'::jsonb,
			summary_error_message = '',
			original_name = `+placeholderForGeneratedTitle+`,
			source_revision = source_revision + $18::bigint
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
		revisionStep,
	)
	if err != nil {
		// A lease that expired while revocation retried trips the 061
		// fence; report it as a lost lease, not a save failure.
		return AudioCompletionOutcome{}, fmt.Errorf("complete audio transcription: %w", failureWriteError(err))
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return AudioCompletionOutcome{}, fmt.Errorf("inspect audio completion: %w", err)
	}
	if rows == 0 {
		return AudioCompletionOutcome{}, nil
	}
	if err := replaceMediaSegmentsTx(ctx, tx, "audio", audio.ID, segments); err != nil {
		return AudioCompletionOutcome{}, failureWriteError(err)
	}
	if audio.FormattingStatus == "pending" {
		payload, err := marshalAudioTranscriptFormattingPayload(audio.ID)
		if err != nil {
			return AudioCompletionOutcome{}, err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO background_jobs (job_type, resource_id, payload, priority)
			VALUES ('audio_transcript_formatting', $1, $2::jsonb, $3)
			ON CONFLICT (job_type, resource_id)
				WHERE status IN ('queued', 'running')
			DO UPDATE SET payload = EXCLUDED.payload, priority = EXCLUDED.priority, updated_at = NOW()
			WHERE background_jobs.status = 'queued'`, audio.ID, payload, PriorityAudioTranscriptFormatting)
		if err != nil {
			return AudioCompletionOutcome{}, fmt.Errorf("queue transcript formatting: %w", err)
		}
	}
	// The item's conversation stays. The new source_revision is what makes
	// LoadChatConversation set its earlier answers aside, and SaveChatTurn
	// refuse one that is still being written.
	if _, err := tx.ExecContext(ctx, `DELETE FROM audio_chunk_checkpoints WHERE audio_id=$1`, audio.ID); err != nil {
		return AudioCompletionOutcome{}, err
	}
	if _, err := tx.ExecContext(ctx, `
 WITH ready AS (UPDATE audio_transcriptions SET waveform_status='pending'
 WHERE id=$1 AND status='completed' AND audio_s3_status='uploaded' AND audio_s3_key<>'' AND waveform IS NULL
 RETURNING id)
 INSERT INTO background_jobs(job_type,resource_id,priority,max_attempts)
 SELECT 'audio_waveform',id,5,3 FROM ready
 ON CONFLICT(job_type,resource_id) WHERE status IN ('queued','running') DO NOTHING`, audio.ID); err != nil {
		return AudioCompletionOutcome{}, err
	}
	if os.Getenv("AUTOMATIC_AUDIO_ENRICHMENT_ENABLED") == "true" {
		if _, err := tx.ExecContext(ctx, `UPDATE audio_transcriptions a SET summary_status='pending' WHERE a.id=$1 AND COALESCE((SELECT automatic_summaries FROM processing_preferences p WHERE p.user_id=a.user_id),true)`, audio.ID); err != nil {
			return AudioCompletionOutcome{}, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO background_jobs(job_type,resource_id,payload)
 SELECT 'audio_summary', a.id, jsonb_build_object('audio_id',a.id,'length','medium','content_type',a.content_type,'automatic',true,'title_source',CASE WHEN a.title_manually_set THEN '' ELSE a.original_name END,'title_only',NOT COALESCE(p.automatic_summaries,true))
 FROM audio_transcriptions a LEFT JOIN processing_preferences p ON p.user_id=a.user_id
 WHERE a.id=$1
 ON CONFLICT (job_type,resource_id) WHERE status IN ('queued','running') DO UPDATE SET payload=EXCLUDED.payload WHERE background_jobs.status='queued'`, audio.ID)
		if err != nil {
			return AudioCompletionOutcome{}, err
		}
	}
	var committed models.AudioTranscription
	if err := tx.GetContext(ctx, &committed, `SELECT `+audioTranscriptionSelectColumns+` FROM audio_transcriptions WHERE id = $1`, audio.ID); err != nil {
		return AudioCompletionOutcome{}, fmt.Errorf("reload committed audio transcription: %w", err)
	}
	if err := completeJobLeaseTx(ctx, tx, lease); err != nil {
		return AudioCompletionOutcome{}, err
	}
	if err := tx.Commit(); err != nil {
		return AudioCompletionOutcome{}, fmt.Errorf("commit audio completion: %w", err)
	}
	return AudioCompletionOutcome{Published: true, Audio: &committed}, nil
}

// placeholderForGeneratedTitle puts a recording back to the name it had before
// an automatic title, because that title describes the transcript being
// replaced. A name a person chose (title_manually_set) is never touched, and
// PostgreSQL reads that flag from the locked row, so a rename that commits
// while publication waits still wins.
//
// The automatic title job keeps the name it started from in its payload, and
// nothing else changes an unflagged name. So if the two differ, the current
// name is a generated one. The oldest job has the original name, because a
// later job can start from an earlier automatic title.
const placeholderForGeneratedTitle = `CASE WHEN title_manually_set THEN original_name
		ELSE COALESCE((
			SELECT j.payload->>'title_source' FROM background_jobs j
			WHERE j.job_type = 'audio_summary' AND j.resource_id = audio_transcriptions.id
			  AND COALESCE(j.payload->>'title_source', '') <> ''
			ORDER BY j.created_at, j.id LIMIT 1
		), original_name)
	END`

// settleFormattingAfterFailedAttempt ends a layout that was waiting when the
// attempt began. The formatter only works on completed recordings, so after a
// failed, stopped or rejected attempt nothing would finish it and the page
// would keep showing formatting in progress. Keep an existing layout of the
// kept transcript; otherwise offer layout again later.
const settleFormattingAfterFailedAttempt = `formatting_status = CASE
		WHEN formatting_status IN ('pending', 'processing') THEN
			CASE WHEN btrim(COALESCE(formatted_transcript_text, ''), E' \t\n\r') <> '' THEN 'completed' ELSE 'none' END
		ELSE formatting_status
	END`

// RejectAudioReplacementWithLease closes a retry whose candidate the worker
// could not use (for example, no usable speech or a failed quality check)
// while keeping the earlier transcript and its derivatives intact. It only
// applies when an earlier usable transcript exists: otherwise it returns an
// empty outcome and the caller reports an ordinary failure.
//
// Either way the candidate's saved pieces go. The next attempt would put them
// together into the same unusable transcript, so retrying could never help.
func (db *DB) RejectAudioReplacementWithLease(ctx context.Context, lease JobLease, audioID, reason string) (AudioCompletionOutcome, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return AudioCompletionOutcome{}, fmt.Errorf("begin audio replacement rejection: %w", err)
	}
	defer tx.Rollback()
	lease.Token, err = lockJobLeaseTx(ctx, tx, lease, "audio_transcription", audioID)
	if err != nil {
		return AudioCompletionOutcome{}, err
	}
	outcome, err := rejectAudioReplacementTx(ctx, tx, lease, audioID, reason)
	if err != nil || outcome.Rejected {
		return outcome, err
	}
	// Nothing was rejected, so the transaction is still open. A stopped
	// recording is no longer active and keeps its pieces for the next attempt.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM audio_chunk_checkpoints
		WHERE audio_id = $1 AND EXISTS (
			SELECT 1 FROM audio_transcriptions
			WHERE id = $1 AND status IN ('pending', 'processing')
		)`, audioID); err != nil {
		return AudioCompletionOutcome{}, fmt.Errorf("clear unusable audio checkpoints: %w", failureWriteError(err))
	}
	if err := tx.Commit(); err != nil {
		return AudioCompletionOutcome{}, fmt.Errorf("commit unusable audio checkpoints: %w", err)
	}
	return outcome, nil
}

// rejectAudioReplacementTx keeps the earlier transcript, records why the new
// attempt was not used, clears that attempt's checkpoints and closes its
// claim. The status stays failed so the CLI and API report the attempt as
// unsuccessful; readers use HasUsableTranscript to keep the earlier words
// usable. The caller must already hold the transcription job lease.
func rejectAudioReplacementTx(ctx context.Context, tx *sqlx.Tx, lease JobLease, audioID, reason string) (AudioCompletionOutcome, error) {
	var retained models.AudioTranscription
	err := tx.GetContext(ctx, &retained, `
		UPDATE audio_transcriptions
		SET status = 'failed',
			processing_stage = 'failed',
			processing_progress = 100,
			error_message = $2,
			`+settleFormattingAfterFailedAttempt+`
		WHERE id = $1 AND status IN ('pending', 'processing')
		  AND btrim(transcript_text, E' \t\n\r') <> ''
		RETURNING `+audioTranscriptionSelectColumns, audioID, reason)
	if errors.Is(err, sql.ErrNoRows) {
		return AudioCompletionOutcome{}, nil
	}
	if err != nil {
		return AudioCompletionOutcome{}, fmt.Errorf("reject replacement audio transcription: %w", failureWriteError(err))
	}
	// Clear checkpoints from the rejected attempt so a future retry does
	// not replay the same regressed chunks.
	if _, err := tx.ExecContext(ctx, `DELETE FROM audio_chunk_checkpoints WHERE audio_id = $1`, audioID); err != nil {
		return AudioCompletionOutcome{}, fmt.Errorf("clear rejected audio checkpoints: %w", err)
	}
	if err := closeFailedClaim(ctx, tx, lease, reason); err != nil {
		return AudioCompletionOutcome{}, err
	}
	if err := tx.Commit(); err != nil {
		return AudioCompletionOutcome{}, fmt.Errorf("commit rejected replacement audio transcription: %w", err)
	}
	return AudioCompletionOutcome{
		Published:       false,
		Rejected:        true,
		RejectionReason: reason,
		Audio:           &retained,
	}, nil
}

// FailAudioTranscriptionAfterProcessingErrorWithLease atomically fails both the
// leased job and the audio row only while the caller holds the live lease.
func (db *DB) FailAudioTranscriptionAfterProcessingErrorWithLease(
	ctx context.Context,
	lease JobLease,
	id, message string,
) (bool, error) {
	snapshot, err := db.FailAudioTranscriptionAfterProcessingErrorWithLeaseSnapshot(ctx, lease, id, message)
	return snapshot != nil, err
}

// FailAudioTranscriptionAfterProcessingErrorWithLeaseSnapshot atomically fails
// both the leased job and the audio row and returns the committed audio row
// snapshot for post-commit webhook delivery. It returns (nil, nil) when the
// lease is no longer owned or the audio row is no longer active, and never
// returns a snapshot if the transaction fails or rolls back.
func (db *DB) FailAudioTranscriptionAfterProcessingErrorWithLeaseSnapshot(
	ctx context.Context,
	lease JobLease,
	id, message string,
) (*models.AudioTranscription, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin audio transcription persistence failure: %w", err)
	}
	defer tx.Rollback()

	lease.Token, err = lockJobLeaseTx(ctx, tx, lease, "audio_transcription", id)
	if errors.Is(err, ErrJobLeaseLost) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var snapshot models.AudioTranscription
	err = tx.GetContext(ctx, &snapshot, `
		UPDATE audio_transcriptions
		SET status = 'failed',
			error_message = CASE
				WHEN btrim(transcript_text, E' \t\n\r') <> '' AND POSITION('earlier transcript' IN LOWER($2)) = 0
					THEN TRIM($2) || ' Your earlier transcript was kept.'
				ELSE $2
			END,
			processing_stage = 'failed', processing_progress = 100,
			`+settleFormattingAfterFailedAttempt+`
		WHERE id = $1
		  AND status IN ('pending', 'processing')
		RETURNING `+audioTranscriptionSelectColumns, id, message)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("mark audio transcription persistence failure: %w", failureWriteError(err))
	}
	if err := closeFailedClaim(ctx, tx, lease, message); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit audio transcription persistence failure: %w", err)
	}
	return &snapshot, nil
}

func (db *DB) StartAudioTranscriptFormattingWithLease(ctx context.Context, lease JobLease, audioID string) (bool, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := lockJobLeaseTx(ctx, tx, lease, "audio_transcript_formatting", audioID); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE audio_transcriptions
		SET formatting_status = 'processing', formatting_error_message = ''
		WHERE id = $1 AND status = 'completed'
		  AND formatting_status IN ('pending', 'processing')`, audioID)
	if err != nil {
		return false, fmt.Errorf("start transcript formatting: %w", failureWriteError(err))
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := verifyJobLeaseActiveTx(ctx, tx, lease); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return rows > 0, nil
}

// CompleteAudioTranscriptFormattingWithLease saves a layout of transcript
// revision. A layout repeats every spoken word, so one made from a replaced
// transcript would show the old words as if they were current.
func (db *DB) CompleteAudioTranscriptFormattingWithLease(ctx context.Context, lease JobLease, audioID string, revision int64, text, model, version string) error {
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("formatted transcript output is empty")
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	lease.Token, err = lockJobLeaseTx(ctx, tx, lease, "audio_transcript_formatting", audioID)
	if err != nil {
		return err
	}
	if err := requireAudioRevisionTx(ctx, tx, audioID, revision); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE audio_transcriptions
		SET formatted_transcript_text = $2,
			formatting_status = 'completed',
			formatting_model = $3,
			formatting_version = $4,
			formatting_error_message = ''
		WHERE id = $1 AND status = 'completed'
		  AND formatting_status IN ('pending', 'processing')`,
		audioID, text, model, version)
	if err != nil {
		return fmt.Errorf("complete transcript formatting: %w", failureWriteError(err))
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrAudioFormattingNotActive
	}
	if err := completeJobLeaseTx(ctx, tx, lease); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) FailAudioTranscriptFormattingWithLease(ctx context.Context, lease JobLease, audioID, message string) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	lease.Token, err = lockJobLeaseTx(ctx, tx, lease, "audio_transcript_formatting", audioID)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE audio_transcriptions
		SET formatting_status = CASE WHEN formatted_transcript_text <> '' THEN 'completed' ELSE 'failed' END,
			formatting_error_message = $2
		WHERE id = $1 AND status = 'completed'
		  AND formatting_status IN ('pending', 'processing')`, audioID, message)
	if err != nil {
		return fmt.Errorf("fail transcript formatting: %w", failureWriteError(err))
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrAudioFormattingNotActive
	}
	if err := closeFailedClaim(ctx, tx, lease, message); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) SkipAudioTranscriptFormattingWithLease(ctx context.Context, lease JobLease, audioID, reason string) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := lockJobLeaseTx(ctx, tx, lease, "audio_transcript_formatting", audioID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE audio_transcriptions
		SET formatting_status = 'skipped',
			formatting_error_message = $2
		WHERE id = $1 AND status = 'completed'
		  AND formatting_status IN ('pending', 'processing')`, audioID, reason); err != nil {
		return err
	}
	if err := verifyJobLeaseActiveTx(ctx, tx, lease); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) StartAudioWaveformWithLease(ctx context.Context, lease JobLease, audioID string) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := lockJobLeaseTx(ctx, tx, lease, "audio_waveform", audioID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE audio_transcriptions SET waveform_status='processing' WHERE id=$1`, audioID); err != nil {
		return err
	}
	if err := verifyJobLeaseActiveTx(ctx, tx, lease); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) CompleteAudioWaveformWithLease(ctx context.Context, lease JobLease, audioID, key string, encoded []byte) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := lockJobLeaseTx(ctx, tx, lease, "audio_waveform", audioID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE audio_transcriptions
		SET waveform = $2::jsonb, waveform_status = 'completed'
		WHERE id = $1
		  AND status IN ('pending', 'processing', 'completed')
		  AND audio_s3_key = $3`, audioID, string(encoded), key); err != nil {
		return err
	}
	if err := completeJobLeaseTx(ctx, tx, lease); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) StartTranscriptWithLease(ctx context.Context, lease JobLease, transcriptID string) (bool, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := lockJobLeaseTx(ctx, tx, lease, "transcript_extraction", transcriptID); err != nil {
		return false, err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE transcripts
		SET status = 'processing', error_message = '', updated_at = NOW()
		WHERE id = $1 AND status IN ('pending', 'processing')`, transcriptID)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := verifyJobLeaseActiveTx(ctx, tx, lease); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return rows > 0, nil
}

func (db *DB) CompleteTranscriptWithSegmentsWithLease(
	ctx context.Context,
	lease JobLease,
	transcript *models.Transcript,
	segments []models.MediaSegment,
) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transcript completion: %w", err)
	}
	defer tx.Rollback()

	if _, err := lockJobLeaseTx(ctx, tx, lease, "transcript_extraction", transcript.ID); err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, `
		UPDATE transcripts
		SET title = $2, channel_name = $3, duration = $4, language = $5,
			transcript_text = $6, word_count = $7, status = $8,
			error_message = $9, updated_at = NOW()
		WHERE id = $1 AND status IN ('pending', 'processing')
		RETURNING updated_at`,
		transcript.ID,
		transcript.Title,
		transcript.ChannelName,
		transcript.Duration,
		transcript.Language,
		transcript.TranscriptText,
		transcript.WordCount,
		transcript.Status,
		transcript.ErrorMessage,
	).Scan(&transcript.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("transcript is no longer active")
	}
	if err != nil {
		return fmt.Errorf("complete transcript: %w", err)
	}
	if err := replaceMediaSegmentsTx(ctx, tx, "transcript", transcript.ID, segments); err != nil {
		return err
	}
	if err := completeJobLeaseTx(ctx, tx, lease); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transcript completion: %w", err)
	}
	return nil
}
