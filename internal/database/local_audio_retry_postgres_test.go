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
		for {
			var blocked bool
			if err := db.GetContext(raceCtx, &blocked, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname = current_database() AND $1::integer = ANY(pg_blocking_pids(pid)))`, pid); err != nil {
				t.Fatal(err)
			}
			if blocked {
				break
			}
			select {
			case err := <-retryDone:
				t.Fatalf("retry did not wait for source row lock: %v", err)
			case <-time.After(5 * time.Millisecond):
			}
		}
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
