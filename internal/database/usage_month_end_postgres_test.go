package database

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/google/uuid"
)

const prevUTCMonthSQL = `(date_trunc('month', NOW() AT TIME ZONE 'UTC') - INTERVAL '1 month')::date`
const currUTCMonthSQL = `date_trunc('month', NOW() AT TIME ZONE 'UTC')::date`

func monthlyUsageForOffset(t *testing.T, db *DB, userID string, monthExpr string) (seconds int64, aiRequests int64) {
	t.Helper()
	err := db.QueryRowContext(context.Background(), `
		SELECT COALESCE(transcription_seconds, 0), COALESCE(ai_requests, 0)
		FROM account_monthly_usage
		WHERE user_id = $1 AND month = `+monthExpr, userID).Scan(&seconds, &aiRequests)
	if err != nil {
		// No row means zero usage for that month.
		return 0, 0
	}
	return seconds, aiRequests
}

func claimQueuedUsageJob(t *testing.T, db *DB, jobType, resourceID, owner string) JobLease {
	t.Helper()
	var lease JobLease
	lease.Owner = owner
	if err := db.QueryRowContext(context.Background(), `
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

func TestAudioUsageStaysInOriginalMonthAcrossMonthEndRestartAndConcurrentRecovery(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()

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
		t.Cleanup(func() {
			_, _ = db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id = $1`, audioA.ID)
			_, _ = db.ExecContext(ctx, `DELETE FROM audio_transcriptions WHERE id = $1`, audioA.ID)
		})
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
		t.Cleanup(func() {
			_, _ = db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id = $1`, audioB.ID)
			_, _ = db.ExecContext(ctx, `DELETE FROM audio_transcriptions WHERE id = $1`, audioB.ID)
		})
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
		t.Cleanup(func() {
			_, _ = db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id = $1`, audio.ID)
			_, _ = db.ExecContext(ctx, `DELETE FROM audio_transcriptions WHERE id = $1`, audio.ID)
		})
		if _, err := db.ExecContext(ctx, `
			UPDATE account_transcription_usage SET month = `+prevUTCMonthSQL+` WHERE user_id = $1 AND resource_id = $2`, owner, audio.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `
			UPDATE account_monthly_usage SET month = `+prevUTCMonthSQL+` WHERE user_id = $1`, owner); err != nil {
			t.Fatal(err)
		}

		// Failing before dispatch releases the previous month's provisional reservation to 0.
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
		t.Cleanup(func() {
			_, _ = db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id = $1`, audio.ID)
			_, _ = db.ExecContext(ctx, `DELETE FROM audio_transcriptions WHERE id = $1`, audio.ID)
		})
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
	ctx := context.Background()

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
			t.Cleanup(func() {
				_, _ = db.ExecContext(ctx, `DELETE FROM background_jobs WHERE id = $1`, lease1.JobID)
			})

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
			t.Cleanup(func() {
				_, _ = db.ExecContext(ctx, `DELETE FROM background_jobs WHERE id = $1`, leaseA.JobID)
			})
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
