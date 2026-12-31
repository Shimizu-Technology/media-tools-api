package database

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestVerifyJobLeaseActiveChecksExactJobOwnerTokenAndExpiry(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()

	audioID := uuid.NewString()
	var jobID, token string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO background_jobs (job_type, resource_id, status, attempts, locked_by, lease_expires_at, lease_token)
		VALUES ('audio_transcription', $1, 'running', 1, 'worker/a', clock_timestamp() + INTERVAL '5 minutes', gen_random_uuid())
		RETURNING id, lease_token::text`,
		audioID,
	).Scan(&jobID, &token); err != nil {
		t.Fatal(err)
	}
	cleanupLeaseFixture(t, db, `DELETE FROM background_jobs WHERE id = $1`, jobID)

	active := JobLease{JobID: jobID, Owner: "worker/a", Token: token}
	if err := db.VerifyJobLeaseActive(ctx, active); err != nil {
		t.Fatalf("VerifyJobLeaseActive(active) = %v, want nil", err)
	}
	if err := db.VerifyJobLeaseActive(ctx, JobLease{JobID: "", Owner: "worker/a", Token: token}); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("empty JobID err = %v, want ErrJobLeaseLost", err)
	}
	if err := db.VerifyJobLeaseActive(ctx, JobLease{JobID: jobID, Owner: "", Token: token}); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("empty Owner err = %v, want ErrJobLeaseLost", err)
	}
	if err := db.VerifyJobLeaseActive(ctx, JobLease{JobID: jobID, Owner: "worker/other", Token: token}); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("wrong Owner err = %v, want ErrJobLeaseLost", err)
	}
	if err := db.VerifyJobLeaseActive(ctx, JobLease{JobID: jobID, Owner: "worker/a", Token: uuid.NewString()}); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("wrong Token err = %v, want ErrJobLeaseLost", err)
	}

	if err := db.VerifyJobLeaseActive(ctx, JobLease{JobID: jobID, Owner: active.Owner}); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("missing Token err = %v, want ErrJobLeaseLost", err)
	}

	// Expire lease and verify immediate rejection.
	if err := db.ExpireBackgroundJobLeaseWithLease(ctx, active); err != nil {
		t.Fatal(err)
	}
	if err := db.VerifyJobLeaseActive(ctx, active); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("expired lease err = %v, want ErrJobLeaseLost", err)
	}

	// Same-owner reclaim with fresh token: old token rejected, new token accepted.
	var newToken string
	if err := db.QueryRowContext(ctx, `
		UPDATE background_jobs
		SET locked_by = 'worker/a',
		    lease_expires_at = clock_timestamp() + INTERVAL '5 minutes',
		    lease_token = gen_random_uuid()
		WHERE id = $1
		RETURNING lease_token::text`,
		jobID,
	).Scan(&newToken); err != nil {
		t.Fatal(err)
	}
	if err := db.VerifyJobLeaseActive(ctx, active); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("old token after reclaim err = %v, want ErrJobLeaseLost", err)
	}
	reclaimed := JobLease{JobID: jobID, Owner: "worker/a", Token: newToken}
	if err := db.VerifyJobLeaseActive(ctx, reclaimed); err != nil {
		t.Fatalf("reclaimed lease err = %v, want nil", err)
	}

	// Stop / failed job rejects immediately.
	if _, err := db.FailBackgroundJobWithLease(ctx, reclaimed, "stopped"); err != nil {
		t.Fatal(err)
	}
	if err := db.VerifyJobLeaseActive(ctx, reclaimed); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("failed job err = %v, want ErrJobLeaseLost", err)
	}
}
