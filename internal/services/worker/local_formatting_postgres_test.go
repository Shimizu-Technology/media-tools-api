package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/jackc/pgx/v5/pgconn"
)

func registerLocalFormattingFixtureCleanup(t *testing.T, db *database.DB, userID string, audioIDs *[]string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, id := range *audioIDs {
			_, _ = db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id = $1`, id)
			_, _ = db.ExecContext(ctx, `DELETE FROM audio_transcriptions WHERE id = $1`, id)
		}
		if userID != "" {
			_, _ = db.ExecContext(ctx, `DELETE FROM account_ai_request_reservations WHERE user_id = $1`, userID)
			_, _ = db.ExecContext(ctx, `DELETE FROM account_monthly_usage WHERE user_id = $1`, userID)
			_, _ = db.ExecContext(ctx, `DELETE FROM account_usage_policies WHERE user_id = $1`, userID)
			_, _ = db.ExecContext(ctx, `DELETE FROM users WHERE id = $1`, userID)
		}
	})
}

func TestLocalFormattingManualAutomaticLegacyAndRetryAtAICap(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	// Startup recovery scans every eligible item. Keep other tests' records
	// out of its reach, including legacy fixtures with no queue row.
	db := openIsolatedSchemaDB(t, url)

	var remoteCalls atomic.Int32
	origTransport := http.DefaultTransport
	http.DefaultTransport = emailTestTransport(func(r *http.Request) (*http.Response, error) {
		remoteCalls.Add(1)
		return nil, errors.New("unexpected remote formatting call to " + r.URL.String())
	})
	t.Cleanup(func() { http.DefaultTransport = origTransport })

	ctx := context.Background()
	userID := uuid.NewString()
	var audioIDs []string
	registerLocalFormattingFixtureCleanup(t, db, userID, &audioIDs)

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
		var closed atomic.Bool
		job := Job{ID: audioID, QueueID: queueID, leaseOwner: owner, leaseToken: leaseToken, alreadyClosed: &closed}
		if err := pool.processAudioTranscriptFormatting(job); err != nil {
			t.Fatalf("processAudioTranscriptFormatting(%s): %v", audioID, err)
		}
		if !closed.Load() {
			t.Fatalf("processAudioTranscriptFormatting(%s) did not atomically mark lease closed", audioID)
		}
		var jobStatus string
		if err := db.QueryRowContext(ctx, `SELECT status FROM background_jobs WHERE id=$1`, queueID).Scan(&jobStatus); err != nil {
			t.Fatalf("load formatting job status(%s): %v", audioID, err)
		}
		if jobStatus != "completed" {
			t.Fatalf("formatting job status(%s) = %q, want completed", audioID, jobStatus)
		}
	}

	// 1. Automatic formatting queued during audio completion at AI cap.
	var autoID string
	if err := db.QueryRowContext(ctx, `INSERT INTO audio_transcriptions(filename,original_name,status,user_id) VALUES('auto.m4a','Auto fixture','processing',$1) RETURNING id`, userID).Scan(&autoID); err != nil {
		t.Fatal(err)
	}
	audioIDs = append(audioIDs, autoID)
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
	audioIDs = append(audioIDs, manualID)
	if err := db.QueueAudioTranscriptFormatting(ctx, manualID); err != nil {
		t.Fatalf("manual QueueAudioTranscriptFormatting at AI cap failed: %v", err)
	}
	runFormattingJob(t, manualID)

	// 3. Legacy pre-rollout pending job (priority 0, old payload) at AI cap.
	var legacyID string
	if err := db.QueryRowContext(ctx, `INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,user_id) VALUES('legacy.m4a','Legacy fixture','completed',$1,'pending',$2) RETURNING id`, spoken, userID).Scan(&legacyID); err != nil {
		t.Fatal(err)
	}
	audioIDs = append(audioIDs, legacyID)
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
	audioIDs = append(audioIDs, skippedID)
	// Verify recovery does NOT silently backfill this skipped item (check by exact ID,
	// not global recovered count, so unrelated fixture rows cannot cause false failures).
	if _, err := pool.RecoverAudioTranscriptFormattingJobs(ctx, 50); err != nil {
		t.Fatalf("RecoverAudioTranscriptFormattingJobs: %v", err)
	}
	var skippedJobs int
	if err := db.GetContext(ctx, &skippedJobs, `SELECT COUNT(*) FROM background_jobs WHERE job_type='audio_transcript_formatting' AND resource_id=$1`, skippedID); err != nil {
		t.Fatal(err)
	}
	if skippedJobs != 0 {
		t.Fatalf("skipped item %s got %d formatting jobs during recovery, want 0 (no silent backfill)", skippedID, skippedJobs)
	}
	// Verify API JSON retires the obsolete wait-a-month wording without mutating DB.
	loadedSkipped, err := db.GetAudioTranscription(ctx, skippedID)
	if err != nil {
		t.Fatal(err)
	}
	if loadedSkipped.FormattingStatus != "skipped" {
		t.Fatalf("skipped item formatting_status = %q after recovery, want skipped", loadedSkipped.FormattingStatus)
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
	if err := db.CompleteAudioTranscriptFormattingWithLease(ctx, staleLease, autoID, 0, spoken, transcriptformat.Model, transcriptformat.Version); !errors.Is(err, database.ErrJobLeaseLost) {
		t.Fatalf("stale lease completion error = %v, want ErrJobLeaseLost", err)
	}
}

func openIsolatedSchemaDB(t *testing.T, baseURL string) *database.DB {
	t.Helper()
	admin, err := database.New(baseURL)
	if err != nil {
		t.Fatal(err)
	}
	schema := "fmt_prio_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(t.Context(), `CREATE SCHEMA `+schema); err != nil {
		_ = admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`); err != nil {
			t.Errorf("drop isolated formatting schema: %v", err)
		}
		_ = admin.Close()
	})
	sep := "?"
	if strings.Contains(baseURL, "?") {
		sep = "&"
	}
	db, err := database.New(baseURL + sep + "search_path=" + schema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.RunMigrations("../../../migrations"); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestLocalFormattingYieldsToForegroundTranscriptionAndSummaries(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	// Run against an isolated schema inside the test database so claim and wake
	// order assertions are deterministic without mutating any unrelated rows.
	db := openIsolatedSchemaDB(t, url)

	ctx := context.Background()
	userID := uuid.NewString()
	var audioIDs []string
	registerLocalFormattingFixtureCleanup(t, db, userID, &audioIDs)

	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,email,name,password_hash) VALUES($1,$2,'Priority Fixture','synthetic-test-hash')`, userID, userID+"@example.invalid"); err != nil {
		t.Fatal(err)
	}

	newAudio := func(status, transcript string) string {
		var id string
		if err := db.QueryRowContext(ctx, `INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,user_id) VALUES('p.m4a','Priority',$1,$2,'none',$3) RETURNING id`, status, transcript, userID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		audioIDs = append(audioIDs, id)
		return id
	}

	// Isolate this test's fixtures with ancient timestamps without mutating any
	// unrelated rows in background_jobs.
	baseTime := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

	legacyFormatID := newAudio("completed", "Legacy priority-0 transcript text.")
	formatID := newAudio("completed", "Priority-3 transcript text.")
	waveformID := newAudio("completed", "Waveform transcript text.")
	transcribeID := newAudio("pending", "")
	summaryID := newAudio("completed", "Summary transcript text.")

	// Older legacy priority-0 layout FIRST, then newer priority-3 layout, waveform,
	// and newer foreground transcription/summary.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO background_jobs(job_type,resource_id,payload,status,priority,run_at,created_at)
		VALUES('audio_transcript_formatting',$1,'{}'::jsonb,'queued',0,$2,$2)`,
		legacyFormatID, baseTime.Add(1*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := db.QueueAudioTranscriptFormatting(ctx, formatID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE background_jobs SET run_at=$2, created_at=$2
		WHERE job_type='audio_transcript_formatting' AND resource_id=$1`,
		formatID, baseTime.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO background_jobs(job_type,resource_id,priority,max_attempts,run_at,created_at)
		VALUES('audio_waveform',$1,$2,3,$3,$3)`,
		waveformID, database.PriorityAudioWaveform, baseTime.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO background_jobs(job_type,resource_id,priority,run_at,created_at)
		VALUES('audio_transcription',$1,0,$2,$2)
		ON CONFLICT (job_type,resource_id) WHERE status IN ('queued','running')
		DO UPDATE SET run_at=$2, created_at=$2`,
		transcribeID, baseTime.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO background_jobs(job_type,resource_id,priority,run_at,created_at)
		VALUES('audio_summary',$1,0,$2,$2)`,
		summaryID, baseTime.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}

	workerID := "priority-test-worker"

	// 1-2. Foreground jobs must be claimed before older legacy priority-0 layout.
	first, err := db.ClaimBackgroundJob(ctx, workerID, time.Minute)
	if err != nil || first == nil || first.ResourceID != transcribeID || first.JobType != "audio_transcription" {
		t.Fatalf("claim 1 = %+v (err=%v), want audio_transcription %s", first, err, transcribeID)
	}
	if err := db.CompleteBackgroundJobWithLease(ctx, database.JobLease{JobID: first.ID, Owner: workerID, Token: *first.LeaseToken}); err != nil {
		t.Fatal(err)
	}

	second, err := db.ClaimBackgroundJob(ctx, workerID, time.Minute)
	if err != nil || second == nil || second.ResourceID != summaryID || second.JobType != "audio_summary" {
		t.Fatalf("claim 2 = %+v (err=%v), want audio_summary %s", second, err, summaryID)
	}
	if err := db.CompleteBackgroundJobWithLease(ctx, database.JobLease{JobID: second.ID, Owner: workerID, Token: *second.LeaseToken}); err != nil {
		t.Fatal(err)
	}

	// 3. Older legacy priority-0 layout is claimed next (effective priority 3, older than priority-3 layout).
	legacyClaim, err := db.ClaimBackgroundJob(ctx, workerID, time.Minute)
	if err != nil || legacyClaim == nil || legacyClaim.ResourceID != legacyFormatID {
		t.Fatalf("claim 3 = %+v (err=%v), want legacy formatting %s", legacyClaim, err, legacyFormatID)
	}

	// While legacy priority-0 layout is RUNNING:
	// - Busy detection must treat it as occupying the maintenance slot so priority-3 layout & waveform are NOT claimed.
	// - NextBackgroundJobWake must NOT return the year-2000 run_at of the waiting maintenance jobs.
	// - A newly arriving foreground job MUST still be claimed immediately.
	wakeWhileLegacyBusy, err := db.NextBackgroundJobWake(ctx)
	if err != nil || wakeWhileLegacyBusy == nil {
		t.Fatalf("NextBackgroundJobWake while legacy layout busy = (%v, %v), want non-nil future wake", wakeWhileLegacyBusy, err)
	}
	if wakeWhileLegacyBusy.Before(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("NextBackgroundJobWake woke on blocked maintenance job (%v) while legacy priority-0 layout was running", wakeWhileLegacyBusy)
	}
	if blocked, err := db.ClaimBackgroundJob(ctx, workerID+"-other", time.Minute); err != nil {
		t.Fatalf("ClaimBackgroundJob while legacy layout busy: %v", err)
	} else if blocked != nil && (blocked.ResourceID == formatID || blocked.ResourceID == waveformID) {
		t.Fatalf("maintenance slot violated while legacy priority-0 layout running: claimed %+v", blocked)
	}

	urgentTranscribeID := newAudio("pending", "")
	if _, err := db.ExecContext(ctx, `
		INSERT INTO background_jobs(job_type,resource_id,priority,run_at,created_at)
		VALUES('audio_transcription',$1,0,$2,$2)
		ON CONFLICT (job_type,resource_id) WHERE status IN ('queued','running')
		DO UPDATE SET run_at=$2, created_at=$2`,
		urgentTranscribeID, baseTime.Add(6*time.Second)); err != nil {
		t.Fatal(err)
	}
	urgentClaim, err := db.ClaimBackgroundJob(ctx, workerID+"-fg", time.Minute)
	if err != nil || urgentClaim == nil || urgentClaim.ResourceID != urgentTranscribeID {
		t.Fatalf("foreground job blocked by running legacy priority-0 layout: got %+v err=%v", urgentClaim, err)
	}
	if err := db.CompleteBackgroundJobWithLease(ctx, database.JobLease{JobID: urgentClaim.ID, Owner: workerID + "-fg", Token: *urgentClaim.LeaseToken}); err != nil {
		t.Fatal(err)
	}

	// Complete legacy layout so remaining maintenance jobs proceed in priority order.
	if err := db.CompleteBackgroundJobWithLease(ctx, database.JobLease{JobID: legacyClaim.ID, Owner: workerID, Token: *legacyClaim.LeaseToken}); err != nil {
		t.Fatal(err)
	}

	fourth, err := db.ClaimBackgroundJob(ctx, workerID, time.Minute)
	if err != nil || fourth == nil || fourth.ResourceID != formatID || fourth.JobType != "audio_transcript_formatting" {
		t.Fatalf("claim 4 = %+v (err=%v), want priority-3 formatting %s", fourth, err, formatID)
	}
	if err := db.CompleteBackgroundJobWithLease(ctx, database.JobLease{JobID: fourth.ID, Owner: workerID, Token: *fourth.LeaseToken}); err != nil {
		t.Fatal(err)
	}

	waveformClaim, err := db.ClaimBackgroundJob(ctx, workerID, time.Minute)
	if err != nil || waveformClaim == nil || waveformClaim.ResourceID != waveformID || waveformClaim.JobType != "audio_waveform" {
		t.Fatalf("claim 5 = %+v (err=%v), want audio_waveform %s", waveformClaim, err, waveformID)
	}

	// While audio_waveform is RUNNING, a queued legacy priority-0 layout MUST NOT be
	// claimed or trigger an immediate wake in NextBackgroundJobWake.
	queuedLegacyID := newAudio("completed", "Queued legacy priority-0 while waveform busy.")
	if _, err := db.ExecContext(ctx, `
		INSERT INTO background_jobs(job_type,resource_id,payload,status,priority,run_at,created_at)
		VALUES('audio_transcript_formatting',$1,'{}'::jsonb,'queued',0,$2,$2)`,
		queuedLegacyID, baseTime); err != nil {
		t.Fatal(err)
	}
	wakeWhileWaveformBusy, err := db.NextBackgroundJobWake(ctx)
	if err != nil || wakeWhileWaveformBusy == nil {
		t.Fatalf("NextBackgroundJobWake while waveform busy = (%v, %v)", wakeWhileWaveformBusy, err)
	}
	if wakeWhileWaveformBusy.Before(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("NextBackgroundJobWake treated queued legacy priority-0 layout as foreground (%v)", wakeWhileWaveformBusy)
	}
	if blocked, err := db.ClaimBackgroundJob(ctx, workerID+"-other2", time.Minute); err != nil {
		t.Fatalf("ClaimBackgroundJob while waveform busy: %v", err)
	} else if blocked != nil && blocked.ResourceID == queuedLegacyID {
		t.Fatalf("queued legacy priority-0 layout bypassed running waveform maintenance slot: %+v", blocked)
	}
	// While waveform is running and layout is deferred, foreground transcription can still claim.
	fgDuringWaveformID := newAudio("pending", "")
	if _, err := db.ExecContext(ctx, `
		INSERT INTO background_jobs(job_type,resource_id,priority,run_at,created_at)
		VALUES('audio_transcription',$1,0,$2,$2)
		ON CONFLICT (job_type,resource_id) WHERE status IN ('queued','running')
		DO UPDATE SET run_at=$2, created_at=$2`,
		fgDuringWaveformID, baseTime.Add(7*time.Second)); err != nil {
		t.Fatal(err)
	}
	fgDuringWaveform, err := db.ClaimBackgroundJob(ctx, workerID+"-fg2", time.Minute)
	if err != nil || fgDuringWaveform == nil || fgDuringWaveform.ResourceID != fgDuringWaveformID {
		t.Fatalf("foreground transcription blocked by running waveform: got %+v err=%v", fgDuringWaveform, err)
	}
	if err := db.CompleteBackgroundJobWithLease(ctx, database.JobLease{JobID: fgDuringWaveform.ID, Owner: workerID + "-fg2", Token: *fgDuringWaveform.LeaseToken}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteBackgroundJobWithLease(ctx, database.JobLease{JobID: waveformClaim.ID, Owner: workerID, Token: *waveformClaim.LeaseToken}); err != nil {
		t.Fatal(err)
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
	t.Cleanup(func() { _ = db.Close() })
	if err := db.RunMigrations("../../../migrations"); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	userID := uuid.NewString()
	var audioIDs []string
	registerLocalFormattingFixtureCleanup(t, db, userID, &audioIDs)

	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,email,name,password_hash) VALUES($1,$2,'Failure Fixture','synthetic-test-hash')`, userID, userID+"@example.invalid"); err != nil {
		t.Fatal(err)
	}
	rawWords := "Exact raw spoken words with punctuation, 123, and Hagåtña."
	var audioID string
	if err := db.QueryRowContext(ctx, `INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,user_id) VALUES('fail.m4a','Fail fixture','completed',$1,'pending',$2) RETURNING id`, rawWords, userID).Scan(&audioID); err != nil {
		t.Fatal(err)
	}
	audioIDs = append(audioIDs, audioID)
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
	var jobStatus string
	if err := db.QueryRowContext(ctx, `SELECT status FROM background_jobs WHERE id=$1`, jobID).Scan(&jobStatus); err != nil {
		t.Fatal(err)
	}
	if jobStatus != "failed" {
		t.Fatalf("background_jobs status after atomic failure = %q, want failed", jobStatus)
	}
}

func TestLocalFormattingAdmissionConflictRollbackAndClaimableUpsert(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	db, err := database.New(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.RunMigrations("../../../migrations"); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	userID := uuid.NewString()
	var audioIDs []string
	registerLocalFormattingFixtureCleanup(t, db, userID, &audioIDs)

	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,email,name,password_hash) VALUES($1,$2,'Admission Fixture','synthetic-test-hash')`, userID, userID+"@example.invalid"); err != nil {
		t.Fatal(err)
	}

	// 1. Conflict against a running job must fail with ErrAudioFormattingNotQueueable
	// and rollback the audio_transcriptions update (no orphaned 'pending' state).
	var conflictID string
	const prevErr = "Previous failure preserved."
	if err := db.QueryRowContext(ctx, `
		INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,formatting_error_message,user_id)
		VALUES('conflict.m4a','Conflict fixture','completed','Raw transcript text.','failed',$1,$2) RETURNING id`,
		prevErr, userID).Scan(&conflictID); err != nil {
		t.Fatal(err)
	}
	audioIDs = append(audioIDs, conflictID)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO background_jobs(job_type,resource_id,status,attempts,locked_by,lease_expires_at,lease_token,priority)
		VALUES('audio_transcript_formatting',$1,'running',1,'active-worker',clock_timestamp()+interval '1 minute',gen_random_uuid(),$2)`,
		conflictID, database.PriorityAudioTranscriptFormatting); err != nil {
		t.Fatal(err)
	}
	if err := db.QueueAudioTranscriptFormatting(ctx, conflictID); !errors.Is(err, database.ErrAudioFormattingNotQueueable) {
		t.Fatalf("QueueAudioTranscriptFormatting with running job = %v, want ErrAudioFormattingNotQueueable", err)
	}
	afterConflict, err := db.GetAudioTranscription(ctx, conflictID)
	if err != nil {
		t.Fatal(err)
	}
	if afterConflict.FormattingStatus != "failed" || afterConflict.FormattingError != prevErr {
		t.Fatalf("admission conflict did not rollback audio row: status=%q err=%q", afterConflict.FormattingStatus, afterConflict.FormattingError)
	}

	// 2. Upsert over an existing queued row with exhausted attempts and future run_at
	// must reset it into a valid, immediately claimable queued job.
	var staleQueuedID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,user_id)
		VALUES('queued.m4a','Stale queued fixture','completed','Raw transcript text.','failed',$1) RETURNING id`,
		userID).Scan(&staleQueuedID); err != nil {
		t.Fatal(err)
	}
	audioIDs = append(audioIDs, staleQueuedID)
	if _, err := db.ExecContext(ctx, `
		INSERT INTO background_jobs(job_type,resource_id,status,attempts,max_attempts,priority,run_at,last_error)
		VALUES('audio_transcript_formatting',$1,'queued',5,5,0,NOW()+interval '1 hour','old error')`,
		staleQueuedID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueueAudioTranscriptFormatting(ctx, staleQueuedID); err != nil {
		t.Fatalf("QueueAudioTranscriptFormatting over stale queued job: %v", err)
	}
	var status, lastErr string
	var attempts, maxAttempts, priority int
	var claimableNow bool
	if err := db.QueryRowContext(ctx, `
		SELECT status, attempts, max_attempts, priority, last_error, (run_at <= NOW())
		FROM background_jobs
		WHERE job_type='audio_transcript_formatting' AND resource_id=$1`, staleQueuedID).
		Scan(&status, &attempts, &maxAttempts, &priority, &lastErr, &claimableNow); err != nil {
		t.Fatal(err)
	}
	if status != "queued" || attempts != 0 || maxAttempts < 1 || priority != database.PriorityAudioTranscriptFormatting || lastErr != "" || !claimableNow {
		t.Fatalf("upserted job not cleanly claimable: status=%q attempts=%d/%d priority=%d lastErr=%q claimableNow=%v",
			status, attempts, maxAttempts, priority, lastErr, claimableNow)
	}
}

func TestLocalFormattingAtomicSuccessFailureImmediateRetryAndStaleWorker(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	db, err := database.New(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.RunMigrations("../../../migrations"); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	userID := uuid.NewString()
	var audioIDs []string
	registerLocalFormattingFixtureCleanup(t, db, userID, &audioIDs)

	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,email,name,password_hash) VALUES($1,$2,'Atomic Fixture','synthetic-test-hash')`, userID, userID+"@example.invalid"); err != nil {
		t.Fatal(err)
	}

	rawWords := "First sentence stays exact. Second sentence stays exact too."
	claimForPool := func(t *testing.T, pool *Pool, audioID string) *models.BackgroundJob {
		t.Helper()
		var claimed models.BackgroundJob
		owner := pool.instanceID + "/w1"
		if err := db.GetContext(ctx, &claimed, `
			UPDATE background_jobs
			SET status='running', attempts=attempts+1, locked_by=$2, locked_at=NOW(),
				lease_expires_at=clock_timestamp()+interval '1 minute', lease_token=gen_random_uuid()
			WHERE job_type='audio_transcript_formatting' AND resource_id=$1 AND status='queued'
			RETURNING id, job_type, resource_id, payload, status, attempts, max_attempts, priority,
				run_at, locked_by, locked_at, lease_expires_at, lease_token, started_at,
				completed_at, last_error, created_at, updated_at`,
			audioID, owner); err != nil {
			t.Fatalf("claim formatting job for %s: %v", audioID, err)
		}
		return &claimed
	}

	// 1. Atomic success through runClaimedJob -> immediate retry succeeds with a new claimable job.
	var successID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,user_id)
		VALUES('ok.m4a','Success fixture','completed',$1,'none',$2) RETURNING id`, rawWords, userID).Scan(&successID); err != nil {
		t.Fatal(err)
	}
	audioIDs = append(audioIDs, successID)
	if err := db.QueueAudioTranscriptFormatting(ctx, successID); err != nil {
		t.Fatal(err)
	}
	pool := NewPool(1, 10, db, nil, nil)
	defer pool.cancel()
	firstClaim := claimForPool(t, pool, successID)
	pool.runClaimedJob(1, firstClaim)

	got, err := db.GetAudioTranscription(ctx, successID)
	if err != nil {
		t.Fatal(err)
	}
	if got.FormattingStatus != "completed" || !transcriptformat.ExactTokensEqual(rawWords, got.FormattedTranscript) {
		t.Fatalf("unexpected success state: status=%q formatted=%q", got.FormattingStatus, got.FormattedTranscript)
	}
	var firstJobStatus string
	if err := db.QueryRowContext(ctx, `SELECT status FROM background_jobs WHERE id=$1`, firstClaim.ID).Scan(&firstJobStatus); err != nil {
		t.Fatal(err)
	}
	if firstJobStatus != "completed" {
		t.Fatalf("first job status = %q, want completed", firstJobStatus)
	}
	// Immediate retry after completion must NOT be lost or rejected.
	if err := db.QueueAudioTranscriptFormatting(ctx, successID); err != nil {
		t.Fatalf("immediate retry after completed layout failed: %v", err)
	}
	var queuedCount int
	if err := db.GetContext(ctx, &queuedCount, `SELECT COUNT(*) FROM background_jobs WHERE job_type='audio_transcript_formatting' AND resource_id=$1 AND status='queued'`, successID); err != nil {
		t.Fatal(err)
	}
	if queuedCount != 1 {
		t.Fatalf("queuedCount after immediate retry on completed = %d, want 1", queuedCount)
	}

	// 2. Atomic failure through runClaimedJob (invalid/unsafe output) -> no requeue, immediate retry not lost or failed by earlier worker.
	var failID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,user_id)
		VALUES('bad.m4a','Failure fixture','completed',$1,'none',$2) RETURNING id`, rawWords, userID).Scan(&failID); err != nil {
		t.Fatal(err)
	}
	audioIDs = append(audioIDs, failID)
	if err := db.QueueAudioTranscriptFormatting(ctx, failID); err != nil {
		t.Fatal(err)
	}
	failPool := NewPool(1, 10, db, nil, nil)
	defer failPool.cancel()
	failPool.formatTranscript = func(context.Context, string) (*transcriptformat.Result, error) {
		return nil, transcriptformat.ErrUnsafeRewrite
	}
	failClaim := claimForPool(t, failPool, failID)
	failPool.runClaimedJob(1, failClaim)

	afterFail, err := db.GetAudioTranscription(ctx, failID)
	if err != nil {
		t.Fatal(err)
	}
	if afterFail.FormattingStatus != "failed" || afterFail.TranscriptText != rawWords {
		t.Fatalf("unexpected failed state: fmt=%q text=%q", afterFail.FormattingStatus, afterFail.TranscriptText)
	}
	var failedJobStatus string
	if err := db.QueryRowContext(ctx, `SELECT status FROM background_jobs WHERE id=$1`, failClaim.ID).Scan(&failedJobStatus); err != nil {
		t.Fatal(err)
	}
	if failedJobStatus != "failed" {
		t.Fatalf("failed job status = %q, want failed (must not requeue after terminal failure)", failedJobStatus)
	}
	// Immediate retry after failure succeeds and persists a new claimable job.
	if err := db.QueueAudioTranscriptFormatting(ctx, failID); err != nil {
		t.Fatalf("immediate retry after failed layout failed: %v", err)
	}
	var retryQueued int
	if err := db.GetContext(ctx, &retryQueued, `SELECT COUNT(*) FROM background_jobs WHERE job_type='audio_transcript_formatting' AND resource_id=$1 AND status='queued'`, failID); err != nil {
		t.Fatal(err)
	}
	if retryQueued != 1 {
		t.Fatalf("retryQueued after immediate retry on failed = %d, want 1", retryQueued)
	}

	// 3. Stale worker cannot complete, fail, or touch a reclaimed attempt.
	var staleID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,user_id)
		VALUES('stale.m4a','Stale fixture','completed',$1,'none',$2) RETURNING id`, rawWords, userID).Scan(&staleID); err != nil {
		t.Fatal(err)
	}
	audioIDs = append(audioIDs, staleID)
	if err := db.QueueAudioTranscriptFormatting(ctx, staleID); err != nil {
		t.Fatal(err)
	}
	workerA := claimForPool(t, pool, staleID)
	leaseA := database.JobLease{JobID: workerA.ID, Owner: *workerA.LockedBy, Token: *workerA.LeaseToken}
	if started, err := db.StartAudioTranscriptFormattingWithLease(ctx, leaseA, staleID); err != nil || !started {
		t.Fatalf("workerA start = (%v, %v)", started, err)
	}
	// Expire workerA's lease and reclaim as workerB.
	if err := db.ExpireBackgroundJobLeaseWithLease(ctx, leaseA); err != nil {
		t.Fatal(err)
	}
	var workerBToken string
	workerBOwner := pool.instanceID + "/w2"
	if err := db.QueryRowContext(ctx, `
		UPDATE background_jobs
		SET status='running', attempts=attempts+1, locked_by=$2, locked_at=NOW(),
			lease_expires_at=clock_timestamp()+interval '1 minute', lease_token=gen_random_uuid()
		WHERE id=$1
		RETURNING lease_token`, workerA.ID, workerBOwner).Scan(&workerBToken); err != nil {
		t.Fatal(err)
	}
	leaseB := database.JobLease{JobID: workerA.ID, Owner: workerBOwner, Token: workerBToken}

	if err := db.CompleteAudioTranscriptFormattingWithLease(ctx, leaseA, staleID, 0, rawWords, "stale", "stale"); !errors.Is(err, database.ErrJobLeaseLost) {
		t.Fatalf("stale workerA complete = %v, want ErrJobLeaseLost", err)
	}
	if err := db.FailAudioTranscriptFormattingWithLease(ctx, leaseA, staleID, "stale failure"); !errors.Is(err, database.ErrJobLeaseLost) {
		t.Fatalf("stale workerA fail = %v, want ErrJobLeaseLost", err)
	}
	// WorkerB succeeds atomically.
	if err := db.CompleteAudioTranscriptFormattingWithLease(ctx, leaseB, staleID, 0, rawWords, transcriptformat.Model, transcriptformat.Version); err != nil {
		t.Fatalf("active workerB complete: %v", err)
	}
	afterB, err := db.GetAudioTranscription(ctx, staleID)
	if err != nil {
		t.Fatal(err)
	}
	if afterB.FormattingStatus != "completed" || afterB.FormattingModel != transcriptformat.Model {
		t.Fatalf("workerB result unexpected: status=%q model=%q", afterB.FormattingStatus, afterB.FormattingModel)
	}
	var bJobStatus string
	if err := db.QueryRowContext(ctx, `SELECT status FROM background_jobs WHERE id=$1`, leaseB.JobID).Scan(&bJobStatus); err != nil {
		t.Fatal(err)
	}
	if bJobStatus != "completed" {
		t.Fatalf("workerB job status = %q, want completed", bJobStatus)
	}
}

func TestLocalFormattingBoundedPGRetryOnDeadlockAndSerialization(t *testing.T) {
	// 1. Unit classification checks: only wrapped PG 40P01 / non-fence 40001 retry in local formatting;
	// metered isRetryableError is NOT broadened.
	deadlockErr := fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "40P01", Message: "deadlock detected"})
	serialErr := fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "40001", Message: "could not serialize access"})
	fenceErr := fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "40001", ConstraintName: "processing_lease_fence", Message: "lease expired"})

	if !isRetryableLocalFormattingDBError(deadlockErr) {
		t.Fatal("expected wrapped 40P01 to be retryable for local formatting")
	}
	if !isRetryableLocalFormattingDBError(serialErr) {
		t.Fatal("expected wrapped 40001 to be retryable for local formatting")
	}
	for _, nonRetryable := range []error{
		fenceErr,
		database.ErrJobLeaseLost,
		fmt.Errorf("wrapped: %w", database.ErrJobLeaseLost),
		transcriptformat.ErrUnsafeRewrite,
		transcriptformat.ErrInvalidResponse,
		database.ErrAudioFormattingNotActive,
		context.Canceled,
		context.DeadlineExceeded,
		&pgconn.PgError{Code: "23505", Message: "unique violation"},
	} {
		if isRetryableLocalFormattingDBError(nonRetryable) {
			t.Fatalf("expected %v NOT to be retryable for local formatting", nonRetryable)
		}
	}
	if isRetryableError(deadlockErr) || isRetryableError(serialErr) {
		t.Fatal("metered isRetryableError must NOT be broadened for PG 40P01/40001")
	}

	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	db, err := database.New(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.RunMigrations("../../../migrations"); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	userID := uuid.NewString()
	var audioIDs []string
	registerLocalFormattingFixtureCleanup(t, db, userID, &audioIDs)

	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,email,name,password_hash) VALUES($1,$2,'Retry Fixture','synthetic-test-hash')`, userID, userID+"@example.invalid"); err != nil {
		t.Fatal(err)
	}

	rawWords := "Raw transcript preserved across transient DB retries."
	newClaimed := func(t *testing.T, pool *Pool, attempts, maxAttempts int) (string, *models.BackgroundJob) {
		t.Helper()
		var audioID string
		if err := db.QueryRowContext(ctx, `
			INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,formatting_status,user_id)
			VALUES('retry.m4a','Retry fixture','completed',$1,'pending',$2) RETURNING id`, rawWords, userID).Scan(&audioID); err != nil {
			t.Fatal(err)
		}
		audioIDs = append(audioIDs, audioID)
		var claimed models.BackgroundJob
		owner := pool.instanceID + "/w1"
		if err := db.GetContext(ctx, &claimed, `
			INSERT INTO background_jobs(job_type,resource_id,status,attempts,max_attempts,locked_by,locked_at,lease_expires_at,lease_token,priority)
			VALUES('audio_transcript_formatting',$1,'running',$2,$3,$4,NOW(),clock_timestamp()+interval '1 minute',gen_random_uuid(),$5)
			RETURNING id, job_type, resource_id, payload, status, attempts, max_attempts, priority,
				run_at, locked_by, locked_at, lease_expires_at, lease_token, started_at,
				completed_at, last_error, created_at, updated_at`,
			audioID, attempts, maxAttempts, owner, database.PriorityAudioTranscriptFormatting); err != nil {
			t.Fatal(err)
		}
		return audioID, &claimed
	}

	// 2. Eligible attempts (1 < 5): lookup (40P01), start (40001), complete save (40P01), fail save (40001)
	// all requeue via lease-fenced RequeueBackgroundJobWithLease.
	stages := []struct {
		name      string
		configure func(*Pool)
	}{
		{
			name: "lookup-40P01",
			configure: func(p *Pool) {
				p.getAudioForFormatting = func(context.Context, string) (*models.AudioTranscription, error) {
					return nil, deadlockErr
				}
			},
		},
		{
			name: "start-40001",
			configure: func(p *Pool) {
				p.startAudioFormatting = func(context.Context, database.JobLease, string) (bool, error) {
					return false, serialErr
				}
			},
		},
		{
			name: "save-complete-40P01",
			configure: func(p *Pool) {
				p.completeAudioFormatting = func(context.Context, database.JobLease, string, int64, string, string, string) error {
					return deadlockErr
				}
			},
		},
		{
			name: "save-fail-40001",
			configure: func(p *Pool) {
				p.formatTranscript = func(context.Context, string) (*transcriptformat.Result, error) {
					return nil, transcriptformat.ErrUnsafeRewrite
				}
				p.failAudioFormatting = func(context.Context, database.JobLease, string, string) error {
					return serialErr
				}
			},
		},
	}

	for _, tc := range stages {
		t.Run(tc.name, func(t *testing.T) {
			pool := NewPool(1, 10, db, nil, nil)
			defer pool.cancel()
			tc.configure(pool)

			_, claimed := newClaimed(t, pool, 1, 5)
			pool.runClaimedJob(1, claimed)

			var status string
			var attempts int
			if err := db.QueryRowContext(ctx, `SELECT status, attempts FROM background_jobs WHERE id=$1`, claimed.ID).Scan(&status, &attempts); err != nil {
				t.Fatal(err)
			}
			if status != "queued" || attempts != 1 {
				t.Fatalf("%s: status=%q attempts=%d, want queued attempts=1", tc.name, status, attempts)
			}
		})
	}

	// 3. Exhausted attempts (5 == 5): bounded retry stops and atomically fails job + audio row,
	// retaining raw words and safe error message.
	exhaustPool := NewPool(1, 10, db, nil, nil)
	defer exhaustPool.cancel()
	exhaustPool.completeAudioFormatting = func(context.Context, database.JobLease, string, int64, string, string, string) error {
		return serialErr
	}
	exhaustAudioID, exhaustClaimed := newClaimed(t, exhaustPool, 5, 5)
	exhaustPool.runClaimedJob(1, exhaustClaimed)

	var exhaustJobStatus string
	if err := db.QueryRowContext(ctx, `SELECT status FROM background_jobs WHERE id=$1`, exhaustClaimed.ID).Scan(&exhaustJobStatus); err != nil {
		t.Fatal(err)
	}
	if exhaustJobStatus != "failed" {
		t.Fatalf("exhausted job status = %q, want failed", exhaustJobStatus)
	}
	exhaustAudio, err := db.GetAudioTranscription(ctx, exhaustAudioID)
	if err != nil {
		t.Fatal(err)
	}
	if exhaustAudio.FormattingStatus != "failed" || exhaustAudio.TranscriptText != rawWords || strings.Contains(exhaustAudio.FormattingError, "40001") {
		t.Fatalf("unexpected exhausted audio state: fmt=%q text=%q err=%q", exhaustAudio.FormattingStatus, exhaustAudio.TranscriptText, exhaustAudio.FormattingError)
	}
}
