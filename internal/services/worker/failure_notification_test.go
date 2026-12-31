package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

type recordedWebhook struct {
	event    string
	userID   *string
	apiKeyID *string
	data     interface{}
}

func newClaimedJob(pool *Pool, jobType JobType, queueID, resourceID, token string, payload []byte) *models.BackgroundJob {
	owner := pool.instanceID + "/claim-" + token
	if len(payload) == 0 {
		payload = []byte(`{}`)
	}
	return &models.BackgroundJob{
		ID:          queueID,
		JobType:     string(jobType),
		ResourceID:  resourceID,
		Payload:     payload,
		Status:      "running",
		Attempts:    1,
		MaxAttempts: 1,
		LockedBy:    &owner,
		LeaseToken:  &token,
		CreatedAt:   time.Now().UTC(),
	}
}

func strPtr(s string) *string { return &s }

func TestAudioSaveFailureSnapshotSurvivesConcurrentRetryCompletionAndFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string // "complete", "fail", "delete"
	}{
		{name: "worker_b_retries_and_completes", mode: "complete"},
		{name: "worker_b_retries_and_fails", mode: "fail"},
		{name: "row_deleted_after_commit", mode: "delete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := NewPool(1, 1, nil, nil, nil)
			t.Cleanup(pool.Stop)

			userID := strPtr("user-owner-1")
			var mu sync.Mutex
			var events []recordedWebhook
			pool.notifyWebhook = func(event string, uID, kID *string, data interface{}) {
				mu.Lock()
				defer mu.Unlock()
				events = append(events, recordedWebhook{
					event:    event,
					userID:   uID,
					apiKeyID: kID,
					data:     data,
				})
			}

			// Shared mutable store simulating the live audio_transcriptions row.
			// If Worker A reloaded from DB post-commit instead of using its
			// transactional snapshot, it would observe Worker B's state or deletion.
			var rowMu sync.Mutex
			liveRow := &models.AudioTranscription{
				ID:              "audio-race-1",
				OriginalName:    "meeting.wav",
				Status:          "processing",
				ProcessingStage: "stitching",
				UserID:          userID,
			}

			committedA := make(chan struct{})
			resumeA := make(chan struct{})
			var failJobCalls atomic.Int32

			pool.failAudioAfterSaveError = func(ctx context.Context, lease database.JobLease, id, message string) (*models.AudioTranscription, error) {
				rowMu.Lock()
				liveRow.Status = "failed"
				liveRow.ProcessingStage = "failed"
				liveRow.ProcessingProgress = 100
				liveRow.ErrorMessage = message
				// Snapshot returned from RETURNING inside the committed transaction.
				snap := *liveRow
				rowMu.Unlock()

				// Signal that Worker A's failure transaction committed, then pause
				// before Worker A's post-commit finishAudioFailure runs.
				close(committedA)
				<-resumeA
				return &snap, nil
			}
			pool.failBackgroundJob = func(ctx context.Context, lease database.JobLease, message string) (database.FailedJobResult, error) {
				failJobCalls.Add(1)
				return database.FailedJobResult{}, errors.New("unexpected fallback FailBackgroundJob call after save failure already closed job")
			}
			pool.dispatchOverride = func(job Job) error {
				return pool.handleAudioSaveError(context.Background(), job, job.ID, false, errors.New("db write failed"))
			}

			claimedA := newClaimedJob(pool, JobAudioTranscription, "job-a", "audio-race-1", "token-a", nil)
			doneA := make(chan struct{})
			go func() {
				defer close(doneA)
				pool.runClaimedJob(0, claimedA)
			}()

			<-committedA

			// While Worker A is paused post-commit, Worker B retries the same item.
			rowMu.Lock()
			switch tc.mode {
			case "complete":
				liveRow.Status = "completed"
				liveRow.ProcessingStage = "completed"
				liveRow.ErrorMessage = ""
				liveRow.TranscriptText = "Worker B committed transcript"
				completedSnap := *liveRow
				rowMu.Unlock()
				pool.NotifyWebhook("audio.completed", completedSnap.UserID, completedSnap.APIKeyID, &completedSnap)
			case "fail":
				liveRow.Status = "failed"
				liveRow.ProcessingStage = "failed"
				liveRow.ErrorMessage = "Worker B distinct provider failure"
				failedSnapB := *liveRow
				rowMu.Unlock()
				pool.finishAudioFailure(&failedSnapB)
			case "delete":
				liveRow = nil
				rowMu.Unlock()
			}

			close(resumeA)
			<-doneA

			if failJobCalls.Load() != 0 {
				t.Fatalf("failBackgroundJob calls = %d, want 0", failJobCalls.Load())
			}

			mu.Lock()
			defer mu.Unlock()

			var failedPayloads []*models.AudioTranscription
			var completedPayloads []*models.AudioTranscription
			for _, ev := range events {
				switch ev.event {
				case "audio.failed":
					at, ok := ev.data.(*models.AudioTranscription)
					if !ok {
						t.Fatalf("audio.failed payload type = %T, want *models.AudioTranscription", ev.data)
					}
					if ev.userID == nil || *ev.userID != *userID || ev.apiKeyID != nil {
						t.Fatalf("audio.failed scope = (%v, %v), want (%q, nil)", ev.userID, ev.apiKeyID, *userID)
					}
					failedPayloads = append(failedPayloads, at)
				case "audio.completed":
					at, ok := ev.data.(*models.AudioTranscription)
					if !ok {
						t.Fatalf("audio.completed payload type = %T, want *models.AudioTranscription", ev.data)
					}
					completedPayloads = append(completedPayloads, at)
				}
			}

			switch tc.mode {
			case "complete":
				if len(completedPayloads) != 1 || completedPayloads[0].Status != "completed" {
					t.Fatalf("completed events = %d, want 1 completed", len(completedPayloads))
				}
				if len(failedPayloads) != 1 {
					t.Fatalf("audio.failed count = %d, want 1", len(failedPayloads))
				}
				got := failedPayloads[0]
				if got.Status != "failed" || got.ErrorMessage != durableAudioSaveFailureMessage || got.TranscriptText != "" {
					t.Fatalf("Worker A sent wrong payload: status=%q err=%q transcript=%q", got.Status, got.ErrorMessage, got.TranscriptText)
				}
			case "fail":
				if len(failedPayloads) != 2 {
					t.Fatalf("audio.failed count = %d, want 2 (one for A, one for B)", len(failedPayloads))
				}
				msgs := map[string]int{}
				for _, p := range failedPayloads {
					if p.Status != "failed" {
						t.Fatalf("expected failed status, got %q", p.Status)
					}
					msgs[p.ErrorMessage]++
				}
				if msgs[durableAudioSaveFailureMessage] != 1 || msgs["Worker B distinct provider failure"] != 1 {
					t.Fatalf("audio.failed error distribution = %v, want 1 for A and 1 for B (no duplicate B)", msgs)
				}
			case "delete":
				if len(failedPayloads) != 1 {
					t.Fatalf("audio.failed count = %d, want 1", len(failedPayloads))
				}
				if failedPayloads[0].Status != "failed" || failedPayloads[0].ErrorMessage != durableAudioSaveFailureMessage {
					t.Fatalf("unexpected snapshot after delete: %+v", failedPayloads[0])
				}
			}
		})
	}
}

func TestAudioFinalFailureSnapshotSurvivesConcurrentRetryRace(t *testing.T) {
	pool := NewPool(1, 1, nil, nil, nil)
	t.Cleanup(pool.Stop)

	apiKeyID := strPtr("key-owner-1")
	userID := strPtr("user-owner-1")
	var mu sync.Mutex
	var events []recordedWebhook
	pool.notifyWebhook = func(event string, uID, kID *string, data interface{}) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, recordedWebhook{event: event, userID: uID, apiKeyID: kID, data: data})
	}

	var rowMu sync.Mutex
	liveRow := &models.AudioTranscription{
		ID:              "audio-final-race",
		Status:          "processing",
		ProcessingStage: "transcribing",
		UserID:          userID,
		APIKeyID:        apiKeyID,
	}

	committedA := make(chan struct{})
	resumeA := make(chan struct{})

	pool.dispatchOverride = func(job Job) error {
		return newPublicAudioError("Worker A provider failure")
	}
	pool.failBackgroundJob = func(ctx context.Context, lease database.JobLease, message string) (database.FailedJobResult, error) {
		rowMu.Lock()
		liveRow.Status = "failed"
		liveRow.ProcessingStage = "failed"
		liveRow.ProcessingProgress = 100
		liveRow.ErrorMessage = message
		snap := *liveRow
		rowMu.Unlock()

		close(committedA)
		<-resumeA
		return database.FailedJobResult{Changed: true, Audio: &snap}, nil
	}

	claimedA := newClaimedJob(pool, JobAudioTranscription, "job-final-a", "audio-final-race", "token-final-a", nil)
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		pool.runClaimedJob(0, claimedA)
	}()

	<-committedA

	// Worker B retries and completes while Worker A is paused post-commit.
	rowMu.Lock()
	liveRow.Status = "completed"
	liveRow.ProcessingStage = "completed"
	liveRow.ErrorMessage = ""
	liveRow.TranscriptText = "Worker B completed transcript"
	rowMu.Unlock()

	close(resumeA)
	<-doneA

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	ev := events[0]
	if ev.event != "audio.failed" {
		t.Fatalf("event = %q, want audio.failed", ev.event)
	}
	// API key scope must win when both UserID and APIKeyID are populated.
	if ev.userID != nil || ev.apiKeyID == nil || *ev.apiKeyID != *apiKeyID {
		t.Fatalf("scope = (%v, %v), want (nil, %q)", ev.userID, ev.apiKeyID, *apiKeyID)
	}
	at, ok := ev.data.(*models.AudioTranscription)
	if !ok {
		t.Fatalf("payload type = %T, want *models.AudioTranscription", ev.data)
	}
	if at.Status != "failed" || at.ErrorMessage != "Worker A provider failure" || at.TranscriptText != "" {
		t.Fatalf("stale payload leaked B's row: status=%q err=%q transcript=%q", at.Status, at.ErrorMessage, at.TranscriptText)
	}
}

func TestAudioFailureNoNotificationOnRollbackStaleClaimOrDeletion(t *testing.T) {
	t.Run("final_failure_paths", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			res  database.FailedJobResult
			err  error
		}{
			{
				name: "transaction_rollback",
				res:  database.FailedJobResult{},
				err:  errors.New("commit failed: serialization failure"),
			},
			{
				name: "stale_claim_lease_lost",
				res:  database.FailedJobResult{},
				err:  database.ErrJobLeaseLost,
			},
			{
				name: "deleted_or_already_terminal",
				res:  database.FailedJobResult{Changed: false, Audio: nil},
				err:  nil,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pool := NewPool(1, 1, nil, nil, nil)
				t.Cleanup(pool.Stop)

				var notified atomic.Int32
				pool.notifyWebhook = func(event string, uID, kID *string, data interface{}) {
					notified.Add(1)
				}
				pool.dispatchOverride = func(job Job) error {
					return newPublicAudioError("non-retryable failure")
				}
				pool.failBackgroundJob = func(ctx context.Context, lease database.JobLease, message string) (database.FailedJobResult, error) {
					return tc.res, tc.err
				}

				claimed := newClaimedJob(pool, JobAudioTranscription, "job-1", "audio-1", "tok-1", nil)
				pool.runClaimedJob(0, claimed)

				if notified.Load() != 0 {
					t.Fatalf("notified = %d, want 0", notified.Load())
				}
			})
		}
	})

	t.Run("save_failure_paths", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			saveSnap *models.AudioTranscription
			saveErr  error
			failRes  database.FailedJobResult
			failErr  error
		}{
			{
				name:     "rollback_on_save_failure_and_fallback_rollback",
				saveSnap: nil,
				saveErr:  errors.New("commit rolled back"),
				failRes:  database.FailedJobResult{},
				failErr:  errors.New("fallback commit rolled back"),
			},
			{
				name:     "stale_claim_on_save_failure_close",
				saveSnap: nil,
				saveErr:  database.ErrJobLeaseLost,
				failRes:  database.FailedJobResult{},
				failErr:  database.ErrJobLeaseLost,
			},
			{
				name:     "stale_claim_or_deleted_row_returns_nil_snapshot",
				saveSnap: nil,
				saveErr:  nil,
				failRes:  database.FailedJobResult{Changed: false},
				failErr:  database.ErrJobLeaseLost,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pool := NewPool(1, 1, nil, nil, nil)
				t.Cleanup(pool.Stop)

				var notified atomic.Int32
				pool.notifyWebhook = func(event string, uID, kID *string, data interface{}) {
					notified.Add(1)
				}
				pool.failAudioAfterSaveError = func(ctx context.Context, lease database.JobLease, id, message string) (*models.AudioTranscription, error) {
					return tc.saveSnap, tc.saveErr
				}
				pool.failBackgroundJob = func(ctx context.Context, lease database.JobLease, message string) (database.FailedJobResult, error) {
					return tc.failRes, tc.failErr
				}
				pool.dispatchOverride = func(job Job) error {
					return pool.handleAudioSaveError(context.Background(), job, job.ID, false, errors.New("save failed"))
				}

				claimed := newClaimedJob(pool, JobAudioTranscription, "job-save", "audio-save", "tok-save", nil)
				pool.runClaimedJob(0, claimed)

				if notified.Load() != 0 {
					t.Fatalf("notified = %d, want 0", notified.Load())
				}
			})
		}
	})
}

func TestLocalAudioSaveFailureMessageClarifiesSameHostAPIRetry(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		hasSharedLocalSource bool
		wantMessage          string
	}{
		{
			name:                 "local_source_clarifies_same_host_api_retry_only",
			hasSharedLocalSource: true,
			wantMessage:          localAudioSaveFailureMessage,
		},
		{
			name:                 "durable_storage_keeps_standard_message",
			hasSharedLocalSource: false,
			wantMessage:          durableAudioSaveFailureMessage,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := NewPool(1, 1, nil, nil, nil)
			t.Cleanup(pool.Stop)

			var gotMessage string
			pool.failAudioAfterSaveError = func(ctx context.Context, lease database.JobLease, id, message string) (*models.AudioTranscription, error) {
				gotMessage = message
				return &models.AudioTranscription{
					ID:           id,
					Status:       "failed",
					ErrorMessage: message,
					UserID:       strPtr("u-1"),
				}, nil
			}
			pool.notifyWebhook = func(string, *string, *string, interface{}) {}

			err := pool.handleAudioSaveError(
				context.Background(),
				Job{QueueID: "q-1", ID: "a-1", leaseOwner: "owner", leaseToken: "tok"},
				"a-1",
				tc.hasSharedLocalSource,
				errors.New("db save error"),
			)
			var alreadyFailed *jobAlreadyFailedError
			if !errors.As(err, &alreadyFailed) {
				t.Fatalf("err = %v, want *jobAlreadyFailedError", err)
			}
			if gotMessage != tc.wantMessage {
				t.Fatalf("message = %q, want %q", gotMessage, tc.wantMessage)
			}
		})
	}

	lower := strings.ToLower(localAudioSaveFailureMessage)
	if !strings.Contains(lower, "api") || !strings.Contains(lower, "same host") || !strings.Contains(lower, "without durable storage") {
		t.Fatalf("localAudioSaveFailureMessage = %q must clarify same-host API retry when durable storage is not configured", localAudioSaveFailureMessage)
	}
	if strings.Contains(lower, "web") {
		t.Fatalf("localAudioSaveFailureMessage = %q must not promise web retry", localAudioSaveFailureMessage)
	}
}

func TestTranscriptAndSummaryFailureSnapshotsSurviveConcurrentMutationAndRollback(t *testing.T) {
	t.Run("transcript_failed_uses_committed_snapshot_and_suppresses_rollback", func(t *testing.T) {
		pool := NewPool(1, 1, nil, nil, nil)
		t.Cleanup(pool.Stop)

		userID := strPtr("user-t-1")
		var mu sync.Mutex
		var events []recordedWebhook
		pool.notifyWebhook = func(event string, uID, kID *string, data interface{}) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, recordedWebhook{event: event, userID: uID, apiKeyID: kID, data: data})
		}

		var rowMu sync.Mutex
		live := &models.Transcript{
			ID:     "tr-1",
			Status: models.StatusProcessing,
			UserID: userID,
		}
		committed := make(chan struct{})
		resume := make(chan struct{})

		pool.dispatchOverride = func(job Job) error { return errors.New("yt-dlp failed") }
		pool.failBackgroundJob = func(ctx context.Context, lease database.JobLease, message string) (database.FailedJobResult, error) {
			rowMu.Lock()
			live.Status = models.StatusFailed
			live.ErrorMessage = message
			snap := *live
			rowMu.Unlock()
			close(committed)
			<-resume
			return database.FailedJobResult{Changed: true, Transcript: &snap}, nil
		}

		claimed := newClaimedJob(pool, JobTranscriptExtraction, "job-tr-1", "tr-1", "tok-tr-1", nil)
		done := make(chan struct{})
		go func() {
			defer close(done)
			pool.runClaimedJob(0, claimed)
		}()

		<-committed
		rowMu.Lock()
		live.Status = models.StatusCompleted
		live.TranscriptText = "re-extracted text"
		live.ErrorMessage = ""
		rowMu.Unlock()
		close(resume)
		<-done

		mu.Lock()
		if len(events) != 1 || events[0].event != "transcript.failed" {
			mu.Unlock()
			t.Fatalf("events = %+v, want 1 transcript.failed", events)
		}
		got, ok := events[0].data.(*models.Transcript)
		if !ok || got.Status != models.StatusFailed || got.ErrorMessage != "yt-dlp failed" || got.TranscriptText != "" {
			mu.Unlock()
			t.Fatalf("transcript.failed payload leaked mutated row: %+v", got)
		}
		mu.Unlock()

		// Rollback / stale claim emits zero notifications.
		pool.failBackgroundJob = func(ctx context.Context, lease database.JobLease, message string) (database.FailedJobResult, error) {
			return database.FailedJobResult{}, database.ErrJobLeaseLost
		}
		pool.runClaimedJob(0, newClaimedJob(pool, JobTranscriptExtraction, "job-tr-2", "tr-1", "tok-tr-2", nil))
		mu.Lock()
		defer mu.Unlock()
		if len(events) != 1 {
			t.Fatalf("expected no additional webhook after lease loss, got %d total", len(events))
		}
	})

	t.Run("summary_failed_uses_committed_snapshot_and_suppresses_rollback", func(t *testing.T) {
		pool := NewPool(1, 1, nil, nil, nil)
		t.Cleanup(pool.Stop)

		apiKeyID := strPtr("key-sum-1")
		userID := strPtr("user-sum-1")
		var mu sync.Mutex
		var events []recordedWebhook
		pool.notifyWebhook = func(event string, uID, kID *string, data interface{}) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, recordedWebhook{event: event, userID: uID, apiKeyID: kID, data: data})
		}

		committed := make(chan struct{})
		resume := make(chan struct{})

		pool.dispatchOverride = func(job Job) error { return errors.New("provider refused") }
		pool.failBackgroundJob = func(ctx context.Context, lease database.JobLease, message string) (database.FailedJobResult, error) {
			snap := &database.SummaryFailureSnapshot{
				SummaryID:    "sum-1",
				TranscriptID: "tr-parent-1",
				UserID:       userID,
				APIKeyID:     apiKeyID,
				Error:        message,
			}
			close(committed)
			<-resume
			return database.FailedJobResult{Changed: true, SummaryFailure: snap}, nil
		}

		payload, _ := json.Marshal(SummaryPayload{SummaryID: "sum-1", TranscriptID: "tr-parent-1"})
		claimed := newClaimedJob(pool, JobSummaryGeneration, "job-sum-1", "sum-1", "tok-sum-1", payload)
		done := make(chan struct{})
		go func() {
			defer close(done)
			pool.runClaimedJob(0, claimed)
		}()

		<-committed
		close(resume)
		<-done

		mu.Lock()
		if len(events) != 1 || events[0].event != "summary.failed" {
			mu.Unlock()
			t.Fatalf("events = %+v, want 1 summary.failed", events)
		}
		if events[0].userID != nil || events[0].apiKeyID == nil || *events[0].apiKeyID != *apiKeyID {
			mu.Unlock()
			t.Fatalf("summary.failed scope = (%v, %v), want (nil, %q)", events[0].userID, events[0].apiKeyID, *apiKeyID)
		}
		body, ok := events[0].data.(map[string]interface{})
		if !ok || body["transcript_id"] != "tr-parent-1" || body["summary_id"] != "sum-1" || body["error"] == "" {
			mu.Unlock()
			t.Fatalf("summary.failed payload = %#v, want transcript_id/summary_id/error", events[0].data)
		}
		mu.Unlock()

		// Rollback emits zero notifications.
		pool.failBackgroundJob = func(ctx context.Context, lease database.JobLease, message string) (database.FailedJobResult, error) {
			return database.FailedJobResult{}, errors.New("tx rollback")
		}
		pool.runClaimedJob(0, newClaimedJob(pool, JobSummaryGeneration, "job-sum-2", "sum-1", "tok-sum-2", payload))
		mu.Lock()
		defer mu.Unlock()
		if len(events) != 1 {
			t.Fatalf("expected no additional webhook after rollback, got %d total", len(events))
		}
	})
}

func TestFailureNotificationPreservesWebhookScopes(t *testing.T) {
	u := strPtr("user-1")
	k := strPtr("key-1")

	for _, tc := range []struct {
		name      string
		inUser    *string
		inKey     *string
		wantCount int
		wantUser  *string
		wantKey   *string
	}{
		{name: "user_only", inUser: u, inKey: nil, wantCount: 1, wantUser: u, wantKey: nil},
		{name: "api_key_only", inUser: nil, inKey: k, wantCount: 1, wantUser: nil, wantKey: k},
		{name: "both_prefers_api_key", inUser: u, inKey: k, wantCount: 1, wantUser: nil, wantKey: k},
		{name: "neither_drops_event", inUser: nil, inKey: nil, wantCount: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := NewPool(1, 1, nil, nil, nil)
			t.Cleanup(pool.Stop)

			var got []recordedWebhook
			pool.notifyWebhook = func(event string, uID, kID *string, data interface{}) {
				got = append(got, recordedWebhook{event: event, userID: uID, apiKeyID: kID, data: data})
			}

			pool.finishAudioFailure(&models.AudioTranscription{
				ID:           "a-scope",
				Status:       "failed",
				ErrorMessage: "failed",
				UserID:       tc.inUser,
				APIKeyID:     tc.inKey,
			})

			if len(got) != tc.wantCount {
				t.Fatalf("delivered = %d, want %d", len(got), tc.wantCount)
			}
			if tc.wantCount == 0 {
				return
			}
			if (got[0].userID == nil) != (tc.wantUser == nil) || (got[0].userID != nil && *got[0].userID != *tc.wantUser) {
				t.Fatalf("userID = %v, want %v", got[0].userID, tc.wantUser)
			}
			if (got[0].apiKeyID == nil) != (tc.wantKey == nil) || (got[0].apiKeyID != nil && *got[0].apiKeyID != *tc.wantKey) {
				t.Fatalf("apiKeyID = %v, want %v", got[0].apiKeyID, tc.wantKey)
			}
		})
	}
}
