package worker

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
)

const noCreditsBody = `{"error":{"message":"You have no credits remaining. Add credits at https://platform.openai.com/settings/organization/billing/.","type":"insufficient_quota","param":null,"code":"credit_balance_exhausted"}}`

func noCreditsResponse() *http.Response {
	return &http.Response{
		StatusCode: http.StatusTooManyRequests, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(noCreditsBody)),
	}
}

// One chunk learns the credits are gone while an earlier one is still in flight. The
// canceled chunk used to be reported instead, which looks temporary, so the whole job
// ran again and again.
func TestOutOfCreditsStopsTheJobAndSaysSo(t *testing.T) {
	// The bubble's clock skips the waits between attempts.
	synctest.Test(t, testOutOfCreditsStopsTheJobAndSaysSo)
}

func testOutOfCreditsStopsTheJobAndSaysSo(t *testing.T) {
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
		return noCreditsResponse(), nil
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
	p.SetAudioTranscriber(audio.NewTranscriberWithOptions("fake-key", audio.TranscriberOptions{Model: "fixture-speech"}))
	_, err := p.transcribeChunks(context.Background(), "audio", "meeting.m4a", paths, 60, 120)
	if err == nil {
		t.Fatal("expected an error")
	}
	if isRetryableError(err) {
		t.Fatalf("running out of credits must not be retried: %v", err)
	}
	if got := calls.Load(); got != 5 {
		t.Fatalf("provider calls=%d, want one for the slow chunk and four for the refused one", got)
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

// Seen in production for four minutes after credits were added.
func TestAStrayRefusalAfterAddingCreditsDoesNotEndTheJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		original := http.DefaultTransport
		http.DefaultTransport = checkpointTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			_, _ = io.Copy(io.Discard, r.Body)
			if calls == 1 {
				return noCreditsResponse(), nil
			}
			return &http.Response{
				StatusCode: http.StatusOK, Header: make(http.Header),
				Body: io.NopCloser(strings.NewReader(`{"text":"Please call tomorrow.","duration":60,"language":"en"}`)),
			}, nil
		})
		defer func() { http.DefaultTransport = original }()
		path := filepath.Join(t.TempDir(), "1.mp3")
		if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
			t.Fatal(err)
		}
		p := NewPool(1, 1, nil, nil, nil)
		p.SetAudioTranscriber(audio.NewTranscriberWithOptions("fake-key", audio.TranscriberOptions{Model: "fixture-speech"}))
		var elapsed time.Duration
		var observed int
		result, err := p.transcribeMeasured(context.Background(), path, "meeting.m4a", func(d time.Duration) { observed++; elapsed += d })
		if observed != 2 || elapsed >= time.Second {
			t.Fatalf("measured %d calls in %v, want both calls without the one-second backoff", observed, elapsed)
		}
		if err != nil || result.Text != "Please call tomorrow." {
			t.Fatalf("result=%v err=%v", result, err)
		}
	})
}

func TestTheDecidingChunkFailureDoesNotDependOnOrder(t *testing.T) {
	noCredits := fmt.Errorf("chunk: %w", &audio.WhisperAPIError{StatusCode: 429, Body: noCreditsBody})
	temporary := fmt.Errorf("chunk: %w", &audio.WhisperAPIError{StatusCode: 503})
	rejected := fmt.Errorf("chunk: %w", &audio.WhisperAPIError{StatusCode: 400})
	canceled := fmt.Errorf("chunk: %w", context.Canceled)
	for name, tc := range map[string]struct{ deciding, other error }{
		"no credits over temporary": {noCredits, temporary},
		"no credits over rejected":  {noCredits, rejected},
		"no credits over canceled":  {noCredits, canceled},
		"temporary over rejected":   {temporary, rejected},
		"temporary over canceled":   {temporary, canceled},
		"rejected over canceled":    {rejected, canceled},
	} {
		for _, results := range [][]chunkTranscription{
			{{Err: tc.deciding}, {}, {Err: tc.other}},
			{{Err: tc.other}, {}, {Err: tc.deciding}},
		} {
			if got := chunkFailure(results); got != tc.deciding {
				t.Errorf("%s: got %v", name, got)
			}
		}
	}
	if err := chunkFailure([]chunkTranscription{{}, {}}); err != nil {
		t.Errorf("no failure: got %v", err)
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
