package database

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/google/uuid"
)

func forEachPostgresProtocol(t *testing.T, fn func(t *testing.T, db *DB)) {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping PostgreSQL regression test")
	}
	for _, tc := range []struct {
		name   string
		simple bool
	}{
		{name: "simple", simple: true},
		{name: "extended", simple: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := NewWithSimpleProtocol(databaseURL, tc.simple)
			if err != nil {
				t.Fatalf("connect test database (%s): %v", tc.name, err)
			}
			t.Cleanup(func() { _ = db.Close() })
			if err := db.RunMigrations("../../migrations"); err != nil {
				t.Fatalf("run migrations (%s): %v", tc.name, err)
			}
			fn(t, db)
		})
	}
}

func TestDeleteDirectLocalUploadCleansTrustedSourceAcrossStatesAndProtocols(t *testing.T) {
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
			t.Cleanup(func() { _, _ = db.ExecContext(context.Background(), `DELETE FROM users WHERE id = $1`, u) })
		}

		for _, tc := range []struct {
			name     string
			state    string // "queued", "running", "stopped"
			internal bool
		}{
			{name: "actor_queued", state: "queued", internal: false},
			{name: "actor_running", state: "running", internal: false},
			{name: "actor_stopped", state: "stopped", internal: false},
			{name: "internal_queued", state: "queued", internal: true},
			{name: "internal_running", state: "running", internal: true},
			{name: "internal_stopped", state: "stopped", internal: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				storedFilename := uuid.NewString() + ".wav"
				tempPath := filepath.Join(os.TempDir(), storedFilename)
				if err := os.WriteFile(tempPath, []byte("accepted local bytes"), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Remove(tempPath) })

				at := &models.AudioTranscription{
					Filename:      storedFilename,
					OriginalName:  "Local Memo.wav",
					Status:        "pending",
					AudioS3Status: "not_configured",
					ContentType:   models.ContentGeneral,
					UserID:        &ownerID,
				}
				if err := db.CreateAudioTranscriptionWithJob(ctx, at, tempPath); err != nil {
					t.Fatalf("CreateAudioTranscriptionWithJob: %v", err)
				}
				t.Cleanup(func() {
					_, _ = db.ExecContext(context.Background(), `DELETE FROM audio_transcriptions WHERE id = $1`, at.ID)
					_, _ = db.ExecContext(context.Background(), `DELETE FROM background_jobs WHERE resource_id = $1`, at.ID)
				})

				switch tc.state {
				case "running":
					if _, err := db.ExecContext(ctx, `
						UPDATE background_jobs
						SET status = 'running', attempts = 1, locked_by = 'worker-a',
						    lease_expires_at = NOW() + interval '5 minutes'
						WHERE job_type = 'audio_transcription' AND resource_id = $1::uuid`, at.ID); err != nil {
						t.Fatal(err)
					}
				case "stopped":
					if _, err := db.CancelAudioTranscriptionForActor(ctx, at.ID, &ownerID, nil, "Stopped by user"); err != nil {
						t.Fatalf("CancelAudioTranscriptionForActor: %v", err)
					}
					// Stop must preserve accepted local bytes for explicit retry/inspection.
					if _, err := os.Stat(tempPath); err != nil {
						t.Fatalf("Stop removed accepted local bytes: %v", err)
					}
				}

				// Unauthorized actor delete must fail and leave the local file intact.
				if err := db.DeleteAudioTranscriptionForActor(ctx, at.ID, &otherID, nil); err == nil {
					t.Fatal("unauthorized actor delete succeeded")
				}
				if _, err := os.Stat(tempPath); err != nil {
					t.Fatalf("unauthorized delete touched local file: %v", err)
				}

				// Authorized delete (actor or internal) must remove the trusted temp file.
				var delErr error
				if tc.internal {
					delErr = db.DeleteAudioTranscription(ctx, at.ID)
				} else {
					delErr = db.DeleteAudioTranscriptionForActor(ctx, at.ID, &ownerID, nil)
				}
				if delErr != nil {
					t.Fatalf("authorized delete failed: %v", delErr)
				}
				if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
					t.Fatalf("expected trusted local source %s to be deleted, stat err = %v", tempPath, err)
				}
			})
		}
	})
}

func TestDeleteAudioNeverRemovesUntrustedDBPath(t *testing.T) {
	forEachPostgresProtocol(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		tmpRoot := t.TempDir()
		t.Setenv("TMPDIR", tmpRoot)

		ownerID := uuid.NewString()
		if _, err := db.ExecContext(ctx, `INSERT INTO users(id, email, password_hash) VALUES($1, $2, 'unused')`, ownerID, ownerID+"@example.invalid"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.ExecContext(context.Background(), `DELETE FROM users WHERE id = $1`, ownerID) })

		outsidePath := filepath.Join(t.TempDir(), "do-not-delete.wav")
		if err := os.WriteFile(outsidePath, []byte("protected"), 0o600); err != nil {
			t.Fatal(err)
		}

		storedFilename := uuid.NewString() + ".wav"
		at := &models.AudioTranscription{
			Filename:      storedFilename,
			OriginalName:  "Tampered.wav",
			Status:        "pending",
			AudioS3Status: "not_configured",
			ContentType:   models.ContentGeneral,
			UserID:        &ownerID,
		}
		if err := db.CreateAudioTranscriptionWithJob(ctx, at, outsidePath); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.ExecContext(context.Background(), `DELETE FROM audio_transcriptions WHERE id = $1`, at.ID)
			_, _ = db.ExecContext(context.Background(), `DELETE FROM background_jobs WHERE resource_id = $1`, at.ID)
		})

		if err := db.DeleteAudioTranscriptionForActor(ctx, at.ID, &ownerID, nil); err != nil {
			t.Fatalf("DeleteAudioTranscriptionForActor: %v", err)
		}
		if _, err := os.Stat(outsidePath); err != nil {
			t.Fatalf("delete removed untrusted outside path: %v", err)
		}
	})
}

func TestEnqueueAndEnsureNeverResurrectStoppedOrDeletedAndPreserveLocalPayload(t *testing.T) {
	forEachPostgresProtocol(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		ownerID := uuid.NewString()
		if _, err := db.ExecContext(ctx, `INSERT INTO users(id, email, password_hash) VALUES($1, $2, 'unused')`, ownerID, ownerID+"@example.invalid"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.ExecContext(context.Background(), `DELETE FROM users WHERE id = $1`, ownerID) })

		// 1. Preserve durable local temp_file_path across EnsureBackgroundJob and EnqueueBackgroundJob.
		storedFilename := uuid.NewString() + ".wav"
		localPath := filepath.Join(t.TempDir(), storedFilename)
		at := &models.AudioTranscription{
			Filename:      storedFilename,
			OriginalName:  "Local.wav",
			Status:        "pending",
			AudioS3Status: "not_configured",
			ContentType:   models.ContentGeneral,
			UserID:        &ownerID,
		}
		if err := db.CreateAudioTranscriptionWithJob(ctx, at, localPath); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.ExecContext(context.Background(), `DELETE FROM audio_transcriptions WHERE id = $1`, at.ID)
			_, _ = db.ExecContext(context.Background(), `DELETE FROM background_jobs WHERE resource_id = $1`, at.ID)
		})

		recoveryPayload, _ := json.Marshal(map[string]string{
			"audio_id":      at.ID,
			"audio_s3_key":  "",
			"original_name": at.OriginalName,
		})
		if created, err := db.EnsureBackgroundJob(ctx, "audio_transcription", at.ID, recoveryPayload); err != nil || created {
			t.Fatalf("EnsureBackgroundJob on active queued audio = (%v, %v), want (false, nil)", created, err)
		}
		if _, err := db.EnqueueBackgroundJob(ctx, "audio_transcription", at.ID, recoveryPayload); err != nil {
			t.Fatalf("EnqueueBackgroundJob refresh failed: %v", err)
		}
		var savedPath string
		if err := db.GetContext(ctx, &savedPath, `
			SELECT payload->>'temp_file_path'
			FROM background_jobs
			WHERE job_type = 'audio_transcription' AND resource_id = $1::uuid AND status = 'queued'`, at.ID); err != nil {
			t.Fatal(err)
		}
		if savedPath != localPath {
			t.Fatalf("durable temp_file_path lost: got %q, want %q", savedPath, localPath)
		}

		// 2. After Stop (Cancel), neither EnqueueBackgroundJob nor EnsureBackgroundJob may recreate a job.
		if _, err := db.CancelAudioTranscriptionForActor(ctx, at.ID, &ownerID, nil, "Stopped"); err != nil {
			t.Fatal(err)
		}
		if created, err := db.EnqueueBackgroundJob(ctx, "audio_transcription", at.ID, recoveryPayload); err != nil || created {
			t.Fatalf("EnqueueBackgroundJob after Stop = (%v, %v), want (false, nil)", created, err)
		}
		if created, err := db.EnsureBackgroundJob(ctx, "audio_transcription", at.ID, recoveryPayload); err != nil || created {
			t.Fatalf("EnsureBackgroundJob after Stop = (%v, %v), want (false, nil)", created, err)
		}
		var activeCount int
		if err := db.GetContext(ctx, &activeCount, `
			SELECT COUNT(*) FROM background_jobs
			WHERE resource_id = $1::uuid AND status IN ('queued', 'running')`, at.ID); err != nil {
			t.Fatal(err)
		}
		if activeCount != 0 {
			t.Fatalf("active jobs recreated after Stop: count=%d", activeCount)
		}

		// 3. After Delete, neither EnqueueBackgroundJob nor EnsureBackgroundJob may recreate any job.
		if err := db.DeleteAudioTranscriptionForActor(ctx, at.ID, &ownerID, nil); err != nil {
			t.Fatal(err)
		}
		for _, kind := range []string{"audio_transcription", "audio_summary", "audio_transcript_formatting", "audio_waveform"} {
			if created, err := db.EnqueueBackgroundJob(ctx, kind, at.ID, []byte(`{}`)); err != nil || created {
				t.Fatalf("EnqueueBackgroundJob(%s) after Delete = (%v, %v), want (false, nil)", kind, created, err)
			}
			if created, err := db.EnsureBackgroundJob(ctx, kind, at.ID, []byte(`{}`)); err != nil || created {
				t.Fatalf("EnsureBackgroundJob(%s) after Delete = (%v, %v), want (false, nil)", kind, created, err)
			}
		}

		// 4. Legacy pending row without a background_jobs row IS recovered by EnsureBackgroundJob.
		legacyTranscript := &models.Transcript{
			YouTubeURL: "https://www.youtube.com/watch?v=dQw4w9WgXcQ",
			YouTubeID:  uuid.NewString()[:11],
			Status:     models.StatusPending,
			UserID:     &ownerID,
		}
		if err := db.CreateTranscript(ctx, legacyTranscript); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.ExecContext(context.Background(), `DELETE FROM transcripts WHERE id = $1`, legacyTranscript.ID)
			_, _ = db.ExecContext(context.Background(), `DELETE FROM background_jobs WHERE resource_id = $1`, legacyTranscript.ID)
		})
		// Delete trigger-created row to simulate a legacy pre-outbox pending record.
		if _, err := db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id = $1::uuid`, legacyTranscript.ID); err != nil {
			t.Fatal(err)
		}
		if created, err := db.EnsureBackgroundJob(ctx, "transcript_extraction", legacyTranscript.ID, []byte(`{}`)); err != nil || !created {
			t.Fatalf("EnsureBackgroundJob(legacy transcript) = (%v, %v), want (true, nil)", created, err)
		}

		// Deleting the transcript blocks late Enqueue/Ensure for transcript and its summary.
		if err := db.DeleteTranscriptForActor(ctx, legacyTranscript.ID, &ownerID, nil); err != nil {
			t.Fatal(err)
		}
		if created, err := db.EnsureBackgroundJob(ctx, "transcript_extraction", legacyTranscript.ID, []byte(`{}`)); err != nil || created {
			t.Fatalf("EnsureBackgroundJob after transcript Delete = (%v, %v), want (false, nil)", created, err)
		}
		if created, err := db.EnqueueBackgroundJob(ctx, "transcript_extraction", legacyTranscript.ID, []byte(`{}`)); err != nil || created {
			t.Fatalf("EnqueueBackgroundJob after transcript Delete = (%v, %v), want (false, nil)", created, err)
		}
	})
}

func TestEnsureBackgroundJobSerializesAgainstConcurrentDelete(t *testing.T) {
	forEachPostgresProtocol(t, func(t *testing.T, db *DB) {
		ctx := context.Background()
		ownerID := uuid.NewString()
		if _, err := db.ExecContext(ctx, `INSERT INTO users(id, email, password_hash) VALUES($1, $2, 'unused')`, ownerID, ownerID+"@example.invalid"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.ExecContext(context.Background(), `DELETE FROM users WHERE id = $1`, ownerID) })

		at := &models.AudioTranscription{
			Filename:      uuid.NewString() + ".wav",
			OriginalName:  "Concurrent.wav",
			Status:        "pending",
			AudioS3Key:    "uploads/" + uuid.NewString() + ".wav",
			AudioS3Status: "uploaded",
			ContentType:   models.ContentGeneral,
			UserID:        &ownerID,
		}
		if err := db.CreateAudioTranscriptionWithJob(ctx, at, ""); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.ExecContext(context.Background(), `DELETE FROM audio_transcriptions WHERE id = $1`, at.ID)
			_, _ = db.ExecContext(context.Background(), `DELETE FROM background_jobs WHERE resource_id = $1`, at.ID)
		})
		// Remove initial job to simulate a legacy row being recovered right as Delete locks it.
		if _, err := db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id = $1::uuid`, at.ID); err != nil {
			t.Fatal(err)
		}

		// Hold FOR UPDATE on the parent row in a transaction to simulate Delete in progress.
		tx, err := db.BeginTxx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `SELECT id FROM audio_transcriptions WHERE id = $1::uuid FOR UPDATE`, at.ID); err != nil {
			t.Fatal(err)
		}

		type result struct {
			created bool
			err     error
		}
		done := make(chan result, 1)
		go func() {
			created, err := db.EnsureBackgroundJob(ctx, "audio_transcription", at.ID, []byte(`{"audio_id":"`+at.ID+`"}`))
			done <- result{created: created, err: err}
		}()

		// EnsureBackgroundJob must block on the parent lock rather than inserting early.
		select {
		case res := <-done:
			t.Fatalf("EnsureBackgroundJob did not serialize on parent lock: %+v", res)
		case <-time.After(150 * time.Millisecond):
		}

		// Complete the deletion and commit.
		if _, err := tx.ExecContext(ctx, `DELETE FROM audio_transcriptions WHERE id = $1::uuid`, at.ID); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		res := <-done
		if res.err != nil || res.created {
			t.Fatalf("EnsureBackgroundJob after concurrent Delete = %+v, want {created:false, err:nil}", res)
		}
		var count int
		if err := db.GetContext(ctx, &count, `SELECT COUNT(*) FROM background_jobs WHERE resource_id = $1::uuid AND status IN ('queued', 'running')`, at.ID); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("zombie job survived concurrent Delete: count=%d", count)
		}
	})
}
