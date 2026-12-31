package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/transcriptformat"
)

type dispatchTestTransport func(*http.Request) (*http.Response, error)

func (f dispatchTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	return f(r)
}

type formatterEchoTransport func(*http.Request) (*http.Response, error)

func (f formatterEchoTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestWhisperRetryBackoffBlockedOnLeaseLossBeforeHeartbeat(t *testing.T) {
	var httpCalls atomic.Int32
	var leaseActive atomic.Bool
	leaseActive.Store(true)
	var reserveCalls atomic.Int32
	var refundCalls atomic.Int32

	original := http.DefaultTransport
	http.DefaultTransport = dispatchTestTransport(func(req *http.Request) (*http.Response, error) {
		n := httpCalls.Add(1)
		if n == 1 {
			// Simulate Stop/Delete occurring during retry backoff before heartbeat notices.
			leaseActive.Store(false)
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"temporary"}}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"text":"should never dispatch","language":"en","duration":1}`)),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })

	p := NewPool(1, 1, nil, nil, nil)
	transcriber := audio.NewTranscriber("synthetic-test-key")
	transcriber.Policy.Now = func() time.Time { return time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) }
	p.SetAudioTranscriber(transcriber)

	audioFile := filepath.Join(t.TempDir(), "retry-lease.mp3")
	if err := os.WriteFile(audioFile, []byte("synthetic audio bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := modelpolicy.WithDispatchGuard(context.Background(), func(context.Context) error {
		if !leaseActive.Load() {
			return database.ErrJobLeaseLost
		}
		return nil
	})
	ctx = modelpolicy.WithReservation(ctx, func(c context.Context) error {
		reserveCalls.Add(1)
		modelpolicy.OnRefusal(c, func(context.Context) error {
			refundCalls.Add(1)
			return nil
		})
		return nil
	})

	_, err := p.transcribeFileWithRetry(ctx, audioFile, "retry-lease.mp3", 3, nil)
	if !errors.Is(err, database.ErrJobLeaseLost) {
		t.Fatalf("transcribeFileWithRetry err = %v, want ErrJobLeaseLost", err)
	}
	if httpCalls.Load() != 1 {
		t.Fatalf("httpCalls = %d, want 1 (retry must not dispatch after lease loss)", httpCalls.Load())
	}
	if reserveCalls.Load() != 1 {
		t.Fatalf("reserveCalls = %d, want 1", reserveCalls.Load())
	}
	if refundCalls.Load() != 0 {
		t.Fatalf("refundCalls = %d, want 0 (already-dispatched attempt must not be refunded)", refundCalls.Load())
	}
}

func TestWhisperChunksBlockedOnLeaseLossBetweenAndParallelChunks(t *testing.T) {
	for _, tc := range []struct {
		name        string
		concurrency int
	}{
		{name: "sequential_between_chunks", concurrency: 1},
		{name: "parallel_chunks", concurrency: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var httpCalls atomic.Int32
			var leaseActive atomic.Bool
			leaseActive.Store(true)
			var reserveCalls atomic.Int32
			var refundCalls atomic.Int32

			original := http.DefaultTransport
			http.DefaultTransport = dispatchTestTransport(func(req *http.Request) (*http.Response, error) {
				n := httpCalls.Add(1)
				if n == 1 {
					// Lease lost while chunk 0 is in flight / between chunks.
					leaseActive.Store(false)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"text":"Synthetic chunk words spoken clearly.","language":"en","duration":5}`)),
				}, nil
			})
			t.Cleanup(func() { http.DefaultTransport = original })

			p := NewPool(1, 1, nil, nil, nil)
			p.chunkConcurrency = tc.concurrency
			transcriber := audio.NewTranscriber("synthetic-test-key")
			transcriber.Policy.Now = func() time.Time { return time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) }
			p.SetAudioTranscriber(transcriber)

			dir := t.TempDir()
			var paths []string
			for i := 0; i < 4; i++ {
				path := filepath.Join(dir, "chunk-"+string(rune('a'+i))+".mp3")
				if err := os.WriteFile(path, []byte("synthetic chunk "+string(rune('0'+i))), 0o600); err != nil {
					t.Fatal(err)
				}
				paths = append(paths, path)
			}

			ctx := modelpolicy.WithDispatchGuard(context.Background(), func(context.Context) error {
				if !leaseActive.Load() {
					return database.ErrJobLeaseLost
				}
				return nil
			})
			ctx = modelpolicy.WithReservation(ctx, func(c context.Context) error {
				reserveCalls.Add(1)
				modelpolicy.OnRefusal(c, func(context.Context) error {
					refundCalls.Add(1)
					return nil
				})
				return nil
			})

			_, err := p.transcribeChunks(ctx, "audio-1", "meeting.m4a", paths, 60, 240)
			if !errors.Is(err, database.ErrJobLeaseLost) {
				t.Fatalf("transcribeChunks err = %v, want ErrJobLeaseLost", err)
			}
			if tc.concurrency == 1 && httpCalls.Load() != 1 {
				t.Fatalf("sequential httpCalls = %d, want 1", httpCalls.Load())
			}
			if tc.concurrency > 1 && httpCalls.Load() >= int32(len(paths)) {
				t.Fatalf("parallel httpCalls = %d, want < %d (later chunks must not dispatch after lease loss)", httpCalls.Load(), len(paths))
			}
			if reserveCalls.Load() != 1 {
				t.Fatalf("reserveCalls = %d, want 1", reserveCalls.Load())
			}
			if refundCalls.Load() != 0 {
				t.Fatalf("refundCalls = %d, want 0", refundCalls.Load())
			}
		})
	}
}

func TestDispatchLeaseCancellationStopsBeforeGuardAndNetwork(t *testing.T) {
	var httpCalls atomic.Int32
	var guardCalls atomic.Int32

	original := http.DefaultTransport
	http.DefaultTransport = dispatchTestTransport(func(req *http.Request) (*http.Response, error) {
		httpCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"text":"never","language":"en","duration":1}`)),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })

	p := NewPool(1, 1, nil, nil, nil)
	transcriber := audio.NewTranscriber("synthetic-test-key")
	transcriber.Policy.Now = func() time.Time { return time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) }
	p.SetAudioTranscriber(transcriber)

	audioFile := filepath.Join(t.TempDir(), "cancelled.mp3")
	if err := os.WriteFile(audioFile, []byte("synthetic audio"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ctx = modelpolicy.WithDispatchGuard(ctx, func(context.Context) error {
		guardCalls.Add(1)
		return nil
	})

	_, err := p.transcribeFileWithRetry(ctx, audioFile, "cancelled.mp3", 2, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if guardCalls.Load() != 0 || httpCalls.Load() != 0 {
		t.Fatalf("guardCalls=%d httpCalls=%d, want 0, 0", guardCalls.Load(), httpCalls.Load())
	}
}

func TestDirectNonWorkerProviderTrafficUnblockedWithoutDispatchGuard(t *testing.T) {
	var openRouterCalls atomic.Int32
	var openAICalls atomic.Int32
	var reserveCalls atomic.Int32

	original := http.DefaultTransport
	http.DefaultTransport = dispatchTestTransport(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Host, "openrouter.ai") {
			openRouterCalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"unavailable"}}`)),
			}, nil
		}
		openAICalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"Direct answer."}}],"model":"fixture/direct"}`)),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })

	svc := summary.New("synthetic-or-key", "fixture/primary")
	svc.WithOpenAIFallback("synthetic-oa-key", "fixture/fallback")
	svc.Policy.Now = func() time.Time { return time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) }

	// Direct non-worker request: reservation only, no worker dispatch guard.
	ctx := modelpolicy.WithReservation(context.Background(), func(context.Context) error {
		reserveCalls.Add(1)
		return nil
	})
	answer, _, err := svc.ChatTranscript(ctx, "recording", "Synthetic transcript.", []summary.ChatMessage{{Role: "user", Content: "Hi"}}, "")
	if err != nil {
		t.Fatalf("direct ChatTranscript failed: %v", err)
	}
	if answer != "Direct answer." {
		t.Fatalf("answer = %q, want %q", answer, "Direct answer.")
	}
	if openRouterCalls.Load() != 1 || openAICalls.Load() != 1 || reserveCalls.Load() != 1 {
		t.Fatalf("calls openrouter=%d openai=%d reserve=%d, want 1, 1, 1", openRouterCalls.Load(), openAICalls.Load(), reserveCalls.Load())
	}
}

func TestSummaryFallbackAndRetryBlockedOnLeaseLoss(t *testing.T) {
	t.Run("openrouter_to_openai_fallback", func(t *testing.T) {
		var openRouterCalls atomic.Int32
		var openAICalls atomic.Int32
		var leaseActive atomic.Bool
		leaseActive.Store(true)
		var reserveCalls atomic.Int32
		var refundCalls atomic.Int32

		original := http.DefaultTransport
		http.DefaultTransport = dispatchTestTransport(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Host, "openrouter.ai") {
				openRouterCalls.Add(1)
				leaseActive.Store(false)
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"unavailable"}}`)),
				}, nil
			}
			openAICalls.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"should not run"}}],"model":"fixture/fallback"}`)),
			}, nil
		})
		t.Cleanup(func() { http.DefaultTransport = original })

		svc := summary.New("synthetic-or-key", "fixture/primary")
		svc.WithOpenAIFallback("synthetic-oa-key", "fixture/fallback")
		svc.Policy.Now = func() time.Time { return time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) }

		ctx := modelpolicy.WithDispatchGuard(context.Background(), func(context.Context) error {
			if !leaseActive.Load() {
				return database.ErrJobLeaseLost
			}
			return nil
		})
		ctx = modelpolicy.WithReservation(ctx, func(c context.Context) error {
			reserveCalls.Add(1)
			modelpolicy.OnRefusal(c, func(context.Context) error {
				refundCalls.Add(1)
				return nil
			})
			return nil
		})

		_, _, err := svc.ChatTranscript(ctx, "recording", "Synthetic transcript.", []summary.ChatMessage{{Role: "user", Content: "Title?"}}, "")
		if !errors.Is(err, database.ErrJobLeaseLost) {
			t.Fatalf("ChatTranscript err = %v, want ErrJobLeaseLost", err)
		}
		if openRouterCalls.Load() != 1 || openAICalls.Load() != 0 {
			t.Fatalf("calls openrouter=%d openai=%d, want 1, 0", openRouterCalls.Load(), openAICalls.Load())
		}
		if reserveCalls.Load() != 1 || refundCalls.Load() != 0 {
			t.Fatalf("reserve=%d refund=%d, want 1, 0", reserveCalls.Load(), refundCalls.Load())
		}
	})

	t.Run("second_summary_attempt_on_same_dispatch_ctx", func(t *testing.T) {
		var calls atomic.Int32
		var leaseActive atomic.Bool
		leaseActive.Store(true)
		var reserveCalls atomic.Int32
		var refundCalls atomic.Int32

		original := http.DefaultTransport
		http.DefaultTransport = dispatchTestTransport(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			leaseActive.Store(false)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"First reply"}}],"model":"fixture/primary"}`)),
			}, nil
		})
		t.Cleanup(func() { http.DefaultTransport = original })

		svc := summary.New("synthetic-or-key", "fixture/primary")
		svc.Policy.Now = func() time.Time { return time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) }

		ctx := modelpolicy.WithDispatchGuard(context.Background(), func(context.Context) error {
			if !leaseActive.Load() {
				return database.ErrJobLeaseLost
			}
			return nil
		})
		ctx = modelpolicy.WithReservation(ctx, func(c context.Context) error {
			reserveCalls.Add(1)
			modelpolicy.OnRefusal(c, func(context.Context) error {
				refundCalls.Add(1)
				return nil
			})
			return nil
		})

		if _, _, err := svc.ChatTranscript(ctx, "recording", "Synthetic transcript.", []summary.ChatMessage{{Role: "user", Content: "First"}}, ""); err != nil {
			t.Fatalf("first call err = %v", err)
		}
		if _, _, err := svc.ChatTranscript(ctx, "recording", "Synthetic transcript.", []summary.ChatMessage{{Role: "user", Content: "Retry"}}, ""); !errors.Is(err, database.ErrJobLeaseLost) {
			t.Fatalf("second call err = %v, want ErrJobLeaseLost", err)
		}
		if calls.Load() != 1 || reserveCalls.Load() != 1 || refundCalls.Load() != 0 {
			t.Fatalf("calls=%d reserve=%d refund=%d, want 1, 1, 0", calls.Load(), reserveCalls.Load(), refundCalls.Load())
		}
	})
}

func TestFormatterMultiChunkBlockedOnLeaseLoss(t *testing.T) {
	var calls atomic.Int32
	var leaseActive atomic.Bool
	leaseActive.Store(true)
	var reserveCalls atomic.Int32
	var refundCalls atomic.Int32

	// Build a synthetic transcript long enough to split into 2 formatting chunks.
	longText := strings.Repeat("word ", 5000)

	original := http.DefaultTransport
	http.DefaultTransport = formatterEchoTransport(func(req *http.Request) (*http.Response, error) {
		bodyBytes, _ := io.ReadAll(req.Body)
		_ = req.Body.Close()
		var payload struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(bodyBytes, &payload)
		chunkText := ""
		for _, m := range payload.Messages {
			if m.Role == "user" {
				chunkText = m.Content
			}
		}
		n := calls.Add(1)
		if n == 1 {
			leaseActive.Store(false)
		}
		inner, _ := json.Marshal(map[string]string{"text": chunkText})
		outer, _ := json.Marshal(map[string]any{
			"model": "fixture/formatter",
			"choices": []map[string]any{
				{"message": map[string]string{"content": string(inner)}},
			},
		})
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(string(outer))),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })

	formatter := transcriptformat.New("synthetic-key", "fixture/formatter")
	formatter.Policy.Now = func() time.Time { return time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) }

	ctx := modelpolicy.WithDispatchGuard(context.Background(), func(context.Context) error {
		if !leaseActive.Load() {
			return database.ErrJobLeaseLost
		}
		return nil
	})
	ctx = modelpolicy.WithReservation(ctx, func(c context.Context) error {
		reserveCalls.Add(1)
		modelpolicy.OnRefusal(c, func(context.Context) error {
			refundCalls.Add(1)
			return nil
		})
		return nil
	})

	_, err := formatter.Format(ctx, longText)
	if !errors.Is(err, database.ErrJobLeaseLost) {
		t.Fatalf("Format err = %v, want ErrJobLeaseLost", err)
	}
	if calls.Load() != 1 || reserveCalls.Load() != 1 || refundCalls.Load() != 0 {
		t.Fatalf("calls=%d reserve=%d refund=%d, want 1, 1, 0", calls.Load(), reserveCalls.Load(), refundCalls.Load())
	}
}
