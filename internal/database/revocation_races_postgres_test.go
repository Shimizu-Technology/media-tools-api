package database

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/google/uuid"
)

func waitForFixtureLock(t *testing.T, ctx context.Context, db *DB, pid int, done <-chan error) {
	t.Helper()
	for {
		var blocked bool
		if err := db.GetContext(ctx, &blocked, "SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND $1::integer=ANY(pg_blocking_pids(pid)))", pid); err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("transaction finished before lock wait: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestFailureMustStillOwnLeaseAfterParentWait(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	for _, kind := range []string{"generic", "save"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			id := insertTestAudio(t, db, "pending")
			tx, err := db.BeginTxx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var pid int
			if err := tx.GetContext(ctx, &pid, "SELECT pg_backend_pid() FROM audio_transcriptions WHERE id=$1 FOR UPDATE", id); err != nil {
				t.Fatal(err)
			}
			var lease JobLease
			if err := db.QueryRowContext(ctx, `UPDATE background_jobs SET status='running',locked_by='expiry',attempts=1,
  lease_expires_at=clock_timestamp()+interval '1 second' WHERE resource_id=$1 RETURNING id,locked_by,lease_token`, id).Scan(&lease.JobID, &lease.Owner, &lease.Token); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				var changed bool
				var err error
				if kind == "generic" {
					changed, err = db.FailBackgroundJobWithLease(ctx, lease, "failed")
				} else {
					changed, err = db.FailAudioTranscriptionAfterProcessingErrorWithLease(ctx, lease, id, "failed")
				}
				if changed {
					err = errors.New("expired worker won terminal transition")
				}
				done <- err
			}()
			waitForFixtureLock(t, ctx, db, pid, done)
			if _, err := tx.ExecContext(ctx, `SELECT pg_sleep(GREATEST(0,EXTRACT(EPOCH FROM lease_expires_at-clock_timestamp()))) FROM background_jobs WHERE id=$1`, lease.JobID); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil && !errors.Is(err, ErrJobLeaseLost) {
				t.Error(err)
			}
			var unchanged bool
			if err := db.GetContext(ctx, &unchanged, `SELECT a.status='pending' AND j.status='running' FROM audio_transcriptions a JOIN background_jobs j ON j.resource_id=a.id WHERE j.id=$1`, lease.JobID); err != nil || !unchanged {
				t.Fatalf("committed expired failure: %v", err)
			}
		})
	}
}

func TestAccountDeletionCatchesConcurrentDerivative(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	owner := createPasswordTestUser(t, db)
	id := insertTestAudio(t, db, "pending")
	if _, err := db.ExecContext(ctx, "UPDATE audio_transcriptions SET user_id=$2 WHERE id=$1", id, owner); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var pid int
	if err := tx.GetContext(ctx, &pid, "SELECT pg_backend_pid() FROM background_jobs WHERE resource_id=$1 FOR UPDATE", id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "SELECT id FROM audio_transcriptions WHERE id=$1 FOR UPDATE", id); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := db.RequestAccountDeletion(ctx, owner, nil, time.Now())
		done <- err
	}()
	cleanupLeaseFixture(t, db, "DELETE FROM account_deletion_requests WHERE app_user_id=$1", owner)
	cleanupLeaseFixture(t, db, "DELETE FROM background_jobs WHERE resource_id IN (SELECT id FROM account_deletion_requests WHERE app_user_id=$1)", owner)
	waitForFixtureLock(t, ctx, db, pid, done)
	if _, err := tx.ExecContext(ctx, `INSERT INTO background_jobs(job_type,resource_id,payload) VALUES ('audio_summary',$1,'{"title_source":"fixture"}')`, id); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.GetContext(ctx, &n, "SELECT count(*) FROM background_jobs WHERE resource_id=$1", id); err != nil || n != 0 {
		t.Fatalf("jobs after account deletion: %d %v", n, err)
	}
}

func TestLegacyTranscriptFailureCannotReplaceReclaimedResult(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	owner := createPasswordTestUser(t, db)
	tr := models.Transcript{UserID: &owner, YouTubeURL: "https://example.invalid/video", YouTubeID: uuid.NewString()[:11], Status: models.StatusPending}
	if err := db.CreateTranscript(ctx, &tr); err != nil {
		t.Fatal(err)
	}
	cleanupLeaseFixture(t, db, "DELETE FROM transcripts WHERE id=$1", tr.ID)
	cleanupLeaseFixture(t, db, "DELETE FROM background_jobs WHERE resource_id=$1", tr.ID)
	if _, err := db.ExecContext(ctx, `UPDATE background_jobs SET status='running',attempts=1,locked_by='old',lease_expires_at=NOW()-interval '1 minute' WHERE resource_id=$1`, tr.ID); err != nil {
		t.Fatal(err)
	}
	var lease JobLease
	if err := db.QueryRowContext(ctx, `UPDATE background_jobs SET attempts=2,locked_by='new',lease_expires_at=NOW()+interval '1 minute' WHERE resource_id=$1 RETURNING id,locked_by,lease_token`, tr.ID).Scan(&lease.JobID, &lease.Owner, &lease.Token); err != nil {
		t.Fatal(err)
	}
	stale := tr
	stale.Status = models.StatusFailed
	stale.ErrorMessage = "late extraction failure"
	if err := db.UpdateTranscript(ctx, &stale); err == nil {
		t.Error("legacy update accepted during reclaim")
	}
	tr.Status = models.StatusCompleted
	tr.TranscriptText = "Current words"
	if err := db.CompleteTranscriptWithSegmentsWithLease(ctx, lease, &tr, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateTranscript(ctx, &stale); err == nil {
		t.Error("legacy update replaced completed transcript")
	}
	wh := models.Webhook{UserID: &owner, URL: "http://localhost/test", Events: []string{"transcript.failed", "transcript.completed"}, Active: true}
	if err := db.CreateWebhook(ctx, &wh); err != nil {
		t.Fatal(err)
	}
	cleanupLeaseFixture(t, db, "DELETE FROM webhooks WHERE id=$1", wh.ID)
	// The previous binary ignored the failure of UpdateTranscript and tried
	// to insert a delivery anyway. The delivery record gates outbound HTTP.
	if _, err := db.ExecContext(ctx, `INSERT INTO webhook_deliveries(webhook_id,event,payload) VALUES($1,'transcript.failed','{}')`, wh.ID); err == nil {
		t.Error("accepted stale delivery")
	}
	if err := db.CreateWebhookDelivery(ctx, &models.WebhookDelivery{WebhookID: wh.ID, Event: "transcript.completed", Payload: `{"data":{"id":"` + tr.ID + `"}}`, Status: "pending"}); err != nil {
		t.Fatal(err)
	}
}

// Simulate the expiry sweep removing a job from the active unique index.
// Startup must not keep the parent locked while waiting for that index.
func TestRecoverySkipsJobClosingOutsideItsSnapshot(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	id := insertTestAudio(t, db, "pending")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE background_jobs SET status='failed' WHERE resource_id=$1", id); err != nil {
		t.Fatal(err)
	}
	recovery, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	if created, err := db.EnsureBackgroundJob(recovery, "audio_transcription", id, nil); err != nil || created {
		t.Fatalf("startup waited or replaced closing job: %v %v", created, err)
	}
	if _, err := tx.ExecContext(ctx, "SELECT id FROM audio_transcriptions WHERE id=$1 FOR UPDATE NOWAIT", id); err != nil {
		t.Fatal(err)
	}
}

// A derivative can commit after the first DELETE's snapshot. Once a
// formatter owns that job, deletion cannot wait on it while holding audio.
func TestAccountDeletionWithNewClaimReleasesParentBeforeWaiting(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	owner := createPasswordTestUser(t, db)
	id := insertTestAudio(t, db, "completed")
	if _, err := db.ExecContext(ctx, "UPDATE audio_transcriptions SET user_id=$2 WHERE id=$1", id, owner); err != nil {
		t.Fatal(err)
	}
	cleanupLeaseFixture(t, db, "DELETE FROM account_deletion_requests WHERE app_user_id=$1", owner)
	cleanupLeaseFixture(t, db, "DELETE FROM background_jobs WHERE resource_id IN (SELECT id FROM account_deletion_requests WHERE app_user_id=$1)", owner)
	parent, err := db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Rollback()
	var pid int
	if err := parent.GetContext(ctx, &pid, "SELECT pg_backend_pid() FROM audio_transcriptions WHERE id=$1 FOR UPDATE", id); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := db.RequestAccountDeletion(ctx, owner, nil, time.Now())
		done <- err
	}()
	waitForFixtureLock(t, ctx, db, pid, done)
	var jobID string
	if err := db.GetContext(ctx, &jobID, `INSERT INTO background_jobs(job_type,resource_id,status,attempts,locked_by,lease_expires_at)
		VALUES ('audio_transcript_formatting',$1,'running',1,'formatter',NOW()+interval '1 minute') RETURNING id`, id); err != nil {
		t.Fatal(err)
	}
	worker, err := db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Rollback()
	if err := worker.GetContext(ctx, &pid, "SELECT pg_backend_pid() FROM background_jobs WHERE id=$1 FOR UPDATE", jobID); err != nil {
		t.Fatal(err)
	}
	if err := parent.Commit(); err != nil {
		t.Fatal(err)
	}
	waitForFixtureLock(t, ctx, db, pid, done)
	// NOWAIT makes the inversion deterministic without waiting on the
	// database's deadlock detector to choose a victim.
	if _, err := worker.ExecContext(ctx, "SELECT id FROM audio_transcriptions WHERE id=$1 FOR UPDATE NOWAIT", id); err != nil {
		t.Errorf("purge holds audio while waiting for its job: %v", err)
	}
	if err := worker.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := db.GetContext(ctx, &remaining, "SELECT count(*) FROM background_jobs WHERE resource_id=$1", id); err != nil || remaining != 0 {
		t.Fatalf("jobs after deletion: %d %v", remaining, err)
	}
}
