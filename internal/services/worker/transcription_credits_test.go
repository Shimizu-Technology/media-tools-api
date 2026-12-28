package worker

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
)

const noCreditsBody = `{"error":{"message":"You have no credits remaining. Add credits at https://platform.openai.com/settings/organization/billing/.","type":"insufficient_quota","param":null,"code":"credit_balance_exhausted"}}`

// One chunk learns the credits are gone while an earlier one is still in flight. The
// canceled chunk used to be reported instead, which looks temporary, so the whole job
// ran again and again.
func TestOutOfCreditsStopsTheJobAndSaysSo(t *testing.T) {
	var calls atomic.Int64
	inFlight := make(chan struct{})
	original := http.DefaultTransport
	http.DefaultTransport = checkpointTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "slow chunk") {
			close(inFlight)
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		<-inFlight
		return &http.Response{
			StatusCode: http.StatusTooManyRequests, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(noCreditsBody)),
		}, nil
	})
	defer func() { http.DefaultTransport = original }()

	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "1.mp3"), filepath.Join(dir, "2.mp3")}
	for i, content := range []string{"slow chunk", "refused chunk"} {
		if err := os.WriteFile(paths[i], []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	p := NewPool(1, 1, nil, nil, nil)
	p.chunkConcurrency = 2
	p.SetAudioTranscriber(audio.NewTranscriber("fake-key"))
	_, err := p.transcribeChunks(context.Background(), "audio", "meeting.m4a", paths, 60, 120)
	if err == nil {
		t.Fatal("expected an error")
	}
	if isRetryableError(err) {
		t.Fatalf("running out of credits must not be retried: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("provider calls=%d, want one per chunk", got)
	}
	message := publicAudioFailureMessage(err)
	if message != outOfCreditsMessage {
		t.Fatalf("message=%q", message)
	}
	for _, private := range []string{"openai", "billing", "http"} {
		if strings.Contains(strings.ToLower(message), private) {
			t.Fatalf("message leaks %q: %s", private, message)
		}
	}
}

func TestOrdinaryRateLimitIsStillRetried(t *testing.T) {
	err := &audio.WhisperAPIError{StatusCode: 429, Body: `{"error":{"type":"requests","code":"rate_limit_exceeded"}}`}
	if !isRetryableError(err) {
		t.Fatal("a rate limit is temporary")
	}
	if got := publicAudioFailureMessage(err); got != genericAudioFailureMessage {
		t.Fatalf("message=%q", got)
	}
}
