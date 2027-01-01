package worker

import (
	"context"
	"errors"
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
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
)

func TestWhisperRetryBackoffStopsDispatchAfterCancelAudioBeforeHeartbeat(t *testing.T) {
	db := backfillDB(t)
	ctx := context.Background()

	var userID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO users (email, password_hash)
		VALUES (gen_random_uuid()::text || '@dispatch-retry.test', 'unused')
		RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), `DELETE FROM users WHERE id = $1`, userID); err != nil {
			t.Errorf("clean up user: %v", err)
		}
	})
	if err := db.EnsureUsagePolicy(ctx, userID, 300, 100, "", ""); err != nil {
		t.Fatal(err)
	}

	var audioID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO audio_transcriptions (filename, original_name, status, user_id)
		VALUES ($1, 'Stop during retry.wav', 'pending', $2)
		RETURNING id`, uuid.NewString()+".wav", userID).Scan(&audioID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id = $1`, audioID); err != nil {
			t.Errorf("clean up job: %v", err)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM audio_transcriptions WHERE id = $1`, audioID); err != nil {
			t.Errorf("clean up recording: %v", err)
		}
	})

	var jobID, leaseToken string
	if err := db.QueryRowContext(ctx, `
		UPDATE background_jobs
		SET status = 'running',
		    locked_by = 'worker/retry-a',
		    locked_at = NOW(),
		    lease_expires_at = clock_timestamp() + INTERVAL '5 minutes',
		    lease_token = gen_random_uuid()
		WHERE job_type = 'audio_transcription' AND resource_id = $1
		RETURNING id, lease_token::text`, audioID).Scan(&jobID, &leaseToken); err != nil {
		t.Fatal(err)
	}

	var httpCalls atomic.Int32
	original := http.DefaultTransport
	http.DefaultTransport = dispatchTestTransport(func(req *http.Request) (*http.Response, error) {
		n := httpCalls.Add(1)
		if n == 1 {
			// User clicks Stop during Whisper retry backoff while worker ctx is still live.
			if _, err := db.CancelAudioTranscriptionForActor(ctx, audioID, &userID, nil, "Stopped by user"); err != nil {
				t.Errorf("CancelAudioTranscriptionForActor: %v", err)
			}
			return &http.Response{
				StatusCode: http.StatusServiceUnavailable,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"error":{"message":"temporary"}}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"text":"stale retry","language":"en","duration":1}`)),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })

	pool := NewPool(1, 1, db, nil, nil)
	defer pool.cancel()
	transcriber := audio.NewTranscriber("synthetic-test-key")
	transcriber.Policy.Now = func() time.Time { return time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) }
	pool.SetAudioTranscriber(transcriber)

	job := Job{
		QueueID:    jobID,
		ID:         audioID,
		leaseOwner: "worker/retry-a",
		leaseToken: leaseToken,
	}
	audioPath := filepath.Join(t.TempDir(), "retry-stop.wav")
	writeSyntheticWAV(t, audioPath)

	dispatchCtx := modelpolicy.WithReservation(pool.dispatchContext(ctx, job), func(c context.Context) error {
		return db.ReserveTranscriptionDuration(c, &userID, nil, audioID, 10, pool.usageDefaults)
	})

	_, err := pool.transcribeFileWithRetry(dispatchCtx, audioPath, "retry-stop.wav", 3, nil)
	if !errors.Is(err, database.ErrJobLeaseLost) {
		t.Fatalf("transcribeFileWithRetry err = %v, want ErrJobLeaseLost", err)
	}
	if httpCalls.Load() != 1 {
		t.Fatalf("httpCalls = %d, want 1", httpCalls.Load())
	}
	usage, err := db.AccountUsage(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if usage.TranscriptionSeconds != 10 {
		t.Fatalf("TranscriptionSeconds = %d, want 10 (already-dispatched attempt must not be refunded)", usage.TranscriptionSeconds)
	}
}

func TestWhisperChunksStopDispatchAfterCancelAudioBeforeHeartbeat(t *testing.T) {
	db := backfillDB(t)
	ctx := context.Background()

	var userID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO users (email, password_hash)
		VALUES (gen_random_uuid()::text || '@dispatch-chunk.test', 'unused')
		RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), `DELETE FROM users WHERE id = $1`, userID); err != nil {
			t.Errorf("clean up user: %v", err)
		}
	})
	if err := db.EnsureUsagePolicy(ctx, userID, 300, 100, "", ""); err != nil {
		t.Fatal(err)
	}

	var audioID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO audio_transcriptions (filename, original_name, status, user_id)
		VALUES ($1, 'Stop between chunks.wav', 'pending', $2)
		RETURNING id`, uuid.NewString()+".wav", userID).Scan(&audioID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id = $1`, audioID); err != nil {
			t.Errorf("clean up job: %v", err)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM audio_transcriptions WHERE id = $1`, audioID); err != nil {
			t.Errorf("clean up recording: %v", err)
		}
	})

	var jobID, leaseToken string
	if err := db.QueryRowContext(ctx, `
		UPDATE background_jobs
		SET status = 'running',
		    locked_by = 'worker/chunk-a',
		    locked_at = NOW(),
		    lease_expires_at = clock_timestamp() + INTERVAL '5 minutes',
		    lease_token = gen_random_uuid()
		WHERE job_type = 'audio_transcription' AND resource_id = $1
		RETURNING id, lease_token::text`, audioID).Scan(&jobID, &leaseToken); err != nil {
		t.Fatal(err)
	}

	var httpCalls atomic.Int32
	original := http.DefaultTransport
	http.DefaultTransport = dispatchTestTransport(func(req *http.Request) (*http.Response, error) {
		httpCalls.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"text":"Synthetic chunk words spoken clearly.","language":"en","duration":5}`)),
		}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })

	pool := NewPool(1, 1, db, nil, nil)
	defer pool.cancel()
	pool.chunkConcurrency = 1
	transcriber := audio.NewTranscriber("synthetic-test-key")
	transcriber.Policy.Now = func() time.Time { return time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) }
	pool.SetAudioTranscriber(transcriber)

	job := Job{
		QueueID:    jobID,
		ID:         audioID,
		leaseOwner: "worker/chunk-a",
		leaseToken: leaseToken,
	}
	dir := t.TempDir()
	chunk1 := filepath.Join(dir, "chunk-1.mp3")
	chunk2 := filepath.Join(dir, "chunk-2.mp3")
	if err := os.WriteFile(chunk1, []byte("chunk-1-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(chunk2, []byte("chunk-2-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	dispatchCtx := modelpolicy.WithReservation(pool.dispatchContext(ctx, job), func(c context.Context) error {
		return db.ReserveTranscriptionDuration(c, &userID, nil, audioID, 15, pool.usageDefaults)
	})

	// Chunk 1 reserves once and completes normally while the lease is live.
	if _, _, err := pool.transcribeChunksWithLeaseAndTimings(dispatchCtx, job.lease(), audioID, "Stop between chunks.wav", []string{chunk1}, fixtureFingerprint(pool, 60), 120); err != nil {
		t.Fatalf("chunk 1 failed: %v", err)
	}
	if httpCalls.Load() != 1 {
		t.Fatalf("after chunk 1 httpCalls = %d, want 1", httpCalls.Load())
	}

	// Stop happens between chunks before heartbeat detects lease loss.
	if _, err := db.CancelAudioTranscriptionForActor(ctx, audioID, &userID, nil, "Stopped by user"); err != nil {
		t.Fatalf("CancelAudioTranscriptionForActor: %v", err)
	}

	// Chunk 2 reuses the same dispatchCtx (sync.Once already ran) and must be
	// blocked by VerifyJobLeaseActive before making any fresh HTTP request.
	_, _, err := pool.transcribeChunksWithLeaseAndTimings(dispatchCtx, job.lease(), audioID, "Stop between chunks.wav", []string{chunk2}, fixtureFingerprint(pool, 60), 120)
	if !errors.Is(err, database.ErrJobLeaseLost) {
		t.Fatalf("chunk 2 err = %v, want ErrJobLeaseLost", err)
	}
	if httpCalls.Load() != 1 {
		t.Fatalf("httpCalls = %d, want 1 (chunk 2 must not dispatch after Stop)", httpCalls.Load())
	}
	usage, err := db.AccountUsage(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if usage.TranscriptionSeconds != 15 {
		t.Fatalf("TranscriptionSeconds = %d, want 15", usage.TranscriptionSeconds)
	}
}
