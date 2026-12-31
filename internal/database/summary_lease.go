package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// SummaryLease identifies a single claim, including when another goroutine
// from the same pool reclaims a job after its heartbeat stopped.
type SummaryLease struct {
	JobID, Owner string
}

// Lock the queue row before the resource, in the same order as terminal
// failure. A separate ownership read would race a replacement claim.
// Never hold either row while waiting on a provider.
func (db *DB) writeSummary(ctx context.Context, lease SummaryLease, kind, id string, requireChange bool, query string, args ...any) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var active bool
	err = tx.GetContext(ctx, &active, `SELECT COALESCE(lease_expires_at > clock_timestamp(), false) FROM background_jobs
        WHERE id=$1 AND locked_by=$2 AND status='running' AND job_type=$3 AND resource_id=$4 FOR UPDATE`, lease.JobID, lease.Owner, kind, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !active {
		return ErrSummaryLeaseLost
	}
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if requireChange {
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("summary is no longer active")
		}
	}
	// A blocked resource update may itself have outlasted the lease.
	if err := tx.GetContext(ctx, &active, `SELECT COALESCE(lease_expires_at > clock_timestamp(), false) FROM background_jobs        WHERE id=$1`, lease.JobID); err != nil {
		return err
	}
	if !active {
		return ErrSummaryLeaseLost
	}
	return tx.Commit()
}

func (db *DB) StartSummary(ctx context.Context, lease SummaryLease, id string) error {
	return db.writeSummary(ctx, lease, "summary_generation", id, true, `UPDATE summaries SET status='processing',error_message=''
        WHERE id=$1 AND status IN ('pending','processing')`, id)
}

func (db *DB) StartAudioSummary(ctx context.Context, lease SummaryLease, id string) error {
	return db.writeSummary(ctx, lease, "audio_summary", id, true, `UPDATE audio_transcriptions SET summary_status='processing',summary_error_message=''
        WHERE id=$1 AND status='completed' AND summary_status<>'completed'`, id)
}

func (db *DB) SkipAudioSummary(ctx context.Context, lease SummaryLease, id, reason string) error {
	return db.writeSummary(ctx, lease, "audio_summary", id, false, `UPDATE audio_transcriptions SET summary_status='skipped',summary_error_message=$2
        WHERE id=$1 AND summary_status IN ('pending','processing')`, id, reason)
}

func (db *DB) SaveGeneratedAudioTitle(ctx context.Context, lease SummaryLease, id, source, title string) error {
	return db.writeSummary(ctx, lease, "audio_summary", id, false, `UPDATE audio_transcriptions SET original_name=$3
        WHERE id=$1 AND original_name=$2 AND NOT title_manually_set`, id, source, title)
}
