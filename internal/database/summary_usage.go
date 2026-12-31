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
	Account  string `json:"account"`
	Month    string `json:"month"`
	Attempts int64  `json:"unrefused_attempts,omitempty"`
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
	if lease.Token != "" {
		if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_lease_token', $1, true)`, lease.Token); err != nil {
			return err
		}
	}
	// Read the current marker under the job lock. A previous worker may have
	// returned its reservation since this attempt loaded the queue payload.
	var marker string
	err = tx.GetContext(ctx, &marker, `SELECT COALESCE(payload->'pending_usage',payload->'usage_dispatch')::text
		FROM background_jobs
		WHERE id=$1 AND status='running' AND locked_by=$2
		  AND ($3::text='' OR lease_token=NULLIF($3::text,'')::uuid)
		  AND lease_expires_at>clock_timestamp()
		  AND job_type IN ('summary_generation','audio_summary')
		  AND (payload ? 'pending_usage' OR payload ? 'usage_dispatch')
		FOR UPDATE`, lease.JobID, lease.Owner, lease.Token)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSummaryLeaseLost
	}
	if err != nil {
		return err
	}
	var slot summarySlot
	if err := json.Unmarshal([]byte(marker), &slot); err != nil {
		return err
	}
	slot.Attempts++
	encoded, err := json.Marshal(slot)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE background_jobs
		SET payload=jsonb_set(payload-'pending_usage', '{usage_dispatch}', $2::jsonb)
		WHERE id=$1`, lease.JobID, string(encoded)); err != nil {
		return err
	}
	modelpolicy.OnRefusal(ctx, func(cleanup context.Context) error {
		return db.refuseSummarySlotAttempt(cleanup, lease.JobID)
	})
	return commitUsage(WithUsageClaimLease(ctx, lease), tx)
}

// A refusal can arrive before or after a replacement fails. The job lock
// orders it with terminal failure, deletion and the next reservation. Only
// the last refusal may restore the marker or return the original month's slot.
func (db *DB) refuseSummarySlotAttempt(ctx context.Context, jobID string) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_control', 'usage_refund', true)`); err != nil {
		return err
	}
	var status, marker string
	err = tx.QueryRowContext(ctx, `SELECT status,(payload->'usage_dispatch')::text
		FROM background_jobs WHERE id=$1 AND payload ? 'usage_dispatch' FOR UPDATE`, jobID).Scan(&status, &marker)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var slot summarySlot
	if err := json.Unmarshal([]byte(marker), &slot); err != nil {
		return err
	}
	if slot.Attempts < 1 {
		return fmt.Errorf("invalid summary usage marker")
	}
	slot.Attempts--
	if slot.Attempts == 0 && status == "failed" {
		if err := refundSummarySlot(ctx, tx, slot); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE background_jobs SET payload=payload-'usage_dispatch' WHERE id=$1`, jobID); err != nil {
			return err
		}
	} else {
		field := "usage_dispatch"
		if slot.Attempts == 0 {
			if status != "queued" && status != "running" {
				return nil // A completed job keeps its charge.
			}
			field = "pending_usage"
		}
		encoded, err := json.Marshal(slot)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE background_jobs
			SET payload=jsonb_set(payload-'usage_dispatch', ARRAY[$2::text], $3::jsonb)
			WHERE id=$1`, jobID, field, string(encoded)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Run only in the transaction that owns the job lock and will mark it failed.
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
	if slot.Account != "" {
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM account_usage_policies WHERE user_id=$1 FOR UPDATE`, slot.Account); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE account_monthly_usage SET ai_requests=ai_requests-1
		WHERE user_id=$1 AND month=$2::date AND ai_requests>0`, slot.Account, slot.Month)
	return err
}
