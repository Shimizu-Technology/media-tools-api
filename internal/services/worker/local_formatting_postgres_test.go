package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/transcriptformat"
	"github.com/google/uuid"
)

func TestLocalFormattingManualAutomaticLegacyAndRetryAtAICap(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	db, err := database.New(url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.RunMigrations("../../../migrations"); err != nil {
		t.Fatal(err)
	}

	var remoteCalls atomic.Int32
	origTransport := http.DefaultTransport
	http.DefaultTransport = emailTestTransport(func(r *http.Request) (*http.Response, error) {
		remoteCalls.Add(1)
		return nil, errors.New("unexpected remote formatting call to " + r.URL.String())
	})
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	ctx := context.Background()
	userID := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,email,name,password_hash) VALUES($1,$2,'Local Format Fixture','synthetic-test-hash')`, userID, userID+"@example.invalid"); err != nil {
		t.Fatal(err)
	}
	// Cap the account at 1 AI request and consume that 1 slot so the account is at the AI limit.
	if err := db.EnsureUsagePolicy(ctx, userID, 60, 1, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ReserveAIRequest(ctx, userID); err != nil {
		t.Fatal(err)
	}

	// Verify metered work is still capped!
	if _, err := db.ReserveAIRequest(ctx, userID); !database.IsUsageCap(err) {
		t.Fatalf("metered AI request was not capped at limit: err=%v", err)
	}

	pool := NewPool(1, 10, db, nil, nil)
	defer pool.cancel()

	spoken := strings.Join([]string{
		"Dr. Maria Santos opened the Hagåtña harbor review at 9:30 a.m. with 1,250 dollars remaining.",
		"Ken asked whether the Tamuning repeater cutover on May 12 still needs an extra splice enclosure, and Maria confirmed it does.",
		"That raises the conduit budget to $4,850.00 and moves the cutover to May 19, 2027—pending sign-off.",
		"Meanwhile, Elena reviewed Håfa Adai onboarding notes, café wifi stability, and 東京タワーの確認が必要です。",
		"Finally, Alex promised to publish the complete rollback checklist and verification steps by Friday afternoon so every operator can review them before cutover!",
		"Everyone agreed to reconvene Monday morning with updated field measurements and confirm the final deployment window.",
	}, " ")

	runFormattingJob := func(t *testing.T, audioID string) {
		t.Helper()
		var queueID, leaseToken string
		owner := uuid.NewString()
		if err := db.QueryRowContext(ctx, `
			UPDATE background_jobs
			SET status='running', attempts=attempts+1, locked_by=$2, locked_at=NOW(),
				lease_expires_at=clock_timestamp()+interval '1 minute', lease_token=gen_random_uuid()
			WHERE job_type='audio_transcript_formatting' AND resource_id=$1 AND status='queued'
			RETURNING id, lease_token`, audioID, owner).Scan(&queueID, &leaseToken); err != nil {
			t.Fatalf("claim formatting job for %s: %v", audioID, err)
		}
		job := Job{ID: audioID, QueueID: queueID, leaseOwner: owner, leaseToken: leaseToken}
		if err := pool.processAudioTranscriptFormatting(job); err != nil {
			t.Fatalf("processAudioTranscriptFormatting(%s): %v", audioID, err)
		}
		if err := db.CompleteBackgroundJobWithLease(ctx, job.lease()); err != nil {
			t.Fatalf("complete formatting job(%s): %v", audioID, err)
		}
	}

	// 1. Automatic formatting queued during audio completion at AI cap.
	var autoID string
	if err := db.QueryRowContext(ctx, `INSERT INTO audio_transcriptions(filename,original_name,status,user_id) VALUES('auto.m4a','Auto fixture','processing',$1) RETURNING id`, userID).Scan(&autoID); err != nil {
		t.Fatal(err)
	}
	txOwner := uuid.NewString()
	var txJobID, txToken string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO background_jobs(job_type,resource_id,status,attempts,locked_by,lease_expires_at,lease_token)
		VALUES('audio_transcription',$1,'running',1,$2,clock_timestamp()+interval '1 minute',gen_random_uuid())
		RETURNING id, lease_token`, autoID, txOwner).Scan(&txJobID, &txToken); err != nil {
		t.Fatal(err)
	}
	at := &models.AudioTranscription{
		ID:               autoID,
		Status:           "completed",
		TranscriptText:   spoken,
		WordCount:        len(strings.Fields(spoken)),
		FormattingStatus: "pending",
		OmittedRanges:    json.RawMessage("[]"),
	}
	updated, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, database.JobLease{JobID: txJobID, Owner: txOwner, Token: txToken}, at, nil)
	if err != nil || !updated {
		t.Fatalf("complete audio transcription: updated=%v err=%v", updated, err)
	}
	var autoPriority int
	if err := db.QueryRowContext(ctx, `SELECT priority FROM background_jobs WHERE job_type='audio_transcript_formatting' AND resource_id=$1 AND status='queued'`, autoID).Scan(&autoPriority); err != nil {
		t.Fatal(err)
	}
	if autoPriority != database.PriorityAudioTranscriptFormatting {
		t.Fatalf("automatic formatting priority = %d, want %d", autoPriority, database.PriorityAudioTranscriptFormatting)
	}
	runFormattingJob(t, autoID)

	// 2. Manual formatting at AI cap.
	var manualID string
	if err := db.QueryRowContext(ctx, `INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,user_id) VALUES('manual.m4a','Manual fixture','completed',$1,'none',$2) RETURNING id`, spoken, userID).Scan(&manualID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueueAudioTranscriptFormatting(ctx, manualID); err != nil {
		t.Fatalf("manual QueueAudioTranscriptFormatting at AI cap failed: %v", err)
	}
	runFormattingJob(t, manualID)

	// 3. Legacy pre-rollout pending job (priority 0, old payload) at AI cap.
	var legacyID string
	if err := db.QueryRowContext(ctx, `INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,user_id) VALUES('legacy.m4a','Legacy fixture','completed',$1,'pending',$2) RETURNING id`, spoken, userID).Scan(&legacyID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO background_jobs(job_type,resource_id,payload,status,priority) VALUES('audio_transcript_formatting',$1,'{}'::jsonb,'queued',0)`, legacyID); err != nil {
		t.Fatal(err)
	}
	runFormattingJob(t, legacyID)

	// 4. Explicit retry of an old quota-skipped item (no silent backfill before retry).
	var skippedID string
	const oldCapMsg = "Skipped: monthly AI limit reached; try again next month. The original transcript is available."
	if err := db.QueryRowContext(ctx, `INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,formatting_error_message,user_id) VALUES('skipped.m4a','Skipped fixture','completed',$1,'skipped',$2,$3) RETURNING id`, spoken, oldCapMsg, userID).Scan(&skippedID); err != nil {
		t.Fatal(err)
	}
	// Verify recovery does NOT silently backfill skipped items.
	recovered, err := pool.RecoverAudioTranscriptFormattingJobs(ctx, 50)
	if err != nil {
		t.Fatalf("RecoverAudioTranscriptFormattingJobs: %v", err)
	}
	if recovered != 0 {
		t.Fatalf("recovered=%d, want 0 (no silent backfill of skipped items)", recovered)
	}
	// Verify API JSON retires the obsolete wait-a-month wording without mutating DB.
	loadedSkipped, err := db.GetAudioTranscription(ctx, skippedID)
	if err != nil {
		t.Fatal(err)
	}
	encodedSkipped, err := json.Marshal(loadedSkipped)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(encodedSkipped)), "next month") {
		t.Fatalf("obsolete wait-a-month message still present in API JSON: %s", string(encodedSkipped))
	}
	// Explicit retry succeeds at AI cap.
	if err := db.QueueAudioTranscriptFormatting(ctx, skippedID); err != nil {
		t.Fatalf("explicit retry of skipped item at AI cap failed: %v", err)
	}
	runFormattingJob(t, skippedID)

	// Verify all 4 items completed locally with exact token identity, zero remote calls, and unchanged AI usage.
	for _, id := range []string{autoID, manualID, legacyID, skippedID} {
		got, err := db.GetAudioTranscription(ctx, id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if got.FormattingStatus != "completed" {
			t.Fatalf("%s formatting_status = %q, want completed", id, got.FormattingStatus)
		}
		if got.FormattingModel != transcriptformat.Model || got.FormattingVersion != transcriptformat.Version {
			t.Fatalf("%s model/version = %q/%q, want %q/%q", id, got.FormattingModel, got.FormattingVersion, transcriptformat.Model, transcriptformat.Version)
		}
		if !transcriptformat.ExactTokensEqual(spoken, got.FormattedTranscript) {
			t.Fatalf("%s formatted output altered spoken words/punctuation:\ngot=%q", id, got.FormattedTranscript)
		}
		if !strings.Contains(got.FormattedTranscript, "\n\n") {
			t.Fatalf("%s expected multi-paragraph output, got %q", id, got.FormattedTranscript)
		}
	}

	if remoteCalls.Load() != 0 {
		t.Fatalf("remoteCalls = %d, want 0", remoteCalls.Load())
	}
	usage, err := db.AccountUsage(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if usage.AIRequests != 1 {
		t.Fatalf("AIRequests = %d, want 1 (unchanged)", usage.AIRequests)
	}

	// Verify 061 lease fencing still blocks stale formatting writes.
	staleLease := database.JobLease{JobID: uuid.NewString(), Owner: "stale-worker", Token: uuid.NewString()}
	if err := db.CompleteAudioTranscriptFormattingWithLease(ctx, staleLease, autoID, spoken, transcriptformat.Model, transcriptformat.Version); !errors.Is(err, database.ErrJobLeaseLost) {
		t.Fatalf("stale lease completion error = %v, want ErrJobLeaseLost", err)
	}
}

func TestLocalFormattingYieldsToForegroundTranscriptionAndSummaries(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	db, err := database.New(url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.RunMigrations("../../../migrations"); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	// Drain any leftover queued/running jobs in this isolated test DB so claim order is deterministic.
	if _, err := db.ExecContext(ctx, `UPDATE background_jobs SET status='completed', completed_at=NOW() WHERE status IN ('queued','running')`); err != nil {
		t.Fatal(err)
	}

	userID := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,email,name,password_hash) VALUES($1,$2,'Priority Fixture','synthetic-test-hash')`, userID, userID+"@example.invalid"); err != nil {
		t.Fatal(err)
	}

	newAudio := func(status, transcript string) string {
		var id string
		if err := db.QueryRowContext(ctx, `INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,user_id) VALUES('p.m4a','Priority',$1,$2,'none',$3) RETURNING id`, status, transcript, userID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	// Queue layout and waveform FIRST (older timestamps), then foreground transcription and summary LATER.
	formatID := newAudio("completed", "Some completed transcript text.")
	waveformID := newAudio("completed", "Some waveform transcript text.")
	transcribeID := newAudio("pending", "")
	summaryID := newAudio("completed", "Some summary transcript text.")

	if err := db.QueueAudioTranscriptFormatting(ctx, formatID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO background_jobs(job_type,resource_id,priority,max_attempts) VALUES('audio_waveform',$1,$2,3)`, waveformID, database.PriorityAudioWaveform); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO background_jobs(job_type,resource_id,priority) VALUES('audio_transcription',$1,0) ON CONFLICT (job_type,resource_id) WHERE status IN ('queued','running') DO NOTHING`, transcribeID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO background_jobs(job_type,resource_id,priority) VALUES('audio_summary',$1,0)`, summaryID); err != nil {
		t.Fatal(err)
	}

	var claimedTypes []string
	workerID := "priority-test-worker"
	for i := 0; i < 4; i++ {
		job, err := db.ClaimBackgroundJob(ctx, workerID, time.Minute)
		if err != nil {
			t.Fatalf("claim %d: %v", i, err)
		}
		if job == nil {
			t.Fatalf("claim %d returned nil", i)
		}
		claimedTypes = append(claimedTypes, job.JobType)
		if err := db.CompleteBackgroundJob(ctx, job.ID, workerID); err != nil {
			t.Fatalf("complete %d: %v", i, err)
		}
	}

	// First two must be foreground (audio_transcription, audio_summary); then formatting; then waveform.
	firstTwo := map[string]bool{claimedTypes[0]: true, claimedTypes[1]: true}
	if !firstTwo["audio_transcription"] || !firstTwo["audio_summary"] {
		t.Fatalf("foreground jobs did not run first: claimed=%v", claimedTypes)
	}
	if claimedTypes[2] != "audio_transcript_formatting" || claimedTypes[3] != "audio_waveform" {
		t.Fatalf("background order = %v, want formatting before waveform", claimedTypes)
	}
}

func TestLocalFormattingFailureRetainsRawWords(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	db, err := database.New(url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.RunMigrations("../../../migrations"); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	userID := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,email,name,password_hash) VALUES($1,$2,'Failure Fixture','synthetic-test-hash')`, userID, userID+"@example.invalid"); err != nil {
		t.Fatal(err)
	}
	rawWords := "Exact raw spoken words with punctuation, 123, and Hagåtña."
	var audioID string
	if err := db.QueryRowContext(ctx, `INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,user_id) VALUES('fail.m4a','Fail fixture','completed',$1,'pending',$2) RETURNING id`, rawWords, userID).Scan(&audioID); err != nil {
		t.Fatal(err)
	}
	owner := uuid.NewString()
	var jobID, token string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO background_jobs(job_type,resource_id,status,attempts,locked_by,lease_expires_at,lease_token,priority)
		VALUES('audio_transcript_formatting',$1,'running',1,$2,clock_timestamp()+interval '1 minute',gen_random_uuid(),$3)
		RETURNING id, lease_token`, audioID, owner, database.PriorityAudioTranscriptFormatting).Scan(&jobID, &token); err != nil {
		t.Fatal(err)
	}
	lease := database.JobLease{JobID: jobID, Owner: owner, Token: token}
	if err := db.FailAudioTranscriptFormattingWithLease(ctx, lease, audioID, "Paragraph layout could not finish. The original transcript is still available."); err != nil {
		t.Fatalf("FailAudioTranscriptFormattingWithLease: %v", err)
	}
	got, err := db.GetAudioTranscription(ctx, audioID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "completed" || got.FormattingStatus != "failed" || got.TranscriptText != rawWords {
		t.Fatalf("unexpected state after formatting failure: status=%q fmt=%q text=%q", got.Status, got.FormattingStatus, got.TranscriptText)
	}
}
