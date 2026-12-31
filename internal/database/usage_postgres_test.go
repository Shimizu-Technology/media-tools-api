package database

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/google/uuid"
)

func TestUsageAtomicConcurrentCapsMonthAndOwner(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	userID := createPasswordTestUser(t, db)
	if err := db.EnsureUsagePolicy(ctx, userID, 2, 3, "", ""); err != nil {
		t.Fatal(err)
	}
	var passed atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := db.ReserveAIRequest(ctx, userID)
			if err == nil {
				passed.Add(1)
			} else if !IsUsageCap(err) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if passed.Load() != 3 {
		t.Fatalf("AI cap race admitted %d want 3", passed.Load())
	}
	first, second := uuid.NewString(), uuid.NewString()
	if err := db.ReserveTranscriptionDuration(ctx, &userID, nil, first, 80); err != nil {
		t.Fatal(err)
	}
	if err := db.ReserveTranscriptionDuration(ctx, &userID, nil, first, 80); err != nil {
		t.Fatal("retry was double charged")
	}
	if err := db.ReserveTranscriptionDuration(ctx, &userID, nil, second, 41); !IsUsageCap(err) {
		t.Fatal("duration cap not enforced")
	}
	if err := db.ReserveTranscriptionDuration(ctx, &userID, nil, second, 0); !IsUsageCap(err) {
		t.Fatal("unknown duration admitted for capped account")
	}
	usage, err := db.AccountUsage(ctx, userID)
	if err != nil || usage.TranscriptionSeconds != 80 || usage.AIRequests != 3 {
		t.Fatal("usage ledger mismatch")
	}
	if _, err := db.ExecContext(ctx, `UPDATE account_monthly_usage SET month=month-INTERVAL '1 month' WHERE user_id=$1`, userID); err != nil {
		t.Fatal(err)
	}
	usage, err = db.AccountUsage(ctx, userID)
	if err != nil || usage.TranscriptionSeconds != 0 || usage.AIRequests != 0 {
		t.Fatal("calendar month did not reset")
	}
	if err := db.EnsureUsagePolicy(ctx, userID, 2, 3, userID, ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := db.ReserveAIRequest(ctx, userID); err != nil {
			t.Fatal("owner capped")
		}
	}
	if err := db.ReserveTranscriptionDuration(ctx, &userID, nil, second, 100000); err != nil {
		t.Fatal("owner duration capped")
	}
}

// A failure comes from a claimed job. A direct UPDATE on the queued
// recording would model a stale worker and must be rejected by migration 061.
func failQueuedUsageAudio(t *testing.T, db *DB, id string) {
	t.Helper()
	ctx := context.Background()
	var lease JobLease
	if err := db.QueryRowContext(ctx, `UPDATE background_jobs SET status='running', locked_by='usage-fixture',
		attempts=1, lease_expires_at=NOW()+interval '1 minute'
		WHERE job_type='audio_transcription' AND resource_id=$1 AND status='queued'
		RETURNING id,locked_by,lease_token`, id).Scan(&lease.JobID, &lease.Owner, &lease.Token); err != nil {
		t.Fatal(err)
	}
	if changed, err := db.FailBackgroundJobWithLease(ctx, lease, "fixture failure"); err != nil || !changed {
		t.Fatalf("fail queued transcription: changed=%v err=%v", changed, err)
	}
}

func TestUsageAdmissionBatchRollbackAndFailedProvisionalRefund(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	userID := createPasswordTestUser(t, db)
	if err := db.EnsureUsagePolicy(ctx, userID, 1, 2, "", ""); err != nil {
		t.Fatal(err)
	}
	batch := &models.Batch{Status: models.StatusPending, TotalCount: 2, UserID: &userID}
	transcripts := []models.Transcript{{YouTubeURL: "https://example.invalid/1", YouTubeID: uuid.NewString(), Status: models.StatusPending, UserID: &userID}, {YouTubeURL: "https://example.invalid/2", YouTubeID: uuid.NewString(), Status: models.StatusPending, UserID: &userID}}
	if err := db.CreateBatchWithTranscripts(ctx, batch, transcripts); !IsUsageCap(err) {
		t.Fatal("batch should exceed cap atomically", err)
	}
	var count int
	if err := db.GetContext(ctx, &count, `SELECT COUNT(*) FROM transcripts WHERE user_id=$1`, userID); err != nil || count != 0 {
		t.Fatal("rejected batch left accepted resources")
	}
	if err := db.GetContext(ctx, &count, `SELECT COUNT(*) FROM batches WHERE user_id=$1`, userID); err != nil || count != 0 {
		t.Fatal("rejected batch left orphan batch")
	}
	audio := &models.AudioTranscription{Filename: "usage.m4a", OriginalName: "usage.m4a", Status: "pending", UserID: &userID}
	if err := db.CreateAudioTranscription(ctx, audio); err != nil {
		t.Fatal(err)
	}
	usage, _ := db.AccountUsage(ctx, userID)
	if usage.TranscriptionSeconds != 60 {
		t.Fatal("no admission reservation")
	}
	failQueuedUsageAudio(t, db, audio.ID)
	usage, _ = db.AccountUsage(ctx, userID)
	if usage.TranscriptionSeconds != 0 {
		t.Fatal("provisional failure not refunded")
	}
}

func TestAutomaticAIReservationsShareCapAndRecoverWithoutDoubleCharge(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	userID := createPasswordTestUser(t, db)
	if err := db.EnsureUsagePolicy(ctx, userID, 300, 2, "", ""); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := db.ReserveAutomaticAIRequest(ctx, &userID, nil, "durable-job:title"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.ReserveAutomaticAIRequest(ctx, &userID, nil, "durable-job:summary"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ReserveAIRequest(ctx, userID); !IsUsageCap(err) {
		t.Fatal("automatic requests did not share the interactive cap")
	}
	if err := db.ReserveAutomaticAIRequest(ctx, &userID, nil, "another-job:summary"); !IsUsageCap(err) {
		t.Fatal("automatic producer bypassed cap")
	}
	usage, err := db.AccountUsage(ctx, userID)
	if err != nil || usage.AIRequests != 2 {
		t.Fatal("retry double charged automatic work")
	}
}

func TestRecoveredPolicyAndPreviousMonthRefund(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	user := createPasswordTestUser(t, db)
	resource := uuid.NewString()
	if err := db.ReserveTranscriptionDuration(ctx, &user, nil, resource, 0); !IsUsageCap(err) {
		t.Fatalf("missing policy must fail closed: %v", err)
	}
	if err := db.EnsureUsagePolicy(ctx, user, 300, 1000, user, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.ReserveTranscriptionDuration(ctx, &user, nil, resource, 0); err != nil {
		t.Fatalf("owner exemption changed: %v", err)
	}
	if err := db.EnsureUsagePolicy(ctx, user, 300, 1000, "", ""); err != nil {
		t.Fatal(err)
	}
	item := &models.AudioTranscription{Filename: "refund.m4a", OriginalName: "refund", Status: "pending", UserID: &user}
	if err := db.CreateAudioTranscription(ctx, item); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE account_transcription_usage SET month=(date_trunc('month',NOW() AT TIME ZONE 'UTC')-interval '1 month')::date WHERE resource_id=$1;`, item.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE account_monthly_usage SET month=(date_trunc('month',NOW() AT TIME ZONE 'UTC')-interval '1 month')::date WHERE user_id=$1`, user); err != nil {
		t.Fatal(err)
	}
	priorAdmission(t, db, item.ID)
	failQueuedUsageAudio(t, db, item.ID)
	var used int64
	if err := db.GetContext(ctx, &used, `SELECT transcription_seconds FROM account_monthly_usage WHERE user_id=$1`, user); err != nil || used != 0 {
		t.Fatalf("old month refund: %d %v", used, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE account_usage_policies SET transcription_limit_seconds=1 WHERE user_id=$1`, user); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET status='pending' WHERE id=$1`, item.ID); !IsUsageCap(err) {
		t.Fatalf("retry admission must enforce cap: %v", err)
	}
}

func TestRetryKeepsTheChargedTranscriptionDuration(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	userID := createPasswordTestUser(t, db)
	if err := db.EnsureUsagePolicy(ctx, userID, 300, 1000, "", ""); err != nil {
		t.Fatal(err)
	}
	var audioID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO audio_transcriptions (user_id, filename, original_name, status)
		VALUES ($1, 'a.caf', 'a.caf', 'pending') RETURNING id`, userID).Scan(&audioID); err != nil {
		t.Fatal(err)
	}
	if err := db.ReserveTranscriptionDuration(ctx, &userID, nil, audioID, 3600); err != nil {
		t.Fatal(err)
	}
	seconds := func() int64 {
		t.Helper()
		var total int64
		if err := db.GetContext(ctx, &total, `SELECT COALESCE(SUM(transcription_seconds),0) FROM account_monthly_usage WHERE user_id = $1`, userID); err != nil {
			t.Fatal(err)
		}
		return total
	}
	if got := seconds(); got != 3600 {
		t.Fatalf("charged = %d", got)
	}
	for _, status := range []string{"failed", "pending", "failed"} {
		if status == "failed" {
			failQueuedUsageAudio(t, db, audioID)
		} else if _, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET status = $2 WHERE id = $1`, audioID, status); err != nil {
			t.Fatal(err)
		}
		if got := seconds(); got != 3600 {
			t.Fatalf("after %s the charge moved to %d", status, got)
		}
	}
}

func TestSummarySlotAtomicAdmissionAndDispatch(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	owner := createPasswordTestUser(t, db)
	if err := db.EnsureUsagePolicy(ctx, owner, 300, 1, "", ""); err != nil {
		t.Fatal(err)
	}
	video := &models.Transcript{YouTubeID: uuid.NewString()[:11], UserID: &owner, Status: models.StatusCompleted, TranscriptText: "Synthetic text"}
	if err := db.CreateTranscript(ctx, video); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id IN (SELECT id FROM summaries WHERE transcript_id=$1)`, video.ID)
		_, _ = db.ExecContext(ctx, `DELETE FROM transcripts WHERE id=$1`, video.ID)
	})
	var wg sync.WaitGroup
	var admitted atomic.Int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			record := &models.Summary{ID: uuid.NewString(), TranscriptID: video.ID, Status: models.StatusPending, KeyPoints: []byte("[]"), Length: "medium", Style: "bullet"}
			err := db.CreateSummary(ctx, record, []byte(`{"length":"medium"}`), owner)
			if err == nil {
				admitted.Add(1)
			} else if !IsUsageCap(err) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	var count int
	if err := db.GetContext(ctx, &count, `SELECT count(*) FROM summaries WHERE transcript_id=$1`, video.ID); err != nil || count != 1 || admitted.Load() != 1 {
		t.Fatalf("expected one accepted summary, got %d accepted and %d stored: %v", admitted.Load(), count, err)
	}
	var job string
	if err := db.GetContext(ctx, &job, `UPDATE background_jobs SET status='running',locked_by='current',lease_expires_at=NOW()+interval '1 minute'
		WHERE resource_id IN (SELECT id FROM summaries WHERE transcript_id=$1) RETURNING id`, video.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.ConsumeSummarySlot(ctx, job, "stale"); err == nil {
		t.Fatal("stale worker consumed a reservation")
	}
	// If the clock crosses the cutoff during COMMIT, the marker must be
	// recoverable by the same owner and remain unusable by a stale one.
	expired := false
	attempt := modelpolicy.WithReservation(ctx, func(ctx context.Context) error {
		err := db.ConsumeSummarySlot(ctx, job, "current")
		expired = true
		return err
	})
	err := modelpolicy.ReserveForDispatch(attempt, func() error {
		if expired {
			return &modelpolicy.Unavailable{Operation: modelpolicy.Text}
		}
		return nil
	})
	if !modelpolicy.Refused(err) {
		t.Fatalf("expected refusal after commit, got %v", err)
	}
	if err := db.ConsumeSummarySlot(ctx, job, "current"); err != nil {
		t.Fatal(err)
	}
	if err := db.FailBackgroundJob(ctx, job, "current", "failure after dispatch"); err != nil {
		t.Fatal(err)
	}
	usage, err := db.AccountUsage(ctx, owner)
	if err != nil || usage.AIRequests != 1 {
		t.Fatalf("dispatched request must stay charged: %+v %v", usage, err)
	}
}

func TestModelRetirementQuotaWaitRollsBack(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	owner := createPasswordTestUser(t, db)
	if err := db.EnsureUsagePolicy(ctx, owner, 2, 3, "", ""); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	if err := db.CheckTranscriptionDuration(ctx, &owner, nil, id, 90, UsageDefaults{}); err != nil {
		t.Fatal(err)
	}
	if err := db.CheckTranscriptionDuration(ctx, &owner, nil, id, 121, UsageDefaults{}); !IsUsageCap(err) {
		t.Fatalf("preview should reject excessive duration: %v", err)
	}
	for _, reserve := range []func(context.Context) error{
		func(ctx context.Context) error { _, err := db.ReserveAIRequest(ctx, owner); return err },
		func(ctx context.Context) error { return db.ReserveAutomaticAIRequest(ctx, &owner, nil, id+":title") },
		func(ctx context.Context) error { return db.ReserveTranscriptionDuration(ctx, &owner, nil, id, 90) },
	} {
		for _, afterCommit := range []bool{false, true} {
			expired := false
			attempt := modelpolicy.WithReservation(ctx, func(ctx context.Context) error {
				expired = !afterCommit
				err := reserve(ctx)
				expired = true
				return err
			})
			err := modelpolicy.ReserveForDispatch(attempt, func() error {
				if expired {
					return &modelpolicy.Unavailable{Operation: modelpolicy.Text}
				}
				return nil
			})
			if !modelpolicy.Refused(err) {
				t.Fatalf("refusal = %v", err)
			}
			usage, err := db.AccountUsage(ctx, owner)
			if err != nil || usage.AIRequests != 0 || usage.TranscriptionSeconds != 0 {
				t.Fatalf("unexpected charge afterCommit=%v: %+v %v", afterCommit, usage, err)
			}
		}
	}
}

func TestAutomaticRefundMonth(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	owner := createPasswordTestUser(t, db)
	if err := db.EnsureUsagePolicy(ctx, owner, 300, 5, "", ""); err != nil {
		t.Fatal(err)
	}
	const month = "(date_trunc('month',NOW() AT TIME ZONE 'UTC') - INTERVAL '1 month')::date"
	for _, query := range []string{
		"INSERT INTO account_monthly_usage(user_id,month,ai_requests) VALUES($1," + month + ",1)",
		"INSERT INTO account_ai_request_reservations(user_id,reservation_key,month) VALUES($1,'job:title'," + month + ")",
	} {
		if _, err := db.ExecContext(ctx, query, owner); err != nil {
			t.Fatal(err)
		}
	}
	expired := false
	attempt := modelpolicy.WithReservation(ctx, func(ctx context.Context) error {
		err := db.ReserveAutomaticAIRequest(ctx, &owner, nil, "job:title")
		expired = true
		return err
	})
	err := modelpolicy.ReserveForDispatch(attempt, func() error {
		if expired {
			return &modelpolicy.Unavailable{Operation: modelpolicy.Text}
		}
		return nil
	})
	if !modelpolicy.Refused(err) {
		t.Fatalf("expected post-commit refusal, got %v", err)
	}
	var oldCharges int
	if err := db.GetContext(ctx, &oldCharges, "SELECT ai_requests FROM account_monthly_usage JOIN account_ai_request_reservations USING(user_id,month) WHERE user_id=$1 AND month="+month, owner); err != nil || oldCharges != 1 {
		t.Fatalf("prior dispatch was refunded: %d %v", oldCharges, err)
	}
	u, err := db.AccountUsage(ctx, owner)
	if err != nil || u.AIRequests != 0 {
		t.Fatalf("current refund: %+v %v", u, err)
	}
}

func TestRefusalCannotRefundReplacementDispatch(t *testing.T) {
	for _, kind := range []string{"audio_transcription", "audio_summary"} {
		t.Run(kind, func(t *testing.T) {
			db := openPostgresIntegrationDB(t)
			ctx := context.Background()
			owner := createPasswordTestUser(t, db)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			must(db.EnsureUsagePolicy(ctx, owner, 300, 10, "", ""))
			id := insertTestAudio(t, db, "completed")
			var job string
			must(db.Get(&job, `INSERT INTO background_jobs(job_type,resource_id,status,attempts,locked_by,lease_expires_at)
			VALUES($1,$2,'running',1,'pool/old',NOW()+interval '1 minute') RETURNING id`, kind, id))
			reserve := func(c context.Context) error {
				if kind == "audio_summary" {
					return db.ReserveAutomaticAIRequest(c, &owner, nil, job+":summary")
				}
				return db.ReserveTranscriptionDuration(c, &owner, nil, id, 45)
			}
			old := WithUsageClaim(ctx, job, "pool/old")
			// The original owner can still undo its own undispatched charge.
			committed := false
			control := modelpolicy.WithReservation(old, func(c context.Context) error {
				must(reserve(c))
				committed = true
				return nil
			})
			err := modelpolicy.ReserveForDispatch(control, func() error {
				if committed {
					return &modelpolicy.Unavailable{Operation: modelpolicy.Text}
				}
				return nil
			})
			if !modelpolicy.Refused(err) {
				t.Fatal(err)
			}
			before, err := db.AccountUsage(ctx, owner)
			must(err)
			if before.AIRequests != 0 || before.TranscriptionSeconds != 0 {
				t.Fatalf("owner could not undo unused reservation: %+v", before)
			}

			replaced := false
			attempt := modelpolicy.WithReservation(old, func(c context.Context) error {
				must(reserve(c))
				// Pause after commit. Reclaim and dispatch from a second attempt
				// before allowing the first attempt's final policy check to run.
				must(db.ExpireBackgroundJobLease(ctx, job, "pool/old"))
				_, err := db.Exec(`UPDATE background_jobs SET locked_by='pool/new',attempts=2,lease_expires_at=NOW()+interval '1 minute' WHERE id=$1`, job)
				must(err)
				next := modelpolicy.WithReservation(WithUsageClaim(ctx, job, "pool/new"), reserve)
				must(modelpolicy.ReserveForDispatch(next, func() error { return nil }))
				replaced = true
				return nil
			})
			err = modelpolicy.ReserveForDispatch(attempt, func() error {
				if replaced {
					return &modelpolicy.Unavailable{Operation: modelpolicy.Text}
				}
				return nil
			})
			if !modelpolicy.Refused(err) {
				t.Fatal(err)
			}
			u, err := db.AccountUsage(ctx, owner)
			must(err)
			if (kind == "audio_summary" && u.AIRequests != 1) || (kind == "audio_transcription" && u.TranscriptionSeconds != 45) {
				t.Fatalf("replacement lost charge: %+v", u)
			}
			if err := reserve(old); err == nil {
				t.Fatal("stale claim reused the new worker's charge")
			}
		})
	}
}

func TestRetranscriptionProtectsPendingSummarySlot(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	owner := createPasswordTestUser(t, db)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(db.EnsureUsagePolicy(ctx, owner, 300, 2, "", ""))
	id := insertTestAudio(t, db, "completed")
	_, err := db.Exec(`UPDATE audio_transcriptions SET user_id=$2, transcript_text='hello' WHERE id=$1`, id, owner)
	must(err)
	at, err := db.GetAudioTranscription(ctx, id)
	must(err)
	retry := *at
	retry.Status = "pending"
	at.SummaryStatus = "pending"
	must(db.QueueAudioSummary(ctx, at, []byte(`{"model":"fixture","length":"long"}`), owner))
	for _, state := range []string{"pending", "none"} {
		retry.SummaryStatus = state
		_, prepared, err := db.PrepareAudioRetranscriptionForActor(ctx, &retry, &owner, nil)
		must(err)
		if prepared {
			t.Error("retranscription displaced an admitted summary")
		}
	}
	var job string
	must(db.Get(&job, `UPDATE background_jobs SET status='running', locked_by='fixture',lease_expires_at=NOW()+interval '1 minute'
	WHERE job_type='audio_summary' AND resource_id=$1 AND payload ? 'pending_usage' AND payload->>'model'='fixture' RETURNING id`, id))
	must(db.StartAudioSummary(ctx, SummaryLease{JobID: job, Owner: "fixture"}, id))
	if _, ok, err := db.PrepareAudioRetranscriptionForActor(ctx, &retry, &owner, nil); err != nil || ok {
		t.Fatalf("retry during active summary: %t %v", ok, err)
	}
	must(db.FailBackgroundJob(ctx, job, "fixture", "refused"))
	u, err := db.AccountUsage(ctx, owner)
	must(err)
	if u.AIRequests != 0 {
		t.Fatal("refusal leaked summary charge")
	}
	_, ok, err := db.PrepareAudioRetranscriptionForActor(ctx, &retry, &owner, nil)
	must(err)
	if !ok {
		t.Fatal("retry stayed blocked after summary failure")
	}
}
