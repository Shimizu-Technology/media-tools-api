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

// Lock the claim in the reservation transaction. Only a live attempt may
// authorize a new dispatch. Refusals can arrive after a lease changes hands.
func lockUsageClaim(ctx context.Context, tx *sqlx.Tx) error {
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
			FROM background_jobs WHERE id=$1 AND status='running' AND locked_by=$2
			AND lease_token=$3::uuid FOR UPDATE`, claim.jobID, claim.owner, claim.token)
	} else {
		err = tx.GetContext(ctx, &active, `SELECT COALESCE(lease_expires_at>clock_timestamp(),false)
			FROM background_jobs WHERE id=$1 AND status='running' AND locked_by=$2 FOR UPDATE`, claim.jobID, claim.owner)
	}
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !active) {
		return ErrUsageClaimLost
	}
	return err
}

// Serialize refusal cleanup with reservations through the account policy row.
// ReserveForDispatch uses sync.Once. Each committed attempt adds one
// reference, and only its final refusal can remove it, at most once. Thus an
// old callback cannot outlive its row. A crash or a possible provider call
// keeps its reference, with constant storage even across repeated restarts.
func (db *DB) withAccountUsageTx(ctx context.Context, account string, fn func(*sqlx.Tx) error) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM account_usage_policies WHERE user_id=$1 FOR UPDATE`, account); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
