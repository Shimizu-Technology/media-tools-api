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
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// Manual summaries reserve capacity in the same transaction as the queue row.
// A refusal before dispatch releases that exact month's slot. Legacy requests
// were already billed without a link, so never charge or refund those again.
type summarySlot struct {
	Account string `json:"account"`
	Month   string `json:"month"`
}

// summaryDispatchState tracks overlapping pre-dispatch attempts that consumed
// a manual summary's pending_usage slot. The slot is restored or refunded only
// when every overlapping attempt explicitly refuses before provider dispatch.
type summaryDispatchState struct {
	Account  string   `json:"account"`
	Month    string   `json:"month"`
	Attempts []string `json:"attempts"`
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
		Pending  sql.NullString `db:"pending_slot"`
		Dispatch sql.NullString `db:"dispatch_state"`
	}
	if lease.Token != "" {
		if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_lease_token', $1, true)`, lease.Token); err != nil {
			return err
		}
		err = tx.GetContext(ctx, &row, `SELECT (payload->'pending_usage')::text AS pending_slot,
			(payload->'usage_dispatch')::text AS dispatch_state
			FROM background_jobs
			WHERE id=$1 AND status='running' AND locked_by=$2 AND lease_token=$3::uuid
			  AND lease_expires_at>clock_timestamp()
			  AND job_type IN ('summary_generation','audio_summary')
			  AND (payload ? 'pending_usage' OR payload ? 'usage_dispatch')
			FOR UPDATE`, lease.JobID, lease.Owner, lease.Token)
	} else {
		err = tx.GetContext(ctx, &row, `SELECT (payload->'pending_usage')::text AS pending_slot,
			(payload->'usage_dispatch')::text AS dispatch_state
			FROM background_jobs
			WHERE id=$1 AND status='running' AND locked_by=$2
			  AND lease_expires_at>clock_timestamp()
			  AND job_type IN ('summary_generation','audio_summary')
			  AND (payload ? 'pending_usage' OR payload ? 'usage_dispatch')
			FOR UPDATE`, lease.JobID, lease.Owner)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSummaryLeaseLost
	}
	if err != nil {
		return err
	}

	attemptToken := uuid.NewString()
	var state summaryDispatchState
	if row.Pending.Valid {
		var slot summarySlot
		if err := json.Unmarshal([]byte(row.Pending.String), &slot); err != nil {
			return err
		}
		state = summaryDispatchState{
			Account:  slot.Account,
			Month:    slot.Month,
			Attempts: []string{attemptToken},
		}
	} else if row.Dispatch.Valid {
		if err := json.Unmarshal([]byte(row.Dispatch.String), &state); err != nil {
			return err
		}
		state.Attempts = append(state.Attempts, attemptToken)
	} else {
		return ErrSummaryLeaseLost
	}

	// Lock the account policy after the job row to serialize with ledger updates.
	if state.Account != "" {
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM account_usage_policies WHERE user_id=$1 FOR UPDATE`, state.Account); err != nil {
			return err
		}
	}
	// Waiting on account_usage_policies may have outlasted the lease.
	var active bool
	if err := tx.GetContext(ctx, &active, `SELECT COALESCE(lease_expires_at>clock_timestamp(),false) FROM background_jobs WHERE id=$1`, lease.JobID); err != nil {
		return err
	}
	if !active {
		return ErrSummaryLeaseLost
	}

	encoded, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE background_jobs
		SET payload=jsonb_set(payload-'pending_usage', '{usage_dispatch}', $2::jsonb)
		WHERE id=$1`, lease.JobID, string(encoded)); err != nil {
		return err
	}

	modelpolicy.OnRefusal(ctx, func(cleanup context.Context) error {
		return db.refuseSummarySlotAttempt(cleanup, lease.JobID, attemptToken)
	})
	return commitUsage(ctx, tx)
}

func (db *DB) refuseSummarySlotAttempt(ctx context.Context, jobID, attemptToken string) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_control', 'usage_refund', true)`); err != nil {
		return err
	}
	var row struct {
		Status   string         `db:"status"`
		Dispatch sql.NullString `db:"dispatch_state"`
	}
	err = tx.GetContext(ctx, &row, `SELECT status, (payload->'usage_dispatch')::text AS dispatch_state
		FROM background_jobs WHERE id=$1 FOR UPDATE`, jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !row.Dispatch.Valid {
		return nil
	}
	var state summaryDispatchState
	if err := json.Unmarshal([]byte(row.Dispatch.String), &state); err != nil {
		return err
	}
	remaining := make([]string, 0, len(state.Attempts))
	found := false
	for _, token := range state.Attempts {
		if token == attemptToken {
			found = true
			continue
		}
		remaining = append(remaining, token)
	}
	if !found {
		return nil
	}
	if len(remaining) > 0 {
		state.Attempts = remaining
		encoded, err := json.Marshal(state)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE background_jobs
			SET payload=jsonb_set(payload, '{usage_dispatch}', $2::jsonb)
			WHERE id=$1`, jobID, string(encoded)); err != nil {
			return err
		}
		return tx.Commit()
	}

	switch row.Status {
	case "failed":
		// All overlapping attempts refused and the job is already failed
		// (e.g., replacement failed pre-dispatch, or job was deleted/cancelled).
		// Refund the original admission month once and clear usage_dispatch.
		if _, err := tx.ExecContext(ctx, `UPDATE background_jobs
			SET payload=payload-'usage_dispatch'
			WHERE id=$1`, jobID); err != nil {
			return err
		}
		if err := refundSummarySlot(ctx, tx, summarySlot{Account: state.Account, Month: state.Month}); err != nil {
			return err
		}
	case "running", "queued":
		// All overlapping attempts refused while the job is still active.
		// Restore pending_usage so terminal failure, deletion, or retry
		// handles the single slot through the normal queue path.
		slotJSON, err := json.Marshal(summarySlot{Account: state.Account, Month: state.Month})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE background_jobs
			SET payload=jsonb_set(payload-'usage_dispatch', '{pending_usage}', $2::jsonb)
			WHERE id=$1`, jobID, string(slotJSON)); err != nil {
			return err
		}
	default:
		// Completed (or unknown terminal) job must never be refunded.
		if _, err := tx.ExecContext(ctx, `UPDATE background_jobs
			SET payload=payload-'usage_dispatch'
			WHERE id=$1`, jobID); err != nil {
			return err
		}
	}
	return tx.Commit()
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
	if slot.Account != "" {
		if _, err := tx.ExecContext(ctx, `SELECT 1 FROM account_usage_policies WHERE user_id=$1 FOR UPDATE`, slot.Account); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE account_monthly_usage SET ai_requests=ai_requests-1
		WHERE user_id=$1 AND month=$2::date AND ai_requests>0`, slot.Account, slot.Month)
	return err
}
