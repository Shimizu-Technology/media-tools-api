package database

import (
	"context"
	"errors"
	"fmt"
)

// SummaryLease identifies a single claim, including when another goroutine
// from the same pool reclaims a job after its heartbeat stopped.
type SummaryLease struct {
	JobID, Owner, Token string
}

// Lock the queue row before the resource, in the same order as terminal
// failure. A separate ownership read would race a replacement claim.
// Never hold either row while waiting on a provider. A non-nil revision also
// requires the recording to still have the transcript the result came from.
func (db *DB) writeSummary(ctx context.Context, lease SummaryLease, kind, id string, revision *int64, requireChange bool, query string, args ...any) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := lockJobLeaseTx(ctx, tx, JobLease{JobID: lease.JobID, Owner: lease.Owner, Token: lease.Token}, kind, id); err != nil {
		if errors.Is(err, ErrJobLeaseLost) {
			return ErrSummaryLeaseLost
		}
		return err
	}
	if revision != nil {
		if err := requireAudioRevisionTx(ctx, tx, id, *revision); err != nil {
			return err
		}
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
	if err := verifyJobLeaseActiveTx(ctx, tx, JobLease{JobID: lease.JobID, Owner: lease.Owner, Token: lease.Token}); err != nil {
		if errors.Is(err, ErrJobLeaseLost) {
			return ErrSummaryLeaseLost
		}
		return err
	}
	return tx.Commit()
}

func (db *DB) StartSummary(ctx context.Context, lease SummaryLease, id string) error {
	return db.writeSummary(ctx, lease, "summary_generation", id, nil, true, `UPDATE summaries SET status='processing',error_message=''
        WHERE id=$1 AND status IN ('pending','processing')`, id)
}

func (db *DB) StartAudioSummary(ctx context.Context, lease SummaryLease, id string) error {
	return db.writeSummary(ctx, lease, "audio_summary", id, nil, true, `UPDATE audio_transcriptions SET summary_status='processing',summary_error_message=''
        WHERE id=$1 AND status='completed' AND summary_status<>'completed'`, id)
}

func (db *DB) SkipAudioSummary(ctx context.Context, lease SummaryLease, id, reason string) error {
	return db.writeSummary(ctx, lease, "audio_summary", id, nil, false, `UPDATE audio_transcriptions SET summary_status='skipped',summary_error_message=$2
        WHERE id=$1 AND summary_status IN ('pending','processing')`, id, reason)
}

// SaveGeneratedAudioTitle renames a recording from its placeholder source to a
// title generated from transcript revision. A rename by a person always wins.
func (db *DB) SaveGeneratedAudioTitle(ctx context.Context, lease SummaryLease, id string, revision int64, source, title string) error {
	return db.writeSummary(ctx, lease, "audio_summary", id, &revision, false, `UPDATE audio_transcriptions SET original_name=$3
        WHERE id=$1 AND original_name=$2 AND NOT title_manually_set`, id, source, title)
}
