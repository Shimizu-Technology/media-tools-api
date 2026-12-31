package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/jmoiron/sqlx"
)

// Manual summaries reserve capacity in the same transaction as the queue row.
// A refusal before dispatch releases that exact month's slot. Legacy requests
// were already billed without a link, so never charge or refund those again.
type summarySlot struct {
	Account string `json:"account"`
	Month   string `json:"month"`
}

func reserveSummarySlot(ctx context.Context, tx *sqlx.Tx, account string, payload []byte) ([]byte, error) {
	if account == "" {
		return payload, nil
	}
	month, err := reserveAIRequestTx(ctx, tx, account)
	if err != nil || month.IsZero() {
		return payload, err
	}
	// Keep job-specific fields intact without coupling database to worker.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		return nil, fmt.Errorf("missing summary payload")
	}
	fields["pending_usage"], err = json.Marshal(summarySlot{Account: account, Month: month.Format(time.DateOnly)})
	if err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

// ErrSummaryLeaseLost means the worker may no longer modify this summary.
var ErrSummaryLeaseLost = errors.New("summary dispatch lost its reservation or lease")

// ConsumeSummarySlot marks dispatch durably. An interrupted worker might have
// reached the provider, so retries must not refund or reserve a second slot.
func (db *DB) ConsumeSummarySlot(ctx context.Context, jobID, workerID string) error {
	return db.ConsumeSummarySlotWithLease(ctx, JobLease{JobID: jobID, Owner: workerID})
}

func (db *DB) ConsumeSummarySlotWithLease(ctx context.Context, lease JobLease) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var row struct {
		Marker string         `db:"slot"`
		Token  sql.NullString `db:"lease_token"`
	}
	if lease.Token != "" {
		if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_lease_token', $1, true)`, lease.Token); err != nil {
			return err
		}
		err = tx.GetContext(ctx, &row, `WITH owned AS (
        SELECT id, payload->'pending_usage' AS slot, lease_token FROM background_jobs
        WHERE id=$1 AND status='running' AND locked_by=$2 AND lease_token=$3::uuid AND lease_expires_at>clock_timestamp()
        AND job_type IN ('summary_generation','audio_summary') AND payload ? 'pending_usage' FOR UPDATE)
        UPDATE background_jobs j SET payload=j.payload-'pending_usage' FROM owned
        WHERE j.id=owned.id RETURNING owned.slot::text AS slot, owned.lease_token::text AS lease_token`, lease.JobID, lease.Owner, lease.Token)
	} else {
		err = tx.GetContext(ctx, &row, `WITH owned AS (
        SELECT id, payload->'pending_usage' AS slot, lease_token FROM background_jobs
        WHERE id=$1 AND status='running' AND locked_by=$2 AND lease_expires_at>clock_timestamp()
        AND job_type IN ('summary_generation','audio_summary') AND payload ? 'pending_usage' FOR UPDATE)
        UPDATE background_jobs j SET payload=j.payload-'pending_usage' FROM owned
        WHERE j.id=owned.id RETURNING owned.slot::text AS slot, owned.lease_token::text AS lease_token`, lease.JobID, lease.Owner)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSummaryLeaseLost
	}
	if err != nil {
		return err
	}
	token := lease.Token
	if token == "" && row.Token.Valid {
		token = row.Token.String
	}
	// Restore the marker only for the same lease. Normal terminal failure
	// then returns the slot exactly once, in the queue transaction.
	modelpolicy.OnRefusal(ctx, func(cleanup context.Context) error {
		rtx, err := db.BeginTxx(cleanup, nil)
		if err != nil {
			return err
		}
		defer rtx.Rollback()
		if _, err := rtx.ExecContext(cleanup, `SELECT set_config('app.job_control', 'usage_refund', true)`); err != nil {
			return err
		}
		if token != "" {
			if _, err := rtx.ExecContext(cleanup, `SELECT set_config('app.job_lease_token', $1, true)`, token); err != nil {
				return err
			}
		}
		var result sql.Result
		if token != "" {
			result, err = rtx.ExecContext(cleanup, `UPDATE background_jobs SET payload=jsonb_set(payload,'{pending_usage}',$3::jsonb)
            WHERE id=$1 AND status='running' AND locked_by=$2 AND lease_token=$4::uuid`, lease.JobID, lease.Owner, row.Marker, token)
		} else {
			result, err = rtx.ExecContext(cleanup, `UPDATE background_jobs SET payload=jsonb_set(payload,'{pending_usage}',$3::jsonb)
            WHERE id=$1 AND status='running' AND locked_by=$2`, lease.JobID, lease.Owner, row.Marker)
		}
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 && token != "" {
			// Deletion won after consumption but before the final cutoff
			// check. The worker cannot run again to release this slot.
			// Consume the revoked claim once, only for this exact attempt.
			var revoked string
			err := rtx.GetContext(cleanup, &revoked, `UPDATE background_jobs
				SET revoked_lease_token=NULL WHERE id=$1 AND status='failed'
				AND revoked_lease_token=$2::uuid RETURNING id`, lease.JobID, token)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrSummaryLeaseLost
			}
			if err != nil {
				return err
			}
			var slot summarySlot
			if err := json.Unmarshal([]byte(row.Marker), &slot); err != nil {
				return err
			}
			if err := refundSummarySlot(cleanup, rtx, slot); err != nil {
				return err
			}
		} else if n != 1 {
			return ErrSummaryLeaseLost
		}
		return rtx.Commit()
	})
	return commitUsage(ctx, tx)
}

// Run only inside the transaction that changed an active job to failed.
// The state transition and the refund either both commit or both roll back.
func releaseSummarySlot(ctx context.Context, tx *sqlx.Tx, job models.BackgroundJob) error {
	if job.JobType != "summary_generation" && job.JobType != "audio_summary" {
		return nil
	}
	var payload struct {
		Pending *summarySlot `json:"pending_usage"`
	}
	if err := json.Unmarshal(job.Payload, &payload); err != nil {
		return err
	}
	if payload.Pending == nil {
		return nil
	}
	return refundSummarySlot(ctx, tx, *payload.Pending)
}

func refundSummarySlot(ctx context.Context, tx *sqlx.Tx, slot summarySlot) error {
	_, err := tx.ExecContext(ctx, `UPDATE account_monthly_usage SET ai_requests=ai_requests-1
		WHERE user_id=$1 AND month=$2::date AND ai_requests>0`, slot.Account, slot.Month)
	return err
}
