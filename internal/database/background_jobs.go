package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"
)

const backgroundJobColumns = `
	id, job_type, resource_id, payload, status, attempts, max_attempts, priority,
	run_at, locked_by, locked_at, lease_expires_at, lease_token, started_at,
	completed_at, last_error, created_at, updated_at
`

// InvalidAudioSourcePublicMessage is persisted with processing_stage='invalid_source'
// atomically inside the leased failure transaction so clients never see a stale
// unguarded follow-up update.
const InvalidAudioSourcePublicMessage = "This recording file was not finalized correctly and cannot be transcribed. Retry will not repair it; replace the file with the original recording if available."

const (
	// PriorityForeground is used by transcription, summaries, auth emails, and deletions.
	PriorityForeground = 0
	// PriorityAudioTranscriptFormatting keeps local paragraph layout behind foreground
	// transcription and summaries, and ahead of waveforms and backfills.
	PriorityAudioTranscriptFormatting = 3
	// PriorityAudioWaveform keeps waveform generation behind foreground work and layout.
	PriorityAudioWaveform = 5
	// PriorityAdminBackfill keeps admin backfills behind all user-triggered work.
	PriorityAdminBackfill = 10
)

func defaultBackgroundJobPriority(jobType string) int {
	switch jobType {
	case "audio_transcript_formatting":
		return PriorityAudioTranscriptFormatting
	case "audio_waveform":
		return PriorityAudioWaveform
	case "admin_backfill":
		return PriorityAdminBackfill
	default:
		return PriorityForeground
	}
}

// effectiveBackgroundJobPriorityExpr normalizes legacy priority-0
// audio_transcript_formatting rows to PriorityAudioTranscriptFormatting
// without requiring a schema change or data migration.
func effectiveBackgroundJobPriorityExpr(prefix string) string {
	return fmt.Sprintf(
		"CASE WHEN %sjob_type = 'audio_transcript_formatting' AND %spriority < %d THEN %d ELSE %spriority END",
		prefix, prefix, PriorityAudioTranscriptFormatting, PriorityAudioTranscriptFormatting, prefix,
	)
}

var ErrAudioSummaryNotQueueable = errors.New("audio summary is already active or audio is not completed")
var ErrAudioFormattingNotQueueable = errors.New("transcript formatting is already active or audio is not completed")

type audioTranscriptFormattingPayload struct {
	AudioID string `json:"audio_id"`
}

// marshalAudioTranscriptFormattingPayload builds the durable job payload in Go
// instead of asking PostgreSQL to reinterpret the resource UUID as text. Keeping
// the UUID and JSON parameters separate avoids ambiguous parameter inference in
// both PostgreSQL's simple and extended query protocols.
func marshalAudioTranscriptFormattingPayload(audioID string) (string, error) {
	payload, err := json.Marshal(audioTranscriptFormattingPayload{AudioID: audioID})
	if err != nil {
		return "", fmt.Errorf("marshal transcript formatting payload: %w", err)
	}
	return string(payload), nil
}

// Revoke jobs before deleting their source. Only rows transitioned here
// can own an unused manual reservation. Never refund a dispatched request.
// Callers supply a fixed SQL predicate and bind all resource and actor IDs.
func revokeDeletedJobs(ctx context.Context, tx *sqlx.Tx, source, predicate string, args ...any) error {
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_control','delete',true)`); err != nil {
		return err
	}
	return revokeSourceJobs(ctx, tx, source, predicate, "Resource was deleted.", args...)
}

// testHookAfterRevokeContention lets tests observe that revocation met a
// locked job and released its savepoint before retrying. Nil in production.
var testHookAfterRevokeContention func()

// Stop, Delete and transcript replacement all need the same lock sequence.
// Callers set the transaction-local control action and bind the source ID first.
func revokeSourceJobs(ctx context.Context, tx *sqlx.Tx, source, predicate, message string, args ...any) error {
	messageArg := fmt.Sprintf("$%d", len(args)+1)
	args = append(args, message)
	// Lock the parent before taking the revocation snapshot. Admissions and
	// publications that already hold it may add jobs while Delete is waiting.
	// Workers lock their job first, so never wait on a job with the parent
	// locked. If busy, release the parent and retry with a fresh snapshot.
	var jobs []models.BackgroundJob
	if _, err := tx.ExecContext(ctx, "SAVEPOINT revoke_jobs"); err != nil {
		return err
	}
	// Allow about two seconds for a checkpoint or usage reservation to
	// finish, with short waits for the common uncontended retry.
	const maxRetries = 11
	for attempt := 0; ; attempt++ {
		if _, err := tx.ExecContext(ctx, "SELECT id FROM "+source+" WHERE id=$1 FOR UPDATE", args[0]); err != nil {
			return err
		}
		err := tx.SelectContext(ctx, &jobs, `
  WITH targets AS MATERIALIZED (
      SELECT id FROM background_jobs
      WHERE status IN ('queued','running') AND (`+predicate+`)
      ORDER BY id FOR UPDATE NOWAIT
  )
  UPDATE background_jobs
  SET status='failed',completed_at=NOW(),locked_by=NULL,locked_at=NULL,
      lease_expires_at=NULL,lease_token=NULL,last_error=`+messageArg+`
  WHERE id IN (SELECT id FROM targets)
  RETURNING job_type,payload`, args...)
		if err == nil {
			break
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" || attempt >= maxRetries {
			return err
		}
		if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT revoke_jobs"); err != nil {
			return err
		}
		if hook := testHookAfterRevokeContention; hook != nil {
			hook()
		}
		jobs = nil
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After((5 * time.Millisecond) << min(attempt, 6)):
		}
	}
	for _, job := range jobs {
		if err := releaseSummarySlot(ctx, tx, job); err != nil {
			return err
		}
	}
	return nil
}

// EnqueueBackgroundJob persists work before waking an in-process worker.
// An active partial unique index makes repeated recovery/submission idempotent.
// Parent existence and active state are checked under a share lock in the same
// transaction so late submits cannot recreate jobs after Stop or Delete.
// If a database trigger already created a queued outbox row, this call refreshes
// its payload while preserving an existing local upload temp_file_path when the
// incoming payload omits it.
func (db *DB) EnqueueBackgroundJob(ctx context.Context, jobType, resourceID string, payload []byte) (bool, error) {
	if len(payload) == 0 {
		payload = []byte(`{}`)
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin enqueue background job: %w", err)
	}
	defer tx.Rollback()

	active, err := lockActiveJobParent(ctx, tx, jobType, resourceID, payload, false)
	if err != nil {
		return false, fmt.Errorf("verify background job parent: %w", err)
	}
	if !active {
		return false, nil
	}

	var id string
	priority := defaultBackgroundJobPriority(jobType)
	err = tx.QueryRowContext(ctx, `
		INSERT INTO background_jobs (job_type, resource_id, payload, priority)
		VALUES ($1::text, $2::uuid, $3::jsonb, $4)
		ON CONFLICT (job_type, resource_id)
			WHERE status IN ('queued', 'running')
		DO UPDATE SET
			payload = CASE
				WHEN background_jobs.job_type = 'audio_transcription'
				 AND COALESCE(EXCLUDED.payload->>'audio_s3_key', '') = ''
				 AND COALESCE(EXCLUDED.payload->>'temp_file_path', '') = ''
				 AND COALESCE(background_jobs.payload->>'temp_file_path', '') <> ''
				THEN EXCLUDED.payload || jsonb_build_object('temp_file_path', background_jobs.payload->'temp_file_path')
				ELSE EXCLUDED.payload
			END,
			priority = CASE
				WHEN background_jobs.job_type = 'audio_transcript_formatting'
				 AND background_jobs.priority < EXCLUDED.priority
				THEN EXCLUDED.priority
				ELSE background_jobs.priority
			END,
			updated_at = NOW()
		WHERE background_jobs.status = 'queued'
		RETURNING id`,
		// JSON must cross database/sql as text. A []byte is encoded as bytea by
		// pgx's simple protocol, and its hex representation is not valid JSON.
		jobType, resourceID, string(payload), priority,
	).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("enqueue background job: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit enqueue background job: %w", err)
	}
	return true, nil
}

// EnsureBackgroundJob is recovery's insert-only counterpart to submission.
// A queued/running job already owns its settings; startup must not replace them.
// Parent existence and active state are checked under a share lock in the same
// transaction so stale recovery snapshots cannot recreate jobs after Stop or Delete.
func (db *DB) EnsureBackgroundJob(ctx context.Context, kind, id string, payload []byte) (bool, error) {
	if len(payload) == 0 {
		payload = []byte(`{}`)
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin ensure background job: %w", err)
	}
	defer tx.Rollback()

	active, err := lockActiveJobParent(ctx, tx, kind, id, payload, true)
	if err != nil {
		return false, fmt.Errorf("verify background job parent: %w", err)
	}
	if !active {
		return false, nil
	}

	// A failure or expiry sweep may hold the job and need this parent.
	// A plain read sees the still-active row without waiting for its removal
	// from the unique index. That transaction owns the terminal transition.
	var exists bool
	if err := tx.GetContext(ctx, &exists, `SELECT EXISTS (
		SELECT FROM background_jobs WHERE job_type=$1 AND resource_id=$2
		AND status IN ('queued','running'))`, kind, id); err != nil || exists {
		return false, err
	}

	priority := defaultBackgroundJobPriority(kind)
	result, err := tx.ExecContext(ctx, `
		INSERT INTO background_jobs (job_type, resource_id, payload, priority)
		VALUES ($1::text, $2::uuid, $3::jsonb, $4)
		ON CONFLICT (job_type, resource_id)
			WHERE status IN ('queued', 'running')
		DO NOTHING`,
		kind, id, string(payload), priority,
	)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit ensure background job: %w", err)
	}
	return n > 0, nil
}

// QueueAudioSummary stores the requested model/length payload in the same
// transaction that exposes the pending summary state. The table trigger creates
// the outbox row; this statement replaces its default recovery payload before
// either change can become visible to a worker.
func (db *DB) QueueAudioSummary(
	ctx context.Context,
	audio *models.AudioTranscription,
	payload []byte,
	account string,
) error {
	if len(payload) == 0 {
		return fmt.Errorf("audio summary payload is required")
	}
	if len(audio.SummaryEvidence) == 0 {
		audio.SummaryEvidence = []byte(`{}`)
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin audio summary queue transaction: %w", err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		UPDATE audio_transcriptions
		SET content_type = $2, summary_text = $3, key_points = $4,
			action_items = $5, decisions = $6, summary_model = $7,
			summary_length = $8, summary_status = $9, summary_evidence = $10,
			summary_error_message = $11
		WHERE id = $1 AND status = 'completed'
		  AND summary_status NOT IN ('pending', 'processing')
		  -- audio is the caller's earlier read and carries the previous summary.
		  -- Never write that text back over a transcript that replaced it.
		  AND source_revision = $12`,
		audio.ID,
		audio.ContentType,
		audio.SummaryText,
		audio.KeyPoints,
		audio.ActionItems,
		audio.Decisions,
		audio.SummaryModel,
		audio.SummaryLength,
		audio.SummaryStatus,
		audio.SummaryEvidence,
		audio.SummaryErrorMessage,
		audio.SourceRevision,
	)
	if err != nil {
		return fmt.Errorf("mark audio summary pending: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect pending audio summary: %w", err)
	}
	if rows == 0 {
		return ErrAudioSummaryNotQueueable
	}

	payload, err = reserveSummarySlot(ctx, tx, account, payload)
	if err != nil {
		return err
	}
	result, err = tx.ExecContext(ctx, `
		INSERT INTO background_jobs (job_type, resource_id, payload)
		VALUES ('audio_summary', $1, $2::jsonb)
		ON CONFLICT (job_type, resource_id)
			WHERE status IN ('queued', 'running')
		DO UPDATE SET payload = EXCLUDED.payload, priority = 0, updated_at = NOW()
		WHERE background_jobs.status = 'queued'`,
		audio.ID, string(payload),
	)
	if err != nil {
		return fmt.Errorf("store audio summary job payload: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrAudioSummaryNotQueueable
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit audio summary queue transaction: %w", err)
	}
	return nil
}

// QueueAudioTranscriptFormatting atomically exposes the pending UI state and
// persists its durable job. Local deterministic paragraph layout makes no AI
// reservation and remains available at the monthly AI limit, including explicit
// retries of historically cap-skipped items.
func (db *DB) QueueAudioTranscriptFormatting(ctx context.Context, audioID string) error {
	payload, err := marshalAudioTranscriptFormattingPayload(audioID)
	if err != nil {
		return err
	}

	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transcript formatting queue transaction: %w", err)
	}
	defer tx.Rollback()

	result, err := tx.ExecContext(ctx, `
		UPDATE audio_transcriptions
		SET formatting_status = 'pending',
			formatting_error_message = ''
		WHERE id = $1
		  AND status = 'completed'
		  AND transcript_text <> ''
		  AND formatting_status NOT IN ('pending', 'processing')`, audioID)
	if err != nil {
		return fmt.Errorf("mark transcript formatting pending: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect transcript formatting queue update: %w", err)
	}
	if rows == 0 {
		return ErrAudioFormattingNotQueueable
	}

	result, err = tx.ExecContext(ctx, `
		INSERT INTO background_jobs (job_type, resource_id, payload, priority)
		VALUES ('audio_transcript_formatting', $1, $2::jsonb, $3)
		ON CONFLICT (job_type, resource_id)
			WHERE status IN ('queued', 'running')
		DO UPDATE SET
			payload = EXCLUDED.payload,
			priority = EXCLUDED.priority,
			run_at = LEAST(background_jobs.run_at, NOW()),
			attempts = 0,
			max_attempts = GREATEST(background_jobs.max_attempts, 1),
			last_error = '',
			updated_at = NOW()
		WHERE background_jobs.status = 'queued'`, audioID, payload, PriorityAudioTranscriptFormatting)
	if err != nil {
		return fmt.Errorf("store transcript formatting job: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("inspect transcript formatting job upsert: %w", err)
	} else if n != 1 {
		return ErrAudioFormattingNotQueueable
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transcript formatting queue transaction: %w", err)
	}
	return nil
}

// ClaimBackgroundJob leases the oldest ready job without blocking other worker
// processes. Expired running jobs are reclaimable after a process crash.
func (db *DB) ClaimBackgroundJob(ctx context.Context, workerID string, lease time.Duration) (*models.BackgroundJob, error) {
	if lease <= 0 {
		lease = 5 * time.Minute
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin background job claim: %w", err)
	}
	defer tx.Rollback()

	// A short global claim lock makes the single maintenance slot safe across
	// processes. It is released before any media/provider work starts.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(606060)`); err != nil {
		return nil, err
	}

	var exhausted []models.BackgroundJob
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_control', 'expire_exhausted', true)`); err != nil {
		return nil, err
	}
	if err := tx.SelectContext(ctx, &exhausted, `UPDATE background_jobs SET status='failed', completed_at=NOW(), last_error='Worker lease expired too many times', locked_by=NULL, locked_at=NULL, lease_expires_at=NULL, lease_token=NULL WHERE status='running' AND lease_expires_at <= clock_timestamp() AND attempts >= max_attempts AND job_type <> 'account_deletion' RETURNING `+backgroundJobColumns); err != nil {
		return nil, err
	}
	for _, job := range exhausted {
		if err := releaseSummarySlot(ctx, tx, job); err != nil {
			return nil, err
		}
		if _, err := failJobResource(ctx, tx, job.JobType, job.ResourceID, job.LastError); err != nil {
			return nil, err
		}
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_control', '', true)`); err != nil {
		return nil, err
	}

	effPriority := effectiveBackgroundJobPriorityExpr("")
	busyEffPriority := effectiveBackgroundJobPriorityExpr("busy.")
	// A heartbeat can still be committing after the old deadline. Only treat
	// an expired maintenance lease as free if we can lock it and confirm expiry.
	// A locked row keeps the slot busy without blocking foreground claims.
	var job models.BackgroundJob
	err = tx.GetContext(ctx, &job, `
		WITH reclaimable AS MATERIALIZED (
			SELECT id FROM background_jobs
			WHERE status = 'running' AND (`+effPriority+`) > 0
			  AND lease_expires_at <= clock_timestamp()
			FOR UPDATE SKIP LOCKED
		)
		SELECT `+backgroundJobColumns+`
		FROM background_jobs
		WHERE ((`+effPriority+`) = 0 OR NOT EXISTS (
			SELECT 1 FROM background_jobs busy
			WHERE busy.status = 'running' AND (`+busyEffPriority+`) > 0
			  AND busy.lease_expires_at IS NOT NULL
			  AND NOT EXISTS (SELECT 1 FROM reclaimable WHERE reclaimable.id = busy.id)
		)) AND ((
			status = 'queued'
			AND run_at <= NOW()
			AND attempts < max_attempts
		) OR (
			status = 'running'
			AND lease_expires_at <= clock_timestamp()
			AND (attempts < max_attempts OR job_type = 'account_deletion')
		))
		ORDER BY CASE WHEN (`+effPriority+`) = 0 THEN 0 ELSE 1 END,
			CASE WHEN (`+effPriority+`) > 0 AND status = 'running' THEN 0 ELSE 1 END,
			(`+effPriority+`) ASC,
			CASE WHEN status = 'queued' THEN 0 ELSE 1 END,
			run_at ASC,
			created_at ASC
		FOR UPDATE SKIP LOCKED
		LIMIT 1`)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, tx.Commit()
	}
	if err != nil {
		return nil, fmt.Errorf("select background job: %w", err)
	}

	err = tx.GetContext(ctx, &job, `
		UPDATE background_jobs
		SET status = 'running',
			attempts = attempts + 1,
			locked_by = $2,
			locked_at = NOW(),
			lease_expires_at = clock_timestamp() + ($3 * INTERVAL '1 millisecond'),
			lease_token = gen_random_uuid(),
			-- A never-started pre-upgrade job has no earlier paid dispatch.
			usage_months = CASE WHEN started_at IS NULL THEN '{}'::jsonb ELSE usage_months END,
			started_at = COALESCE(started_at, NOW()),
			last_error = ''
		WHERE id = $1
		RETURNING `+backgroundJobColumns,
		job.ID, workerID, lease.Milliseconds(),
	)
	if err != nil {
		return nil, fmt.Errorf("lease background job: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit background job claim: %w", err)
	}
	return &job, nil
}

// NextBackgroundJobWake returns the earliest time currently deferred durable
// work can become claimable. A nil result means there is no queued or leased
// work, allowing event-driven workers to sleep without a recurring DB poll.
func (db *DB) NextBackgroundJobWake(ctx context.Context) (*time.Time, error) {
	effPriority := effectiveBackgroundJobPriorityExpr("")
	busyEffPriority := effectiveBackgroundJobPriorityExpr("busy.")
	var next sql.NullTime
	err := db.GetContext(ctx, &next, `
		SELECT MIN(wake_at)
		FROM (
			SELECT run_at AS wake_at
			FROM background_jobs
			WHERE status = 'queued' AND attempts < max_attempts
			  AND ((`+effPriority+`) = 0 OR NOT EXISTS (SELECT 1 FROM background_jobs busy WHERE (`+busyEffPriority+`) > 0 AND busy.status = 'running' AND busy.lease_expires_at >= NOW()))
			UNION ALL
			SELECT lease_expires_at AS wake_at
			FROM background_jobs
			WHERE status = 'running' AND lease_expires_at IS NOT NULL
			  AND ((`+effPriority+`) = 0 OR NOT EXISTS (SELECT 1 FROM background_jobs busy WHERE (`+busyEffPriority+`) > 0 AND busy.status = 'running' AND busy.lease_expires_at >= NOW() AND busy.id <> background_jobs.id))
		) AS deferred_jobs`)
	if err != nil {
		return nil, fmt.Errorf("find next background job wake: %w", err)
	}
	if !next.Valid {
		return nil, nil
	}
	return &next.Time, nil
}

// Every job type enforces database-clock lease expiry so a stalled worker
// cannot revive, complete, fail, or requeue a claim after its lease expires.
const activeJobClaim = ` AND lease_expires_at > clock_timestamp()`

func (db *DB) HeartbeatBackgroundJob(ctx context.Context, jobID, workerID string, lease time.Duration) error {
	return db.HeartbeatBackgroundJobWithLease(ctx, JobLease{JobID: jobID, Owner: workerID}, lease)
}

func (db *DB) HeartbeatBackgroundJobWithLease(ctx context.Context, lease JobLease, duration time.Duration) error {
	if lease.JobID == "" || lease.Owner == "" {
		return ErrJobLeaseLost
	}
	result, err := db.ExecContext(ctx, `
			UPDATE background_jobs
			SET lease_expires_at = clock_timestamp() + ($3 * INTERVAL '1 millisecond')
			WHERE id = $1 AND status = 'running' AND locked_by = $2 AND ($4::text = '' OR lease_token = NULLIF($4::text, '')::uuid)`+activeJobClaim,
		lease.JobID, lease.Owner, duration.Milliseconds(), lease.Token,
	)
	if err != nil {
		return fmt.Errorf("heartbeat background job: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect heartbeat: %w", err)
	}
	if rows == 0 {
		return ErrJobLeaseLost
	}
	return nil
}

// ExpireBackgroundJobLease makes canceled in-flight work immediately
// reclaimable during a graceful deploy instead of waiting for the full lease.
// The row stays running so attempts/max-attempts bookkeeping still describes
// what happened and the normal expired-lease claim path remains authoritative.
func (db *DB) ExpireBackgroundJobLease(ctx context.Context, jobID, workerID string) error {
	return db.ExpireBackgroundJobLeaseWithLease(ctx, JobLease{JobID: jobID, Owner: workerID})
}

func (db *DB) ExpireBackgroundJobLeaseWithLease(ctx context.Context, lease JobLease) error {
	if lease.JobID == "" || lease.Owner == "" {
		return ErrJobLeaseLost
	}
	result, err := db.ExecContext(ctx, `
			UPDATE background_jobs
			SET lease_expires_at = clock_timestamp() - INTERVAL '1 second',
				updated_at = NOW()
			WHERE id = $1 AND status = 'running' AND locked_by = $2 AND ($3::text = '' OR lease_token = NULLIF($3::text, '')::uuid)`+activeJobClaim,
		lease.JobID, lease.Owner, lease.Token,
	)
	if err != nil {
		return fmt.Errorf("expire background job lease: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect lease expiry: %w", err)
	}
	if rows == 0 {
		return ErrJobLeaseLost
	}
	return nil
}

func (db *DB) CompleteBackgroundJob(ctx context.Context, jobID, workerID string) error {
	return db.CompleteBackgroundJobWithLease(ctx, JobLease{JobID: jobID, Owner: workerID})
}

func (db *DB) CompleteBackgroundJobWithLease(ctx context.Context, lease JobLease) error {
	return completeClaim(ctx, db, lease)
}

// A standalone completion and one inside a publication transaction enforce
// the same ownership and database-clock expiry conditions.
func completeClaim(ctx context.Context, exec sqlx.ExecerContext, lease JobLease) error {
	if lease.JobID == "" || lease.Owner == "" {
		return ErrJobLeaseLost
	}
	result, err := exec.ExecContext(ctx, `
			UPDATE background_jobs
			SET status = 'completed',
				completed_at = NOW(),
				locked_by = NULL,
				locked_at = NULL,
				lease_expires_at = NULL,
				lease_token = NULL,
				last_error = ''
			WHERE id = $1 AND status = 'running' AND locked_by = $2 AND ($3::text = '' OR lease_token = NULLIF($3::text, '')::uuid)`+activeJobClaim,
		lease.JobID, lease.Owner, lease.Token,
	)
	if err != nil {
		return fmt.Errorf("complete background job: %w", failureWriteError(err))
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect job completion: %w", err)
	}
	if rows == 0 {
		return ErrJobLeaseLost
	}
	return nil
}

// SummaryFailureSnapshot captures the committed summary failure metadata and
// owning transcript scope inside the failure transaction so post-commit
// webhook delivery never reloads a mutated or deleted row.
type SummaryFailureSnapshot struct {
	SummaryID    string
	TranscriptID string
	UserID       *string
	APIKeyID     *string
	Error        string
}

// FailedJobResult reports whether a durable failure transaction transitioned
// the resource row and carries the exact committed snapshot for post-commit
// notifications without re-querying the database.
type FailedJobResult struct {
	Changed        bool
	Audio          *models.AudioTranscription
	Transcript     *models.Transcript
	SummaryFailure *SummaryFailureSnapshot
}

// FailBackgroundJob changes both durable work and its visible resource in one
// transaction. This is also the catch-all for panics and early read failures.
func (db *DB) FailBackgroundJob(ctx context.Context, jobID, workerID, message string) error {
	_, err := db.FailBackgroundJobWithResult(ctx, jobID, workerID, message)
	return err
}

// FailBackgroundJobWithResult reports a committed resource transition. Only
// that caller can emit the failure webhook, including on the last retry.
func (db *DB) FailBackgroundJobWithResult(ctx context.Context, jobID, workerID, message string) (bool, error) {
	result, err := db.failBackgroundJob(ctx, JobLease{JobID: jobID, Owner: workerID}, message, true)
	return result.Changed, err
}

// FailBackgroundJobWithLease authenticates the per-claim lease token and
// rejects any worker that lost ownership, including when the job already
// failed under another control path or was superseded by a replacement.
func (db *DB) FailBackgroundJobWithLease(ctx context.Context, lease JobLease, message string) (bool, error) {
	result, err := db.failBackgroundJob(ctx, lease, message, false)
	return result.Changed, err
}

// FailBackgroundJobWithLeaseSnapshot atomically fails the leased job and its
// resource row and returns the committed snapshot for post-commit failure
// notifications. It never returns a snapshot if the lease was lost, no
// resource transitioned, or the transaction rolled back.
func (db *DB) FailBackgroundJobWithLeaseSnapshot(ctx context.Context, lease JobLease, message string) (FailedJobResult, error) {
	return db.failBackgroundJob(ctx, lease, message, false)
}

func (db *DB) failBackgroundJob(ctx context.Context, lease JobLease, message string, allowAlreadyFailed bool) (FailedJobResult, error) {
	if lease.JobID == "" || lease.Owner == "" {
		return FailedJobResult{}, ErrJobLeaseLost
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return FailedJobResult{}, err
	}
	defer tx.Rollback()
	var job models.BackgroundJob
	// Keep the running claim intact while the resource or account may be
	// locked. Closing it last rechecks expiry after all blocking writes.
	err = tx.GetContext(ctx, &job, `SELECT `+backgroundJobColumns+` FROM background_jobs
		WHERE id=$1 AND status='running' AND locked_by=$2
		  AND ($3::text = '' OR lease_token = NULLIF($3::text, '')::uuid)`+activeJobClaim+`
		FOR UPDATE`, lease.JobID, lease.Owner, lease.Token)
	if errors.Is(err, sql.ErrNoRows) {
		if allowAlreadyFailed {
			var status string
			if e := tx.GetContext(ctx, &status, `SELECT status FROM background_jobs WHERE id=$1`, lease.JobID); e == nil && status == "failed" {
				return FailedJobResult{}, nil
			}
		}
		return FailedJobResult{}, ErrJobLeaseLost
	}
	if err != nil {
		return FailedJobResult{}, err
	}
	if job.LeaseToken == nil {
		return FailedJobResult{}, ErrJobLeaseLost
	}
	lease.Token = *job.LeaseToken
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_lease_token', $1, true)`, lease.Token); err != nil {
		return FailedJobResult{}, err
	}
	if err := releaseSummarySlot(ctx, tx, job); err != nil {
		return FailedJobResult{}, err
	}
	result, err := failJobResource(ctx, tx, job.JobType, job.ResourceID, message)
	if err != nil {
		return FailedJobResult{}, failureWriteError(err)
	}
	if err := closeFailedClaim(ctx, tx, lease, message); err != nil {
		return FailedJobResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return FailedJobResult{}, err
	}
	return result, nil
}

// Fencing triggers also check the database clock after a row-lock wait.
func failureWriteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "40001" && pgErr.ConstraintName == "processing_lease_fence" {
		return fmt.Errorf("%w: %w", ErrJobLeaseLost, err)
	}
	return err
}

func closeFailedClaim(ctx context.Context, tx *sqlx.Tx, lease JobLease, message string) error {
	result, err := tx.ExecContext(ctx, `
		UPDATE background_jobs SET status='failed', completed_at=NOW(), locked_by=NULL,
			locked_at=NULL, lease_expires_at=NULL, lease_token=NULL, last_error=$3
		WHERE id=$1 AND status='running' AND locked_by=$2
		  AND lease_token=$4::uuid`+activeJobClaim, lease.JobID, lease.Owner, message, lease.Token)
	if err != nil {
		return failureWriteError(err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrJobLeaseLost
	}
	return nil
}

// RequeueBackgroundJob releases a retryable job while preserving its attempt
// count. Only the worker that owns the current lease may reschedule it.
func (db *DB) RequeueBackgroundJob(
	ctx context.Context,
	jobID, workerID, message string,
	delay time.Duration,
	resetAttempts bool,
) error {
	return db.RequeueBackgroundJobWithLease(ctx, JobLease{JobID: jobID, Owner: workerID}, message, delay, resetAttempts)
}

func (db *DB) RequeueBackgroundJobWithLease(
	ctx context.Context,
	lease JobLease,
	message string,
	delay time.Duration,
	resetAttempts bool,
) error {
	if lease.JobID == "" || lease.Owner == "" {
		return ErrJobLeaseLost
	}
	if delay < 0 {
		delay = 0
	}
	result, err := db.ExecContext(ctx, `
			UPDATE background_jobs
			SET status = 'queued',
				run_at = NOW() + ($3 * INTERVAL '1 millisecond'),
				attempts = CASE WHEN $5 THEN 0 ELSE attempts END,
				locked_by = NULL,
				locked_at = NULL,
				lease_expires_at = NULL,
				lease_token = NULL,
				completed_at = NULL,
				last_error = $4
			WHERE id = $1 AND status = 'running' AND locked_by = $2 AND ($6::text = '' OR lease_token = NULLIF($6::text, '')::uuid)`+activeJobClaim,
		lease.JobID, lease.Owner, delay.Milliseconds(), message, resetAttempts, lease.Token)
	if err != nil {
		return fmt.Errorf("requeue background job: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("inspect background job retry: %w", err)
	}
	if rows == 0 {
		return ErrJobLeaseLost
	}
	return nil
}

func (db *DB) CountQueuedBackgroundJobs(ctx context.Context) (int, error) {
	var count int
	if err := db.GetContext(ctx, &count, `
		SELECT COUNT(*)
		FROM background_jobs
		WHERE status = 'queued'
		   OR (status = 'running' AND lease_expires_at < NOW())`,
	); err != nil {
		return 0, fmt.Errorf("count queued background jobs: %w", err)
	}
	return count, nil
}

func failJobResource(ctx context.Context, tx *sqlx.Tx, kind, id, message string) (FailedJobResult, error) {
	var query string
	switch kind {
	case "admin_backfill":
		query = `UPDATE backfill_runs SET dispatch_status='failed' WHERE id=$1 AND $2::text IS NOT NULL`
	case "audio_waveform":
		query = `UPDATE audio_transcriptions SET waveform_status='failed', waveform=NULL WHERE id=$1 AND $2::text IS NOT NULL`
	case "audio_transcription":
		stage := "failed"
		if message == InvalidAudioSourcePublicMessage {
			stage = "invalid_source"
		}
		var at models.AudioTranscription
		err := tx.GetContext(ctx, &at, `
			UPDATE audio_transcriptions
			SET status='failed', processing_stage=$3, processing_progress=100,
				`+settleFormattingAfterFailedAttempt+`,
				error_message=CASE
					WHEN btrim(transcript_text, E' \t\n\r') <> '' AND $3 <> 'invalid_source' AND POSITION('earlier transcript' IN LOWER($2)) = 0
						THEN TRIM($2) || ' Your earlier transcript was kept.'
					ELSE $2
				END
			WHERE id=$1 AND status IN ('pending','processing')
			RETURNING `+audioTranscriptionSelectColumns, id, message, stage)
		if errors.Is(err, sql.ErrNoRows) {
			return FailedJobResult{}, nil
		}
		if err != nil {
			return FailedJobResult{}, err
		}
		return FailedJobResult{Changed: true, Audio: &at}, nil
	case "transcript_extraction":
		var t models.Transcript
		err := tx.GetContext(ctx, &t, `
			UPDATE transcripts
			SET status='failed', error_message=$2
			WHERE id=$1 AND status IN ('pending','processing')
			RETURNING *`, id, message)
		if errors.Is(err, sql.ErrNoRows) {
			return FailedJobResult{}, nil
		}
		if err != nil {
			return FailedJobResult{}, err
		}
		return FailedJobResult{Changed: true, Transcript: &t}, nil
	case "summary_generation":
		var transcriptID string
		err := tx.GetContext(ctx, &transcriptID, `
			UPDATE summaries
			SET status='failed', error_message=$2
			WHERE id=$1 AND status IN ('pending','processing')
			RETURNING transcript_id`, id, message)
		if errors.Is(err, sql.ErrNoRows) {
			return FailedJobResult{}, nil
		}
		if err != nil {
			return FailedJobResult{}, err
		}
		var scope struct {
			UserID   *string `db:"user_id"`
			APIKeyID *string `db:"api_key_id"`
		}
		err = tx.GetContext(ctx, &scope, `SELECT user_id, api_key_id FROM transcripts WHERE id=$1`, transcriptID)
		if errors.Is(err, sql.ErrNoRows) {
			return FailedJobResult{Changed: true}, nil
		}
		if err != nil {
			return FailedJobResult{}, err
		}
		return FailedJobResult{
			Changed: true,
			SummaryFailure: &SummaryFailureSnapshot{
				SummaryID:    id,
				TranscriptID: transcriptID,
				UserID:       scope.UserID,
				APIKeyID:     scope.APIKeyID,
				Error:        message,
			},
		}, nil
	case "audio_summary":
		query = `UPDATE audio_transcriptions SET summary_status='failed', summary_error_message=$2 WHERE id=$1 AND summary_status IN ('pending','processing')`
	case "audio_transcript_formatting":
		query = `UPDATE audio_transcriptions SET formatting_status=CASE WHEN formatted_transcript_text <> '' THEN 'completed' ELSE 'failed' END, formatting_error_message=$2 WHERE id=$1 AND formatting_status IN ('pending','processing')`
	default:
		return FailedJobResult{}, nil
	}
	result, err := tx.ExecContext(ctx, query, id, message)
	if err != nil {
		return FailedJobResult{}, err
	}
	n, err := result.RowsAffected()
	return FailedJobResult{Changed: n > 0}, err
}
