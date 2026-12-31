package database

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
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

// ConsumeSummarySlot marks dispatch durably. An interrupted worker might have
// reached the provider, so retries must not refund or reserve a second slot.
func (db *DB) ConsumeSummarySlot(ctx context.Context, jobID, workerID string) error {
	result, err := db.ExecContext(ctx, `UPDATE background_jobs SET payload=payload-'pending_usage'
		WHERE id=$1 AND status='running' AND locked_by=$2 AND lease_expires_at>NOW()
		AND job_type IN ('summary_generation','audio_summary') AND payload ? 'pending_usage'`, jobID, workerID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("summary dispatch lost its reservation or lease")
	}
	return nil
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
