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
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var marker string
	err = tx.GetContext(ctx, &marker, `WITH owned AS (
        SELECT id,payload->'pending_usage' AS slot FROM background_jobs
        WHERE id=$1 AND status='running' AND locked_by=$2 AND lease_expires_at>clock_timestamp()
        AND job_type IN ('summary_generation','audio_summary') AND payload ? 'pending_usage' FOR UPDATE)
        UPDATE background_jobs j SET payload=j.payload-'pending_usage' FROM owned
        WHERE j.id=owned.id RETURNING owned.slot::text`, jobID, workerID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSummaryLeaseLost
	}
	if err != nil {
		return err
	}
	// Restore the marker only for the same lease. Normal terminal failure
	// then returns the slot exactly once, in the queue transaction.
	modelpolicy.OnRefusal(ctx, func(cleanup context.Context) error {
		result, err := db.ExecContext(cleanup, `UPDATE background_jobs SET payload=jsonb_set(payload,'{pending_usage}',$3::jsonb)
            WHERE id=$1 AND status='running' AND locked_by=$2`, jobID, workerID, marker)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrSummaryLeaseLost
		}
		return nil
	})
	return commitUsage(ctx, tx)
}

// Run only inside the transaction that changed a running job to failed.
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
	_, err := tx.ExecContext(ctx, `UPDATE account_monthly_usage SET ai_requests=ai_requests-1
		WHERE user_id=$1 AND month=$2::date AND ai_requests>0`, payload.Pending.Account, payload.Pending.Month)
	return err
}
