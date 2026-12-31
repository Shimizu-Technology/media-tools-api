package database

import (
	"context"
	"database/sql"
	"errors"
)

// VerifyJobLeaseActive checks whether the given job lease is still live in the
// database (status = 'running', matching owner, matching lease_token when set,
// and lease_expires_at > clock_timestamp()) without holding a row lock.
// Callers use this immediately before each external provider dispatch so Stop,
// Delete, expiry, or reclaim prevents fresh network requests without waiting
// for the next heartbeat tick.
func (db *DB) VerifyJobLeaseActive(ctx context.Context, lease JobLease) error {
	if lease.JobID == "" || lease.Owner == "" {
		return ErrJobLeaseLost
	}
	var active bool
	var err error
	if lease.Token != "" {
		err = db.GetContext(ctx, &active, `
			SELECT COALESCE(lease_expires_at > clock_timestamp(), false)
			FROM background_jobs
			WHERE id = $1
			  AND status = 'running'
			  AND locked_by = $2
			  AND lease_token = $3::uuid`,
			lease.JobID, lease.Owner, lease.Token,
		)
	} else {
		err = db.GetContext(ctx, &active, `
			SELECT COALESCE(lease_expires_at > clock_timestamp(), false)
			FROM background_jobs
			WHERE id = $1
			  AND status = 'running'
			  AND locked_by = $2`,
			lease.JobID, lease.Owner,
		)
	}
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !active) {
		return ErrJobLeaseLost
	}
	return err
}
