package database

import (
	"context"
	"errors"
	"testing"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

func TestFailAudioSnapshotTransactionsInPostgres(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()

	t.Run("save_failure_returns_committed_snapshot_and_rejects_stale", func(t *testing.T) {
		id := insertTestAudio(t, db, "processing")
		var job models.BackgroundJob
		if err := db.GetContext(ctx, &job, `
			UPDATE background_jobs
			SET status = 'running', attempts = 1, locked_by = 'worker-a',
				locked_at = NOW(), lease_expires_at = NOW() + INTERVAL '5 minutes',
				lease_token = gen_random_uuid()
			WHERE resource_id = $1 AND job_type = 'audio_transcription'
			RETURNING `+backgroundJobColumns, id); err != nil {
			t.Fatalf("lease audio job: %v", err)
		}

		staleLease := JobLease{JobID: job.ID, Owner: "worker-stale", Token: *job.LeaseToken}
		snap, err := db.FailAudioTranscriptionAfterProcessingErrorWithLeaseSnapshot(ctx, staleLease, id, "stale save failure")
		if err != nil || snap != nil {
			t.Fatalf("stale save failure = (%+v, %v), want (nil, nil)", snap, err)
		}

		liveLease := JobLease{JobID: job.ID, Owner: "worker-a", Token: *job.LeaseToken}
		const msg = "save failure snapshot message"
		snap, err = db.FailAudioTranscriptionAfterProcessingErrorWithLeaseSnapshot(ctx, liveLease, id, msg)
		if err != nil {
			t.Fatalf("live save failure err = %v", err)
		}
		if snap == nil {
			t.Fatal("expected committed audio snapshot, got nil")
		}
		if snap.ID != id || snap.Status != "failed" || snap.ProcessingStage != "failed" || snap.ProcessingProgress != 100 || snap.ErrorMessage != msg {
			t.Fatalf("unexpected snapshot: %+v", snap)
		}

		// Repeat call with the now-closed lease returns (nil, nil).
		repeat, err := db.FailAudioTranscriptionAfterProcessingErrorWithLeaseSnapshot(ctx, liveLease, id, "repeat")
		if err != nil || repeat != nil {
			t.Fatalf("repeat save failure = (%+v, %v), want (nil, nil)", repeat, err)
		}
	})

	t.Run("final_failure_returns_committed_snapshot_and_rejects_stale", func(t *testing.T) {
		id := insertTestAudio(t, db, "processing")
		var job models.BackgroundJob
		if err := db.GetContext(ctx, &job, `
			UPDATE background_jobs
			SET status = 'running', attempts = 1, locked_by = 'worker-a',
				locked_at = NOW(), lease_expires_at = NOW() + INTERVAL '5 minutes',
				lease_token = gen_random_uuid()
			WHERE resource_id = $1 AND job_type = 'audio_transcription'
			RETURNING `+backgroundJobColumns, id); err != nil {
			t.Fatalf("lease audio job: %v", err)
		}

		staleLease := JobLease{JobID: job.ID, Owner: "worker-stale", Token: *job.LeaseToken}
		res, err := db.FailBackgroundJobWithLeaseSnapshot(ctx, staleLease, "stale final failure")
		if !errors.Is(err, ErrJobLeaseLost) || res.Changed || res.Audio != nil {
			t.Fatalf("stale final failure = (%+v, %v), want (zero, ErrJobLeaseLost)", res, err)
		}

		liveLease := JobLease{JobID: job.ID, Owner: "worker-a", Token: *job.LeaseToken}
		res, err = db.FailBackgroundJobWithLeaseSnapshot(ctx, liveLease, InvalidAudioSourcePublicMessage)
		if err != nil {
			t.Fatalf("live final failure err = %v", err)
		}
		if !res.Changed || res.Audio == nil {
			t.Fatalf("expected changed=true with audio snapshot, got %+v", res)
		}
		if res.Audio.ID != id || res.Audio.Status != "failed" || res.Audio.ProcessingStage != "invalid_source" || res.Audio.ErrorMessage != InvalidAudioSourcePublicMessage {
			t.Fatalf("unexpected audio snapshot: %+v", res.Audio)
		}
	})
}
