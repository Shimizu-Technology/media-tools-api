package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
	"github.com/google/uuid"
)

func TestModelRetirementTerminalizesResumedSpeechWithoutCharging(t *testing.T) {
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
	_, err := db.ExecContext(ctx, `INSERT INTO audio_transcriptions
		(id,filename,original_name,user_id,status,transcript_text,summary_text,audio_s3_key)
		VALUES($1,'fixture.wav','Fixture',$2,'pending','Earlier transcript','Earlier summary','synthetic-object')`, id, user)
	if err != nil {
		t.Fatal(err)
	}
	usage, err := db.AccountUsage(ctx, user)
	if err != nil || usage.TranscriptionSeconds != 60 {
		t.Fatalf("queued reservation = %+v, error = %v", usage, err)
	}
	// The pending insert must enqueue through the real trigger. Simulate an
	// older worker stopping after it acquired the job, before any paid work.
	if _, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET status='processing' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE background_jobs SET status='running', locked_by='legacy-worker', attempts=1,
		lease_expires_at=NOW()-INTERVAL '1 minute'
		WHERE job_type='audio_transcription' AND resource_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	pool := NewPool(1, 1, db, nil, nil)
	defer pool.Stop()
	pool.SetAudioTranscriber(transcriber)
	// Other package tests may have left eligible jobs in this database.
	// Reclaim only this fixture, without mutating their leases or priority.
	var claimed models.BackgroundJob
	if err := db.GetContext(ctx, &claimed, `UPDATE background_jobs SET locked_by=$2,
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

	saved, err := db.GetAudioTranscription(ctx, id)
	if err != nil || saved.Status != "failed" || !strings.Contains(saved.ErrorMessage, "Speech transcription is unavailable") ||
		saved.TranscriptText != "Earlier transcript" || saved.SummaryText != "Earlier summary" || saved.AudioS3Key != "synthetic-object" {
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
			stale.runClaimedJob(0, &claimed)
			current, err := db.GetAudioTranscription(ctx, id)
			if err != nil || current.SummaryStatus == "failed" {
				t.Fatalf("stale worker ended the current attempt: %+v, %v", current, err)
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
