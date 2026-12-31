package worker

import (
	"context"
	"errors"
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
