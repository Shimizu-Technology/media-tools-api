package database

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

func TestPrepareLocalAudioRetranscriptionForActorPostgres(t *testing.T) {
	forEachPostgresProtocol(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		tmpRoot := t.TempDir()
		t.Setenv("TMPDIR", tmpRoot)

		ownerID := uuid.NewString()
		otherID := uuid.NewString()
		for _, u := range []string{ownerID, otherID} {
			if _, err := db.ExecContext(ctx, `INSERT INTO users(id, email, password_hash) VALUES($1, $2, 'unused')`, u, u+"@example.invalid"); err != nil {
				t.Fatal(err)
			}
			cleanupLeaseFixture(t, db, `DELETE FROM users WHERE id = $1`, u)
		}

		// 1. Upload -> Stop -> wrong actor rejected -> owner explicit retry queues durable temp_file_path -> Delete cleans up.
		storedFilename := uuid.NewString() + ".wav"
		tempPath := filepath.Join(os.TempDir(), storedFilename)
		if err := os.WriteFile(tempPath, []byte("synthetic local audio"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(tempPath) })

		at := &models.AudioTranscription{
			Filename:      storedFilename,
			OriginalName:  "Local Retry Memo.wav",
			Status:        "pending",
			AudioS3Status: "not_configured",
			ContentType:   models.ContentGeneral,
			UserID:        &ownerID,
		}
		if err := db.CreateAudioTranscriptionWithJob(ctx, at, tempPath); err != nil {
			t.Fatalf("CreateAudioTranscriptionWithJob: %v", err)
		}
		cleanupLeaseFixture(t, db, `DELETE FROM background_jobs WHERE resource_id = $1`, at.ID)
		cleanupLeaseFixture(t, db, `DELETE FROM audio_transcriptions WHERE id = $1`, at.ID)

		if _, err := db.CancelAudioTranscriptionForActor(ctx, at.ID, &ownerID, nil, "Processing was stopped by the user."); err != nil {
			t.Fatalf("CancelAudioTranscriptionForActor: %v", err)
		}

		retryReq := &models.AudioTranscription{
			ID:                 at.ID,
			Status:             "pending",
			ProcessingStage:    "queued",
			ProcessingProgress: 0,
		}

		// Wrong actor must not prepare a retry or create any job.
		if _, prepared, err := db.PrepareLocalAudioRetranscriptionForActor(ctx, retryReq, &otherID, nil); err != nil || prepared {
			t.Fatalf("wrong actor retry = (%v, %v), want (false, nil)", prepared, err)
		}
		var activeJobs int
		if err := db.GetContext(ctx, &activeJobs, `
			SELECT COUNT(*) FROM background_jobs
			WHERE resource_id = $1::uuid AND status IN ('queued', 'running')`, at.ID); err != nil {
			t.Fatal(err)
		}
		if activeJobs != 0 {
			t.Fatalf("wrong actor created %d active jobs", activeJobs)
		}

		// Same owner succeeds and queues a durable job carrying the verified temp_file_path.
		prev, prepared, err := db.PrepareLocalAudioRetranscriptionForActor(ctx, retryReq, &ownerID, nil)
		if err != nil || !prepared || prev == nil {
			t.Fatalf("owner local retry = (%v, %v, %v), want (prev, true, nil)", prev, prepared, err)
		}

		var queuedPayload struct {
			AudioID      string `db:"audio_id"`
			TempFilePath string `db:"temp_file_path"`
			AudioS3Key   string `db:"audio_s3_key"`
			OriginalName string `db:"original_name"`
		}
		if err := db.GetContext(ctx, &queuedPayload, `
			SELECT COALESCE(payload->>'audio_id', '') AS audio_id,
			       COALESCE(payload->>'temp_file_path', '') AS temp_file_path,
			       COALESCE(payload->>'audio_s3_key', '') AS audio_s3_key,
			       COALESCE(payload->>'original_name', '') AS original_name
			FROM background_jobs
			WHERE job_type = 'audio_transcription'
			  AND resource_id = $1::uuid
			  AND status = 'queued'`, at.ID); err != nil {
			t.Fatalf("load queued local retry job: %v", err)
		}
		if queuedPayload.AudioID != at.ID || queuedPayload.TempFilePath != tempPath || queuedPayload.AudioS3Key != "" || queuedPayload.OriginalName != at.OriginalName {
			t.Fatalf("unexpected queued retry payload: %+v", queuedPayload)
		}

		// Delete overrides queued local retry and removes the trusted file.
		if err := db.DeleteAudioTranscriptionForActor(ctx, at.ID, &ownerID, nil); err != nil {
			t.Fatalf("DeleteAudioTranscriptionForActor: %v", err)
		}
		if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
			t.Fatalf("expected temp file %s removed on delete, stat err = %v", tempPath, err)
		}
		if _, prepared, err := db.PrepareLocalAudioRetranscriptionForActor(ctx, retryReq, &ownerID, nil); err != nil || prepared {
			t.Fatalf("retry after delete = (%v, %v), want (false, nil)", prepared, err)
		}

		// 2. Missing local file fails with ErrLocalAudioSourceUnavailable and rolls back cleanly.
		missingFilename := uuid.NewString() + ".wav"
		missingPath := filepath.Join(os.TempDir(), missingFilename)
		if err := os.WriteFile(missingPath, []byte("will be removed"), 0o600); err != nil {
			t.Fatal(err)
		}
		missingAt := &models.AudioTranscription{
			Filename:      missingFilename,
			OriginalName:  "Missing Local.wav",
			Status:        "pending",
			AudioS3Status: "not_configured",
			ContentType:   models.ContentGeneral,
			UserID:        &ownerID,
		}
		if err := db.CreateAudioTranscriptionWithJob(ctx, missingAt, missingPath); err != nil {
			t.Fatal(err)
		}
		cleanupLeaseFixture(t, db, `DELETE FROM background_jobs WHERE resource_id = $1`, missingAt.ID)
		cleanupLeaseFixture(t, db, `DELETE FROM audio_transcriptions WHERE id = $1`, missingAt.ID)

		if _, err := db.CancelAudioTranscriptionForActor(ctx, missingAt.ID, &ownerID, nil, "Stopped"); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(missingPath); err != nil {
			t.Fatal(err)
		}

		_, prepared, err = db.PrepareLocalAudioRetranscriptionForActor(ctx, &models.AudioTranscription{
			ID:                 missingAt.ID,
			Status:             "pending",
			ProcessingStage:    "queued",
			ProcessingProgress: 0,
		}, &ownerID, nil)
		if !errors.Is(err, ErrLocalAudioSourceUnavailable) || prepared {
			t.Fatalf("missing source retry = (%v, %v), want (false, ErrLocalAudioSourceUnavailable)", prepared, err)
		}
		var missingStatus string
		if err := db.GetContext(ctx, &missingStatus, `SELECT status FROM audio_transcriptions WHERE id = $1::uuid`, missingAt.ID); err != nil {
			t.Fatal(err)
		}
		if missingStatus != "failed" {
			t.Fatalf("missing source mutated status to %q, want failed", missingStatus)
		}
		if err := db.GetContext(ctx, &activeJobs, `
			SELECT COUNT(*) FROM background_jobs
			WHERE resource_id = $1::uuid AND status IN ('queued', 'running')`, missingAt.ID); err != nil {
			t.Fatal(err)
		}
		if activeJobs != 0 {
			t.Fatalf("missing source left %d active jobs", activeJobs)
		}

		// 3. Symlink in TempDir is rejected and rolled back cleanly.
		outsideFile := filepath.Join(t.TempDir(), "secret.wav")
		if err := os.WriteFile(outsideFile, []byte("outside"), 0o600); err != nil {
			t.Fatal(err)
		}
		symlinkFilename := uuid.NewString() + ".wav"
		symlinkPath := filepath.Join(os.TempDir(), symlinkFilename)
		if err := os.Symlink(outsideFile, symlinkPath); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(symlinkPath) })

		symlinkAt := &models.AudioTranscription{
			Filename:      symlinkFilename,
			OriginalName:  "Symlink.wav",
			Status:        "pending",
			AudioS3Status: "not_configured",
			ContentType:   models.ContentGeneral,
			UserID:        &ownerID,
		}
		if err := db.CreateAudioTranscriptionWithJob(ctx, symlinkAt, symlinkPath); err != nil {
			t.Fatal(err)
		}
		cleanupLeaseFixture(t, db, `DELETE FROM background_jobs WHERE resource_id = $1`, symlinkAt.ID)
		cleanupLeaseFixture(t, db, `DELETE FROM audio_transcriptions WHERE id = $1`, symlinkAt.ID)

		if _, err := db.CancelAudioTranscriptionForActor(ctx, symlinkAt.ID, &ownerID, nil, "Stopped"); err != nil {
			t.Fatal(err)
		}
		_, prepared, err = db.PrepareLocalAudioRetranscriptionForActor(ctx, &models.AudioTranscription{
			ID:                 symlinkAt.ID,
			Status:             "pending",
			ProcessingStage:    "queued",
			ProcessingProgress: 0,
		}, &ownerID, nil)
		if !errors.Is(err, ErrLocalAudioSourceUnavailable) || prepared {
			t.Fatalf("symlink source retry = (%v, %v), want (false, ErrLocalAudioSourceUnavailable)", prepared, err)
		}

		// 4. Delete serialized against locked Retry sees and revokes any committed job.
		raceFilename := uuid.NewString() + ".wav"
		racePath := filepath.Join(os.TempDir(), raceFilename)
		if err := os.WriteFile(racePath, []byte("race audio"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(racePath) })

		raceAt := &models.AudioTranscription{
			Filename:      raceFilename,
			OriginalName:  "Race.wav",
			Status:        "pending",
			AudioS3Status: "not_configured",
			ContentType:   models.ContentGeneral,
			UserID:        &ownerID,
		}
		if err := db.CreateAudioTranscriptionWithJob(ctx, raceAt, racePath); err != nil {
			t.Fatal(err)
		}
		cleanupLeaseFixture(t, db, `DELETE FROM background_jobs WHERE resource_id = $1`, raceAt.ID)
		cleanupLeaseFixture(t, db, `DELETE FROM audio_transcriptions WHERE id = $1`, raceAt.ID)

		if _, err := db.CancelAudioTranscriptionForActor(ctx, raceAt.ID, &ownerID, nil, "Stopped"); err != nil {
			t.Fatal(err)
		}

		raceCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		lockTx, err := db.BeginTxx(raceCtx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer lockTx.Rollback()
		var pid int
		if err := lockTx.GetContext(raceCtx, &pid, `SELECT pg_backend_pid() FROM audio_transcriptions WHERE id = $1::uuid FOR UPDATE`, raceAt.ID); err != nil {
			t.Fatal(err)
		}
		retryDone := make(chan error, 1)
		go func() {
			_, _, err := db.PrepareLocalAudioRetranscriptionForActor(raceCtx, &models.AudioTranscription{
				ID:                 raceAt.ID,
				Status:             "pending",
				ProcessingStage:    "queued",
				ProcessingProgress: 0,
			}, &ownerID, nil)
			retryDone <- err
		}()
		waitForFixtureLock(t, raceCtx, db, pid, retryDone)
		if err := lockTx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := <-retryDone; err != nil {
			t.Fatalf("retry after lock release: %v", err)
		}
		if err := db.DeleteAudioTranscriptionForActor(raceCtx, raceAt.ID, &ownerID, nil); err != nil {
			t.Fatalf("delete after retry: %v", err)
		}
		if err := db.GetContext(raceCtx, &activeJobs, `
			SELECT COUNT(*) FROM background_jobs
			WHERE resource_id = $1::uuid AND status IN ('queued', 'running')`, raceAt.ID); err != nil {
			t.Fatal(err)
		}
		if activeJobs != 0 {
			t.Fatalf("%d active jobs survived Delete", activeJobs)
		}
		if _, err := os.Stat(racePath); !os.IsNotExist(err) {
			t.Fatalf("expected race temp file removed on Delete, stat err = %v", err)
		}
	})
}

func TestTerminalLocalAudioSourceCleanupSerializationPostgres(t *testing.T) {
	forEachPostgresProtocol(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		tmpRoot := t.TempDir()
		t.Setenv("TMPDIR", tmpRoot)
		t.Setenv("AUTOMATIC_AUDIO_ENRICHMENT_ENABLED", "false")

		ownerID := uuid.NewString()
		if _, err := db.ExecContext(ctx, `INSERT INTO users(id, email, password_hash) VALUES($1, $2, 'unused')`, ownerID, ownerID+"@example.invalid"); err != nil {
			t.Fatal(err)
		}
		cleanupLeaseFixture(t, db, `DELETE FROM users WHERE id = $1`, ownerID)

		createLocalAudio := func(t *testing.T, label, content string) (*models.AudioTranscription, string) {
			t.Helper()
			storedFilename := uuid.NewString() + ".wav"
			tempPath := filepath.Join(os.TempDir(), storedFilename)
			if err := os.WriteFile(tempPath, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(tempPath) })

			at := &models.AudioTranscription{
				Filename:      storedFilename,
				OriginalName:  label,
				Status:        "pending",
				AudioS3Status: "not_configured",
				ContentType:   models.ContentGeneral,
				UserID:        &ownerID,
			}
			if err := db.CreateAudioTranscriptionWithJob(ctx, at, tempPath); err != nil {
				t.Fatalf("CreateAudioTranscriptionWithJob(%s): %v", label, err)
			}
			cleanupLeaseFixture(t, db, `DELETE FROM background_jobs WHERE resource_id = $1`, at.ID)
			cleanupLeaseFixture(t, db, `DELETE FROM audio_transcriptions WHERE id = $1`, at.ID)
			return at, tempPath
		}

		claimQueuedJob := func(t *testing.T, audioID, owner string) (models.BackgroundJob, JobLease) {
			t.Helper()
			var job models.BackgroundJob
			if err := db.GetContext(ctx, &job, `
				UPDATE background_jobs
				SET status = 'running', attempts = attempts + 1, lease_token=gen_random_uuid(), locked_by = $2,
					locked_at = NOW(), lease_expires_at = NOW() + INTERVAL '1 minute'
				WHERE resource_id = $1::uuid AND job_type = 'audio_transcription' AND status = 'queued'
				RETURNING `+backgroundJobColumns, audioID, owner); err != nil {
				t.Fatalf("claim queued audio job %s: %v", audioID, err)
			}
			if job.LeaseToken == nil || *job.LeaseToken == "" {
				t.Fatalf("expected lease_token on claimed job %s", job.ID)
			}
			lease := JobLease{JobID: job.ID, Owner: *job.LockedBy, Token: *job.LeaseToken}
			if _, started, err := db.StartAudioTranscription(ctx, lease, audioID); err != nil || !started {
				t.Fatalf("StartAudioTranscription(%s) = (%t, %v), want (true, nil)", audioID, started, err)
			}
			return job, lease
		}

		commitTerminal := func(t *testing.T, lease JobLease, at *models.AudioTranscription, mode string) {
			t.Helper()
			switch mode {
			case "complete":
				completed := *at
				completed.Status = "completed"
				completed.ProcessingStage = "completed"
				completed.ProcessingProgress = 100
				completed.TranscriptText = "Synthetic transcript for " + at.OriginalName
				completed.Language = "en"
				completed.Duration = 12.5
				completed.WordCount = 5
				completed.OmittedRanges = []byte("[]")
				completed.FormattingStatus = "none"
				updated, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, lease, &completed, nil)
				if err != nil || !updated {
					t.Fatalf("CompleteAudioTranscriptionWithSegmentsWithLease = (%t, %v), want (true, nil)", updated, err)
				}
			case "fail_save":
				failed, err := db.FailAudioTranscriptionAfterProcessingErrorWithLease(ctx, lease, at.ID, "save failed")
				if err != nil || !failed {
					t.Fatalf("FailAudioTranscriptionAfterProcessingErrorWithLease = (%t, %v), want (true, nil)", failed, err)
				}
			case "fail_job", "invalid":
				message := "transcription failed"
				if mode == "invalid" {
					message = InvalidAudioSourcePublicMessage
				}
				changed, err := db.FailBackgroundJobWithLease(ctx, lease, message)
				if err != nil || !changed {
					t.Fatalf("FailBackgroundJobWithLease = (%t, %v), want (true, nil)", changed, err)
				}
			default:
				t.Fatalf("unknown terminal mode %q", mode)
			}
		}

		retryReqFor := func(audioID string) *models.AudioTranscription {
			return &models.AudioTranscription{
				ID:                 audioID,
				Status:             "pending",
				ProcessingStage:    "queued",
				ProcessingProgress: 0,
			}
		}

		t.Run("cancel_before_remove_preserves_input", func(t *testing.T) {
			at, path := createLocalAudio(t, "cancel.wav", "accepted")
			job, lease := claimQueuedJob(t, at.ID, "cancel-cleanup")
			commitTerminal(t, lease, at, "complete")
			cleanupCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			testHookBeforeTerminalLocalRemove = func(tx *sqlx.Tx, _, _ string) {
				cancel()
				// Cancellation must not asynchronously release the lock between
				// the final cancellation check and the filesystem operation.
				var held int
				if err := tx.GetContext(ctx, &held, "SELECT 1"); err != nil {
					t.Errorf("cleanup transaction already lost: %v", err)
				}
			}
			defer func() { testHookBeforeTerminalLocalRemove = nil }()
			if removed, err := db.CleanupTerminalLocalAudioSource(cleanupCtx, at.ID, job.ID); removed || !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled cleanup: removed=%t, err=%v", removed, err)
			}
			if _, err := os.Stat(path); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := db.PrepareLocalAudioRetranscriptionForActor(ctx, retryReqFor(at.ID), &ownerID, nil); !ok || err != nil {
				t.Fatalf("retry after cleanup cancellation: prepared=%t, err=%v", ok, err)
			}
		})

		// 1. Serialization A: Retry acquires the parent FOR UPDATE lock first while
		// former worker's Cleanup waits. Former worker must preserve accepted bytes,
		// including after a replacement reaches its own terminal state.
		for _, tc := range []struct {
			name            string
			firstMode       string
			replacementMode string
		}{
			{"complete_then_retry_completes", "complete", "complete"},
			{"fail_save_then_retry_fails_save", "fail_save", "fail_save"},
			{"fail_job_then_retry_fails_job", "fail_job", "fail_job"},
		} {
			t.Run("retry_wins_lock_"+tc.name, func(t *testing.T) {
				at, tempPath := createLocalAudio(t, tc.name+".wav", "accepted-"+tc.name)
				job1, lease1 := claimQueuedJob(t, at.ID, "worker-a-"+tc.name)
				commitTerminal(t, lease1, at, tc.firstMode)

				raceCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()

				retryPIDCh := make(chan int, 1)
				releaseRetry := make(chan struct{})
				testHookBeforeLocalRetryCommit = func(tx *sqlx.Tx, audioID string) {
					if audioID != at.ID {
						return
					}
					var pid int
					if err := tx.GetContext(raceCtx, &pid, `SELECT pg_backend_pid()`); err != nil {
						return
					}
					retryPIDCh <- pid
					select {
					case <-releaseRetry:
					case <-raceCtx.Done():
					}
				}
				t.Cleanup(func() { testHookBeforeLocalRetryCommit = nil })

				type retryResult struct {
					prepared bool
					err      error
				}
				retryResCh := make(chan retryResult, 1)
				go func() {
					_, prepared, err := db.PrepareLocalAudioRetranscriptionForActor(raceCtx, retryReqFor(at.ID), &ownerID, nil)
					retryResCh <- retryResult{prepared: prepared, err: err}
				}()

				var retryPID int
				select {
				case retryPID = <-retryPIDCh:
				case res := <-retryResCh:
					t.Fatalf("retry finished before reaching lock hook: prepared=%t err=%v", res.prepared, res.err)
				case <-raceCtx.Done():
					t.Fatal("timed out waiting for retry to hold parent lock")
				}

				type cleanupResult struct {
					removed bool
					err     error
				}
				cleanupResCh := make(chan cleanupResult, 1)
				cleanupDoneErr := make(chan error, 1)
				go func() {
					removed, err := db.CleanupTerminalLocalAudioSource(raceCtx, at.ID, job1.ID)
					cleanupResCh <- cleanupResult{removed: removed, err: err}
					cleanupDoneErr <- err
				}()

				waitForFixtureLock(t, raceCtx, db, retryPID, cleanupDoneErr)
				close(releaseRetry)

				retryRes := <-retryResCh
				if retryRes.err != nil || !retryRes.prepared {
					t.Fatalf("retry = (%t, %v), want (true, nil)", retryRes.prepared, retryRes.err)
				}
				cleanupRes := <-cleanupResCh
				if cleanupRes.err != nil || cleanupRes.removed {
					t.Fatalf("stale cleanup after retry = (%t, %v), want (false, nil)", cleanupRes.removed, cleanupRes.err)
				}

				// Accepted local bytes must survive for replacement attempt.
				gotBytes, err := os.ReadFile(tempPath)
				if err != nil || string(gotBytes) != "accepted-"+tc.name {
					t.Fatalf("accepted local bytes damaged after stale cleanup: (%q, %v)", string(gotBytes), err)
				}

				// Let the replacement finish before replaying the original cleanup.
				job2, lease2 := claimQueuedJob(t, at.ID, "worker-b-"+tc.name)
				if job2.ID == job1.ID {
					t.Fatalf("expected distinct replacement job ID, got %s", job2.ID)
				}
				commitTerminal(t, lease2, at, tc.replacementMode)

				// Late stale cleanup for job1 still refuses.
				if removed, err := db.CleanupTerminalLocalAudioSource(raceCtx, at.ID, job1.ID); err != nil || removed {
					t.Fatalf("late stale cleanup for job1 = (%t, %v), want (false, nil)", removed, err)
				}
				if _, err := os.Stat(tempPath); err != nil {
					t.Fatalf("expected local source to survive late job1 cleanup: %v", err)
				}

				// A failed save or provider call leaves the source usable for retry.
				if tc.replacementMode != "complete" {
					if removed, err := db.CleanupTerminalLocalAudioSource(raceCtx, at.ID, job2.ID); err != nil || removed {
						t.Fatalf("recoverable failure cleanup removed=%t err=%v", removed, err)
					}
					if _, prepared, err := db.PrepareLocalAudioRetranscriptionForActor(ctx, retryReqFor(at.ID), &ownerID, nil); err != nil || !prepared {
						t.Fatalf("retry after replacement failure prepared=%t err=%v", prepared, err)
					}
					return
				}
				if removed, err := db.CleanupTerminalLocalAudioSource(raceCtx, at.ID, job2.ID); err != nil || !removed {
					t.Fatalf("replacement job2 cleanup = (%t, %v), want (true, nil)", removed, err)
				}
				if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
					t.Fatalf("expected local source removed after replacement terminal cleanup, stat err = %v", err)
				}
			})
		}

		// 2. Serialization B: Cleanup acquires the parent FOR UPDATE lock first while
		// Retry waits. Cleanup removes the file before releasing the lock, so Retry
		// observes ErrLocalAudioSourceUnavailable and rolls back cleanly.
		for _, mode := range []string{"complete", "invalid"} {
			t.Run("cleanup_wins_lock_"+mode, func(t *testing.T) {
				at, tempPath := createLocalAudio(t, "cleanup-first-"+mode+".wav", "cleanup-first-"+mode)
				job1, lease1 := claimQueuedJob(t, at.ID, "worker-c-"+mode)
				commitTerminal(t, lease1, at, mode)

				raceCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()

				cleanupPIDCh := make(chan int, 1)
				releaseCleanup := make(chan struct{})
				testHookBeforeTerminalLocalRemove = func(tx *sqlx.Tx, audioID, jobID string) {
					if audioID != at.ID || jobID != job1.ID {
						return
					}
					var pid int
					if err := tx.GetContext(raceCtx, &pid, `SELECT pg_backend_pid()`); err != nil {
						return
					}
					cleanupPIDCh <- pid
					select {
					case <-releaseCleanup:
					case <-raceCtx.Done():
					}
				}
				t.Cleanup(func() { testHookBeforeTerminalLocalRemove = nil })

				type cleanupResult struct {
					removed bool
					err     error
				}
				cleanupResCh := make(chan cleanupResult, 1)
				go func() {
					removed, err := db.CleanupTerminalLocalAudioSource(raceCtx, at.ID, job1.ID)
					cleanupResCh <- cleanupResult{removed: removed, err: err}
				}()

				var cleanupPID int
				select {
				case cleanupPID = <-cleanupPIDCh:
				case res := <-cleanupResCh:
					t.Fatalf("cleanup finished before reaching lock hook: removed=%t err=%v", res.removed, res.err)
				case <-raceCtx.Done():
					t.Fatal("timed out waiting for cleanup to hold parent lock")
				}

				type retryResult struct {
					prepared bool
					err      error
				}
				retryResCh := make(chan retryResult, 1)
				retryDoneErr := make(chan error, 1)
				go func() {
					_, prepared, err := db.PrepareLocalAudioRetranscriptionForActor(raceCtx, retryReqFor(at.ID), &ownerID, nil)
					retryResCh <- retryResult{prepared: prepared, err: err}
					retryDoneErr <- err
				}()

				waitForFixtureLock(t, raceCtx, db, cleanupPID, retryDoneErr)
				close(releaseCleanup)

				cleanupRes := <-cleanupResCh
				if cleanupRes.err != nil || !cleanupRes.removed {
					t.Fatalf("cleanup = (%t, %v), want (true, nil)", cleanupRes.removed, cleanupRes.err)
				}
				retryRes := <-retryResCh
				if !errors.Is(retryRes.err, ErrLocalAudioSourceUnavailable) || retryRes.prepared {
					t.Fatalf("waiting retry after cleanup = (%t, %v), want (false, ErrLocalAudioSourceUnavailable)", retryRes.prepared, retryRes.err)
				}

				if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
					t.Fatalf("expected temp file removed by winning cleanup, stat err = %v", err)
				}
				var activeJobs int
				if err := db.GetContext(raceCtx, &activeJobs, `
					SELECT COUNT(*) FROM background_jobs
					WHERE resource_id = $1::uuid AND status IN ('queued', 'running')`, at.ID); err != nil {
					t.Fatal(err)
				}
				if activeJobs != 0 {
					t.Fatalf("rolled-back retry left %d active jobs", activeJobs)
				}
				wantStatus := "failed"
				if mode == "complete" {
					wantStatus = "completed"
				}
				var status string
				if err := db.GetContext(raceCtx, &status, `SELECT status FROM audio_transcriptions WHERE id = $1::uuid`, at.ID); err != nil {
					t.Fatal(err)
				}
				if status != wantStatus {
					t.Fatalf("audio status after rolled-back retry = %q, want %q", status, wantStatus)
				}
			})
		}

		// 3. Replacement admitted then Stopped before former worker runs Cleanup:
		// former worker must NOT delete the local bytes preserved by Stop.
		for _, firstMode := range []string{"complete", "fail_job"} {
			t.Run("replacement_stopped_preserves_source_"+firstMode, func(t *testing.T) {
				at, tempPath := createLocalAudio(t, "stop-preserve-"+firstMode+".wav", "preserved-after-stop")
				job1, lease1 := claimQueuedJob(t, at.ID, "worker-stop-1-"+firstMode)
				commitTerminal(t, lease1, at, firstMode)

				// Owner retries, admitting replacement job2.
				if _, prepared, err := db.PrepareLocalAudioRetranscriptionForActor(ctx, retryReqFor(at.ID), &ownerID, nil); err != nil || !prepared {
					t.Fatalf("retry after %s = (%t, %v), want (true, nil)", firstMode, prepared, err)
				}
				// Owner stops replacement job2; Stop must preserve the local source.
				if _, err := db.CancelAudioTranscriptionForActor(ctx, at.ID, &ownerID, nil, "Processing was stopped by the user."); err != nil {
					t.Fatalf("CancelAudioTranscriptionForActor: %v", err)
				}

				// Delayed former worker cleanup for job1 arrives after job2 was stopped.
				if removed, err := db.CleanupTerminalLocalAudioSource(ctx, at.ID, job1.ID); err != nil || removed {
					t.Fatalf("delayed job1 cleanup after stopped replacement = (%t, %v), want (false, nil)", removed, err)
				}
				gotBytes, err := os.ReadFile(tempPath)
				if err != nil || string(gotBytes) != "preserved-after-stop" {
					t.Fatalf("local bytes destroyed after stopped replacement: (%q, %v)", string(gotBytes), err)
				}

				// Owner can still explicitly retry again using the preserved bytes, and Delete removes them.
				if _, prepared, err := db.PrepareLocalAudioRetranscriptionForActor(ctx, retryReqFor(at.ID), &ownerID, nil); err != nil || !prepared {
					t.Fatalf("second retry after stop = (%t, %v), want (true, nil)", prepared, err)
				}
				if err := db.DeleteAudioTranscriptionForActor(ctx, at.ID, &ownerID, nil); err != nil {
					t.Fatalf("DeleteAudioTranscriptionForActor: %v", err)
				}
				if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
					t.Fatalf("expected Delete to remove preserved local file, stat err = %v", err)
				}
			})
		}

		// 4. Safety checks: no arbitrary file deletion, no deletion for non-terminal
		// jobs, symlinks, outside paths, or S3-backed audio.
		t.Run("no_arbitrary_file_deletion_and_s3_safety", func(t *testing.T) {
			// 4a. Non-terminal (queued/running) job does not delete.
			activeAt, activePath := createLocalAudio(t, "active.wav", "still-active")
			activeJob, _ := claimQueuedJob(t, activeAt.ID, "worker-active")
			if removed, err := db.CleanupTerminalLocalAudioSource(ctx, activeAt.ID, activeJob.ID); err != nil || removed {
				t.Fatalf("running job cleanup = (%t, %v), want (false, nil)", removed, err)
			}
			if _, err := os.Stat(activePath); err != nil {
				t.Fatalf("running job file deleted: %v", err)
			}

			// 4b. Tampered outside path in payload is never deleted.
			outsideFile := filepath.Join(t.TempDir(), "do-not-delete.txt")
			if err := os.WriteFile(outsideFile, []byte("precious"), 0o600); err != nil {
				t.Fatal(err)
			}
			tamperedAt, _ := createLocalAudio(t, "tampered.wav", "original")
			tamperedJob, tamperedLease := claimQueuedJob(t, tamperedAt.ID, "worker-tampered")
			commitTerminal(t, tamperedLease, tamperedAt, "complete")
			if _, err := db.ExecContext(ctx, `
				UPDATE background_jobs
				SET payload = jsonb_set(payload, '{temp_file_path}', to_jsonb($2::text), true)
				WHERE id = $1::uuid`, tamperedJob.ID, outsideFile); err != nil {
				t.Fatal(err)
			}
			if removed, err := db.CleanupTerminalLocalAudioSource(ctx, tamperedAt.ID, tamperedJob.ID); err != nil || removed {
				t.Fatalf("outside path cleanup = (%t, %v), want (false, nil)", removed, err)
			}
			if got, err := os.ReadFile(outsideFile); err != nil || string(got) != "precious" {
				t.Fatalf("outside file was modified or deleted: (%q, %v)", string(got), err)
			}

			// 4c. Symlink in TempDir matching filename is never deleted.
			symlinkTarget := filepath.Join(t.TempDir(), "symlink-target.txt")
			if err := os.WriteFile(symlinkTarget, []byte("target-keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			symlinkAt, symlinkPath := createLocalAudio(t, "symlink.wav", "replace-with-link")
			symlinkJob, symlinkLease := claimQueuedJob(t, symlinkAt.ID, "worker-symlink")
			commitTerminal(t, symlinkLease, symlinkAt, "complete")
			if err := os.Remove(symlinkPath); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(symlinkTarget, symlinkPath); err != nil {
				t.Fatal(err)
			}
			if removed, err := db.CleanupTerminalLocalAudioSource(ctx, symlinkAt.ID, symlinkJob.ID); err != nil || removed {
				t.Fatalf("symlink cleanup = (%t, %v), want (false, nil)", removed, err)
			}
			if _, err := os.Lstat(symlinkPath); err != nil {
				t.Fatalf("symlink itself was removed: %v", err)
			}
			if got, err := os.ReadFile(symlinkTarget); err != nil || string(got) != "target-keep" {
				t.Fatalf("symlink target was modified or deleted: (%q, %v)", string(got), err)
			}

			// 4d. S3-backed audio never deletes a matching local file via local-only cleanup.
			s3Filename := uuid.NewString() + ".wav"
			s3LocalPath := filepath.Join(os.TempDir(), s3Filename)
			if err := os.WriteFile(s3LocalPath, []byte("s3-local-copy"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(s3LocalPath) })
			s3At := &models.AudioTranscription{
				Filename:      s3Filename,
				OriginalName:  "s3-backed.wav",
				Status:        "pending",
				AudioS3Key:    "audio/" + s3Filename,
				AudioS3Status: "uploaded",
				ContentType:   models.ContentGeneral,
				UserID:        &ownerID,
			}
			if err := db.CreateAudioTranscriptionWithJob(ctx, s3At, s3LocalPath); err != nil {
				t.Fatal(err)
			}
			cleanupLeaseFixture(t, db, `DELETE FROM background_jobs WHERE resource_id = $1`, s3At.ID)
			cleanupLeaseFixture(t, db, `DELETE FROM audio_transcriptions WHERE id = $1`, s3At.ID)
			s3Job, s3Lease := claimQueuedJob(t, s3At.ID, "worker-s3")
			commitTerminal(t, s3Lease, s3At, "complete")
			if removed, err := db.CleanupTerminalLocalAudioSource(ctx, s3At.ID, s3Job.ID); err != nil || removed {
				t.Fatalf("S3-backed audio cleanup = (%t, %v), want (false, nil)", removed, err)
			}
			if got, err := os.ReadFile(s3LocalPath); err != nil || string(got) != "s3-local-copy" {
				t.Fatalf("S3-backed local file was deleted: (%q, %v)", string(got), err)
			}
		})
	})
}
