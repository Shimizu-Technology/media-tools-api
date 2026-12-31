package database

import (
	"context"
	"database/sql"
	"errors"
	"time"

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

// A refund must release all usage, but must not erase the billing month of
// the job a replacement worker is about to recover. Keep that month on the
// durable queue record, separate for each operation (e.g. summary and title).
type usagePeriod struct {
	jobID, operation              string
	month, legacyStart, admission *time.Time
}

func lockUsageClaim(ctx context.Context, tx *sqlx.Tx) error {
	_, err := lockUsagePeriod(ctx, tx, "")
	return err
}

// Lock the job before locking the account. started_at survives requeue and
// bounds which paid rows could belong to a job queued before period tracking.
func lockUsagePeriod(ctx context.Context, tx *sqlx.Tx, operation string) (usagePeriod, error) {
	var period usagePeriod
	claim, ok := ctx.Value(usageClaimKey{}).(usageClaim)
	if !ok {
		return period, nil
	}
	if claim.jobID == "" || claim.owner == "" {
		return period, ErrUsageClaimLost
	}
	period.jobID, period.operation = claim.jobID, operation
	var active bool
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(lease_expires_at>clock_timestamp(),false),
		(usage_months->>($4::text))::date,
		CASE WHEN usage_months IS NULL THEN date_trunc('month',started_at AT TIME ZONE 'UTC')::date END,
		date_trunc('month',created_at AT TIME ZONE 'UTC')::date
		FROM background_jobs WHERE id=$1 AND status='running' AND locked_by=$2
		AND ($3::text='' OR lease_token=NULLIF($3::text,'')::uuid)
		FOR UPDATE`, claim.jobID, claim.owner, claim.token, operation).Scan(&active, &period.month, &period.legacyStart, &period.admission)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !active) {
		return period, ErrUsageClaimLost
	}
	return period, err
}

// Called only while holding the live job row lock. Rollback, preview, and
// quota denial create no marker. The final lease and policy checks still
// run immediately before the marker and the reservation commit together.
func (p usagePeriod) commit(ctx context.Context, tx *sqlx.Tx, month time.Time) error {
	if p.jobID != "" && p.month == nil {
		if _, err := tx.ExecContext(ctx, `UPDATE background_jobs SET usage_months=
			COALESCE(usage_months,'{}'::jsonb) || jsonb_build_object($2::text,$3::text)
			WHERE id=$1`, p.jobID, p.operation, month.Format(time.DateOnly)); err != nil {
			return failureWriteError(err)
		}
	}
	return commitUsage(ctx, tx)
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
