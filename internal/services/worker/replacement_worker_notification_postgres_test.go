package worker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/webhook"
)

// TestWorkerRetryNotificationsFollowReplacementDecision drives the real
// worker through a first transcription and four retries with a stubbed
// provider. Only accepted publications may notify: a retry that produces no
// usable speech, one whose words fail the quality check, and one stopped
// mid-flight must keep the earlier words and send nothing, including no
// audio.failed (#150).
func TestWorkerRetryNotificationsFollowReplacementDecision(t *testing.T) {
	db := backfillDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	var userID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO users (email, password_hash)
		VALUES (gen_random_uuid()::text || '@retry-notify150.test', 'unused')
		RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		if _, err := db.ExecContext(cleanup, `DELETE FROM users WHERE id = $1`, userID); err != nil {
			t.Errorf("clean up retry notification user: %v", err)
		}
	})
	wh := registerLeaseTestWebhook(t, db, userID)

	var audioID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO audio_transcriptions (filename, original_name, status, user_id)
		VALUES ($1, 'Synthetic retry memo.wav', 'pending', $2)
		RETURNING id`, uuid.NewString()+".wav", userID).Scan(&audioID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		for _, query := range []string{
			`DELETE FROM background_jobs WHERE resource_id = $1`,
			`DELETE FROM audio_transcriptions WHERE id = $1`,
		} {
			if _, err := db.ExecContext(cleanup, query, audioID); err != nil {
				t.Errorf("clean up retry notification fixture (%s): %v", query, err)
			}
		}
	})

	// The stub answers with whatever the current step sets. A gated step
	// holds the request until released or until the worker's context ends.
	var response atomic.Value
	response.Store("")
	var gate atomic.Pointer[chan struct{}]
	inProvider := make(chan struct{}, 4)
	originalTransport := http.DefaultTransport
	http.DefaultTransport = checkpointTransport(func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		inProvider <- struct{}{}
		if g := gate.Load(); g != nil {
			select {
			case <-*g:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(response.Load().(string))),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = originalTransport })

	whSvc := webhook.New(db)
	defer whSvc.Shutdown()
	transcriber := audio.NewTranscriber("synthetic-test-key")
	transcriber.Policy.Now = func() time.Time { return time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) }
	pool := NewPool(1, 2, db, nil, nil)
	pool.leaseDuration = 5 * time.Minute
	pool.SetAudioTranscriber(transcriber)
	pool.SetWebhookService(whSvc)
	defer pool.Stop()

	whisper := func(text string) string {
		if text == "" {
			return `{"text":"","language":"en","duration":1.0,"segments":[]}`
		}
		encoded, _ := json.Marshal(text)
		return `{"text":` + string(encoded) + `,"language":"en","duration":1.0,"segments":[{"start":0,"end":1,"text":` + string(encoded) + `}]}`
	}
	claim := func(step string) *models.BackgroundJob {
		t.Helper()
		path := filepath.Join(t.TempDir(), "synthetic-"+step+".wav")
		writeSyntheticWAV(t, path)
		payload, _ := json.Marshal(AudioPayload{AudioID: audioID, TempFilePath: path, OriginalName: "Synthetic retry memo.wav"})
		var job models.BackgroundJob
		if err := db.GetContext(ctx, &job, `
			UPDATE background_jobs
			SET status = 'running', attempts = 1, locked_by = $2,
				locked_at = NOW(), lease_expires_at = clock_timestamp() + INTERVAL '5 minutes',
				lease_token = gen_random_uuid(), payload = $3::jsonb
			WHERE resource_id = $1 AND job_type = 'audio_transcription' AND status = 'queued'
			RETURNING *`, audioID, pool.instanceID+"/claim-"+step, string(payload)); err != nil {
			t.Fatalf("claim %s: %v", step, err)
		}
		return &job
	}
	retry := func() {
		t.Helper()
		req := &models.AudioTranscription{ID: audioID, Status: "pending", ProcessingStage: "queued"}
		if _, prepared, err := db.PrepareAudioRetranscriptionForActor(ctx, req, &userID, nil); err != nil || !prepared {
			t.Fatalf("prepare retry: prepared=%v err=%v", prepared, err)
		}
	}
	current := func() *models.AudioTranscription {
		t.Helper()
		got, err := db.GetAudioTranscription(ctx, audioID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	const first = "First verified transcript words."
	const replacement = "Replacement verified transcript words."

	// 1. First attempt publishes and notifies once.
	response.Store(whisper(first))
	pool.runClaimedJob(0, claim("first"))
	if got := current(); got.Status != "completed" || got.TranscriptText != first {
		t.Fatalf("first attempt: status=%q text=%q", got.Status, got.TranscriptText)
	}

	// 2. A retry with no usable speech is rejected without a webhook.
	retry()
	response.Store(whisper(""))
	pool.runClaimedJob(0, claim("empty"))
	if got := current(); got.Status != "failed" || got.TranscriptText != first || got.ErrorMessage != models.EmptyReplacementReason {
		t.Fatalf("empty retry: status=%q text=%q message=%q", got.Status, got.TranscriptText, got.ErrorMessage)
	}

	// 3. A retry whose words fail the quality check is rejected the same way.
	retry()
	unstable := func(text string) string {
		encoded, _ := json.Marshal(text)
		return `{"start":0,"end":0.3,"text":` + string(encoded) + `,"compression_ratio":3.1,"avg_logprob":-0.2}`
	}
	response.Store(`{"text":"Alpha bravo. Charlie delta. Echo foxtrot.","language":"en","duration":1.0,"segments":[` +
		unstable("Alpha bravo.") + `,` + unstable("Charlie delta.") + `,` + unstable("Echo foxtrot.") + `]}`)
	pool.runClaimedJob(0, claim("quality"))
	if got := current(); got.Status != "failed" || got.TranscriptText != first ||
		!strings.HasPrefix(got.ErrorMessage, "The new transcription attempt failed the quality check") {
		t.Fatalf("quality-rejected retry: status=%q text=%q message=%q", got.Status, got.TranscriptText, got.ErrorMessage)
	}

	// 4. A retry stopped while the provider is working keeps the earlier
	// words and does not notify when the late answer arrives.
	retry()
	// Drain the earlier calls' signals so the wait below sees this attempt.
	for len(inProvider) > 0 {
		<-inProvider
	}
	release := make(chan struct{})
	gate.Store(&release)
	response.Store(whisper("Late words from a stopped attempt."))
	stopped := claim("stopped")
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		pool.runClaimedJob(0, stopped)
	}()
	select {
	case <-inProvider:
	case <-workerDone:
		t.Fatal("stopped attempt ended before reaching the provider")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := db.CancelAudioTranscriptionForActor(ctx, audioID, &userID, nil, "Processing was stopped by the user."); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case <-workerDone:
	case <-time.After(15 * time.Second):
		t.Fatal("stopped attempt did not finish")
	}
	gate.Store(nil)
	if got := current(); got.Status != "failed" || got.TranscriptText != first ||
		!strings.Contains(got.ErrorMessage, "Your earlier transcript was kept.") {
		t.Fatalf("stopped retry: status=%q text=%q message=%q", got.Status, got.TranscriptText, got.ErrorMessage)
	}

	// 5. An accepted replacement publishes and notifies with the new words.
	retry()
	response.Store(whisper(replacement))
	pool.runClaimedJob(0, claim("accepted"))
	got := current()
	if got.Status != "completed" || got.TranscriptText != replacement {
		t.Fatalf("accepted retry: status=%q text=%q", got.Status, got.TranscriptText)
	}

	events := leaseTestEvents(t, db, wh, whSvc, pool)
	if len(events) != 2 || events[0] != "audio.completed" || events[1] != "audio.completed" {
		t.Fatalf("webhook events = %v, want [audio.completed audio.completed] from the two accepted publications", events)
	}
	var payloads []string
	if err := db.SelectContext(ctx, &payloads, `SELECT payload FROM webhook_deliveries WHERE webhook_id = $1 ORDER BY created_at, id`, wh.ID); err != nil {
		t.Fatal(err)
	}
	if len(payloads) != 2 || !strings.Contains(payloads[0], first) || !strings.Contains(payloads[1], replacement) {
		t.Fatalf("notifications must carry each committed version, got %v", payloads)
	}
}
