package worker

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/google/uuid"
)

const workerPrevUTCMonthSQL = `(date_trunc('month', NOW() AT TIME ZONE 'UTC') - INTERVAL '1 month')::date`
const workerCurrUTCMonthSQL = `date_trunc('month', NOW() AT TIME ZONE 'UTC')::date`

func workerMonthlyUsage(t *testing.T, db *database.DB, userID, monthExpr string) (seconds, aiRequests int64) {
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

// TestWorkerRestartMonthEndUsageSingleCharge simulates two independent worker
// pools across a UTC month-end crash and restart for audio, automatic summary,
// and automatic title reservations.
func TestWorkerRestartMonthEndUsageSingleCharge(t *testing.T) {
	db := backfillDB(t)
	ctx := t.Context()

	userID := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id, email, password_hash) VALUES($1, $2, 'unused')`, userID, userID+"@month-end.test"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := db.ExecContext(cleanup, `DELETE FROM users WHERE id = $1`, userID); err != nil {
			t.Errorf("clean up month-end fixture: %v", err)
		}
	})
	if err := db.EnsureUsagePolicy(ctx, userID, 5, 2, "", ""); err != nil {
		t.Fatal(err)
	}

	poolA := NewPool(1, 1, db, nil, nil)
	defer poolA.cancel()
	poolB := NewPool(1, 1, db, nil, nil)
	defer poolB.cancel()

	// 1. Audio admitted in previous UTC month (60s provisional), crashed before dispatch,
	//    resumed by independent poolB in current UTC month.
	audio := &models.AudioTranscription{
		Filename:     uuid.NewString() + ".m4a",
		OriginalName: "Recording 2026-12-31.m4a",
		Status:       "pending",
		UserID:       &userID,
	}
	if err := db.CreateAudioTranscription(ctx, audio); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := db.ExecContext(cleanup, `DELETE FROM background_jobs WHERE resource_id = $1`, audio.ID); err != nil {
			t.Errorf("clean up month-end fixture: %v", err)
		}
		if _, err := db.ExecContext(cleanup, `DELETE FROM audio_transcriptions WHERE id = $1`, audio.ID); err != nil {
			t.Errorf("clean up month-end fixture: %v", err)
		}
	})
	if _, err := db.ExecContext(ctx, `UPDATE account_transcription_usage SET month = `+workerPrevUTCMonthSQL+` WHERE user_id = $1 AND resource_id = $2`, userID, audio.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE account_monthly_usage SET month = `+workerPrevUTCMonthSQL+` WHERE user_id = $1`, userID); err != nil {
		t.Fatal(err)
	}

	var audioJobID, tokenA string
	if err := db.QueryRowContext(ctx, `
		UPDATE background_jobs
		SET status = 'running', attempts = 1, locked_by = $2, locked_at = NOW(),
		    lease_expires_at = clock_timestamp() + INTERVAL '1 minute'
		WHERE job_type = 'audio_transcription' AND resource_id = $1
		RETURNING id, lease_token::text`, audio.ID, poolA.instanceID).Scan(&audioJobID, &tokenA); err != nil {
		t.Fatal(err)
	}
	// Pool A crashes and its lease expires before Pool B reclaims after UTC month-end.
	if err := db.ExpireBackgroundJobLeaseWithLease(ctx, database.JobLease{JobID: audioJobID, Owner: poolA.instanceID, Token: tokenA}); err != nil {
		t.Fatal(err)
	}
	var tokenB string
	if err := db.QueryRowContext(ctx, `
		UPDATE background_jobs
		SET attempts = 2, locked_by = $2, locked_at = NOW(),
		    lease_expires_at = clock_timestamp() + INTERVAL '1 minute'
		WHERE id = $1
		RETURNING lease_token::text`, audioJobID, poolB.instanceID).Scan(&tokenB); err != nil {
		t.Fatal(err)
	}

	staleAudioJob := Job{QueueID: audioJobID, ID: audio.ID, leaseOwner: poolA.instanceID, leaseToken: tokenA}
	liveAudioJob := Job{QueueID: audioJobID, ID: audio.ID, leaseOwner: poolB.instanceID, leaseToken: tokenB}

	// Stale Pool A cannot reserve or dispatch.
	staleCtx := modelpolicy.WithReservation(poolA.dispatchContext(ctx, staleAudioJob), func(c context.Context) error {
		return db.ReserveTranscriptionDuration(c, &userID, nil, audio.ID, 150, poolA.usageDefaults)
	})
	if err := modelpolicy.ReserveForDispatch(staleCtx, func() error { return nil }); !errors.Is(err, database.ErrJobLeaseLost) {
		t.Fatalf("stale poolA audio dispatch err = %v, want ErrJobLeaseLost", err)
	}

	// Live Pool B upgrades the original month's 60s provisional to 150s without touching current month.
	liveCtx := modelpolicy.WithReservation(poolB.dispatchContext(ctx, liveAudioJob), func(c context.Context) error {
		return db.ReserveTranscriptionDuration(c, &userID, nil, audio.ID, 150, poolB.usageDefaults)
	})
	if err := modelpolicy.ReserveForDispatch(liveCtx, func() error { return nil }); err != nil {
		t.Fatalf("live poolB audio dispatch failed: %v", err)
	}
	prevSec, _ := workerMonthlyUsage(t, db, userID, workerPrevUTCMonthSQL)
	currSec, _ := workerMonthlyUsage(t, db, userID, workerCurrUTCMonthSQL)
	if prevSec != 150 || currSec != 0 {
		t.Fatalf("after poolB audio recovery: prev=%ds curr=%ds, want prev=150s curr=0s", prevSec, currSec)
	}

	// 2. Automatic summary and automatic title reserved in previous UTC month by Pool A,
	//    crashed, and resumed by independent Pool B in current UTC month.
	var summaryJobID, sumTokenA string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO background_jobs(job_type, resource_id, status, attempts, locked_by, locked_at, lease_expires_at)
		VALUES ('audio_summary', $1, 'running', 1, $2, NOW(), clock_timestamp() + INTERVAL '1 minute')
		RETURNING id, lease_token::text`, audio.ID, poolA.instanceID).Scan(&summaryJobID, &sumTokenA); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := db.ExecContext(cleanup, `DELETE FROM background_jobs WHERE id = $1`, summaryJobID); err != nil {
			t.Errorf("clean up month-end fixture: %v", err)
		}
	})

	jobA := Job{QueueID: summaryJobID, ID: audio.ID, leaseOwner: poolA.instanceID, leaseToken: sumTokenA}
	for _, op := range []string{"summary", "title"} {
		dispatchCtx := poolA.withJobUsage(ctx, jobA, &userID, nil, op)
		if err := modelpolicy.ReserveForDispatch(dispatchCtx, func() error { return nil }); err != nil {
			t.Fatalf("poolA initial %s reserve failed: %v", op, err)
		}
	}
	// Shift both automatic reservations and their 2 AI requests into the previous UTC month (cap 2/2 full).
	if _, err := db.ExecContext(ctx, `
		UPDATE account_ai_request_reservations
		SET month = `+workerPrevUTCMonthSQL+`
		WHERE user_id = $1`, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE account_monthly_usage
		SET ai_requests = ai_requests + 2
		WHERE user_id = $1 AND month = `+workerPrevUTCMonthSQL, userID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		DELETE FROM account_monthly_usage
		WHERE user_id = $1 AND month = `+workerCurrUTCMonthSQL, userID); err != nil {
		t.Fatal(err)
	}

	// Move the job's durable period markers along with the artificial ledger dates.
	if _, err := db.ExecContext(ctx, `UPDATE background_jobs SET payload=jsonb_set(payload,'{usage_months}',
		(SELECT jsonb_object_agg(k,to_char(`+workerPrevUTCMonthSQL+`,'YYYY-MM-DD'))
		 FROM jsonb_object_keys(payload->'usage_months') k)) WHERE id=$1`, summaryJobID); err != nil {
		t.Fatal(err)
	}
	// Pool A crashes; Pool B reclaims the same durable audio_summary job in the new UTC month.
	if err := db.ExpireBackgroundJobLeaseWithLease(ctx, database.JobLease{JobID: summaryJobID, Owner: poolA.instanceID, Token: sumTokenA}); err != nil {
		t.Fatal(err)
	}
	var sumTokenB string
	if err := db.QueryRowContext(ctx, `
		UPDATE background_jobs
		SET attempts = 2, locked_by = $2, locked_at = NOW(),
		    lease_expires_at = clock_timestamp() + INTERVAL '1 minute'
		WHERE id = $1
		RETURNING lease_token::text`, summaryJobID, poolB.instanceID).Scan(&sumTokenB); err != nil {
		t.Fatal(err)
	}
	jobB := Job{QueueID: summaryJobID, ID: audio.ID, leaseOwner: poolB.instanceID, leaseToken: sumTokenB}

	for _, op := range []string{"summary", "title"} {
		// Stale Pool A is fenced.
		if err := modelpolicy.ReserveForDispatch(poolA.withJobUsage(ctx, jobA, &userID, nil, op), func() error { return nil }); !errors.Is(err, database.ErrJobLeaseLost) {
			t.Fatalf("stale poolA %s err = %v, want ErrJobLeaseLost", op, err)
		}
		// Live Pool B reuses previous month's reservation without charging current month.
		if err := modelpolicy.ReserveForDispatch(poolB.withJobUsage(ctx, jobB, &userID, nil, op), func() error { return nil }); err != nil {
			t.Fatalf("live poolB %s recovery failed: %v", op, err)
		}
	}

	_, prevAI := workerMonthlyUsage(t, db, userID, workerPrevUTCMonthSQL)
	_, currAI := workerMonthlyUsage(t, db, userID, workerCurrUTCMonthSQL)
	if prevAI != 2 || currAI != 0 {
		t.Fatalf("after poolB automatic summary+title recovery: prev=%d curr=%d, want prev=2 curr=0", prevAI, currAI)
	}

	// 3. A genuinely new automatic summary job in Pool B charges the current UTC month only.
	var newSummaryJobID, newToken string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO background_jobs(job_type, resource_id, status, attempts, locked_by, locked_at, lease_expires_at)
		VALUES ('audio_summary', $1, 'running', 1, $2, NOW(), clock_timestamp() + INTERVAL '1 minute')
		RETURNING id, lease_token::text`, uuid.NewString(), poolB.instanceID).Scan(&newSummaryJobID, &newToken); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := db.ExecContext(cleanup, `DELETE FROM background_jobs WHERE id = $1`, newSummaryJobID); err != nil {
			t.Errorf("clean up month-end fixture: %v", err)
		}
	})
	newJob := Job{QueueID: newSummaryJobID, ID: audio.ID, leaseOwner: poolB.instanceID, leaseToken: newToken}
	if err := modelpolicy.ReserveForDispatch(poolB.withJobUsage(ctx, newJob, &userID, nil, "summary"), func() error { return nil }); err != nil {
		t.Fatalf("new-month automatic summary failed: %v", err)
	}
	_, prevAI = workerMonthlyUsage(t, db, userID, workerPrevUTCMonthSQL)
	_, currAI = workerMonthlyUsage(t, db, userID, workerCurrUTCMonthSQL)
	if prevAI != 2 || currAI != 1 {
		t.Fatalf("after genuinely new summary job: prev=%d curr=%d, want prev=2 curr=1", prevAI, currAI)
	}
}
