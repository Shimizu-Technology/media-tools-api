package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/diagnostics"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
)

// failJob runs one claimed job that fails with err and returns the message saved
// for its owner. The pool has no database, so a job sent back to the queue
// instead of being failed would panic.
func failJob(t *testing.T, jobType JobType, err error, maxAttempts int) (saved string, events []recordedWebhook) {
	t.Helper()
	pool := NewPool(1, 1, nil, nil, nil)
	t.Cleanup(pool.Stop)
	pool.notifyWebhook = func(event string, userID, keyID *string, data interface{}) {
		events = append(events, recordedWebhook{event: event, data: data})
	}
	pool.dispatchOverride = func(Job) error { return err }
	pool.failBackgroundJob = func(_ context.Context, _ database.JobLease, message string) (database.FailedJobResult, error) {
		saved = message
		return database.FailedJobResult{Changed: true, Transcript: &models.Transcript{
			ID: "resource", UserID: strPtr("owner"), Status: models.StatusFailed, ErrorMessage: message,
		}}, nil
	}
	claimed := newClaimedJob(pool, jobType, "job", "resource", "token", nil)
	claimed.MaxAttempts = maxAttempts
	pool.runClaimedJob(0, claimed)
	return saved, events
}

func TestSummaryOutOfCreditsOnBothProvidersIsNotRetried(t *testing.T) {
	original := http.DefaultTransport
	http.DefaultTransport = checkpointTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() == "api.openai.com" {
			return noCreditsResponse(), nil
		}
		return &http.Response{StatusCode: http.StatusPaymentRequired, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":402}}`))}, nil
	})
	defer func() { http.DefaultTransport = original }()
	service := summary.New("fake-key", "fixture/primary").WithOpenAIFallback("fake-key", "fixture-fallback")
	_, err := service.Summarize(context.Background(), "Synthetic words.", summary.Options{})
	err = fmt.Errorf("generate summary: %w", err)

	if isRetryableError(err) {
		t.Fatalf("running out of credits must not be retried: %v", err)
	}
	if outcome, category := classifySummaryTimingError(err); outcome != diagnostics.OutcomeUnavailable || category != diagnostics.ErrorProviderOutOfCredits {
		t.Fatalf("classified as (%s, %s)", outcome, category)
	}
	if saved, _ := failJob(t, JobAudioSummary, err, 3); !strings.Contains(saved, "run out of AI credits") {
		t.Fatalf("saved message = %q", saved)
	}

	rateLimit := &summary.ProviderError{StatusCode: http.StatusTooManyRequests, ErrorType: "requests", Code: "rate_limit_exceeded"}
	if _, category := classifySummaryTimingError(rateLimit); !isRetryableError(rateLimit) || category != diagnostics.ErrorProviderRateLimit {
		t.Fatal("a rate limit is temporary")
	}
}

// OpenRouter sends this 402 while other requests hold the budget, and says how
// long to wait. The job goes back to the queue for that long.
func TestSummaryWaitsForOpenRouterRequestsInFlight(t *testing.T) {
	original := http.DefaultTransport
	http.DefaultTransport = checkpointTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusPaymentRequired, Header: http.Header{"Retry-After": {"60"}}, Body: io.NopCloser(strings.NewReader(
			`{"error":{"code":402,"message":"x","metadata":{"reason":"in_flight_budget_exhausted","limit_source":"openrouter_in_flight_budget"}}}`))}, nil
	})
	defer func() { http.DefaultTransport = original }()
	_, err := summary.New("fake-key", "fixture/primary").Summarize(context.Background(), "Synthetic words.", summary.Options{})
	var provider *summary.ProviderError
	if !errors.As(err, &provider) || !isRetryableError(err) || provider.RetryAfter != time.Minute {
		t.Fatalf("err = %#v, want a retry after one minute", err)
	}
	if message := summary.PublicErrorMessage(err); strings.Contains(message, "credits") {
		t.Fatalf("message = %q", message)
	}
}

func TestVideoFailuresAreSavedInPlainLanguage(t *testing.T) {
	whisper := func(status int, body string) error {
		return fmt.Errorf("extraction failed: %w", fmt.Errorf("Whisper transcription failed: %w", &audio.WhisperAPIError{StatusCode: status, Body: body}))
	}
	refused := &modelpolicy.Unavailable{Operation: modelpolicy.Speech}
	for name, tc := range map[string]struct {
		err         error
		want        string
		maxAttempts int
	}{
		"out of credits":     {whisper(429, noCreditsBody), videoOutOfCreditsMessage, 3},
		"audio refused":      {whisper(400, `{"error":{"message":"See https://platform.openai.com/docs"}}`), videoSpeechFailureMessage, 3},
		"no transcription":   {fmt.Errorf("extraction failed: %w", audio.ErrNoTranscription), videoSpeechFailureMessage, 3},
		"speech unavailable": {fmt.Errorf("extraction failed: %w", refused), refused.Error(), 3},
		"over the limit":     {fmt.Errorf("extraction failed: %w", database.ErrMonthlyUsageCap), videoUsageCapMessage, 3},
		"yt-dlp output": {
			errors.New("extraction failed: yt-dlp metadata failed: ERROR: see https://github.com/yt-dlp. Configure YT_DLP_COOKIES_FILE"),
			genericVideoFailureMessage, 3,
		},
		// Retried until the last attempt, which is the one that saves a message.
		"provider outage": {whisper(503, `{"error":{"message":"https://status.openai.com"}}`), videoTemporaryFailureMessage, 1},
		"rate limit":      {whisper(429, `{"error":{"code":"rate_limit_exceeded"}}`), videoTemporaryFailureMessage, 1},
	} {
		t.Run(name, func(t *testing.T) {
			saved, events := failJob(t, JobTranscriptExtraction, tc.err, tc.maxAttempts)
			if saved != tc.want {
				t.Errorf("saved message = %q, want %q", saved, tc.want)
			}
			if len(events) != 1 || events[0].event != "transcript.failed" {
				t.Fatalf("events = %+v, want one transcript.failed", events)
			}
			sent := events[0].data.(*models.Transcript).ErrorMessage
			for _, text := range []string{saved, sent} {
				for _, private := range []string{"http", "openai", "billing", "whisper", "yt-dlp", "cookies", "{", "status"} {
					if strings.Contains(strings.ToLower(text), private) {
						t.Errorf("message leaks %q: %s", private, text)
					}
				}
			}
		})
	}
}
