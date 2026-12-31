package worker

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/diagnostics"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/webhook"
)

// writeSyntheticWAV writes a valid 1-second 8 kHz 16-bit mono PCM WAV file so
// ffprobe reports a clean duration without needing ffmpeg transcoding.
func writeSyntheticWAV(t *testing.T, path string) {
	t.Helper()
	const sampleRate = 8000
	const dataSize = sampleRate * 2 // 1 second, 16-bit mono
	buf := make([]byte, 44+dataSize)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+dataSize))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(buf[22:24], 1) // mono
	binary.LittleEndian.PutUint32(buf[24:28], sampleRate)
	binary.LittleEndian.PutUint32(buf[28:32], sampleRate*2)
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(dataSize))
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		t.Fatalf("write synthetic wav: %v", err)
	}
}

// Each queued notification gets one delivery record, even when transport
// retries or shuts down. Use a deliberately non-deliverable URL so the test
// observes the real queue without making external requests.
func registerLeaseTestWebhook(t *testing.T, db *database.DB, userID string) *models.Webhook {
	t.Helper()
	wh := &models.Webhook{
		UserID: &userID,
		URL:    "http://localhost/lease-test",
		Events: []string{"audio.completed", "audio.failed"},
		Secret: "synthetic-test-secret",
		Active: true,
	}
	if err := db.CreateWebhook(context.Background(), wh); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), "DELETE FROM webhooks WHERE id = $1", wh.ID); err != nil {
			t.Errorf("remove test webhook: %v", err)
		}
	})
	return wh
}

// Both simulated workers have returned, so there are no more producers.
// Let dispatch finish before Stop cancels workers, then drain the service.
func leaseTestEvents(t *testing.T, db *database.DB, wh *models.Webhook, svc *webhook.Service, pools ...*Pool) []string {
	t.Helper()
	for _, pool := range pools {
		pool.webhookWG.Wait()
		pool.Stop()
	}
	svc.Shutdown()
	var events []string
	if err := db.SelectContext(context.Background(), &events, "SELECT event FROM webhook_deliveries WHERE webhook_id = $1", wh.ID); err != nil {
		t.Fatal(err)
	}
	return events
}

func TestWorkerExpiryReclaimSinglePublicationAndSingleWebhook(t *testing.T) {
	db := backfillDB(t)
	ctx := context.Background()

	var userID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO users (email, password_hash)
		VALUES (gen_random_uuid()::text || '@race-worker.test', 'unused')
		RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), `DELETE FROM users WHERE id = $1`, userID); err != nil {
			t.Errorf("clean up worker fixture user: %v", err)
		}
	})

	wh := registerLeaseTestWebhook(t, db, userID)

	audioPathA := filepath.Join(t.TempDir(), "synthetic-race-a.wav")
	audioPathB := filepath.Join(t.TempDir(), "synthetic-race-b.wav")
	writeSyntheticWAV(t, audioPathA)
	writeSyntheticWAV(t, audioPathB)

	var audioID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO audio_transcriptions (filename, original_name, status, user_id)
		VALUES ($1, 'Synthetic race memo.wav', 'pending', $2)
		RETURNING id`, uuid.NewString()+".wav", userID).Scan(&audioID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM background_jobs WHERE resource_id = $1`, audioID)
		_, _ = db.ExecContext(context.Background(), `DELETE FROM audio_transcriptions WHERE id = $1`, audioID)
	}()

	payloadA, _ := json.Marshal(AudioPayload{AudioID: audioID, TempFilePath: audioPathA, OriginalName: "Synthetic race memo.wav"})
	payloadB, _ := json.Marshal(AudioPayload{AudioID: audioID, TempFilePath: audioPathB, OriginalName: "Synthetic race memo.wav"})

	// Gate Worker A inside its Whisper HTTP call so we can expire its lease and let Worker B reclaim.
	workerAInProvider := make(chan struct{})
	releaseWorkerA := make(chan struct{})
	var callNum atomic.Int32
	originalTransport := http.DefaultTransport
	http.DefaultTransport = checkpointTransport(func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		n := callNum.Add(1)
		if n == 1 {
			close(workerAInProvider)
			<-releaseWorkerA
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body: io.NopCloser(strings.NewReader(
					`{"text":"Stale worker A transcript that must never publish.","language":"en","duration":1.0,"segments":[{"start":0,"end":1,"text":"Stale worker A transcript that must never publish."}]}`,
				)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body: io.NopCloser(strings.NewReader(
				`{"text":"Current worker B verified transcript.","language":"en","duration":1.0,"segments":[{"start":0,"end":1,"text":"Current worker B verified transcript."}]}`,
			)),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = originalTransport })

	whSvc := webhook.New(db)
	defer whSvc.Shutdown()
	transcriber := audio.NewTranscriber("synthetic-test-key")
	transcriber.Policy.Now = func() time.Time { return time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) }

	poolA := NewPool(1, 2, db, nil, nil)
	poolA.leaseDuration = 5 * time.Minute
	poolA.SetAudioTranscriber(transcriber)
	poolA.SetWebhookService(whSvc)
	defer poolA.Stop()

	poolB := NewPool(1, 2, db, nil, nil)
	poolB.leaseDuration = 5 * time.Minute
	poolB.SetAudioTranscriber(transcriber)
	poolB.SetWebhookService(whSvc)
	defer poolB.Stop()

	var jobA models.BackgroundJob
	if err := db.GetContext(ctx, &jobA, `
		UPDATE background_jobs
		SET status = 'running', attempts = 1, locked_by = $2,
			locked_at = NOW(), lease_expires_at = clock_timestamp() + INTERVAL '5 minutes',
			lease_token = gen_random_uuid(), payload = $3::jsonb
		WHERE resource_id = $1 AND job_type = 'audio_transcription' AND status = 'queued'
		RETURNING *`, audioID, poolA.instanceID+"/claim-a", string(payloadA)); err != nil {
		t.Fatal(err)
	}

	workerADone := make(chan struct{})
	go func() {
		defer close(workerADone)
		poolA.runClaimedJob(0, &jobA)
	}()

	// Release the stub even if an assertion fails before the reclaim.
	defer func() {
		select {
		case <-releaseWorkerA:
		default:
			close(releaseWorkerA)
		}
		poolA.cancel()
		select {
		case <-workerADone:
		case <-time.After(5 * time.Second):
			t.Error("worker A did not stop after cancellation")
		}
	}()
	select {
	case <-workerAInProvider:
	case <-workerADone:
		t.Fatal("worker A stopped before entering provider")
	case <-time.After(10 * time.Second):
		t.Fatal("worker A did not enter provider")
	}

	// Expire Worker A's lease and let Worker B reclaim the same durable job row.
	if err := db.ExpireBackgroundJobLeaseWithLease(ctx, database.JobLease{
		JobID: jobA.ID, Owner: *jobA.LockedBy, Token: *jobA.LeaseToken,
	}); err != nil {
		t.Fatal(err)
	}
	var jobB models.BackgroundJob
	if err := db.GetContext(ctx, &jobB, `
		UPDATE background_jobs
		SET status = 'running', attempts = attempts + 1, locked_by = $2,
			locked_at = NOW(), lease_expires_at = clock_timestamp() + INTERVAL '5 minutes',
			lease_token = gen_random_uuid(), payload = $3::jsonb
		WHERE id = $1 AND status = 'running' AND lease_expires_at <= clock_timestamp()
		RETURNING *`, jobA.ID, poolB.instanceID+"/claim-b", string(payloadB)); err != nil {
		t.Fatal(err)
	}

	// Worker B finishes and commits.
	poolB.runClaimedJob(0, &jobB)

	// Now release stalled Worker A so it attempts to stitch, publish, and notify.
	close(releaseWorkerA)
	select {
	case <-workerADone:
	case <-time.After(10 * time.Second):
		t.Fatal("worker A did not finish after provider release")
	}

	events := leaseTestEvents(t, db, wh, whSvc, poolA, poolB)

	got, err := db.GetAudioTranscription(ctx, audioID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "completed" || got.TranscriptText != "Current worker B verified transcript." {
		t.Fatalf("unexpected final audio state: status=%q text=%q", got.Status, got.TranscriptText)
	}
	segs, err := db.ListMediaSegments(ctx, "audio", audioID)
	if err != nil {
		t.Fatal(err)
	}
	if len(segs) != 1 || segs[0].Text != "Current worker B verified transcript." {
		t.Fatalf("unexpected final segments: %+v", segs)
	}
	if trA, ok := poolA.timings.Get(audioID); !ok || trA.EventualOutcome != diagnostics.OutcomeFailed {
		t.Fatalf("expected poolA timing to record failed/lease_lost, got ok=%t trace=%+v", ok, trA)
	}
	if trB, ok := poolB.timings.Get(audioID); !ok || trB.EventualOutcome != diagnostics.OutcomeSucceeded {
		t.Fatalf("expected poolB timing to record succeeded, got ok=%t trace=%+v", ok, trB)
	}

	if len(events) != 1 || events[0] != "audio.completed" {
		t.Fatalf("webhook events = %v, want exactly [audio.completed]", events)
	}
}

func TestWorkerLateFailureAfterReplacementDoesNotOverwriteOrNotify(t *testing.T) {
	t.Run("late failure", func(t *testing.T) { checkReplacedAudioWorker(t, false) })
	t.Run("heartbeat cancels provider", func(t *testing.T) { checkReplacedAudioWorker(t, true) })
}

func checkReplacedAudioWorker(t *testing.T, waitHeartbeat bool) {
	db := backfillDB(t)
	ctx := context.Background()

	var userID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO users (email, password_hash)
		VALUES (gen_random_uuid()::text || '@late-fail-worker.test', 'unused')
		RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), `DELETE FROM users WHERE id = $1`, userID); err != nil {
			t.Errorf("clean up worker fixture user: %v", err)
		}
	})

	wh := registerLeaseTestWebhook(t, db, userID)

	audioPathA := filepath.Join(t.TempDir(), "synthetic-fail-a.wav")
	writeSyntheticWAV(t, audioPathA)

	var audioID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO audio_transcriptions (filename, original_name, status, user_id)
		VALUES ($1, 'Synthetic late fail.wav', 'pending', $2)
		RETURNING id`, uuid.NewString()+".wav", userID).Scan(&audioID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM background_jobs WHERE resource_id = $1`, audioID)
		_, _ = db.ExecContext(context.Background(), `DELETE FROM audio_transcriptions WHERE id = $1`, audioID)
	}()

	payloadA, _ := json.Marshal(AudioPayload{AudioID: audioID, TempFilePath: audioPathA, OriginalName: "Synthetic late fail.wav"})

	workerAInProvider := make(chan context.Context, 1)
	releaseWorkerA := make(chan struct{})
	originalTransport := http.DefaultTransport
	http.DefaultTransport = checkpointTransport(func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		workerAInProvider <- r.Context()
		<-releaseWorkerA
		// Non-retryable 400 error arriving after a replacement already claimed the job.
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"late provider failure"}}`)),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = originalTransport })

	whSvc := webhook.New(db)
	defer whSvc.Shutdown()
	transcriber := audio.NewTranscriber("synthetic-test-key")
	transcriber.Policy.Now = func() time.Time { return time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) }

	pool := NewPool(1, 2, db, nil, nil)
	pool.leaseDuration = 5 * time.Minute
	if waitHeartbeat {
		pool.leaseDuration = 1500 * time.Millisecond
	}
	pool.SetAudioTranscriber(transcriber)
	pool.SetWebhookService(whSvc)
	defer pool.Stop()

	var jobA models.BackgroundJob
	if err := db.GetContext(ctx, &jobA, `
		UPDATE background_jobs
		SET status = 'running', attempts = 1, locked_by = $2,
			locked_at = NOW(), lease_expires_at = clock_timestamp() + INTERVAL '5 minutes',
			lease_token = gen_random_uuid(), payload = $3::jsonb
		WHERE resource_id = $1 AND job_type = 'audio_transcription' AND status = 'queued'
		RETURNING *`, audioID, pool.instanceID+"/claim-old", string(payloadA)); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		pool.runClaimedJob(0, &jobA)
	}()

	defer func() {
		select {
		case <-releaseWorkerA:
		default:
			close(releaseWorkerA)
		}
		<-done
	}()
	var provider context.Context
	select {
	case provider = <-workerAInProvider:
	case <-done:
		t.Fatal("worker stopped before entering provider")
	case <-time.After(10 * time.Second):
		t.Fatal("worker did not enter provider")
	}

	// Expire claim-old and simulate a replacement claim from the same pool taking control.
	if err := db.ExpireBackgroundJobLeaseWithLease(ctx, database.JobLease{
		JobID: jobA.ID, Owner: *jobA.LockedBy, Token: *jobA.LeaseToken,
	}); err != nil {
		t.Fatal(err)
	}
	var jobReplacement models.BackgroundJob
	if err := db.GetContext(ctx, &jobReplacement, `
		UPDATE background_jobs
		SET status = 'running', attempts = attempts + 1, locked_by = $2,
			locked_at = NOW(), lease_expires_at = clock_timestamp() + INTERVAL '5 minutes',
			lease_token = gen_random_uuid()
		WHERE id = $1 AND status = 'running' AND lease_expires_at <= clock_timestamp()
		RETURNING *`, jobA.ID, pool.instanceID+"/claim-replacement"); err != nil {
		t.Fatal(err)
	}

	if waitHeartbeat {
		select {
		case <-provider.Done():
			if provider.Err() != context.Canceled {
				t.Fatalf("unexpected provider cancellation: %v", provider.Err())
			}
		case <-time.After(5 * time.Second):
			t.Fatal("lost heartbeat left provider running")
		}
	}

	// Release claim-old so its failure arrives while claim-replacement is active.
	close(releaseWorkerA)
	<-done

	if _, err := os.Stat(audioPathA); err != nil {
		t.Fatalf("lost claim removed the replacement's local input: %v", err)
	}
	events := leaseTestEvents(t, db, wh, whSvc, pool)

	// Replacement job and audio status must remain active and untouched.
	var jobStatus, lockedBy string
	if err := db.QueryRowContext(ctx, `SELECT status, locked_by FROM background_jobs WHERE id = $1`, jobA.ID).Scan(&jobStatus, &lockedBy); err != nil {
		t.Fatal(err)
	}
	if jobStatus != "running" || lockedBy != pool.instanceID+"/claim-replacement" {
		t.Fatalf("late failure corrupted replacement job: status=%q locked_by=%q", jobStatus, lockedBy)
	}
	got, err := db.GetAudioTranscription(ctx, audioID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "processing" {
		t.Fatalf("late failure corrupted audio status = %q, want processing", got.Status)
	}

	if len(events) != 0 {
		t.Fatalf("late failure emitted unexpected webhook events: %v", events)
	}
}

// A failed retry can include the original words in its committed snapshot.
// Delete after that commit but before the worker reaches the webhook service.
func TestDeletedRecordingSuppressesCommittedFailureDelivery(t *testing.T) {
	db := backfillDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	owner, id := uuid.NewString(), uuid.NewString()
	if _, err := db.ExecContext(ctx, "INSERT INTO users(id,email,password_hash) VALUES($1,$2,'unused')", owner, owner+"@example.invalid"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		for _, q := range []string{"DELETE FROM background_jobs WHERE resource_id=$1", "DELETE FROM audio_transcriptions WHERE id=$1"} {
			if _, err := db.ExecContext(cleanup, q, id); err != nil {
				t.Error(err)
			}
		}
		if _, err := db.ExecContext(cleanup, "DELETE FROM users WHERE id=$1", owner); err != nil {
			t.Error(err)
		}
	})
	wh := registerLeaseTestWebhook(t, db, owner)
	if _, err := db.ExecContext(ctx, `INSERT INTO audio_transcriptions(id,user_id,filename,original_name,status,transcript_text,summary_text)
		VALUES($1,$2,'memo.wav','Memo','pending','prior synthetic words','prior synthetic summary')`, id, owner); err != nil {
		t.Fatal(err)
	}
	lease, err := claimFixtureAudio(ctx, db, id)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := db.FailAudioTranscriptionAfterProcessingErrorWithLeaseSnapshot(ctx, lease, id, "retry failed")
	if err != nil || snap == nil || snap.TranscriptText == "" || snap.SummaryText == "" {
		t.Fatalf("failure snapshot missing prior content: %v", err)
	}
	if err := db.DeleteAudioTranscriptionForActor(ctx, id, &owner, nil); err != nil {
		t.Fatal(err)
	}
	svc := webhook.New(db)
	pool := NewPool(1, 1, db, nil, nil)
	pool.SetWebhookService(svc)
	pool.finishAudioFailure(snap)
	if events := leaseTestEvents(t, db, wh, svc, pool); len(events) != 0 {
		t.Fatalf("queued deleted recording content: %v", events)
	}
}
