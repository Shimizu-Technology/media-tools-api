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
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/diagnostics"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
	"github.com/google/uuid"
)

func TestModelRetirementTerminalizesResumedSpeechWithoutCharging(t *testing.T) {
	t.Run("object storage", func(t *testing.T) { testResumedSpeechRefusal(t, "synthetic-object") })
	t.Run("local upload", func(t *testing.T) { testResumedSpeechRefusal(t, "") })
}

func testResumedSpeechRefusal(t *testing.T, storageKey string) {
	db := backfillDB(t)
	ctx := context.Background()
	user, id := uuid.NewString(), uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,email,password_hash) VALUES($1,$2,'unused')`, user, user+"@example.invalid"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id=$1`, id)
		_, _ = db.ExecContext(ctx, `DELETE FROM audio_transcriptions WHERE id=$1`, id)
		_, _ = db.ExecContext(ctx, `DELETE FROM users WHERE id=$1`, user)
	})
	if err := db.EnsureUsagePolicy(ctx, user, 300, 1000, "", ""); err != nil {
		t.Fatal(err)
	}
	transcriber := audio.NewTranscriber("synthetic-key")
	now := time.Date(2027, 2, 24, 23, 59, 59, 0, time.UTC)
	transcriber.Policy.Now = func() time.Time { return now }
	if err := transcriber.CheckAvailability(); err != nil {
		t.Fatal(err)
	}
	filename := uuid.NewString() + ".wav"
	_, err := db.ExecContext(ctx, `INSERT INTO audio_transcriptions
		(id,filename,original_name,user_id,status,transcript_text,summary_text,audio_s3_key)
		VALUES($1,$3,'Fixture',$2,'pending','Earlier transcript','Earlier summary',$4)`, id, user, filename, storageKey)
	if err != nil {
		t.Fatal(err)
	}
	var localPath string
	if storageKey == "" {
		t.Setenv("TMPDIR", t.TempDir())
		localPath = filepath.Join(os.TempDir(), filename)
		writeSyntheticWAV(t, localPath)
		if _, err := db.ExecContext(ctx, `UPDATE background_jobs SET payload=jsonb_set(payload,'{temp_file_path}',to_jsonb($2::text)) WHERE resource_id=$1 AND job_type='audio_transcription'`, id, localPath); err != nil {
			t.Fatal(err)
		}
	}
	usage, err := db.AccountUsage(ctx, user)
	if err != nil || usage.TranscriptionSeconds != 60 {
		t.Fatalf("queued reservation = %+v, error = %v", usage, err)
	}
	// The pending insert must enqueue through the real trigger. Simulate an
	// older worker stopping after it acquired the job, before any paid work.
	var legacy database.JobLease
	if err := db.QueryRowContext(ctx, `UPDATE background_jobs SET status='running', locked_by='legacy-worker', attempts=1, lease_token=gen_random_uuid(),
		lease_expires_at=NOW()+INTERVAL '1 minute'
		WHERE job_type='audio_transcription' AND resource_id=$1 RETURNING id,locked_by,lease_token`, id).Scan(
		&legacy.JobID, &legacy.Owner, &legacy.Token); err != nil {
		t.Fatal(err)
	}
	if _, started, err := db.StartAudioTranscription(ctx, legacy, id); err != nil || !started {
		t.Fatalf("legacy start: started=%v err=%v", started, err)
	}
	if err := db.ExpireBackgroundJobLeaseWithLease(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	pool := NewPool(1, 1, db, nil, nil)
	defer pool.Stop()
	pool.SetAudioTranscriber(transcriber)
	// Other package tests may have left eligible jobs in this database.
	// Reclaim only this fixture, without mutating their leases or priority.
	var claimed models.BackgroundJob
	if err := db.GetContext(ctx, &claimed, `UPDATE background_jobs SET locked_by=$2, lease_token=gen_random_uuid(),
		lease_expires_at=NOW()+INTERVAL '1 minute', attempts=attempts+1
		WHERE resource_id=$1 AND job_type='audio_transcription' AND status='running'
		AND lease_expires_at < NOW() RETURNING *`, id, pool.instanceID); err != nil {
		t.Fatal(err)
	}
	if claimed.Attempts != 2 {
		t.Fatal("expected the guarded worker to reclaim the expired audio job")
	}
	original := http.DefaultTransport
	http.DefaultTransport = checkpointTransport(func(*http.Request) (*http.Response, error) {
		t.Error("retired speech reached a transport")
		return nil, context.Canceled
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	pool.runClaimedJob(0, &claimed)
	tr, ok := pool.timings.Get(id)
	if !ok || tr.AttemptCount != 2 || tr.FirstAttemptOutcome != diagnostics.OutcomeUnknown ||
		tr.EventualOutcome != diagnostics.OutcomeUnavailable || tr.Stages.Queue.Status != diagnostics.StageUnknown ||
		tr.Stages.Provider.Status != diagnostics.StageUnknown || tr.ProviderCalls != nil ||
		len(tr.Attempts) != 1 || tr.Attempts[0].ErrorCategory != diagnostics.ErrorModelUnavailable {
		t.Fatalf("incorrect recovered speech timing: %+v", tr)
	}

	saved, err := db.GetAudioTranscription(ctx, id)
	if err != nil || saved.Status != "failed" || !strings.Contains(saved.ErrorMessage, "Speech transcription is unavailable") ||
		saved.TranscriptText != "Earlier transcript" || saved.SummaryText != "Earlier summary" || saved.AudioS3Key != storageKey {
		t.Fatalf("resumed audio failed to retain the saved result, source and reason: %+v, %v", saved, err)
	}
	usage, err = db.AccountUsage(ctx, user)
	if err != nil || usage.TranscriptionSeconds != 0 || usage.AIRequests != 0 {
		t.Fatalf("refused usage = %+v, error = %v", usage, err)
	}
	var status string
	if err := db.GetContext(ctx, &status, `SELECT status FROM background_jobs WHERE id=$1`, claimed.ID); err != nil || status != "failed" {
		t.Fatalf("durable job should be terminal: status=%s, err=%v", status, err)
	}
	if localPath != "" {
		if _, err := os.Stat(localPath); err != nil {
			t.Fatalf("refusal lost accepted local upload: %v", err)
		}
		retry := &models.AudioTranscription{ID: id, Status: "pending", ProcessingStage: "queued"}
		if _, admitted, err := db.PrepareLocalAudioRetranscriptionForActor(ctx, retry, &user, nil); err != nil || !admitted {
			t.Fatalf("local retry admitted=%v, err=%v", admitted, err)
		}
	}
}

func TestModelRetirementGuardSurvivesLegacySelectionAndRollback(t *testing.T) {
	now := time.Date(2027, 1, 13, 0, 0, 0, 0, time.UTC)
	// A later configuration and a rollback to the guarded release read the
	// same durable data. Result attribution and explicit selections differ.
	at := models.AudioTranscription{ID: "fixture", SummaryModel: "openai/gpt-4o"}
	legacy := audioSummaryRecoveryPayload(at)
	for _, model := range []string{"fixture/qualified", "openai/gpt-4.1-mini"} {
		svc := summary.New("synthetic-key", model)
		svc.Policy.Now = func() time.Time { return now }
		err := svc.CheckSummary(legacy.Model)
		if (model == "fixture/qualified") != (err == nil) {
			t.Fatalf("recovered default %s: error=%v", model, err)
		}
		if err := svc.CheckSummary("openai/gpt-4o"); err == nil {
			t.Fatalf("explicit legacy selection passed using %s", model)
		}
	}
}

// A legacy writer billed on admission without a per-job refund marker. A
// guarded writer can return its own slot without touching earlier charges.
func TestModelRetirementSummaryAdmissionAcrossRollout(t *testing.T) {
	db := backfillDB(t)
	ctx := context.Background()
	user, id := uuid.NewString(), uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,email,password_hash) VALUES($1,$2,'unused')`, user, user+"@example.invalid"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id=$1`, id)
		_, _ = db.ExecContext(ctx, `DELETE FROM audio_transcriptions WHERE id=$1`, id)
		_, _ = db.ExecContext(ctx, `DELETE FROM users WHERE id=$1`, user)
	})
	if err := db.EnsureUsagePolicy(ctx, user, 300, 2, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO audio_transcriptions
		(id,filename,original_name,user_id,status,transcript_text,summary_text,summary_status)
		VALUES($1,'fixture.wav','Fixture',$2,'completed','Earlier transcript','Earlier summary','completed')`, id, user); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ReserveAIRequest(ctx, user); err != nil {
		t.Fatal(err)
	}
	original := http.DefaultTransport
	http.DefaultTransport = checkpointTransport(func(*http.Request) (*http.Response, error) {
		t.Error("retired text reached a transport")
		return nil, context.Canceled
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	for _, scenario := range []string{"legacy", "guarded", "interrupted", "lost lease"} {
		legacy := scenario == "legacy"
		if legacy {
			// The original writer relied on the database trigger's bare payload.
			if _, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET summary_status='pending' WHERE id=$1`, id); err != nil {
				t.Fatal(err)
			}
		} else {
			at, err := db.GetAudioTranscription(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			at.SummaryStatus = "pending"
			payload, err := json.Marshal(AudioSummaryPayload{AudioID: id})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.QueueAudioSummary(ctx, at, payload, user); err != nil {
				t.Fatal(err)
			}
			usage, err := db.AccountUsage(ctx, user)
			if err != nil || usage.AIRequests != 2 {
				t.Fatalf("admission: %+v, %v", usage, err)
			}
		}
		service := summary.New("synthetic", "openai/gpt-4.1-mini")
		service.Policy.Now = func() time.Time { return time.Date(2027, 1, 13, 0, 0, 0, 0, time.UTC) }
		pool := NewPool(1, 1, db, nil, service)
		defer pool.Stop()
		var claimed models.BackgroundJob
		if err := db.GetContext(ctx, &claimed, `UPDATE background_jobs SET status='running',locked_by=$2,
			lease_expires_at=NOW()+INTERVAL '1 minute',attempts=1 WHERE resource_id=$1 AND job_type='audio_summary' AND status='queued' RETURNING *`, id, pool.instanceID); err != nil {
			t.Fatal(err)
		}
		if scenario == "lost lease" {
			stale := NewPool(1, 1, db, nil, summary.New("synthetic", "fixture/allowed"))
			defer stale.Stop()
			oldClaim := claimed
			oldClaim.LockedBy = &stale.instanceID
			stale.runClaimedJob(0, &oldClaim)
			current, err := db.GetAudioTranscription(ctx, id)
			if err != nil || current.SummaryStatus != "pending" || current.SummaryText != "Earlier summary" {
				t.Fatalf("stale worker changed the current attempt: %+v, %v", current, err)
			}
		}
		if scenario == "interrupted" {
			// The previous worker saved the visible refusal, then exited before
			// marking the queue row failed and releasing its reservation.
			if _, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET summary_status='failed',
                summary_error_message='Service unavailable' WHERE id=$1`, id); err != nil {
				t.Fatal(err)
			}
		}
		pool.runClaimedJob(0, &claimed)
		saved, err := db.GetAudioTranscription(ctx, id)
		if err != nil || saved.SummaryStatus != "failed" || saved.SummaryText != "Earlier summary" || !strings.Contains(saved.SummaryErrorMessage, "unavailable") {
			t.Fatalf("legacy=%t: saved summary or failure reason missing: %v", legacy, err)
		}
		usage, err := db.AccountUsage(ctx, user)
		if err != nil || usage.AIRequests != 1 {
			t.Fatalf("scenario=%s: changed historical usage: %+v, %v", scenario, usage, err)
		}
	}
}

// Exercise the real terminal transaction rather than calling an unleased
// processor. Scope the claim to this fixture in the shared test database.
func runAudioSummaryFixture(t *testing.T, p *Pool, id string, payload []byte) error {
	t.Helper()
	if _, err := p.db.EnqueueBackgroundJob(p.ctx, "audio_summary", id, payload); err != nil {
		t.Fatal(err)
	}
	var job models.BackgroundJob
	if err := p.db.Get(&job, `UPDATE background_jobs SET status='running',attempts=attempts+1,locked_by=$2,
 lease_expires_at=NOW()+interval '1 minute' WHERE resource_id=$1 AND job_type='audio_summary' AND status='queued' RETURNING *`, id, p.instanceID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = p.db.Exec("DELETE FROM background_jobs WHERE id=$1", job.ID) })
	p.runClaimedJob(0, &job)
	if err := p.db.Get(&job, "SELECT * FROM background_jobs WHERE id=$1", job.ID); err != nil {
		t.Fatal(err)
	}
	if job.Status == "failed" {
		return errors.New(job.LastError)
	}
	if job.Status != "completed" {
		t.Fatalf("unexpected summary queue status %s", job.Status)
	}
	return nil
}

func TestFinalSummaryFailureIsPublicAndOwned(t *testing.T) {
	db := backfillDB(t)
	ctx := context.Background()
	v := &models.Transcript{YouTubeID: uuid.NewString()[:11], Status: models.StatusCompleted, TranscriptText: "Synthetic meeting."}
	if err := db.CreateTranscript(ctx, v); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM transcripts WHERE id=$1", v.ID)
	record := &models.Summary{ID: uuid.NewString(), TranscriptID: v.ID, Status: models.StatusPending, KeyPoints: []byte("[]"), Length: "medium", Style: "bullet"}
	payload, err := json.Marshal(SummaryPayload{SummaryID: record.ID, TranscriptID: v.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSummary(ctx, record, payload, ""); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM background_jobs WHERE resource_id=$1", record.ID)
	p := NewPool(1, 1, db, nil, summary.New("synthetic", "fixture/allowed"))
	defer p.Stop()
	original := http.DefaultTransport
	defer func() { http.DefaultTransport = original }()
	calls := 0
	http.DefaultTransport = checkpointTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 503, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})
	var job models.BackgroundJob
	owner := p.instanceID + "/current"
	if err := db.Get(&job, `UPDATE background_jobs SET status='running',attempts=max_attempts,locked_by=$2,
 lease_expires_at=NOW()+interval '1 minute' WHERE resource_id=$1 AND job_type='summary_generation' RETURNING *`, record.ID, owner); err != nil {
		t.Fatal(err)
	}
	// Even an exact owner cannot dispatch without its claim token.
	missingToken := job
	missingToken.LeaseToken = nil
	p.runClaimedJob(0, &missingToken)
	// A resumed stale claim belongs to this pool, but it no longer owns the row.
	old := job
	stale := p.instanceID + "/old"
	old.LockedBy = &stale
	p.runClaimedJob(0, &old)
	saved, err := db.GetSummary(ctx, record.ID)
	if err != nil || saved.Status != models.StatusPending || calls != 0 {
		t.Fatalf("stale start: %+v calls=%d err=%v", saved, calls, err)
	}
	p.runClaimedJob(0, &job)
	saved, err = db.GetSummary(ctx, record.ID)
	want := summary.PublicErrorMessage(&summary.ProviderError{StatusCode: 503})
	if err != nil || saved.Status != models.StatusFailed || saved.ErrorMessage != want || calls != 1 {
		t.Fatalf("terminal failure: %+v calls=%d err=%v", saved, calls, err)
	}
	if changed, err := db.FailBackgroundJobWithResult(ctx, job.ID, stale, "late"); err != nil || changed {
		t.Fatalf("duplicate failure must not emit a webhook: %t, %v", changed, err)
	}
}

func TestSamePoolReclaimUsesNewOwner(t *testing.T) {
	pool := NewPool(1, 1, nil, nil, nil)
	defer pool.cancel()
	pool.claimBackgroundJob = func(_ context.Context, owner string, _ time.Duration) (*models.BackgroundJob, error) {
		return &models.BackgroundJob{ID: "same-job", LockedBy: &owner}, nil
	}
	first, err := pool.claimDurableJob()
	if err != nil {
		t.Fatal(err)
	}
	next, err := pool.claimDurableJob()
	if err != nil {
		t.Fatal(err)
	}
	if *first.LockedBy == *next.LockedBy {
		t.Fatal("a late worker could acknowledge another claim")
	}
}

func TestTextMigrationPreservesChoicesAttributionAndRecovery(t *testing.T) {
	db := backfillDB(t)
	ctx := t.Context()
	cutoff := time.Date(2027, 1, 13, 0, 0, 0, 0, time.UTC)

	cleanupRow := func(query, id string) {
		t.Helper()
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := db.ExecContext(cleanup, query, id); err != nil {
				t.Errorf("clean up text migration fixture: %v", err)
			}
		})
	}
	marshal := func(value any) []byte {
		t.Helper()
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	user := uuid.NewString()
	audioID := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,email,password_hash) VALUES($1,$2,'unused')`, user, user+"@example.invalid"); err != nil {
		t.Fatal(err)
	}
	cleanupRow("DELETE FROM users WHERE id=$1", user)
	cleanupRow("DELETE FROM audio_transcriptions WHERE id=$1", audioID)
	cleanupRow("DELETE FROM background_jobs WHERE resource_id=$1", audioID)
	if err := db.EnsureUsagePolicy(ctx, user, 300, 10, "", ""); err != nil {
		t.Fatal(err)
	}
	// Seed previously summarized audio with historic attribution openai/gpt-4o.
	if _, err := db.ExecContext(ctx, `INSERT INTO audio_transcriptions
		(id,filename,original_name,user_id,status,transcript_text,summary_text,summary_model,summary_status)
		VALUES($1,'rec.wav','recording-2026-12-31-10-00-00.wav',$2,'completed','We agreed to ship the release on Friday.','Earlier summary','openai/gpt-4o','completed')`, audioID, user); err != nil {
		t.Fatal(err)
	}

	claimAudioSummary := func(pool *Pool) models.BackgroundJob {
		var job models.BackgroundJob
		if err := db.GetContext(ctx, &job, `UPDATE background_jobs SET status='running',locked_by=$2,
			lease_expires_at=NOW()+INTERVAL '1 minute',attempts=attempts+1
			WHERE resource_id=$1 AND job_type='audio_summary' AND status='queued' RETURNING *`, audioID, pool.instanceID); err != nil {
			t.Fatal(err)
		}
		return job
	}

	// 1. Queued repeat with EXPLICIT retired model across restart & cutoff:
	//    must return selection error, zero provider calls, zero net usage, and preserve historic summary_model + summary_text.
	at, err := db.GetAudioTranscription(ctx, audioID)
	if err != nil {
		t.Fatal(err)
	}
	at.SummaryStatus = "pending"
	at.SummaryErrorMessage = ""
	explicitPayload := marshal(AudioSummaryPayload{AudioID: audioID, Model: "openai/gpt-4o", Length: "medium", ContentType: "meeting"})
	if err := db.QueueAudioSummary(ctx, at, explicitPayload, user); err != nil {
		t.Fatal(err)
	}

	// Simulate restart: RecoverAudioSummaryJobs must NOT overwrite the durable payload's explicit model.
	migratedSvc := summary.NewWithModels("synthetic-key", "fixture/qualified-v2", "fixture/qualified-chat-v2", "").WithTitleModel("fixture/qualified-title-v2")
	migratedSvc.Policy.Now = func() time.Time { return cutoff }
	pool := NewPool(1, 1, db, nil, migratedSvc)
	defer pool.Stop()
	if _, err := pool.RecoverAudioSummaryJobs(ctx, 50); err != nil {
		t.Fatal(err)
	}

	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	providerCalls := 0
	http.DefaultTransport = checkpointTransport(func(req *http.Request) (*http.Response, error) {
		providerCalls++
		return &http.Response{
			StatusCode: 200,
			Header:     make(http.Header),
			Body: io.NopCloser(strings.NewReader(
				`{"model":"fixture/qualified-v2","choices":[{"message":{"content":"{\"summary\":{\"text\":\"Migrated summary\",\"citations\":[]},\"key_points\":[],\"action_items\":[],\"decisions\":[],\"topics\":[]}"}}]}`,
			)),
		}, nil
	})

	job := claimAudioSummary(pool)
	pool.runClaimedJob(0, &job)
	if providerCalls != 0 {
		t.Fatalf("explicit retired repeat made %d provider calls, want 0", providerCalls)
	}
	saved, err := db.GetAudioTranscription(ctx, audioID)
	if err != nil || saved.SummaryStatus != "failed" ||
		!strings.Contains(saved.SummaryErrorMessage, "This AI model is unavailable") ||
		saved.SummaryText != "Earlier summary" || saved.SummaryModel != "openai/gpt-4o" {
		t.Fatalf("explicit retired repeat mutated historic attribution or missed selection error: %+v, err=%v", saved, err)
	}
	usage, err := db.AccountUsage(ctx, user)
	if err != nil || usage.AIRequests != 0 {
		t.Fatalf("explicit retired repeat charged usage: %+v, err=%v", usage, err)
	}
	var jobStatus string
	if err := db.GetContext(ctx, &jobStatus, `SELECT status FROM background_jobs WHERE id=$1`, job.ID); err != nil || jobStatus != "failed" {
		t.Fatalf("explicit retired repeat job status = %q (want terminal failed), err=%v", jobStatus, err)
	}

	// 2. Queued repeat with NO explicit model (default) while ALL text routes are unavailable:
	//    must fail with default-unavailable reason, zero provider calls, zero usage, preserve historic output.
	at, err = db.GetAudioTranscription(ctx, audioID)
	if err != nil {
		t.Fatal(err)
	}
	at.SummaryStatus = "pending"
	at.SummaryErrorMessage = ""
	defaultPayload := marshal(AudioSummaryPayload{AudioID: audioID, Length: "medium", ContentType: "meeting"})
	if err := db.QueueAudioSummary(ctx, at, defaultPayload, user); err != nil {
		t.Fatal(err)
	}
	unavailableSvc := summary.New("synthetic-key", "openai/gpt-4.1-mini")
	unavailableSvc.Policy.Now = func() time.Time { return cutoff }
	unavailPool := NewPool(1, 1, db, nil, unavailableSvc)
	defer unavailPool.Stop()
	job = claimAudioSummary(unavailPool)
	unavailPool.runClaimedJob(0, &job)
	if providerCalls != 0 {
		t.Fatalf("unavailable default repeat made %d provider calls, want 0", providerCalls)
	}
	saved, err = db.GetAudioTranscription(ctx, audioID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.SummaryStatus != "failed" ||
		!strings.Contains(saved.SummaryErrorMessage, "AI summaries and answers are unavailable") ||
		saved.SummaryText != "Earlier summary" || saved.SummaryModel != "openai/gpt-4o" {
		t.Fatalf("unavailable default repeat state: %+v", saved)
	}
	usage, err = db.AccountUsage(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	if usage.AIRequests != 0 {
		t.Fatalf("unavailable default repeat charged usage: %+v", usage)
	}

	// 3. Explicit retry after a qualified default route is restored:
	//    must succeed with the new qualified model and update summary_model.
	at, err = db.GetAudioTranscription(ctx, audioID)
	if err != nil {
		t.Fatal(err)
	}
	at.SummaryStatus = "pending"
	at.SummaryErrorMessage = ""
	if err := db.QueueAudioSummary(ctx, at, defaultPayload, user); err != nil {
		t.Fatal(err)
	}
	http.DefaultTransport = checkpointTransport(func(req *http.Request) (*http.Response, error) {
		providerCalls++
		segs, err := db.ListMediaSegments(ctx, "audio", audioID)
		if err != nil {
			return nil, err
		}
		if len(segs) == 0 {
			return nil, errors.New("missing test evidence")
		}
		segID := segs[0].ID
		payload := `{"summary":{"text":"Migrated summary","citations":["` + segID + `"]},"key_points":[{"text":"Ship Friday","citations":["` + segID + `"]}],"action_items":[],"decisions":[],"topics":[]}`
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		return &http.Response{
			StatusCode: 200,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"model":"fixture/qualified-v2","choices":[{"message":{"content":` + string(encoded) + `}}]}`)),
		}, nil
	})
	job = claimAudioSummary(pool)
	pool.runClaimedJob(0, &job)
	saved, err = db.GetAudioTranscription(ctx, audioID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.SummaryStatus != "completed" || saved.SummaryModel != "fixture/qualified-v2" || saved.SummaryText != "Migrated summary" || providerCalls != 1 {
		t.Fatalf("restored default retry failed: calls=%d saved=%+v", providerCalls, saved)
	}
	usage, err = db.AccountUsage(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	if usage.AIRequests != 1 {
		t.Fatalf("restored default retry usage = %+v, want 1", usage)
	}

	// 4. Automatic title generation: manual edit (`title_manually_set=true`) skips provider dispatch and charges zero usage.

	if _, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET title_manually_set=true WHERE id=$1`, audioID); err != nil {
		t.Fatal(err)
	}
	titleCalls := 0
	http.DefaultTransport = checkpointTransport(func(*http.Request) (*http.Response, error) {
		titleCalls++
		return &http.Response{
			StatusCode: 200,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"model":"fixture/qualified-title-v2","choices":[{"message":{"content":"Should Not Overwrite"}}]}`)),
		}, nil
	})
	titlePayload := marshal(AudioSummaryPayload{AudioID: audioID, Automatic: true, TitleOnly: true, TitleSource: "recording-2026-12-31-10-00-00.wav"})
	if err := runAudioSummaryFixture(t, pool, audioID, titlePayload); err != nil {
		t.Fatalf("manual title skip returned error: %v", err)
	}
	if titleCalls != 0 {
		t.Fatalf("manually edited title made %d provider calls, want 0", titleCalls)
	}
	usage, err = db.AccountUsage(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	if usage.AIRequests != 1 {
		t.Fatalf("manual title skip changed usage: %+v, want 1", usage)
	}

	// A manual edit that committed after the dispatch guard ran must
	// reject the reservation itself, without a compensating refund.
	guarded := db.WithAutomaticTitleGuard(ctx, audioID, "recording-2026-12-31-10-00-00.wav", &user, nil)
	if err := db.ReserveAutomaticAIRequest(guarded, &user, nil, audioID+":title"); !errors.Is(err, database.ErrTitleChanged) {
		t.Fatalf("stale title reservation returned %v", err)
	}
	usage, err = db.AccountUsage(ctx, user)
	if err != nil || usage.AIRequests != 1 {
		t.Fatalf("stale title charged usage: %+v err=%v", usage, err)
	}

	// 5. The separately configured title route becomes usable after a manual edit is cleared.
	if _, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET title_manually_set=false WHERE id=$1`, audioID); err != nil {
		t.Fatal(err)
	}
	http.DefaultTransport = checkpointTransport(func(*http.Request) (*http.Response, error) {
		titleCalls++
		return &http.Response{
			StatusCode: 200,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"model":"fixture/qualified-title-v2","choices":[{"message":{"content":"Friday Release Sync"}}]}`)),
		}, nil
	})
	if err := runAudioSummaryFixture(t, pool, audioID, titlePayload); err != nil {
		t.Fatalf("migrated title generation failed: %v", err)
	}
	saved, err = db.GetAudioTranscription(ctx, audioID)
	if err != nil {
		t.Fatal(err)
	}
	if titleCalls != 1 || saved.OriginalName != "Friday Release Sync" {
		t.Fatalf("migrated title: calls=%d name=%q", titleCalls, saved.OriginalName)
	}

	// A manual rename during the first provider call must stop the
	// fallback as well. The first call was made, so its charge remains.
	if _, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET original_name='recording-2026-12-31-10-00-00.wav' WHERE id=$1`, audioID); err != nil {
		t.Fatal(err)
	}
	migratedSvc.WithOpenAIFallback("synthetic-key", "fixture/qualified-fallback")
	renameCalls := 0
	http.DefaultTransport = checkpointTransport(func(*http.Request) (*http.Response, error) {
		renameCalls++
		if _, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET original_name='Chosen title', title_manually_set=true WHERE id=$1`, audioID); err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusBadGateway, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})
	if err := runAudioSummaryFixture(t, pool, audioID, titlePayload); err != nil {
		t.Fatal(err)
	}
	saved, err = db.GetAudioTranscription(ctx, audioID)
	if err != nil || renameCalls != 1 || saved.OriginalName != "Chosen title" {
		t.Fatalf("rename during dispatch: calls=%d err=%v", renameCalls, err)
	}
	usage, err = db.AccountUsage(ctx, user)
	if err != nil || usage.AIRequests != 3 {
		t.Fatalf("expected one summary and two dispatched titles: %+v err=%v", usage, err)
	}

	// A new video summary has its own pending row, unlike an audio repeat.
	// A missing job must preserve a pending request but ignore attribution
	// attached to a previous result.
	video := &models.Transcript{YouTubeID: uuid.NewString()[:11], Status: models.StatusCompleted, TranscriptText: "Synthetic video transcript."}
	if err := db.CreateTranscript(ctx, video); err != nil {
		t.Fatal(err)
	}
	cleanupRow("DELETE FROM transcripts WHERE id=$1", video.ID)
	for _, tc := range []struct {
		result, queuedModel       string
		alreadyQueued, useDefault bool
	}{
		{queuedModel: "openai/gpt-4o"},
		{result: "Previous result", useDefault: true},
		// The original trigger and pre-upgrade recovery both copied
		// model_used into model. Leave this job in place across restart.
		{result: "Previous result", queuedModel: "openai/gpt-4o", alreadyQueued: true, useDefault: true},
		{queuedModel: "openai/gpt-4o", alreadyQueued: true},
	} {
		id := uuid.NewString()
		if _, err := db.ExecContext(ctx, `INSERT INTO summaries(id,transcript_id,model_used,summary_text,status,length,style)
          VALUES($1,$2,'openai/gpt-4o',$3,'pending','medium','bullet')`, id, video.ID, tc.result); err != nil {
			t.Fatal(err)
		}
		cleanupRow("DELETE FROM background_jobs WHERE resource_id=$1", id)
		if !tc.alreadyQueued {
			if _, err := db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id=$1 AND job_type='summary_generation'`, id); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := pool.RecoverSummaryJobs(ctx, 50); err != nil {
			t.Fatal(err)
		}
		var recovered SummaryPayload
		var raw []byte
		if err := db.GetContext(ctx, &raw, `SELECT payload FROM background_jobs WHERE resource_id=$1 AND job_type='summary_generation' AND status='queued'`, id); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &recovered); err != nil {
			t.Fatal(err)
		}
		if recovered.Model != tc.queuedModel {
			t.Fatalf("recovered model=%q, want %q", recovered.Model, tc.queuedModel)
		}
		runner := pool
		expectedError := "This AI model is unavailable"
		if tc.useDefault {
			runner = unavailPool
			expectedError = "AI summaries and answers are unavailable"
		}
		var pending models.BackgroundJob
		if err := db.GetContext(ctx, &pending, `UPDATE background_jobs SET status='running',locked_by=$2,
                lease_expires_at=NOW()+interval '1 minute',attempts=attempts+1
                WHERE resource_id=$1 AND job_type='summary_generation' AND status='queued' RETURNING *`, id, runner.instanceID); err != nil {
			t.Fatal(err)
		}
		runner.runClaimedJob(0, &pending)
		result, err := db.GetSummary(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if result.Status != models.StatusFailed || !strings.Contains(result.ErrorMessage, expectedError) || result.SummaryText != tc.result || result.ModelUsed != "openai/gpt-4o" || renameCalls != 1 {
			t.Fatalf("video recovery: status=%s message=%q model=%q text=%q calls=%d", result.Status, result.ErrorMessage, result.ModelUsed, result.SummaryText, renameCalls)
		}
	}
}

func TestTextMigrationKeepsExplicitVideoSelections(t *testing.T) {
	prior := &models.Summary{SummaryText: "Saved result", ModelUsed: "old"}
	for _, tc := range []struct {
		payload SummaryPayload
		want    string
	}{
		{SummaryPayload{Model: "old"}, ""},
		{SummaryPayload{Model: "old", ExplicitModel: true}, "old"},
		{SummaryPayload{Model: "old", PendingUsage: json.RawMessage(`{}`)}, "old"},
		{SummaryPayload{Model: "old", UsageDispatch: json.RawMessage(`{}`)}, "old"},
		{SummaryPayload{Model: "another"}, "another"},
	} {
		if got := tc.payload.modelForDispatch(prior); got != tc.want {
			t.Errorf("payload %+v selected %q, want %q", tc.payload, got, tc.want)
		}
	}
}
