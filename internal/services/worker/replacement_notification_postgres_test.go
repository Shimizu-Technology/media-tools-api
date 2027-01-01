package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/webhook"
)

// TestAudioReplacementNotificationGuardsPostgres checks the committed rows
// and notification payloads that the worker's notifier serializes: exact gaps
// on an accepted partial result, and the updated revision with a cleared
// summary after an accepted repair. The rejected and cancelled steps call the
// database directly and only confirm that no delivery exists. The worker's own
// decision to notify is driven end to end in
// TestWorkerRetryNotificationsFollowReplacementDecision.
func TestAudioReplacementNotificationGuardsPostgres(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	db, err := database.NewWithSimpleProtocol(databaseURL, true)
	if err != nil {
		t.Fatalf("connect postgres: %v", err)
	}
	defer db.Close()
	if err := db.RunMigrations(filepath.Join("..", "..", "..", "migrations")); err != nil {
		t.Fatalf("run migrations: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var userID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO users (email, password_hash)
		VALUES (gen_random_uuid()::text || '@notify150.test', 'unused')
		RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM webhooks WHERE user_id = $1`, userID)
		_, _ = db.ExecContext(context.Background(), `DELETE FROM audio_transcriptions WHERE user_id = $1`, userID)
		_, _ = db.ExecContext(context.Background(), `DELETE FROM users WHERE id = $1`, userID)
	}()

	wh := &models.Webhook{
		UserID: &userID,
		URL:    "https://192.0.2.150/hook",
		Events: []string{"audio.completed", "audio.failed"},
		Secret: "test-secret",
		Active: true,
	}
	if err := db.CreateWebhook(ctx, wh); err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	whSvc := webhook.New(db)
	defer whSvc.Shutdown()

	pool := NewPool(1, 10, db, nil, nil)
	pool.SetWebhookService(whSvc)

	claimJob := func(audioID, owner string) database.JobLease {
		t.Helper()
		var job models.BackgroundJob
		if err := db.GetContext(ctx, &job, `
			UPDATE background_jobs
			SET status='running', attempts=1, locked_by=$2, locked_at=NOW(),
				lease_expires_at=clock_timestamp()+INTERVAL '5 minutes', lease_token=gen_random_uuid()
			WHERE resource_id=$1 AND job_type='audio_transcription' AND status='queued'
			RETURNING id, job_type, resource_id, payload, status, attempts, max_attempts, run_at, locked_by, locked_at, lease_expires_at, lease_token, last_error, created_at, updated_at, completed_at`, audioID, owner); err != nil {
			t.Fatalf("claim job (%s): %v", owner, err)
		}
		lease := database.JobLease{JobID: job.ID, Owner: *job.LockedBy, Token: *job.LeaseToken}
		if _, started, err := db.StartAudioTranscription(ctx, lease, audioID); err != nil || !started {
			t.Fatalf("start audio (%s): started=%v err=%v", owner, started, err)
		}
		return lease
	}

	// 1. Accepted first partial result triggers audio.completed with exact gaps in payload.
	partialID := uuid.NewString()
	_, err = db.ExecContext(ctx, `
		INSERT INTO audio_transcriptions (id, filename, original_name, audio_s3_key, audio_s3_status, status, user_id)
		VALUES ($1, 'partial.wav', 'Partial Call.wav', 'recordings/partial.wav', 'uploaded', 'pending', $2)`, partialID, userID)
	if err != nil {
		t.Fatalf("insert partial audio: %v", err)
	}
	partialLease := claimJob(partialID, "pool/p1")
	s0, e0 := int64(0), int64(20000)
	partialCandidate := &models.AudioTranscription{
		ID: partialID, UserID: &userID, Filename: "partial.wav", OriginalName: "Partial Call.wav",
		Duration: 60, Language: "en", TranscriptText: "First twenty seconds spoken.", WordCount: 4,
		Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
		QualityWarning:   "Omitted 1 section.",
		OmittedRanges:    json.RawMessage(`[{"start":20,"end":45,"reason":"silence"}]`),
		FormattingStatus: "none",
	}
	outPartial, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, partialLease, partialCandidate, []models.MediaSegment{
		{StartMS: &s0, EndMS: &e0, Text: "First twenty seconds spoken."},
	})
	if err != nil || !outPartial.Published || outPartial.Audio == nil {
		t.Fatalf("publish first partial: out=%+v err=%v", outPartial, err)
	}
	pool.NotifyWebhook("audio.completed", outPartial.Audio.UserID, outPartial.Audio.APIKeyID, outPartial.Audio)

	// Attach a stale summary to verify accepted replacement invalidates it before notifying.
	if _, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET summary_text='Stale v1 summary', summary_status='completed' WHERE id=$1`, partialID); err != nil {
		t.Fatalf("seed stale summary: %v", err)
	}

	// 2. Rejected replacement (shifted gap) commits no delivery (database level).
	_, prepared, err := db.PrepareAudioRetranscriptionForActor(ctx, &models.AudioTranscription{
		ID: partialID, Status: "pending", ProcessingStage: "queued",
	}, &userID, nil)
	if err != nil || !prepared {
		t.Fatalf("prepare retry for shifted gap: prepared=%v err=%v", prepared, err)
	}
	shiftLease := claimJob(partialID, "pool/p2")
	shiftCandidate := &models.AudioTranscription{
		ID: partialID, UserID: &userID, Duration: 60, Language: "en",
		TranscriptText: "Shifted words.", WordCount: 2,
		Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
		QualityWarning:   "Omitted 1 section.",
		OmittedRanges:    json.RawMessage(`[{"start":40,"end":55,"reason":"low confidence"}]`),
		FormattingStatus: "none",
	}
	outShift, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, shiftLease, shiftCandidate, nil)
	if err != nil || outShift.Published || !outShift.Rejected {
		t.Fatalf("expected shifted gap rejection, got (%+v, %v)", outShift, err)
	}

	// 3. Cancelled attempt commits no delivery (database level).
	_, prepared, err = db.PrepareAudioRetranscriptionForActor(ctx, &models.AudioTranscription{
		ID: partialID, Status: "pending", ProcessingStage: "queued",
	}, &userID, nil)
	if err != nil || !prepared {
		t.Fatalf("prepare retry for cancel: prepared=%v err=%v", prepared, err)
	}
	_ = claimJob(partialID, "pool/p3")
	if _, err := db.CancelAudioTranscriptionForActor(ctx, partialID, &userID, nil, "Processing was stopped by the user."); err != nil {
		t.Fatalf("cancel retry: %v", err)
	}

	// 4. Accepted full repair triggers audio.completed with cleared stale summary and complete coverage.
	_, prepared, err = db.PrepareAudioRetranscriptionForActor(ctx, &models.AudioTranscription{
		ID: partialID, Status: "pending", ProcessingStage: "queued",
	}, &userID, nil)
	if err != nil || !prepared {
		t.Fatalf("prepare retry for full repair: prepared=%v err=%v", prepared, err)
	}
	repairLease := claimJob(partialID, "pool/p4")
	sFull, eFull := int64(0), int64(60000)
	repairedCandidate := &models.AudioTranscription{
		ID: partialID, UserID: &userID, Duration: 60, Language: "en",
		TranscriptText: "All sixty seconds recovered cleanly.", WordCount: 5,
		Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
		OmittedRanges:    json.RawMessage(`[]`),
		FormattingStatus: "none",
	}
	outRepair, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, repairLease, repairedCandidate, []models.MediaSegment{
		{StartMS: &sFull, EndMS: &eFull, Text: "All sixty seconds recovered cleanly."},
	})
	if err != nil || !outRepair.Published || outRepair.Audio == nil {
		t.Fatalf("publish full repair: out=%+v err=%v", outRepair, err)
	}
	pool.NotifyWebhook("audio.completed", outRepair.Audio.UserID, outRepair.Audio.APIKeyID, outRepair.Audio)

	pool.webhookWG.Wait()
	deadline := time.Now().Add(3 * time.Second)
	var deliveries []models.WebhookDelivery
	for time.Now().Before(deadline) {
		deliveries, err = db.ListWebhookDeliveries(ctx, wh.ID, 10)
		if err == nil && len(deliveries) >= 2 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if len(deliveries) != 2 {
		t.Fatalf("webhook deliveries count = %d, want exactly 2 (initial partial + accepted repair; rejected & cancelled suppressed)", len(deliveries))
	}
	// ListWebhookDeliveries is ordered DESC (newest first).
	var sawPartial, sawRepaired bool
	for _, d := range deliveries {
		if d.Event != "audio.completed" {
			t.Fatalf("unexpected webhook event %q", d.Event)
		}
		var envelope struct {
			Data models.AudioTranscription `json:"data"`
		}
		if err := json.Unmarshal([]byte(d.Payload), &envelope); err != nil {
			t.Fatalf("unmarshal webhook payload: %v", err)
		}
		data := envelope.Data
		if data.Coverage != nil && data.Coverage.IsPartial &&
			data.SourceRevision == 1 &&
			len(data.Coverage.MissingRanges) == 1 &&
			data.Coverage.MissingRanges[0].Start == 20 &&
			data.Coverage.MissingRanges[0].End == 45 &&
			data.Coverage.MissingRanges[0].Reason == "silence" {
			sawPartial = true
		}
		if data.TranscriptText == "All sixty seconds recovered cleanly." &&
			data.Coverage != nil && !data.Coverage.IsPartial &&
			data.SourceRevision == 2 &&
			data.SummaryText == "" &&
			data.SummaryStatus == "none" &&
			!strings.Contains(d.Payload, "Stale v1 summary") {
			sawRepaired = true
		}
	}
	if !sawPartial {
		t.Fatalf("missing partial completion webhook with exact gaps in deliveries: %+v", deliveries)
	}
	if !sawRepaired {
		t.Fatalf("missing repaired completion webhook with cleared stale summary and source_revision=2: %+v", deliveries)
	}
}
