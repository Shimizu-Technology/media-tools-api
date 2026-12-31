package worker

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/transcriptformat"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	emailservice "github.com/Shimizu-Technology/media-tools-api/internal/services/email"
	"github.com/google/uuid"
)

type emailTestTransport func(*http.Request) (*http.Response, error)

func (f emailTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestDurableAuthEmailRequeueAndDelivery(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	db, err := database.New(url)
	if err != nil {
		t.Fatal("connect test database")
	}
	t.Cleanup(func() { _ = db.Close() })
	if err = db.RunMigrations("../../../migrations"); err != nil {
		t.Fatal(err)
	}
	service, _ := emailservice.New("resend", "synthetic-unit-key", "Media Tools <test@example.invalid>", "synthetic-worker-secret")
	id := uuid.NewString()
	address := uuid.NewString() + "@example.invalid"
	sealed, _ := service.Seal(emailservice.CodeMessage(address, "456789", "signup"))
	ch := database.EmailChallenge{ID: id, Purpose: "signup", Email: address, CodeHash: service.CodeHash(id, "456789"), PasswordHash: "synthetic-encoded-password-hash"}
	if _, err = db.IssueEmailChallenge(context.Background(), ch, sealed); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM background_jobs WHERE resource_id=$1`, id)
		_, _ = db.Exec(`DELETE FROM auth_email_challenges WHERE id=$1`, id)
	})
	pool := NewPool(1, 10, db, nil, nil)
	defer pool.cancel()
	pool.SetEmailService(service)
	calls := 0
	service.Client = &http.Client{Transport: emailTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Idempotency-Key") != "auth-email/"+id {
			t.Error("idempotency key changed")
		}
		status := 429
		if calls > 1 {
			status = 200
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": []string{"40"}}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	claim := func() *models.BackgroundJob {
		var job models.BackgroundJob
		err := db.Get(&job, `UPDATE background_jobs SET status='running',attempts=attempts+1,locked_by=$2,lease_expires_at=NOW()+INTERVAL '5 minutes' WHERE resource_id=$1 RETURNING *`, id, pool.instanceID)
		if err != nil {
			t.Fatal(err)
		}
		return &job
	}
	pool.runClaimedJob(1, claim())
	var status string
	var runAt time.Time
	if err = db.QueryRow(`SELECT status,run_at FROM background_jobs WHERE resource_id=$1`, id).Scan(&status, &runAt); err != nil || status != "queued" || time.Until(runAt) < 35*time.Second {
		t.Fatal("provider throttle not durably requeued")
	}
	// Simulate process replacement. It reads the same encrypted outbox and uses
	// the same provider key; no process-local secret or body needs recovery.
	pool2 := NewPool(1, 10, db, nil, nil)
	defer pool2.cancel()
	pool2.SetEmailService(service)
	pool.instanceID = pool2.instanceID
	pool2.runClaimedJob(1, claim())
	if err = db.Get(&status, `SELECT status FROM background_jobs WHERE resource_id=$1`, id); err != nil || status != "completed" || calls != 2 {
		t.Fatal("retry did not complete")
	}
	var stored string
	if err = db.Get(&stored, `SELECT sealed FROM auth_email_outbox WHERE id=$1`, id); err != nil || stored != "" {
		t.Fatal("delivered secret payload retained")
	}
}

func TestAutomaticEnrichmentChecksCapBeforeProvider(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	db, err := database.New(url)
	if err != nil {
		t.Fatal("connect test database")
	}
	t.Cleanup(func() { _ = db.Close() })
	if err = db.RunMigrations("../../../migrations"); err != nil {
		t.Fatal(err)
	}
	var userID, audioID string
	if err = db.QueryRow(`INSERT INTO users(email,password_hash,name) VALUES($1,'','Automatic quota') RETURNING id`, uuid.NewString()+"@example.invalid").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM users WHERE id=$1`, userID) })
	if err = db.EnsureUsagePolicy(context.Background(), userID, 300, 1, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ReserveAIRequest(context.Background(), userID); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(`INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,summary_status,user_id) VALUES('quota.m4a','New Recording','completed','Synthetic quota fixture.','pending',$1) RETURNING id`, userID).Scan(&audioID); err != nil {
		t.Fatal(err)
	}
	// A configured synthetic route must stop at the usage gate.
	original := http.DefaultTransport
	http.DefaultTransport = emailTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("quota-refused work reached HTTP transport")
		return nil, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	pool := NewPool(1, 10, db, nil, summary.New("synthetic-key", "fixture/model"))
	defer pool.cancel()
	for _, source := range []string{"New Recording", ""} {
		payload, _ := json.Marshal(AudioSummaryPayload{AudioID: audioID, Automatic: true, TitleSource: source})
		err = runAudioSummaryFixture(t, pool, audioID, payload)
		if err != nil {
			t.Fatal(err)
		}
		var status, message, transcriptStatus string
		if err = db.QueryRow(`SELECT summary_status,summary_error_message,status FROM audio_transcriptions WHERE id=$1`, audioID).Scan(&status, &message, &transcriptStatus); err != nil || status != "skipped" || !strings.Contains(message, "monthly AI limit") || transcriptStatus != "completed" {
			t.Fatal("automatic cap did not skip enrichment and preserve transcription", err)
		}
	}
}

func TestFormattingJobsChargeCapAndCannotRequeueWhenCapped(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	db, err := database.New(url)
	if err != nil {
		t.Fatal("connect local database")
	}
	t.Cleanup(func() { _ = db.Close() })
	if err = db.RunMigrations("../../../migrations"); err != nil {
		t.Fatal(err)
	}
	var userID string
	if err = db.QueryRow(`INSERT INTO users(email,password_hash) VALUES($1,'') RETURNING id`, uuid.NewString()+"@example.invalid").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM users WHERE id=$1`, userID) })
	if err = db.EnsureUsagePolicy(context.Background(), userID, 300, 1, "", ""); err != nil {
		t.Fatal(err)
	}
	calls := 0
	original := http.DefaultTransport
	http.DefaultTransport = emailTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "api.openai.com" || r.URL.Host == "openrouter.ai" {
			calls++
			return nil, errors.New("unexpected remote formatting call")
		}
		return original.RoundTrip(r)
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	pool := NewPool(1, 10, db, nil, nil)
	defer pool.cancel()
	pool.SetTranscriptFormatter(transcriptformat.New())
	// Exhaust the monthly AI cap first to prove local formatting still succeeds
	// with zero remote calls and zero usage change.
	if _, err = db.ReserveAIRequest(context.Background(), userID); err != nil {
		t.Fatal(err)
	}
	var ids []string
	t.Cleanup(func() {
		for _, id := range ids {
			_, _ = db.Exec(`DELETE FROM background_jobs WHERE resource_id=$1`, id)
			_, _ = db.Exec(`DELETE FROM audio_transcriptions WHERE id=$1`, id)
		}
	})
	for i := 0; i < 2; i++ {
		var audioID string
		if err = db.QueryRow(`INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,user_id) VALUES('quota.m4a','Quota fixture','completed','Synthetic quota fixture.','pending',$1) RETURNING id`, userID).Scan(&audioID); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, audioID)
		var closed atomic.Bool
		job := Job{ID: audioID, leaseOwner: uuid.NewString(), alreadyClosed: &closed}
		if err = db.QueryRow(`INSERT INTO background_jobs(job_type,resource_id,status,attempts,locked_by,lease_expires_at,priority)
			VALUES('audio_transcript_formatting',$1,'running',1,$2,NOW()+interval '1 minute',3) RETURNING id,lease_token`, audioID, job.leaseOwner).Scan(&job.QueueID, &job.leaseToken); err != nil {
			t.Fatal(err)
		}
		if err = pool.processAudioTranscriptFormatting(job); err != nil {
			t.Fatal(err)
		}
		if !closed.Load() {
			t.Fatalf("expected atomic lease close for formatting job %s", job.QueueID)
		}
		var jobStatus string
		if err = db.QueryRow(`SELECT status FROM background_jobs WHERE id=$1`, job.QueueID).Scan(&jobStatus); err != nil || jobStatus != "completed" {
			t.Fatalf("formatting job status = %q (err=%v), want completed", jobStatus, err)
		}
	}
	usage, err := db.AccountUsage(context.Background(), userID)
	if err != nil || usage.AIRequests != 1 || calls != 0 {
		t.Fatalf("local formatting charged AI quota or made remote calls: usage=%v calls=%d err=%v", usage, calls, err)
	}
	for _, id := range ids {
		var status, transcriptionStatus, formatted string
		if err = db.QueryRow(`SELECT formatting_status,status,formatted_transcript_text FROM audio_transcriptions WHERE id=$1`, id).Scan(&status, &transcriptionStatus, &formatted); err != nil || status != "completed" || transcriptionStatus != "completed" || formatted != "Synthetic quota fixture." {
			t.Fatalf("local formatting did not complete cleanly at AI cap: status=%q tx=%q formatted=%q err=%v", status, transcriptionStatus, formatted, err)
		}
		if err = db.QueueAudioTranscriptFormatting(context.Background(), id); err != nil {
			t.Fatalf("local formatting requeue at AI cap failed: %v", err)
		}
	}
}
