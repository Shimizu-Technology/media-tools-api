package database

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

func cleanupLeaseFixture(t *testing.T, db *DB, query, id string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := db.ExecContext(ctx, query, id); err != nil {
			t.Errorf("clean up lease fixture (%s): %v", query, err)
		}
	})
}

func TestAudioLeaseExpiryReclaimAndSamePoolFencing(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	id := insertTestAudio(t, db, "pending")
	var job models.BackgroundJob
	must(db.GetContext(ctx, &job, `
		UPDATE background_jobs
		SET status = 'running', attempts = 1, locked_by = 'pool-a/claim-1',
			locked_at = NOW(), lease_expires_at = NOW() + INTERVAL '1 minute'
		WHERE resource_id = $1 AND job_type = 'audio_transcription' AND status = 'queued'
		RETURNING `+backgroundJobColumns, id))
	if job.LeaseToken == nil || *job.LeaseToken == "" {
		t.Fatal("expected database-generated lease_token on initial claim")
	}
	lease1 := JobLease{JobID: job.ID, Owner: *job.LockedBy, Token: *job.LeaseToken}

	retryCount, started, err := db.StartAudioTranscription(ctx, lease1, id)
	must(err)
	if !started || retryCount != 1 {
		t.Fatalf("StartAudioTranscription = (%d, %t), want (1, true)", retryCount, started)
	}
	must(db.UpdateAudioProcessingWithLease(ctx, lease1, id, "transcoding", 30))
	must(db.SaveAudioPieceWithLease(ctx, lease1, id, 50, "chunk-hash-1", []byte(`{"text":"hello"}`)))

	// Expire lease 1 (simulating stall or shutdown release).
	must(db.ExpireBackgroundJobLeaseWithLease(ctx, lease1))

	// Expired lease 1 cannot extend, write progress, checkpoint, complete, fail, or requeue.
	if err := db.HeartbeatBackgroundJobWithLease(ctx, lease1, time.Minute); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("expired heartbeat err = %v, want ErrJobLeaseLost", err)
	}
	if err := db.UpdateAudioProcessingWithLease(ctx, lease1, id, "transcribing", 70); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("expired progress err = %v, want ErrJobLeaseLost", err)
	}
	if err := db.SaveAudioPieceWithLease(ctx, lease1, id, 50, "chunk-hash-2", []byte(`{"text":"stale"}`)); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("expired checkpoint err = %v, want ErrJobLeaseLost", err)
	}
	if err := db.RequeueBackgroundJobWithLease(ctx, lease1, "late retry", time.Second, false); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("expired requeue err = %v, want ErrJobLeaseLost", err)
	}
	if changed, err := db.FailBackgroundJobWithLease(ctx, lease1, "late failure"); !errors.Is(err, ErrJobLeaseLost) || changed {
		t.Fatalf("expired fail = (%t, %v), want (false, ErrJobLeaseLost)", changed, err)
	}
	if err := db.CompleteBackgroundJobWithLease(ctx, lease1); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("expired complete err = %v, want ErrJobLeaseLost", err)
	}

	// Same pool reclaims the expired job with a distinct claim owner and receives a new lease_token.
	var reclaimed models.BackgroundJob
	must(db.GetContext(ctx, &reclaimed, `
		UPDATE background_jobs
		SET status = 'running', attempts = attempts + 1, locked_by = 'pool-a/claim-2',
			locked_at = NOW(), lease_expires_at = clock_timestamp() + INTERVAL '1 minute',
			lease_token = gen_random_uuid()
		WHERE id = $1 AND status = 'running' AND lease_expires_at <= clock_timestamp()
		RETURNING `+backgroundJobColumns, job.ID))
	if reclaimed.LeaseToken == nil || *reclaimed.LeaseToken == "" || *reclaimed.LeaseToken == lease1.Token {
		t.Fatalf("reclaim did not issue a fresh lease_token: old=%q new=%v", lease1.Token, reclaimed.LeaseToken)
	}
	lease2 := JobLease{JobID: reclaimed.ID, Owner: *reclaimed.LockedBy, Token: *reclaimed.LeaseToken}

	// Even if a caller forged lease2's Owner but presented lease1's Token, it is rejected.
	forged := JobLease{JobID: reclaimed.ID, Owner: lease2.Owner, Token: lease1.Token}
	if err := db.UpdateAudioProcessingWithLease(ctx, forged, id, "stitching", 95); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("mismatched token progress err = %v, want ErrJobLeaseLost", err)
	}

	// Stale lease 1 cannot publish while lease 2 owns the job.
	startMS, endMS := int64(0), int64(1000)
	staleAudio := &models.AudioTranscription{
		ID: id, Duration: 1.0, Language: "en", TranscriptText: "stale result",
		WordCount: 2, Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
		OmittedRanges: json.RawMessage(`[]`), FormattingStatus: "none",
	}
	if updated, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, lease1, staleAudio, []models.MediaSegment{
		{StartMS: &startMS, EndMS: &endMS, Text: "stale result"},
	}); !errors.Is(err, ErrJobLeaseLost) || updated {
		t.Fatalf("stale publish = (%t, %v), want (false, ErrJobLeaseLost)", updated, err)
	}

	// Active lease 2 publishes atomically and closes the background job in the same transaction.
	freshAudio := &models.AudioTranscription{
		ID: id, Duration: 2.0, Language: "en", TranscriptText: "current verified result",
		WordCount: 3, Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
		OmittedRanges: json.RawMessage(`[]`), FormattingStatus: "none",
	}
	updated, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, lease2, freshAudio, []models.MediaSegment{
		{StartMS: &startMS, EndMS: &endMS, Text: "current verified result"},
	})
	must(err)
	if !updated {
		t.Fatal("expected active lease 2 completion to commit")
	}

	// Verify job closed, revision incremented, and checkpoints cleared.
	var jobStatus string
	var token sqlNullString
	must(db.QueryRowContext(ctx, `SELECT status, lease_token::text FROM background_jobs WHERE id = $1`, job.ID).Scan(&jobStatus, &token))
	if jobStatus != "completed" || token.Valid {
		t.Fatalf("post-commit job = (status=%q, token=%v), want (completed, NULL)", jobStatus, token)
	}
	var rev int64
	var savedText string
	must(db.QueryRowContext(ctx, `SELECT source_revision, transcript_text FROM audio_transcriptions WHERE id = $1`, id).Scan(&rev, &savedText))
	if rev != 1 || savedText != "current verified result" {
		t.Fatalf("post-commit audio = (rev=%d, text=%q), want (1, current verified result)", rev, savedText)
	}
	var checkpoints int
	must(db.GetContext(ctx, &checkpoints, `SELECT COUNT(*) FROM audio_chunk_checkpoints WHERE audio_id = $1`, id))
	if checkpoints != 0 {
		t.Fatalf("checkpoints remaining = %d, want 0", checkpoints)
	}

	// Late failure or completion from lease 1 after lease 2 committed is still rejected.
	if changed, err := db.FailBackgroundJobWithLease(ctx, lease1, "very late failure"); !errors.Is(err, ErrJobLeaseLost) || changed {
		t.Fatalf("late fail after commit = (%t, %v), want (false, ErrJobLeaseLost)", changed, err)
	}
}

type sqlNullString struct {
	String string
	Valid  bool
}

func (n *sqlNullString) Scan(value any) error {
	if value == nil {
		n.String, n.Valid = "", false
		return nil
	}
	switch v := value.(type) {
	case string:
		n.String, n.Valid = v, true
	case []byte:
		n.String, n.Valid = string(v), true
	}
	return nil
}

// Use the same transaction-local control as the expired-job sweep to
// reschedule unrelated test fixtures. Production heartbeats cannot revive an
// expired claim by changing its run time along with the expiry.
func deferOtherFixtureJobs(t *testing.T, db *DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var baseline []models.BackgroundJob
	if err := db.SelectContext(ctx, &baseline, `SELECT `+backgroundJobColumns+` FROM background_jobs WHERE status IN ('queued','running')`); err != nil {
		t.Fatal(err)
	}
	reschedule := func(ctx context.Context, restore bool) error {
		tx, err := db.BeginTxx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_control','expire_exhausted',true)`); err != nil {
			return err
		}
		for _, job := range baseline {
			runAt, expires := job.RunAt, job.LeaseExpiresAt
			if !restore {
				runAt = time.Now().Add(24 * time.Hour)
				expires = &runAt
			}
			if _, err := tx.ExecContext(ctx, `UPDATE background_jobs SET run_at=$2,lease_expires_at=$3 WHERE id=$1`, job.ID, runAt, expires); err != nil {
				return err
			}
		}
		return tx.Commit()
	}
	if err := reschedule(ctx, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := reschedule(cleanup, true); err != nil {
			t.Error(err)
		}
	})
}

func TestLegacyUnguardedSQLRejectedDuringMixedDeployment(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	owner := createPasswordTestUser(t, db)
	id := insertTestAudio(t, db, "pending")
	_, err := db.ExecContext(ctx, "UPDATE audio_transcriptions SET user_id=$2 WHERE id=$1", id, owner)
	must(err)
	// Simulate an older worker claiming the job, stalling until expiry, and a
	// newer fenced worker reclaiming it.
	var job models.BackgroundJob
	must(db.GetContext(ctx, &job, `
		UPDATE background_jobs
		SET status = 'running', attempts = 1, locked_by = 'legacy-worker-v1',
			locked_at = NOW() - INTERVAL '10 minutes',
			lease_expires_at = NOW() - INTERVAL '1 minute'
		WHERE resource_id = $1 AND job_type = 'audio_transcription' AND status = 'queued'
		RETURNING `+backgroundJobColumns, id))

	// Legacy worker trying to heartbeat its own expired lease via unguarded SQL is rejected.
	if _, err := db.ExecContext(ctx, `
		UPDATE background_jobs
		SET lease_expires_at = NOW() + INTERVAL '5 minutes', run_at = NOW() + INTERVAL '1 minute'
		WHERE id = $1 AND status = 'running' AND locked_by = 'legacy-worker-v1'`, job.ID); err == nil {
		t.Fatal("expected DB trigger to reject legacy heartbeat on expired lease")
	}

	// New fenced worker reclaims the expired job.
	var fenced models.BackgroundJob
	must(db.GetContext(ctx, &fenced, `
		UPDATE background_jobs
		SET status = 'running', attempts = attempts + 1, locked_by = 'fenced-worker-v2/claim-1',
			locked_at = NOW(), lease_expires_at = clock_timestamp() + INTERVAL '5 minutes',
			lease_token = gen_random_uuid()
		WHERE id = $1 AND status = 'running' AND lease_expires_at <= clock_timestamp()
		RETURNING `+backgroundJobColumns, job.ID))
	fencedLease := JobLease{JobID: fenced.ID, Owner: *fenced.LockedBy, Token: *fenced.LeaseToken}
	_, started, err := db.StartAudioTranscription(ctx, fencedLease, id)
	must(err)
	if !started {
		t.Fatal("fenced worker failed to start audio transcription")
	}

	// Include a retry with its attempts counter reset. The old attempt
	// must stay fenced even while no replacement is actively running.
	for _, state := range []string{"running", "requeued", "stopped then retried"} {
		if state == "requeued" {
			must(db.RequeueBackgroundJobWithLease(ctx, fencedLease, "", time.Minute, true))
		}
		wantStatus := "processing"
		if state == "stopped then retried" {
			_, err := db.CancelAudioTranscriptionForActor(ctx, id, &owner, nil, "Stopped")
			must(err)
			_, ok, err := db.PrepareAudioRetranscriptionForActor(ctx, &models.AudioTranscription{ID: id, Status: "pending", ProcessingStage: "queued"}, &owner, nil)
			must(err)
			if !ok {
				t.Fatal("replacement was not admitted")
			}
			var queued int
			must(db.GetContext(ctx, &queued, "SELECT count(*) FROM background_jobs WHERE resource_id=$1 AND job_type='audio_transcription' AND status='queued' AND started_at IS NULL", id))
			if queued != 1 {
				t.Fatalf("expected one new unclaimed retry, got %d", queued)
			}
			wantStatus = "pending"
		}
		t.Run(state, func(t *testing.T) {
			// Now simulate the resumed legacy worker executing every unguarded SQL path
			// from pre-061 binaries (no app.job_lease_token set). Every one must fail.
			if err := db.UpdateAudioProcessing(ctx, id, "transcribing", 70); err == nil {
				t.Error("expected DB fence to reject legacy unguarded UpdateAudioProcessing")
			}
			if _, err := db.IncrementAudioRetryCount(ctx, id); err == nil {
				t.Error("expected DB fence to reject legacy unguarded IncrementAudioRetryCount")
			}
			if _, err := db.ExecContext(ctx, `
		INSERT INTO audio_chunk_checkpoints (audio_id, content_hash, result)
		VALUES ($1, 'legacy-hash', '{"text":"stale"}'::jsonb)`, id); err == nil {
				t.Error("expected DB fence to reject legacy unguarded checkpoint insert")
			}
			if _, err := db.ExecContext(ctx, `
		INSERT INTO media_segments (item_type, item_id, ordinal, text)
		VALUES ('audio', $1, 0, 'stale segment')`, id); err == nil {
				t.Error("expected DB fence to reject legacy unguarded media_segments insert")
			}
			legacyAudio := &models.AudioTranscription{
				ID: id, Duration: 1.0, Language: "en", TranscriptText: "stale legacy transcript",
				WordCount: 3, Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
				OmittedRanges: json.RawMessage(`[]`), FormattingStatus: "pending",
			}
			if _, err := db.CompleteAudioTranscriptionWithSegments(ctx, legacyAudio, nil); err == nil {
				t.Error("expected DB fence to reject legacy unguarded CompleteAudioTranscriptionWithSegments")
			}

			// Verify no derivative formatting job was scheduled and status is still owned by fenced worker.
			var formattingJobs int
			must(db.GetContext(ctx, &formattingJobs, `
		SELECT COUNT(*) FROM background_jobs
		WHERE resource_id = $1 AND job_type = 'audio_transcript_formatting'`, id))
			if formattingJobs != 0 {
				t.Fatalf("legacy attempt scheduled %d formatting jobs, want 0", formattingJobs)
			}
			got, err := db.GetAudioTranscription(ctx, id)
			must(err)
			if got.Status != wantStatus || got.TranscriptText != "" {
				t.Fatalf("legacy attempt corrupted audio state: status=%q text=%q", got.Status, got.TranscriptText)
			}
		})
	}
}

func TestStopProcessingKeepsAudioAndPriorResultsAndFencesLateWork(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	var userID string
	must(db.QueryRowContext(ctx, `
		INSERT INTO users (email, password_hash)
		VALUES (gen_random_uuid()::text || '@fence.test', 'unused')
		RETURNING id`).Scan(&userID))
	cleanupLeaseFixture(t, db, `DELETE FROM users WHERE id = $1`, userID)

	id := insertTestAudio(t, db, "completed")
	must(execNoErr(db.ExecContext(ctx, `
		UPDATE audio_transcriptions
		SET user_id = $2, audio_s3_key = 'recordings/accepted-source.m4a',
			audio_s3_status = 'uploaded', transcript_text = 'Earlier usable transcript',
			word_count = 3, duration = 12.5, language = 'en',
			summary_text = 'Earlier usable summary', summary_status = 'completed'
		WHERE id = $1`, id, userID)))
	startMS, endMS := int64(0), int64(2000)
	must(db.EnsureLegacyMediaSegments(ctx, "audio", id, "Earlier usable transcript", []models.MediaSegment{
		{StartMS: &startMS, EndMS: &endMS, Text: "Earlier usable transcript"},
	}, nil))

	// Start an explicit retry.
	retryReq := &models.AudioTranscription{
		ID: id, Status: "pending", ProcessingStage: "queued", ProcessingProgress: 0,
	}
	_, prepared, err := db.PrepareAudioRetranscriptionForActor(ctx, retryReq, &userID, nil)
	must(err)
	if !prepared {
		t.Fatal("expected retry preparation to succeed")
	}
	var job1 models.BackgroundJob
	must(db.GetContext(ctx, &job1, `
		UPDATE background_jobs
		SET status = 'running', attempts = 1, locked_by = 'pool/attempt-1',
			locked_at = NOW(), lease_expires_at = clock_timestamp() + INTERVAL '5 minutes',
			lease_token = gen_random_uuid()
		WHERE resource_id = $1 AND job_type = 'audio_transcription' AND status = 'queued'
		RETURNING `+backgroundJobColumns, id))
	lease1 := JobLease{JobID: job1.ID, Owner: *job1.LockedBy, Token: *job1.LeaseToken}
	_, started, err := db.StartAudioTranscription(ctx, lease1, id)
	must(err)
	if !started {
		t.Fatal("expected attempt 1 to start")
	}

	// User clicks Stop processing.
	cancelled, err := db.CancelAudioTranscriptionForActor(ctx, id, &userID, nil, "Processing was stopped by the user.")
	must(err)
	if cancelled.Status != "failed" || cancelled.AudioS3Key != "recordings/accepted-source.m4a" ||
		cancelled.TranscriptText != "Earlier usable transcript" || cancelled.SummaryText != "Earlier usable summary" {
		t.Fatalf("stop processing did not preserve accepted audio and prior results: %+v", cancelled)
	}
	segs, err := db.ListMediaSegments(ctx, "audio", id)
	must(err)
	if len(segs) != 1 || segs[0].Text != "Earlier usable transcript" {
		t.Fatalf("stop processing did not preserve prior segments: %+v", segs)
	}

	// Background job 1 must be durably revoked.
	var j1Status string
	must(db.GetContext(ctx, &j1Status, `SELECT status FROM background_jobs WHERE id = $1`, job1.ID))
	if j1Status != "failed" {
		t.Fatalf("cancelled job status = %q, want failed", j1Status)
	}

	// Stopped worker 1 (both fenced and legacy unguarded SQL) cannot heartbeat, mutate, checkpoint, or publish.
	if err := db.HeartbeatBackgroundJobWithLease(ctx, lease1, time.Minute); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("cancelled heartbeat err = %v, want ErrJobLeaseLost", err)
	}
	if err := db.UpdateAudioProcessingWithLease(ctx, lease1, id, "transcribing", 80); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("cancelled progress err = %v, want ErrJobLeaseLost", err)
	}
	if err := db.UpdateAudioProcessing(ctx, id, "transcribing", 80); err == nil {
		t.Fatal("expected DB fence to reject legacy progress write after cancel")
	}
	if _, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET status='processing' WHERE id=$1`, id); err == nil {
		t.Fatal("expected DB fence to reject legacy failed->processing transition after cancel")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO audio_chunk_checkpoints(audio_id,content_hash,result) VALUES($1,'late','{}'::jsonb)`, id); err == nil {
		t.Fatal("expected DB fence to reject legacy checkpoint insert after cancel")
	}

	// User explicitly retries again -> fresh job J2 is created and claimed.
	_, prepared2, err := db.PrepareAudioRetranscriptionForActor(ctx, retryReq, &userID, nil)
	must(err)
	if !prepared2 {
		t.Fatal("expected second retry preparation after cancel to succeed")
	}
	var job2 models.BackgroundJob
	must(db.GetContext(ctx, &job2, `
		UPDATE background_jobs
		SET status = 'running', attempts = 1, locked_by = 'pool/attempt-2',
			locked_at = NOW(), lease_expires_at = clock_timestamp() + INTERVAL '5 minutes',
			lease_token = gen_random_uuid()
		WHERE resource_id = $1 AND job_type = 'audio_transcription' AND status = 'queued'
		RETURNING `+backgroundJobColumns, id))
	if job2.ID == job1.ID {
		t.Fatal("expected replacement retry to create a distinct background_jobs row")
	}

	// Failed attempt 1 arriving AFTER replacement job 2 started cannot fail or touch replacement.
	if changed, err := db.FailBackgroundJobWithLease(ctx, lease1, "late failure from stopped attempt 1"); !errors.Is(err, ErrJobLeaseLost) || changed {
		t.Fatalf("late failed job after replacement = (%t, %v), want (false, ErrJobLeaseLost)", changed, err)
	}
	var j2Status string
	must(db.GetContext(ctx, &j2Status, `SELECT status FROM background_jobs WHERE id = $1`, job2.ID))
	if j2Status != "running" {
		t.Fatalf("replacement job status = %q, want running", j2Status)
	}
}

func TestDeleteAudioWinsAgainstLateWork(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	var userID string
	must(db.QueryRowContext(ctx, `
		INSERT INTO users (email, password_hash)
		VALUES (gen_random_uuid()::text || '@delete-fence.test', 'unused')
		RETURNING id`).Scan(&userID))
	cleanupLeaseFixture(t, db, `DELETE FROM users WHERE id = $1`, userID)

	id := insertTestAudio(t, db, "pending")
	must(execNoErr(db.ExecContext(ctx, `UPDATE audio_transcriptions SET user_id = $2 WHERE id = $1`, id, userID)))

	var job models.BackgroundJob
	must(db.GetContext(ctx, &job, `
		UPDATE background_jobs
		SET status = 'running', attempts = 1, locked_by = 'pool/delete-race',
			locked_at = NOW(), lease_expires_at = clock_timestamp() + INTERVAL '5 minutes',
			lease_token = gen_random_uuid()
		WHERE resource_id = $1 AND job_type = 'audio_transcription' AND status = 'queued'
		RETURNING `+backgroundJobColumns, id))
	lease := JobLease{JobID: job.ID, Owner: *job.LockedBy, Token: *job.LeaseToken}

	// Delete wins atomically.
	must(db.DeleteAudioTranscriptionForActor(ctx, id, &userID, nil))

	var jobStatus string
	must(db.GetContext(ctx, &jobStatus, `SELECT status FROM background_jobs WHERE id = $1`, job.ID))
	if jobStatus != "failed" {
		t.Fatalf("job status after delete = %q, want failed", jobStatus)
	}
	if err := db.HeartbeatBackgroundJobWithLease(ctx, lease, time.Minute); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("heartbeat after delete err = %v, want ErrJobLeaseLost", err)
	}
	lateAudio := &models.AudioTranscription{
		ID: id, Duration: 1.0, Language: "en", TranscriptText: "late after delete",
		WordCount: 3, Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
		OmittedRanges: json.RawMessage(`[]`), FormattingStatus: "pending",
	}
	if updated, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, lease, lateAudio, nil); !errors.Is(err, ErrJobLeaseLost) || updated {
		t.Fatalf("publish after delete = (%t, %v), want (false, ErrJobLeaseLost)", updated, err)
	}
	if changed, err := db.FailBackgroundJobWithLease(ctx, lease, "late failure after delete"); !errors.Is(err, ErrJobLeaseLost) || changed {
		t.Fatalf("fail after delete = (%t, %v), want (false, ErrJobLeaseLost)", changed, err)
	}
}

func TestMigration061RollbackAndReapply(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()

	downSQL, err := os.ReadFile(filepath.Join("..", "..", "migrations", "061_fence_processing_attempts.down.sql"))
	if err != nil {
		t.Fatalf("read 061 down migration: %v", err)
	}
	upSQL, err := os.ReadFile(filepath.Join("..", "..", "migrations", "061_fence_processing_attempts.up.sql"))
	if err != nil {
		t.Fatalf("read 061 up migration: %v", err)
	}

	// Ensure up migration is always re-applied even if an assertion fails.
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), string(upSQL)); err != nil {
			t.Errorf("re-apply 061 up migration: %v", err)
		}
	})

	if _, err := db.ExecContext(ctx, string(downSQL)); err != nil {
		t.Fatalf("apply 061 down migration: %v", err)
	}
	var hasLeaseToken bool
	if err := db.GetContext(ctx, &hasLeaseToken, `
		SELECT EXISTS(
			SELECT 1 FROM information_schema.columns
			WHERE table_name = 'background_jobs' AND column_name = 'lease_token'
		)`); err != nil {
		t.Fatalf("inspect lease_token after down migration: %v", err)
	}
	if hasLeaseToken {
		t.Fatal("lease_token column still exists after 061 down migration")
	}

	if _, err := db.ExecContext(ctx, string(upSQL)); err != nil {
		t.Fatalf("re-apply 061 up migration: %v", err)
	}
	if err := db.GetContext(ctx, &hasLeaseToken, `
		SELECT EXISTS(
			SELECT 1 FROM information_schema.columns
			WHERE table_name = 'background_jobs' AND column_name = 'lease_token'
		)`); err != nil {
		t.Fatalf("inspect lease_token after re-apply: %v", err)
	}
	if !hasLeaseToken {
		t.Fatal("lease_token column missing after 061 up migration re-apply")
	}
}

func execNoErr(_ any, err error) error { return err }

// Ensure uuid import is exercised in this file if needed for future fixtures.
var _ = uuid.Nil

// PostgreSQL does not refresh a statement's snapshot after it waits for a lock.
// Hold a publishing transaction open until the deleting connection is waiting,
// then commit a derivative that was invisible when Delete began.
func TestDeleteWaitsForConcurrentAudioPublication(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	id := insertTestAudio(t, db, "pending")
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var pid int
	if err := tx.GetContext(ctx, &pid, "SELECT pg_backend_pid()"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE background_jobs SET status='completed' WHERE resource_id=$1 AND job_type='audio_transcription'", id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "UPDATE audio_transcriptions SET status='completed' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO background_jobs(job_type,resource_id) VALUES('audio_waveform',$1)", id); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- db.DeleteAudioTranscription(ctx, id) }()
	for {
		var blocked bool
		if err := db.GetContext(ctx, &blocked, "SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND $1::integer=ANY(pg_blocking_pids(pid)))", pid); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("delete returned before publisher: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.GetContext(ctx, &count, "SELECT count(*) FROM background_jobs WHERE resource_id=$1 AND status IN ('queued','running')", id); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("%d active derivatives survived delete", count)
	}
}

// pieceFixture gives a running job a lease of two seconds, and saves for it.
func pieceFixture(t *testing.T, db *DB) (lease JobLease, id string, save func(key string, progress int) error) {
	t.Helper()
	ctx := t.Context()
	id = uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO audio_transcriptions(id,filename,original_name,status) VALUES($1,'s.mp3','s.mp3','pending')`, id); err != nil {
		t.Fatal(err)
	}
	cleanupLeaseFixture(t, db, `DELETE FROM audio_transcriptions WHERE id = $1`, id)
	cleanupLeaseFixture(t, db, `DELETE FROM background_jobs WHERE resource_id = $1`, id)
	lease.Owner = "worker/a"
	if err := db.QueryRowContext(ctx, `
		UPDATE background_jobs SET status='running', attempts=1, locked_by=$2, lease_expires_at=clock_timestamp()+INTERVAL '2 seconds'
		WHERE resource_id=$1 RETURNING id, lease_token`, id, lease.Owner).Scan(&lease.JobID, &lease.Token); err != nil {
		t.Fatal(err)
	}
	save = func(key string, progress int) error {
		return db.SaveAudioPieceWithLease(ctx, lease, id, progress, key, []byte(`{}`))
	}
	if err := save("in time", 50); err != nil {
		t.Fatal(err)
	}
	return lease, id, save
}

func checkPieces(t *testing.T, db *DB, id string, wantSaved, wantProgress int) {
	t.Helper()
	var saved, progress int
	if err := db.QueryRowContext(t.Context(), `
		SELECT (SELECT count(*) FROM audio_chunk_checkpoints WHERE audio_id=$1), processing_progress
		FROM audio_transcriptions WHERE id=$1`, id).Scan(&saved, &progress); err != nil {
		t.Fatal(err)
	}
	if saved != wantSaved || progress != wantProgress {
		t.Fatalf("saved=%d progress=%d, want %d and %d", saved, progress, wantSaved, wantProgress)
	}
}

// A save that waits for the job lock can outlive its lease without anyone else
// touching the row. It must see that, and write neither result nor progress,
// also when it had nothing new to write.
func TestSaveAudioPieceRejectsALeaseThatExpiredWhileItWaited(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	lease, id, save := pieceFixture(t, db)
	tx, err := db.BeginTxx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT 1 FROM background_jobs WHERE id=$1 FOR UPDATE`, lease.JobID); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 3)
	go func() { results <- save("too late", 60) }()
	go func() { results <- save("", 60) }()
	go func() { results <- save("", 49) }()
	if _, err := tx.Exec(`SELECT pg_sleep(2.2)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := <-results; !errors.Is(err, ErrJobLeaseLost) {
			t.Errorf("late save = %v, want ErrJobLeaseLost", err)
		}
	}
	checkPieces(t, db, id, 1, 50)
}

// A renewal that started in time can commit after the old deadline. A save that
// arrives in between still owns the job, and has to wait for the renewal.
func TestSaveAudioPieceWaitsForALeaseRenewal(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	lease, id, save := pieceFixture(t, db)
	tx, err := db.BeginTxx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE background_jobs SET lease_expires_at=clock_timestamp()+INTERVAL '1 minute' WHERE id=$1`, lease.JobID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`SELECT pg_sleep(2.2)`); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- save("after the old deadline", 60) }()
	select {
	case err := <-result:
		t.Fatalf("save = %v before the renewal committed", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	checkPieces(t, db, id, 2, 60)
}

// Someone can change the item, for example its title, while a piece is saved.
// The paid result does not wait for that. Only the progress is skipped.
func TestSaveAudioPieceDoesNotWaitForTheItem(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	_, id, save := pieceFixture(t, db)
	tx, err := db.BeginTxx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE audio_transcriptions SET original_name='New title' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- save("during an edit", 60) }()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("the save waited for the edit")
	}
	checkPieces(t, db, id, 2, 50)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := save("", 70); err != nil {
		t.Fatal(err)
	}
	checkPieces(t, db, id, 2, 70)
}
