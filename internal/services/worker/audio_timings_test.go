package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/diagnostics"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
	"github.com/google/uuid"
)

type timingRoundTripFunc func(*http.Request) (*http.Response, error)

func (f timingRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestClassifyAudioTimingError(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		stage       string
		wantOutcome diagnostics.Outcome
		wantCat     diagnostics.ErrorCategory
	}{
		{
			name:        "normalized invalid source after probe",
			err:         fmt.Errorf("probe: %w", newPublicAudioError(InvalidAudioSourceMessage())),
			stage:       "preparation",
			wantOutcome: diagnostics.OutcomeFailed,
			wantCat:     diagnostics.ErrorInvalidSource,
		},
		{
			name:        "video with no audio after conversion",
			err:         fmt.Errorf("transcode: %w", newPublicAudioError("This video has no audio track. Upload a video that contains audio.")),
			stage:       "preparation",
			wantOutcome: diagnostics.OutcomeFailed,
			wantCat:     diagnostics.ErrorInvalidSource,
		},
		{
			name:        "unreadable duration is not a missing audio track",
			err:         newPublicAudioError("We couldn't read this recording's duration. Try another supported audio file."),
			stage:       "preparation",
			wantOutcome: diagnostics.OutcomeFailed,
			wantCat:     diagnostics.ErrorPreparation,
		},
		{
			name:        "raw invalid source",
			err:         errors.New("moov atom not found"),
			stage:       "preparation",
			wantOutcome: diagnostics.OutcomeFailed,
			wantCat:     diagnostics.ErrorInvalidSource,
		},
		{
			name:        "nil error",
			err:         nil,
			wantOutcome: diagnostics.OutcomeSucceeded,
			wantCat:     diagnostics.ErrorNone,
		},
		{
			name:        "model cutoff refusal",
			err:         &modelpolicy.Unavailable{Operation: modelpolicy.Speech},
			wantOutcome: diagnostics.OutcomeUnavailable,
			wantCat:     diagnostics.ErrorModelUnavailable,
		},
		{
			name:        "out of credits",
			err:         &audio.WhisperAPIError{StatusCode: 429, Body: `{"error":{"type":"insufficient_quota"}}`},
			wantOutcome: diagnostics.OutcomeUnavailable,
			wantCat:     diagnostics.ErrorProviderOutOfCredits,
		},
		{
			name:        "provider rate limit",
			err:         &audio.WhisperAPIError{StatusCode: 429, Body: `{"error":{"type":"rate_limit_exceeded"}}`},
			wantOutcome: diagnostics.OutcomeRetryableError,
			wantCat:     diagnostics.ErrorProviderRateLimit,
		},
		{
			name:        "provider 503",
			err:         &audio.WhisperAPIError{StatusCode: 503, Body: `upstream unavailable`},
			wantOutcome: diagnostics.OutcomeRetryableError,
			wantCat:     diagnostics.ErrorProviderServer,
		},
		{
			name:        "stopped at save",
			err:         errAudioStopped,
			stage:       "save",
			wantOutcome: diagnostics.OutcomeCancelled,
			wantCat:     diagnostics.ErrorCancelled,
		},
		{
			name:        "lease lost at save",
			err:         database.ErrUsageClaimLost,
			stage:       "save",
			wantOutcome: diagnostics.OutcomeFailed,
			wantCat:     diagnostics.ErrorLeaseLost,
		},
		{
			name:        "preparation timeout",
			err:         context.DeadlineExceeded,
			stage:       "preparation",
			wantOutcome: diagnostics.OutcomeRetryableError,
			wantCat:     diagnostics.ErrorPreparation,
		},
		{
			name:        "save rollback error",
			err:         errors.New("db rollback"),
			stage:       "save",
			wantOutcome: diagnostics.OutcomeFailed,
			wantCat:     diagnostics.ErrorSave,
		},
		{
			name:        "lease lost",
			err:         database.ErrUsageClaimLost,
			wantOutcome: diagnostics.OutcomeFailed,
			wantCat:     diagnostics.ErrorLeaseLost,
		},
		{
			name:        "cancelled",
			err:         context.Canceled,
			wantOutcome: diagnostics.OutcomeCancelled,
			wantCat:     diagnostics.ErrorCancelled,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotOutcome, gotCat := classifyAudioTimingError(tt.err, tt.stage)
			if gotOutcome != tt.wantOutcome || gotCat != tt.wantCat {
				t.Fatalf("got (%s, %s), want (%s, %s)", gotOutcome, gotCat, tt.wantOutcome, tt.wantCat)
			}
		})
	}
}

func TestClassifySummaryTimingError(t *testing.T) {
	outcome, cat := classifySummaryTimingError(&summary.ProviderError{StatusCode: 502})
	if outcome != diagnostics.OutcomeRetryableError || cat != diagnostics.ErrorProviderServer {
		t.Fatalf("got (%s, %s), want (retryable_error, provider_server_error)", outcome, cat)
	}
	creditErr := fmt.Errorf("generate audio summary: %w", &summary.ProviderError{StatusCode: http.StatusPaymentRequired})
	outcome, cat = classifySummaryTimingError(creditErr)
	if outcome != diagnostics.OutcomeUnavailable || cat != diagnostics.ErrorProviderOutOfCredits {
		t.Fatalf("summary credit refusal got (%s, %s), want (unavailable, provider_out_of_credits)", outcome, cat)
	}
	outcome, cat = classifySummaryTimingError(database.ErrSummaryLeaseLost)
	if outcome != diagnostics.OutcomeFailed || cat != diagnostics.ErrorLeaseLost {
		t.Fatalf("got (%s, %s), want (failed, lease_lost)", outcome, cat)
	}
}

func TestTranscribeChunksWithTimingsMeasuresProviderWithoutDB(t *testing.T) {
	original := http.DefaultTransport
	http.DefaultTransport = timingRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(5 * time.Millisecond)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"text":"Synthetic chunk fixture text.","duration":30,"language":"en"}`)),
		}, nil
	})
	defer func() { http.DefaultTransport = original }()

	tmpDir := t.TempDir()
	chunk1 := filepath.Join(tmpDir, "chunk1.mp3")
	chunk2 := filepath.Join(tmpDir, "chunk2.mp3")
	if err := os.WriteFile(chunk1, []byte("synthetic audio chunk one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(chunk2, []byte("synthetic audio chunk two"), 0o600); err != nil {
		t.Fatal(err)
	}

	p := NewPool(1, 1, nil, nil, nil)
	p.SetAudioTranscriber(audio.NewTranscriberWithOptions("synthetic-key", audio.TranscriberOptions{Model: "fixture-speech"}))

	results, stats, err := p.transcribeChunksWithTimings(context.Background(), "00000000-0000-0000-0000-000000000147", "fixture.mp3", []string{chunk1, chunk2}, 60, 120)
	if err != nil {
		t.Fatalf("transcribeChunksWithTimings failed: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2", len(results))
	}
	if stats.providerCalls != 2 {
		t.Fatalf("providerCalls = %d, want 2", stats.providerCalls)
	}
	if stats.providerDuration <= 0 {
		t.Fatalf("providerDuration = %v, want > 0", stats.providerDuration)
	}
	// With nil DB, checkpoint DB operations were not observed (only local hashing ran).
	if stats.checkpointObserved {
		t.Fatalf("checkpointObserved = true with nil DB, want false")
	}
}

func TestTimingRecoveredClaimAndLateRequeue(t *testing.T) {
	now := time.Unix(500, 0)
	p := &Pool{timings: diagnostics.NewAudioTimingTracker(diagnostics.AudioTimingOptions{Now: func() time.Time { return now }})}
	const id = "synthetic-recording"
	var first, second diagnostics.Attempt
	job := Job{ID: id, CreatedAt: now.Add(-time.Hour), claimedAt: now, claimNumber: 3, timing: &first}
	a := p.startTiming(job, id, diagnostics.AttemptTranscription, 3)
	a.Finish(diagnostics.AttemptUpdate{Outcome: diagnostics.OutcomeRetryableError, ErrorCategory: diagnostics.ErrorStorage})
	first.Refine(diagnostics.OutcomeRetryableError, diagnostics.ErrorNone, true)
	now = now.Add(2 * time.Second)
	job.claimNumber, job.claimedAt, job.timing = 4, now, &second
	now = now.Add(time.Second) // Looking up the row is not time spent waiting for the worker.
	b := p.startTiming(job, id, diagnostics.AttemptTranscription, 4)
	b.Finish(diagnostics.AttemptUpdate{Outcome: diagnostics.OutcomeSucceeded, Readable: true})
	first.Refine(diagnostics.OutcomeFailed, diagnostics.ErrorLeaseLost, false)
	second.Refine(diagnostics.OutcomeCancelled, diagnostics.ErrorCancelled, false)
	tr, ok := p.timings.Get(id)
	if !ok || tr.FirstAttemptOutcome != diagnostics.OutcomeUnknown || tr.EventualOutcome != diagnostics.OutcomeSucceeded || tr.AttemptCount != 4 ||
		tr.Attempts[0].Stages.Queue.Status != diagnostics.StageUnknown || tr.AcceptanceToReadable.Status != diagnostics.StageUnknown ||
		tr.Stages.Queue.DurationMS == nil || *tr.Stages.Queue.DurationMS != 2000 {
		t.Fatalf("bad recovered retry: %+v", tr)
	}
}

func TestTimingCheckpointFailureBeforeDispatch(t *testing.T) {
	p := NewPool(1, 1, nil, nil, nil)
	_, stats, err := p.transcribeChunksWithTimings(context.Background(), "fixture", "recording.mp3", []string{filepath.Join(t.TempDir(), "missing.mp3")}, 60, 60)
	_, cat := classifyAudioTimingError(err, "provider")
	if cat != diagnostics.ErrorCheckpoint || !stats.checkpointObserved || stats.providerCalls != 0 {
		t.Fatalf("error=%v category=%v stats=%+v", err, cat, stats)
	}
}

func TestTimingAdmissionRefusal(t *testing.T) {
	p := NewPool(1, 1, nil, nil, nil)
	p.SetAudioTranscriber(audio.NewTranscriberWithOptions("synthetic-key", audio.TranscriberOptions{Model: "fixture-speech"}))
	path := filepath.Join(t.TempDir(), "fixture.mp3")
	if err := os.WriteFile(path, []byte("synthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := modelpolicy.WithReservation(context.Background(), func(context.Context) error {
		return newPublicAudioError("Monthly transcription limit reached. Try again next month.")
	})
	_, err := p.transcribeMeasured(ctx, path, "fixture.mp3", func(time.Duration) {
		t.Error("refused dispatch counted as a provider call")
	})
	if _, cat := classifyAudioTimingError(err, "provider"); cat != diagnostics.ErrorUsageCap {
		t.Fatalf("admission refusal = %v, category = %v", err, cat)
	}
}

func TestTimingDisabledAutomaticSummary(t *testing.T) {
	db := backfillDB(t)
	user, id := uuid.NewString(), uuid.NewString()
	if _, err := db.Exec(`INSERT INTO users(id,email,password_hash) VALUES($1,$2,'unused')`, user, user+"@example.invalid"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec("DELETE FROM audio_transcriptions WHERE id=$1", id)
		_, _ = db.Exec("DELETE FROM processing_preferences WHERE user_id=$1", user)
		_, _ = db.Exec("DELETE FROM users WHERE id=$1", user)
	})
	if _, err := db.Exec(`INSERT INTO processing_preferences(user_id,automatic_summaries) VALUES($1,false)`, user); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO audio_transcriptions(id,filename,original_name,status,user_id,transcript_text)
		VALUES($1,'fixture.mp3','Fixture','completed',$2,'Synthetic transcript')`, id, user); err != nil {
		t.Fatal(err)
	}
	p := NewPool(1, 1, db, nil, nil)
	defer p.Stop()
	payload, err := json.Marshal(AudioSummaryPayload{AudioID: id, Automatic: true, TitleOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := runAudioSummaryFixture(t, p, id, payload); err != nil {
		t.Fatal(err)
	}
	tr, ok := p.timings.Get(id)
	if !ok || tr.SummaryAttemptCount != 0 || tr.SummaryEventualOutcome != diagnostics.OutcomeSkipped ||
		tr.Stages.Summary.Status != diagnostics.StageOmitted || tr.AcceptanceToSummary.Status != diagnostics.StageOmitted {
		t.Fatalf("disabled summary timing: %+v", tr)
	}

	// The preference can also change after an automatic job was queued.
	// Replay its original payload as a title retry after the first skip.
	if _, err := db.Exec("UPDATE audio_transcriptions SET summary_status='pending' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	payload, err = json.Marshal(AudioSummaryPayload{AudioID: id, Automatic: true})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := runAudioSummaryFixture(t, p, id, payload); err != nil {
			t.Fatal(err)
		}
	}
	tr, ok = p.timings.Get(id)
	if !ok || tr.SummaryAttemptCount != 1 || tr.SummaryEventualOutcome != diagnostics.OutcomeSkipped {
		t.Fatalf("title retry changed skipped summary: %+v", tr)
	}
}
