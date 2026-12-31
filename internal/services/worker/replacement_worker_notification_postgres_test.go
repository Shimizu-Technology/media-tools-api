package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sort"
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
// worker through a first transcription and six retries with a stubbed
// provider. Only accepted publications may notify: a retry that produces no
// usable speech, one whose words fail the quality check, two that dropped
// earlier speech without declaring a gap, and one stopped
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
	inProvider := make(chan struct{}, 16)
	originalTransport := http.DefaultTransport
	http.DefaultTransport = checkpointTransport(func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		// Never block the provider on the signal; the stopped step drains
		// earlier signals before it waits.
		select {
		case inProvider <- struct{}{}:
		default:
		}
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
	// timed builds a Whisper answer from (start, end, text) segments.
	type timedSegment struct {
		start, end float64
		text       string
		noSpeech   float64
	}
	timed := func(segments ...timedSegment) string {
		var texts []string
		var parts []string
		for _, segment := range segments {
			encoded, _ := json.Marshal(segment.text)
			texts = append(texts, segment.text)
			parts = append(parts, fmt.Sprintf(`{"start":%g,"end":%g,"text":%s,"no_speech_prob":%g}`, segment.start, segment.end, encoded, segment.noSpeech))
		}
		full, _ := json.Marshal(strings.Join(texts, " "))
		return `{"text":` + string(full) + `,"language":"en","duration":60.0,"segments":[` + strings.Join(parts, ",") + `]}`
	}
	const first = "First verified transcript words about the launch plan. We agreed on dates and owners. Then we reviewed the budget and risks."
	firstAnswer := timed(
		timedSegment{0, 18, "First verified transcript words about the launch plan.", 0},
		timedSegment{20, 38, "We agreed on dates and owners.", 0},
		timedSegment{40, 58, "Then we reviewed the budget and risks.", 0},
	)
	const replacement = "Replacement verified transcript about the launch plan. We agreed on dates and owners again. Then we reviewed the budget, risks and next steps."
	replacementAnswer := timed(
		timedSegment{0, 18.5, "Replacement verified transcript about the launch plan.", 0},
		timedSegment{19.5, 38, "We agreed on dates and owners again.", 0},
		timedSegment{40.5, 58, "Then we reviewed the budget, risks and next steps.", 0},
	)

	// 1. First attempt publishes and notifies once.
	response.Store(firstAnswer)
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

	// 4. Retries that look complete but dropped earlier speech are rejected
	// by the publication check: a "Thank you." loop that cleanup removes,
	// and a single word.
	// Whisper's classic loop over quiet audio: one phrase with a high
	// no-speech probability, which cleanup collapses to a single segment.
	loop := []timedSegment{{0, 5, "First words before the loop.", 0.1}}
	for i := 0; i < 10; i++ {
		loop = append(loop, timedSegment{5 + float64(i)*5, 10 + float64(i)*5, "Thank you.", 0.9})
	}
	for _, step := range []struct {
		name, answer string
	}{
		{"loop", timed(loop...)},
		{"one-word", timed(timedSegment{0, 0.6, "you", 0})},
	} {
		retry()
		response.Store(step.answer)
		pool.runClaimedJob(0, claim(step.name))
		if got := current(); got.Status != "failed" || got.TranscriptText != first ||
			!strings.Contains(got.ErrorMessage, "so your earlier transcript was kept") {
			t.Fatalf("%s retry: status=%q text=%q message=%q", step.name, got.Status, got.TranscriptText, got.ErrorMessage)
		}
	}

	// 5. A retry stopped while the provider is working keeps the earlier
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

	// 6. An accepted replacement publishes and notifies with the new words.
	retry()
	response.Store(replacementAnswer)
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
	if len(payloads) != 2 {
		t.Fatalf("delivery payloads = %d, want 2", len(payloads))
	}
	// Deliveries are dispatched asynchronously, so match by revision rather
	// than by delivery order. Sorting keeps a missing or duplicated
	// publication visible.
	type published struct {
		text     string
		revision int64
	}
	gotPayloads := make([]published, 0, len(payloads))
	for i, payload := range payloads {
		var envelope struct {
			Data struct {
				TranscriptText string `json:"transcript_text"`
				SourceRevision int64  `json:"source_revision"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(payload), &envelope); err != nil {
			t.Fatalf("decode payload %d: %v", i, err)
		}
		gotPayloads = append(gotPayloads, published{envelope.Data.TranscriptText, envelope.Data.SourceRevision})
	}
	sort.Slice(gotPayloads, func(i, j int) bool { return gotPayloads[i].revision < gotPayloads[j].revision })
	// The committed row carries the advanced revision; the worker's
	// in-memory copy would not.
	for i, want := range []published{{first, 1}, {replacement, 2}} {
		if gotPayloads[i] != want {
			t.Fatalf("payloads = %+v, want one each of %+v and %+v", gotPayloads, published{first, 1}, published{replacement, 2})
		}
	}
}
