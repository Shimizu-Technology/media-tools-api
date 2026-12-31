package database

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/google/uuid"
)

const prevUTCMonthSQL = `(date_trunc('month', NOW() AT TIME ZONE 'UTC') - INTERVAL '1 month')::date`
const currUTCMonthSQL = `date_trunc('month', NOW() AT TIME ZONE 'UTC')::date`

func monthlyUsageForOffset(t *testing.T, db *DB, userID string, monthExpr string) (seconds int64, aiRequests int64) {
	t.Helper()
	err := db.QueryRowContext(t.Context(), `
		SELECT COALESCE(transcription_seconds, 0), COALESCE(ai_requests, 0)
		FROM account_monthly_usage
		WHERE user_id = $1 AND month = `+monthExpr, userID).Scan(&seconds, &aiRequests)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0
	}
	if err != nil {
		t.Fatalf("read monthly usage: %v", err)
	}
	return seconds, aiRequests
}

func claimQueuedUsageJob(t *testing.T, db *DB, jobType, resourceID, owner string) JobLease {
	t.Helper()
	var lease JobLease
	lease.Owner = owner
	if err := db.QueryRowContext(t.Context(), `
		UPDATE background_jobs
		SET status = 'running',
		    attempts = attempts + 1,
		    locked_by = $3,
		    locked_at = NOW(),
		    lease_expires_at = NOW() + INTERVAL '1 minute'
		WHERE job_type = $1 AND resource_id = $2 AND status = 'queued'
		RETURNING id, lease_token`, jobType, resourceID, owner).Scan(&lease.JobID, &lease.Token); err != nil {
		t.Fatalf("claim queued %s job for %s: %v", jobType, resourceID, err)
	}
	return lease
}

// Move the queue row with the admission hold. Both originate in one transaction.
func priorAdmission(t *testing.T, db *DB, id string) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `UPDATE background_jobs SET created_at=now()-interval '1 month'
    WHERE resource_id=$1 AND job_type='audio_transcription'`, id); err != nil {
		t.Fatal(err)
	}
}

func TestAudioUsageStaysInOriginalMonthAcrossMonthEndRestartAndConcurrentRecovery(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := t.Context()

	t.Run("provisional-upgraded-once-and-enforces-original-month-cap", func(t *testing.T) {
		owner := createPasswordTestUser(t, db)
		// 3 minutes (180s) monthly transcription cap.
		if err := db.EnsureUsagePolicy(ctx, owner, 3, 5, "", ""); err != nil {
			t.Fatal(err)
		}

		// Record an unrelated historical 50s charge in the previous UTC month.
		histResource := uuid.NewString()
		if _, err := db.ExecContext(ctx, `
			INSERT INTO account_monthly_usage(user_id, month, transcription_seconds)
			VALUES ($1, `+prevUTCMonthSQL+`, 50)`, owner); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `
			INSERT INTO account_transcription_usage(user_id, resource_id, month, seconds, provisional)
			VALUES ($1, $2, `+prevUTCMonthSQL+`, 50, FALSE)`, owner, histResource); err != nil {
			t.Fatal(err)
		}

		// Admit audio A and shift its durable provisional reservation (60s) into the previous UTC month.
		audioA := &models.AudioTranscription{
			Filename:     uuid.NewString() + ".m4a",
			OriginalName: "month-end-a.m4a",
			Status:       "pending",
			UserID:       &owner,
		}
		if err := db.CreateAudioTranscription(ctx, audioA); err != nil {
			t.Fatal(err)
		}
		cleanupMonthEndJob(t, db, audioA.ID)
		if _, err := db.ExecContext(ctx, `
			UPDATE account_transcription_usage
			SET month = `+prevUTCMonthSQL+`
			WHERE user_id = $1 AND resource_id = $2`, owner, audioA.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `
			UPDATE account_monthly_usage
			SET transcription_seconds = transcription_seconds + 60
			WHERE user_id = $1 AND month = `+prevUTCMonthSQL, owner); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `
			DELETE FROM account_monthly_usage
			WHERE user_id = $1 AND month = `+currUTCMonthSQL, owner); err != nil {
			t.Fatal(err)
		}

		// Worker 1 resumes in the new UTC month.
		priorAdmission(t, db, audioA.ID)
		lease1 := claimQueuedUsageJob(t, db, "audio_transcription", audioA.ID, "worker/restart-1")
		ctx1 := WithUsageClaimLease(ctx, lease1)

		// 50s historical + 131s > 180s cap in original month: preview and reserve must both fail closed.
		if err := db.CheckTranscriptionDuration(ctx1, &owner, nil, audioA.ID, 131, UsageDefaults{}); !IsUsageCap(err) {
			t.Fatalf("CheckTranscriptionDuration expected original-month cap error, got %v", err)
		}
		if err := db.ReserveTranscriptionDuration(ctx1, &owner, nil, audioA.ID, 131); !IsUsageCap(err) {
			t.Fatalf("ReserveTranscriptionDuration expected original-month cap error, got %v", err)
		}
		prevSec, _ := monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
		currSec, _ := monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
		if prevSec != 110 || currSec != 0 {
			t.Fatalf("after cap rejection: prev=%ds curr=%ds, want prev=110s curr=0s", prevSec, currSec)
		}

		// 50s historical + 120s = 170s <= 180s cap in original month: replaces 60s provisional once.
		if err := db.ReserveTranscriptionDuration(ctx1, &owner, nil, audioA.ID, 120); err != nil {
			t.Fatalf("ReserveTranscriptionDuration(120s) failed: %v", err)
		}
		prevSec, _ = monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
		currSec, _ = monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
		if prevSec != 170 || currSec != 0 {
			t.Fatalf("after month-end upgrade: prev=%ds curr=%ds, want prev=170s curr=0s", prevSec, currSec)
		}

		// Simulate crash + independent restart / lease reclaim by Worker 2 in the new UTC month.
		lease2 := reclaimUsageJob(t, ctx, db, lease1)
		ctx2 := WithUsageClaimLease(ctx, lease2)

		// Stale Worker 1 must remain fenced (#178).
		if err := db.ReserveTranscriptionDuration(ctx1, &owner, nil, audioA.ID, 120); !errors.Is(err, ErrUsageClaimLost) {
			t.Fatalf("stale worker expected ErrUsageClaimLost, got %v", err)
		}

		// Concurrent retries from live Worker 2 and stale Worker 1 must not double-charge either month.
		var wg sync.WaitGroup
		var liveOK, staleBlocked atomic.Int32
		for i := 0; i < 6; i++ {
			wg.Add(1)
			useLive := i%2 == 0
			go func() {
				defer wg.Done()
				if useLive {
					if err := db.ReserveTranscriptionDuration(ctx2, &owner, nil, audioA.ID, 120); err == nil {
						liveOK.Add(1)
					} else {
						t.Errorf("live worker retry failed: %v", err)
					}
				} else {
					if err := db.ReserveTranscriptionDuration(ctx1, &owner, nil, audioA.ID, 120); errors.Is(err, ErrUsageClaimLost) {
						staleBlocked.Add(1)
					} else {
						t.Errorf("stale worker expected ErrUsageClaimLost, got %v", err)
					}
				}
			}()
		}
		wg.Wait()
		if liveOK.Load() != 3 || staleBlocked.Load() != 3 {
			t.Fatalf("concurrent recovery counts: liveOK=%d staleBlocked=%d, want 3 and 3", liveOK.Load(), staleBlocked.Load())
		}
		prevSec, _ = monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
		currSec, _ = monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
		if prevSec != 170 || currSec != 0 {
			t.Fatalf("after concurrent recovery: prev=%ds curr=%ds, want prev=170s curr=0s", prevSec, currSec)
		}

		// A genuinely new audio item B in the current UTC month charges only the current month.
		audioB := &models.AudioTranscription{
			Filename:     uuid.NewString() + ".m4a",
			OriginalName: "month-end-b.m4a",
			Status:       "pending",
			UserID:       &owner,
		}
		if err := db.CreateAudioTranscription(ctx, audioB); err != nil {
			t.Fatal(err)
		}
		cleanupMonthEndJob(t, db, audioB.ID)
		leaseB := claimQueuedUsageJob(t, db, "audio_transcription", audioB.ID, "worker/new-month")
		if err := db.ReserveTranscriptionDuration(WithUsageClaimLease(ctx, leaseB), &owner, nil, audioB.ID, 95); err != nil {
			t.Fatalf("new-month audio B reserve failed: %v", err)
		}
		prevSec, _ = monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
		currSec, _ = monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
		if prevSec != 170 || currSec != 95 {
			t.Fatalf("after genuinely new audio B: prev=%ds curr=%ds, want prev=170s curr=95s", prevSec, currSec)
		}
	})

	t.Run("provisional-released-on-failure-then-fresh-retry-uses-current-month", func(t *testing.T) {
		owner := createPasswordTestUser(t, db)
		if err := db.EnsureUsagePolicy(ctx, owner, 3, 5, "", ""); err != nil {
			t.Fatal(err)
		}
		audio := &models.AudioTranscription{
			Filename:     uuid.NewString() + ".m4a",
			OriginalName: "month-end-release.m4a",
			Status:       "pending",
			UserID:       &owner,
		}
		if err := db.CreateAudioTranscription(ctx, audio); err != nil {
			t.Fatal(err)
		}
		cleanupMonthEndJob(t, db, audio.ID)
		if _, err := db.ExecContext(ctx, `
			UPDATE account_transcription_usage SET month = `+prevUTCMonthSQL+` WHERE user_id = $1 AND resource_id = $2`, owner, audio.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `
			UPDATE account_monthly_usage SET month = `+prevUTCMonthSQL+` WHERE user_id = $1`, owner); err != nil {
			t.Fatal(err)
		}

		// Failing before dispatch releases the previous month's provisional reservation to 0.
		priorAdmission(t, db, audio.ID)
		failQueuedUsageAudio(t, db, audio.ID)
		prevSec, _ := monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
		currSec, _ := monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
		if prevSec != 0 || currSec != 0 {
			t.Fatalf("after provisional failure: prev=%ds curr=%ds, want 0 and 0", prevSec, currSec)
		}

		// A fresh user retry in the current UTC month charges the current month, not the historical month.
		reloaded, err := db.GetAudioTranscription(ctx, audio.ID)
		if err != nil {
			t.Fatal(err)
		}
		reloaded.Status = "pending"
		if _, prepared, err := db.PrepareAudioRetranscriptionForActor(ctx, reloaded, &owner, nil); err != nil || !prepared {
			t.Fatalf("PrepareAudioRetranscriptionForActor: prepared=%v err=%v", prepared, err)
		}
		lease := claimQueuedUsageJob(t, db, "audio_transcription", audio.ID, "worker/fresh-retry")
		if err := db.ReserveTranscriptionDuration(WithUsageClaimLease(ctx, lease), &owner, nil, audio.ID, 100); err != nil {
			t.Fatalf("ReserveTranscriptionDuration on fresh retry: %v", err)
		}
		prevSec, _ = monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
		currSec, _ = monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
		if prevSec != 0 || currSec != 100 {
			t.Fatalf("after fresh retry in current month: prev=%ds curr=%ds, want prev=0s curr=100s", prevSec, currSec)
		}
	})

	t.Run("refusal-after-month-end-upgrade-releases-original-month", func(t *testing.T) {
		owner := createPasswordTestUser(t, db)
		if err := db.EnsureUsagePolicy(ctx, owner, 5, 5, "", ""); err != nil {
			t.Fatal(err)
		}
		// Unrelated 50s charge in previous month.
		if _, err := db.ExecContext(ctx, `
			INSERT INTO account_monthly_usage(user_id, month, transcription_seconds)
			VALUES ($1, `+prevUTCMonthSQL+`, 50)`, owner); err != nil {
			t.Fatal(err)
		}
		audio := &models.AudioTranscription{
			Filename:     uuid.NewString() + ".m4a",
			OriginalName: "month-end-refusal.m4a",
			Status:       "pending",
			UserID:       &owner,
		}
		if err := db.CreateAudioTranscription(ctx, audio); err != nil {
			t.Fatal(err)
		}
		cleanupMonthEndJob(t, db, audio.ID)
		if _, err := db.ExecContext(ctx, `
			UPDATE account_transcription_usage SET month = `+prevUTCMonthSQL+` WHERE user_id = $1 AND resource_id = $2`, owner, audio.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `
			UPDATE account_monthly_usage SET transcription_seconds = transcription_seconds + 60
			WHERE user_id = $1 AND month = `+prevUTCMonthSQL, owner); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `
			DELETE FROM account_monthly_usage WHERE user_id = $1 AND month = `+currUTCMonthSQL, owner); err != nil {
			t.Fatal(err)
		}

		priorAdmission(t, db, audio.ID)
		leaseA := claimQueuedUsageJob(t, db, "audio_transcription", audio.ID, "worker/refuse-a")
		reserve := func(c context.Context) error {
			return db.ReserveTranscriptionDuration(c, &owner, nil, audio.ID, 120)
		}
		runOverlappingRefusals(t, WithUsageClaimLease(ctx, leaseA), reserve, func() (context.Context, func(context.Context) error) {
			leaseB := reclaimUsageJob(t, ctx, db, leaseA)
			return WithUsageClaimLease(ctx, leaseB), reserve
		}, "a-then-b", modelpolicy.Speech)

		prevSec, _ := monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
		currSec, _ := monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
		if prevSec != 50 || currSec != 0 {
			t.Fatalf("after overlapping refusals across month-end: prev=%ds curr=%ds, want prev=50s curr=0s", prevSec, currSec)
		}
	})
}

func TestAutomaticSummaryAndTitleUsageStaysInOriginalMonthAcrossMonthEnd(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := t.Context()

	for _, op := range []string{"summary", "title"} {
		t.Run(op, func(t *testing.T) {
			owner := createPasswordTestUser(t, db)
			// Monthly AI cap = 2.
			if err := db.EnsureUsagePolicy(ctx, owner, 300, 2, "", ""); err != nil {
				t.Fatal(err)
			}
			audioID := insertTestAudio(t, db, "completed")
			lease1 := JobLease{Owner: "worker/orig"}
			if err := db.QueryRowContext(ctx, `
				INSERT INTO background_jobs(job_type, resource_id, status, attempts, locked_by, lease_expires_at)
				VALUES ('audio_summary', $1, 'running', 1, $2, NOW() + INTERVAL '1 minute')
				RETURNING id, lease_token`, audioID, lease1.Owner).Scan(&lease1.JobID, &lease1.Token); err != nil {
				t.Fatal(err)
			}
			cleanupLeaseFixture(t, db, `DELETE FROM background_jobs WHERE id = $1`, lease1.JobID)

			key := lease1.JobID + ":" + op
			// Previous month has 1 unrelated historical AI charge + 1 reservation for this job (2/2 cap full).
			if _, err := db.ExecContext(ctx, `
				INSERT INTO account_monthly_usage(user_id, month, ai_requests)
				VALUES ($1, `+prevUTCMonthSQL+`, 2)`, owner); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `
				INSERT INTO account_ai_request_reservations(user_id, reservation_key, month)
				VALUES ($1, $2, `+prevUTCMonthSQL+`)`, owner, key); err != nil {
				t.Fatal(err)
			}

			// Crash + restart in the new UTC month: Worker 2 reclaims the job.
			lease2 := reclaimUsageJob(t, ctx, db, lease1)
			ctx1 := WithUsageClaimLease(ctx, lease1)
			ctx2 := WithUsageClaimLease(ctx, lease2)

			// Stale lease must stay fenced (#178).
			if err := db.ReserveAutomaticAIRequest(ctx1, &owner, nil, key); !errors.Is(err, ErrUsageClaimLost) {
				t.Fatalf("stale worker expected ErrUsageClaimLost, got %v", err)
			}

			// Concurrent recovery retries on the same logical operation must reuse the original month's reservation.
			var wg sync.WaitGroup
			var liveOK, staleBlocked atomic.Int32
			for i := 0; i < 6; i++ {
				wg.Add(1)
				useLive := i%2 == 0
				go func() {
					defer wg.Done()
					if useLive {
						if err := db.ReserveAutomaticAIRequest(ctx2, &owner, nil, key); err == nil {
							liveOK.Add(1)
						} else {
							t.Errorf("live worker retry failed: %v", err)
						}
					} else {
						if err := db.ReserveAutomaticAIRequest(ctx1, &owner, nil, key); errors.Is(err, ErrUsageClaimLost) {
							staleBlocked.Add(1)
						} else {
							t.Errorf("stale worker expected ErrUsageClaimLost, got %v", err)
						}
					}
				}()
			}
			wg.Wait()
			if liveOK.Load() != 3 || staleBlocked.Load() != 3 {
				t.Fatalf("concurrent recovery counts: liveOK=%d staleBlocked=%d, want 3 and 3", liveOK.Load(), staleBlocked.Load())
			}

			_, prevAI := monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
			_, currAI := monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
			if prevAI != 2 || currAI != 0 {
				t.Fatalf("after month-end recovery for %s: prev=%d curr=%d, want prev=2 curr=0", op, prevAI, currAI)
			}

			// A post-commit refusal of a resumed attempt must not undo the original month's reservation.
			refuseAfterCommit(t, ctx2, func(c context.Context) error {
				return db.ReserveAutomaticAIRequest(c, &owner, nil, key)
			}, func() error { return nil })
			_, prevAI = monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
			_, currAI = monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
			if prevAI != 2 || currAI != 0 {
				t.Fatalf("after resumed refusal for %s: prev=%d curr=%d, want prev=2 curr=0", op, prevAI, currAI)
			}

			// Genuinely new operations in the current UTC month charge the current month and enforce its cap.
			newKey1 := uuid.NewString() + ":" + op
			newKey2 := uuid.NewString() + ":" + op
			newKey3 := uuid.NewString() + ":" + op
			if err := db.ReserveAutomaticAIRequest(ctx, &owner, nil, newKey1); err != nil {
				t.Fatalf("new operation 1 failed: %v", err)
			}
			if err := db.ReserveAutomaticAIRequest(ctx, &owner, nil, newKey2); err != nil {
				t.Fatalf("new operation 2 failed: %v", err)
			}
			if err := db.ReserveAutomaticAIRequest(ctx, &owner, nil, newKey3); !IsUsageCap(err) {
				t.Fatalf("new operation 3 expected current-month cap error, got %v", err)
			}
			_, prevAI = monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
			_, currAI = monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
			if prevAI != 2 || currAI != 2 {
				t.Fatalf("after genuinely new %s operations: prev=%d curr=%d, want prev=2 curr=2", op, prevAI, currAI)
			}
		})

		t.Run(op+"/overlapping-refusals-preserve-original-month-and-leave-current-zero", func(t *testing.T) {
			owner := createPasswordTestUser(t, db)
			if err := db.EnsureUsagePolicy(ctx, owner, 300, 5, "", ""); err != nil {
				t.Fatal(err)
			}
			// Previous month holds 1 unrelated historical request + 1 original reservation for this job.
			audioID := insertTestAudio(t, db, "completed")
			leaseA := JobLease{Owner: "worker/refuse-a"}
			if err := db.QueryRowContext(ctx, `
				INSERT INTO background_jobs(job_type, resource_id, status, attempts, locked_by, lease_expires_at)
				VALUES ('audio_summary', $1, 'running', 1, $2, NOW() + INTERVAL '1 minute')
				RETURNING id, lease_token`, audioID, leaseA.Owner).Scan(&leaseA.JobID, &leaseA.Token); err != nil {
				t.Fatal(err)
			}
			cleanupLeaseFixture(t, db, `DELETE FROM background_jobs WHERE id = $1`, leaseA.JobID)
			key := leaseA.JobID + ":" + op
			if _, err := db.ExecContext(ctx, `
				INSERT INTO account_monthly_usage(user_id, month, ai_requests)
				VALUES ($1, `+prevUTCMonthSQL+`, 2)`, owner); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `
				INSERT INTO account_ai_request_reservations(user_id, reservation_key, month)
				VALUES ($1, $2, `+prevUTCMonthSQL+`)`, owner, key); err != nil {
				t.Fatal(err)
			}
			reserve := func(c context.Context) error {
				return db.ReserveAutomaticAIRequest(c, &owner, nil, key)
			}

			// Overlapping recovered attempts A and B in the new month both reuse the previous month's
			// reservation and both get refused before dispatch. Neither may refund the original Month 1
			// charge or create a Month 2 charge.
			runOverlappingRefusals(t, WithUsageClaimLease(ctx, leaseA), reserve, func() (context.Context, func(context.Context) error) {
				leaseB := reclaimUsageJob(t, ctx, db, leaseA)
				return WithUsageClaimLease(ctx, leaseB), reserve
			}, "a-then-b", modelpolicy.Text)

			_, prevAI := monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
			_, currAI := monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
			if prevAI != 2 || currAI != 0 {
				t.Fatalf("overlapping month-end %s refusals: prev=%d curr=%d, want prev=2 curr=0", op, prevAI, currAI)
			}
		})
	}
}

func TestMonthEndPaidRetryCannotRewriteHistory(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := t.Context()
	owner := createPasswordTestUser(t, db)
	if err := db.EnsureUsagePolicy(ctx, owner, 3, 5, "", ""); err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO account_monthly_usage(user_id,month,transcription_seconds)
 VALUES ($1,`+prevUTCMonthSQL+`,170)`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO account_transcription_usage(user_id,resource_id,month,seconds,provisional)
 VALUES ($1,$2,`+prevUTCMonthSQL+`,120,FALSE)`, owner, id); err != nil {
		t.Fatal(err)
	}
	// A pre-upgrade job lacks a saved usage month. Its first start provides
	// the lower bound for recovering an existing paid reservation.
	lease := JobLease{Owner: "old-job"}
	if err := db.QueryRowContext(ctx, `INSERT INTO background_jobs(job_type,resource_id,status,attempts,locked_by,lease_expires_at,started_at,usage_months)
	VALUES ('audio_transcription',$1,'running',2,$2,clock_timestamp()+INTERVAL '1 minute',`+prevUTCMonthSQL+`,NULL)
	RETURNING id,lease_token`, id, lease.Owner).Scan(&lease.JobID, &lease.Token); err != nil {
		t.Fatal(err)
	}
	cleanupMonthEndJob(t, db, id)
	ctx = WithUsageClaimLease(ctx, lease)
	// A worker that loses its lease after reservation can observe a slightly
	// different duration on recovery. Its refusal must not reprice the paid call.
	refused := false
	retry := modelpolicy.WithReservation(ctx, func(c context.Context) error {
		err := db.ReserveTranscriptionDuration(c, &owner, nil, id, 119)
		refused = true
		return err
	})
	err := modelpolicy.ReserveForDispatch(retry, func() error {
		if refused {
			return &modelpolicy.Unavailable{Operation: modelpolicy.Speech}
		}
		return nil
	})
	if !modelpolicy.Refused(err) || !refused {
		t.Fatalf("expected refusal after reservation, got %v", err)
	}
	var seconds, attempts int64
	if err := db.QueryRowContext(ctx, `SELECT seconds,unrefused_attempts FROM account_transcription_usage WHERE user_id=$1 AND resource_id=$2 AND month=`+prevUTCMonthSQL, owner, id).Scan(&seconds, &attempts); err != nil {
		t.Fatal(err)
	}
	prev, _ := monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
	curr, _ := monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
	if seconds != 120 || attempts != 1 || prev != 170 || curr != 0 {
		t.Fatalf("refused retry changed historical charge: seconds=%d attempts=%d prev=%d current=%d", seconds, attempts, prev, curr)
	}
	// A later successful attempt still has to fit the original limit. Its
	// own slightly longer probe must not reprice the historical charge.
	for _, probe := range []float64{131, math.MaxFloat64, math.Inf(1), math.NaN()} {
		if err := db.CheckTranscriptionDuration(ctx, &owner, nil, id, probe, UsageDefaults{}); !IsUsageCap(err) {
			t.Fatalf("preview of %v should fail closed, got %v", probe, err)
		}
		if err := db.ReserveTranscriptionDuration(ctx, &owner, nil, id, probe); !IsUsageCap(err) {
			t.Fatalf("reservation of %v should fail closed, got %v", probe, err)
		}
	}
	if err := db.ReserveTranscriptionDuration(ctx, &owner, nil, id, 121); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT seconds,unrefused_attempts FROM account_transcription_usage WHERE user_id=$1 AND resource_id=$2 AND month=`+prevUTCMonthSQL, owner, id).Scan(&seconds, &attempts); err != nil {
		t.Fatal(err)
	}
	prev, _ = monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
	curr, _ = monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
	if seconds != 120 || attempts != 2 || prev != 170 || curr != 0 {
		t.Fatalf("successful retry changed historical charge: seconds=%d attempts=%d prev=%d current=%d", seconds, attempts, prev, curr)
	}
}

func TestMonthEndRefundBeforeReclaimPreservesPeriod(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := t.Context()
	owner := createPasswordTestUser(t, db)
	if err := db.EnsureUsagePolicy(ctx, owner, 3, 2, "", ""); err != nil {
		t.Fatal(err)
	}
	at := &models.AudioTranscription{Filename: uuid.NewString() + ".m4a", OriginalName: "rollover.m4a", UserID: &owner, Status: "pending"}
	if err := db.CreateAudioTranscription(ctx, at); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE account_transcription_usage SET month=`+prevUTCMonthSQL+` WHERE user_id=$1`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE account_monthly_usage SET month=`+prevUTCMonthSQL+` WHERE user_id=$1`, owner); err != nil {
		t.Fatal(err)
	}
	cleanupMonthEndJob(t, db, at.ID)
	priorAdmission(t, db, at.ID)
	lease := claimQueuedUsageJob(t, db, "audio_transcription", at.ID, "before-refund")
	var next JobLease
	reserve := func(c context.Context) error { return db.ReserveTranscriptionDuration(c, &owner, nil, at.ID, 120) }
	refuseAfterCommit(t, WithUsageClaimLease(ctx, lease), reserve, func() error {
		next = reclaimUsageJob(t, ctx, db, lease)
		return nil
	})
	prev, _ := monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
	if prev != 0 {
		t.Fatalf("refusal retained %ds", prev)
	}
	if err := reserve(WithUsageClaimLease(ctx, next)); err != nil {
		t.Fatal(err)
	}
	prev, _ = monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
	curr, _ := monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
	if prev != 120 || curr != 0 {
		t.Fatalf("reclaim after refund billed wrong period: prior=%d now=%d", prev, curr)
	}
}

func TestMonthEndFreshRetranscriptionUsesCurrentCap(t *testing.T) {
	for _, mode := range []string{"ordinary", "claimed-before-midnight", "failed", "orphan-hold"} {
		t.Run(mode, func(t *testing.T) { checkFreshMonthEndRun(t, mode) })
	}
}

func checkFreshMonthEndRun(t *testing.T, mode string) {
	db := openPostgresIntegrationDB(t)
	ctx := t.Context()
	owner := createPasswordTestUser(t, db)
	if err := db.EnsureUsagePolicy(ctx, owner, 3, 2, "", ""); err != nil {
		t.Fatal(err)
	}
	at := &models.AudioTranscription{Filename: uuid.NewString() + ".m4a", OriginalName: "rerun.m4a", UserID: &owner, Status: "completed"}
	if err := db.CreateAudioTranscription(ctx, at); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO account_monthly_usage(user_id,month,transcription_seconds)
 VALUES ($1,`+prevUTCMonthSQL+`,120),($1,`+currUTCMonthSQL+`,90)`, owner); err != nil {
		t.Fatal(err)
	}
	if mode != "orphan-hold" {
		if _, err := db.ExecContext(ctx, `INSERT INTO account_transcription_usage(user_id,resource_id,month,seconds,provisional)
 VALUES ($1,$2,`+prevUTCMonthSQL+`,120,FALSE)`, owner, at.ID); err != nil {
			t.Fatal(err)
		}
	}
	// An earlier release could leave an older provisional hold next to
	// the paid row. A new operation must not repurpose either of them.
	const olderMonth = "(" + prevUTCMonthSQL + " - INTERVAL '1 month')::date"
	if _, err := db.ExecContext(ctx, `INSERT INTO account_monthly_usage(user_id,month,transcription_seconds) VALUES($1,`+olderMonth+`,60)`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO account_transcription_usage(user_id,resource_id,month,seconds,provisional) VALUES($1,$2,`+olderMonth+`,60,TRUE)`, owner, at.ID); err != nil {
		t.Fatal(err)
	}
	at.Status = "pending"
	if _, ok, err := db.PrepareAudioRetranscriptionForActor(ctx, at, &owner, nil); err != nil || !ok {
		t.Fatalf("new job: %v %v", ok, err)
	}
	cleanupMonthEndJob(t, db, at.ID)
	lease := claimQueuedUsageJob(t, db, "audio_transcription", at.ID, "new-run")
	if mode == "claimed-before-midnight" {
		// Only the first claim predates midnight. This job has not reserved yet.
		if _, err := db.ExecContext(ctx, `UPDATE background_jobs SET
          created_at=now()-interval '1 month',started_at=now()-interval '1 month' WHERE id=$1`, lease.JobID); err != nil {
			t.Fatal(err)
		}
	}
	job := WithUsageClaimLease(ctx, lease)
	if err := db.ReserveTranscriptionDuration(job, &owner, nil, at.ID, 120); !IsUsageCap(err) {
		t.Fatalf("old payment bypassed current cap: %v", err)
	}
	if mode == "failed" {
		if changed, err := db.FailBackgroundJobWithLease(ctx, lease, "monthly cap"); err != nil || !changed {
			t.Fatalf("worker failure did not commit: changed=%t err=%v", changed, err)
		}
		if older, _ := monthlyUsageForOffset(t, db, owner, olderMonth); older != 60 {
			t.Fatalf("worker failure released a historical hold: %d", older)
		}
		return
	}
	if err := db.ReserveTranscriptionDuration(job, &owner, nil, at.ID, 90); err != nil {
		t.Fatal(err)
	}
	prev, _ := monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
	curr, _ := monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
	if older, _ := monthlyUsageForOffset(t, db, owner, olderMonth); older != 60 {
		t.Fatalf("changed old hold: %d", older)
	}
	if prev != 120 || curr != 180 {
		t.Fatalf("new operation billed wrong period: prior=%d now=%d", prev, curr)
	}
}

func cleanupMonthEndJob(t *testing.T, db *DB, id string) {
	t.Helper()
	cleanupLeaseFixture(t, db, `DELETE FROM audio_transcriptions WHERE id=$1`, id)
	cleanupLeaseFixture(t, db, `DELETE FROM background_jobs WHERE resource_id=$1`, id)
}

// The refused attempt must leave no bill, but its replacement must still
// check the original cap even when no reservation row survives the refund.
func TestMonthEndAIRefundBeforeReplacementReserves(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	for _, op := range []string{"summary", "title"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			deferOtherFixtureJobs(t, db)
			owner := createPasswordTestUser(t, db)
			if err := db.EnsureUsagePolicy(ctx, owner, 3, 1, "", ""); err != nil {
				t.Fatal(err)
			}
			resource := uuid.NewString()
			if _, err := db.ExecContext(ctx, `INSERT INTO background_jobs(job_type,resource_id,payload) VALUES ('audio_summary',$1,'{"automatic":true}')`, resource); err != nil {
				t.Fatal(err)
			}
			cleanupMonthEndJob(t, db, resource)
			claim := func(worker string) JobLease {
				t.Helper()
				j, err := db.ClaimBackgroundJob(ctx, worker, time.Minute)
				if err != nil || j == nil || j.ResourceID != resource || j.LeaseToken == nil {
					t.Fatalf("claim failed for %s: %v", worker, err)
				}
				return JobLease{JobID: j.ID, Owner: worker, Token: *j.LeaseToken}
			}
			a := claim("original")
			key := a.JobID + ":" + op
			reserve := func(c context.Context) error { return db.ReserveAutomaticAIRequest(c, &owner, nil, key) }
			var b JobLease
			refuseAfterCommit(t, WithUsageClaimLease(ctx, a), reserve, func() error {
				if err := db.ExpireBackgroundJobLeaseWithLease(ctx, a); err != nil {
					return err
				}
				b = claim("replacement")
				return nil
			})
			_, current := monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
			if current != 0 {
				t.Fatalf("refused %s still charged %d", op, current)
			}
			// Simulate the UTC boundary by moving only the marker that survived the
			// refund. The current month is already full from another operation.
			res, err := db.ExecContext(ctx, `UPDATE background_jobs SET usage_months=jsonb_set(usage_months,
 ARRAY[$2::text],to_jsonb(to_char(`+prevUTCMonthSQL+`,'YYYY-MM-DD')),false)
 WHERE id=$1 AND usage_months->>($2::text)=to_char(`+currUTCMonthSQL+`,'YYYY-MM-DD')
 AND payload->>'automatic'='true'`, a.JobID, "automatic:"+key)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("missing period after refund: rows=%d err=%v", n, err)
			}
			// A late Submit can replace the entire queued payload. The month
			// survives even when an explicit retry also resets the attempt count.
			if err := db.RequeueBackgroundJobWithLease(ctx, b, "backoff", 0, true); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE background_jobs SET payload='{"automatic":true,"length":"short"}'
              WHERE id=$1 AND status='queued'`, b.JobID); err != nil {
				t.Fatal(err)
			}
			b = claim("after-refresh")
			if _, err := db.ReserveAIRequest(ctx, owner); err != nil {
				t.Fatal(err)
			}
			if err := reserve(WithUsageClaimLease(ctx, b)); err != nil {
				t.Fatal(err)
			}
			_, prior := monthlyUsageForOffset(t, db, owner, prevUTCMonthSQL)
			_, current = monthlyUsageForOffset(t, db, owner, currUTCMonthSQL)
			if prior != 1 || current != 1 {
				t.Fatalf("%s after refund: previous=%d current=%d", op, prior, current)
			}
			if err := db.CompleteBackgroundJobWithLease(ctx, b); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Exercise rollback inside a transaction so no other test loses the column
// or sees the old failure trigger, even if an assertion fails midway.
func TestMonthEndMigration062RollbackAndReapply(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// Isolate queue contents from other test fixtures and keep table locks local.
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE background_jobs (LIKE public.background_jobs INCLUDING ALL) ON COMMIT DROP`); err != nil {
		t.Fatal(err)
	}
	apply := func(direction string) error {
		t.Helper()
		script, err := os.ReadFile(filepath.Join("..", "..", "migrations", "062_job_usage_months."+direction+".sql"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.ExecContext(ctx, string(script))
		return err
	}
	if err := apply("down"); err != nil {
		t.Fatal(err)
	}
	var exists bool
	if err := tx.GetContext(ctx, &exists, `SELECT EXISTS(SELECT FROM pg_attribute WHERE attrelid='background_jobs'::regclass AND attname='usage_months' AND NOT attisdropped)`); err != nil || exists {
		t.Fatalf("rollback column still present=%t err=%v", exists, err)
	}
	newJob := func() string {
		t.Helper()
		var id string
		if err := tx.GetContext(ctx, &id, `INSERT INTO background_jobs(job_type,resource_id)
           VALUES('audio_transcription',gen_random_uuid()) RETURNING id`); err != nil {
			t.Fatal(err)
		}
		return id
	}
	legacy := newJob()
	for _, kind := range []string{"audio_transcription", "transcript_extraction"} {
		if _, err := tx.ExecContext(ctx, `SAVEPOINT before_retry`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO background_jobs(job_type,resource_id,started_at,run_at,attempts)
           VALUES($1,gen_random_uuid(),now()-interval '1 day',now()+interval '1 day',0)`, kind); err != nil {
			t.Fatal(err)
		}
		if err := checkSpeechDrain(ctx, tx); err == nil || !strings.Contains(err.Error(), "drain started speech jobs") {
			t.Fatalf("preflight did not reject deferred %s: %v", kind, err)
		}
		if err := apply("up"); err == nil || !strings.Contains(err.Error(), "drain started speech jobs") {
			t.Fatalf("migration did not reject deferred %s: %v", kind, err)
		}
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT before_retry`); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkSpeechDrain(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := apply("up"); err != nil {
		t.Fatal(err)
	}
	fresh := newJob()
	var valid bool
	if err := tx.GetContext(ctx, &valid, `SELECT a.usage_months IS NULL AND b.usage_months='{}'::jsonb
      FROM background_jobs a,background_jobs b WHERE a.id=$1 AND b.id=$2`, legacy, fresh); err != nil || !valid {
		t.Fatalf("migration did not distinguish existing and new jobs: valid=%t err=%v", valid, err)
	}
}

// Place the UTC boundary between the policy lock and the next statement
// without waiting for a real calendar rollover or changing the server clock.
func TestMonthEndUsageClockAfterPolicyLock(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := t.Context()
	user := createPasswordTestUser(t, db)
	if err := db.EnsureUsagePolicy(ctx, user, 3, 2, "", ""); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM account_usage_policies WHERE user_id=$1 FOR UPDATE`, user); err != nil {
		t.Fatal(err)
	}
	var correct bool
	// Shift transaction start just before midnight. The usage clock
	// must advance past it, while NOW() would still report December.
	if err := tx.GetContext(ctx, &correct, `SELECT
      timestamptz '2027-01-01 00:00:00+00' - interval '1 microsecond'
        + (`+usageClockSQL+` - transaction_timestamp()) >= timestamptz '2027-01-01 00:00:00+00'`); err != nil || !correct {
		t.Fatalf("reservation used the pre-lock transaction clock: %v", err)
	}
}

func TestMonthEndFirstMarkerRecognizesExpiredLease(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := t.Context()
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	lease := JobLease{Owner: "marker-worker"}
	if err := tx.QueryRowContext(ctx, `INSERT INTO background_jobs
		(job_type,resource_id,status,attempts,locked_by,lease_expires_at)
		VALUES ('audio_transcription',$1,'running',1,$2,clock_timestamp()+INTERVAL '1 minute')
		RETURNING id,lease_token`, uuid.NewString(), lease.Owner).Scan(&lease.JobID, &lease.Token); err != nil {
		t.Fatal(err)
	}
	ctx = WithUsageClaimLease(ctx, lease)
	period, err := lockUsagePeriod(ctx, tx, "speech")
	if err != nil {
		t.Fatal(err)
	}
	// Model expiry during a quota wait without sleeping. The trigger sees
	// the expired lease on the marker write, before the final claim check.
	if _, err := tx.ExecContext(ctx, `UPDATE background_jobs SET lease_expires_at=clock_timestamp()-INTERVAL '1 second' WHERE id=$1`, lease.JobID); err != nil {
		t.Fatal(err)
	}
	if err := period.commit(ctx, tx, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("expected lease loss on marker write, got %v", err)
	}
}
