package database

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jmoiron/sqlx"
)

var ErrUsageClaimLost = errors.New("usage reservation no longer belongs to this worker")

type usageClaimKey struct{}
type usageClaim struct{ jobID, owner, token string }

// WithUsageClaim identifies the specific attempt that owns a reservation.
// Retries share a logical job ID and each receive a unique lease owner.
func WithUsageClaim(ctx context.Context, jobID, owner string) context.Context {
	return context.WithValue(ctx, usageClaimKey{}, usageClaim{jobID: jobID, owner: owner})
}

// WithUsageClaimLease binds a usage reservation to both the lease owner and
// its database-generated lease token.
func WithUsageClaimLease(ctx context.Context, lease JobLease) context.Context {
	return context.WithValue(ctx, usageClaimKey{}, usageClaim{jobID: lease.JobID, owner: lease.Owner, token: lease.Token})
}

// Lock the claim in the same transaction as the ledger mutation. A separate
// ownership read would let the replacement consume the charge between the
// read and DELETE. A refund is safe after expiry only while this exact claim
// still owns the row or Stop/Delete recorded its token for cleanup only.
// A new dispatch always needs a live lease.
func lockUsageClaim(ctx context.Context, tx *sqlx.Tx, refund bool) error {
	claim, ok := ctx.Value(usageClaimKey{}).(usageClaim)
	if !ok {
		return nil // No queue for a direct request.
	}
	if claim.jobID == "" || claim.owner == "" {
		return ErrUsageClaimLost
	}
	var active bool
	var err error
	if claim.token != "" {
		err = tx.GetContext(ctx, &active, `SELECT COALESCE(lease_expires_at>clock_timestamp(),false)
			FROM background_jobs WHERE id=$1 AND (
				(status='running' AND locked_by=$2 AND lease_token=$3::uuid)
				OR ($4::boolean AND status='failed' AND revoked_lease_token=$3::uuid)
			) FOR UPDATE`, claim.jobID, claim.owner, claim.token, refund)
	} else {
		err = tx.GetContext(ctx, &active, `SELECT COALESCE(lease_expires_at>clock_timestamp(),false)
			FROM background_jobs WHERE id=$1 AND status='running' AND locked_by=$2 FOR UPDATE`, claim.jobID, claim.owner)
	}
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !active && !refund) {
		return ErrUsageClaimLost
	}
	return err
}

func (db *DB) refundClaimUsage(ctx context.Context, account, query string, args ...any) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockUsageClaim(ctx, tx, true); err != nil {
		return err
	}
	// A retry can use a different job for the same recording. Serialize
	// refunds with reserve_transcription_usage before it reads prior usage.
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM account_usage_policies WHERE user_id=$1 FOR UPDATE`, account); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, query, append([]any{account}, args...)...); err != nil {
		return err
	}
	return tx.Commit()
}
