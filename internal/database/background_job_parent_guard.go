package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"
)

func isAutomaticOrTitleOnlyAudioSummaryPayload(payload []byte) bool {
	if len(payload) == 0 {
		return false
	}
	var opts struct {
		Automatic bool `json:"automatic"`
		TitleOnly bool `json:"title_only"`
	}
	if err := json.Unmarshal(payload, &opts); err != nil {
		return false
	}
	return opts.Automatic || opts.TitleOnly
}

// lockActiveJobParent locks the owning parent row in share mode inside the job
// insertion transaction and verifies the parent still exists in an active state
// for jobType. Locking the parent before touching background_jobs matches the
// parent-first lock order used by Delete and Cancel, serializing insertion
// against concurrent Stop/Delete without deadlocking.
func lockActiveJobParent(
	ctx context.Context,
	tx *sqlx.Tx,
	jobType, resourceID string,
	payload []byte,
	isRecovery bool,
) (bool, error) {
	var ok int
	var err error
	switch jobType {
	case "transcript_extraction":
		err = tx.GetContext(ctx, &ok, `
			SELECT 1 FROM transcripts
			WHERE id = $1::uuid
			  AND status::text IN ('pending', 'processing')
			FOR SHARE`, resourceID)
	case "summary_generation":
		var transcriptID string
		err = tx.GetContext(ctx, &transcriptID, `
			SELECT transcript_id FROM summaries
			WHERE id = $1::uuid`, resourceID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		// Lock transcripts before summaries to match DeleteTranscript's lock order.
		err = tx.GetContext(ctx, &ok, `
			SELECT 1 FROM transcripts
			WHERE id = $1::uuid
			FOR SHARE`, transcriptID)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		err = tx.GetContext(ctx, &ok, `
			SELECT 1 FROM summaries
			WHERE id = $1::uuid
			  AND transcript_id = $2::uuid
			  AND status IN ('pending', 'processing')
			FOR SHARE`, resourceID, transcriptID)
	case "audio_transcription":
		err = tx.GetContext(ctx, &ok, `
			SELECT 1 FROM audio_transcriptions
			WHERE id = $1::uuid
			  AND status IN ('pending', 'processing')
			FOR SHARE`, resourceID)
	case "audio_summary":
		if !isRecovery && isAutomaticOrTitleOnlyAudioSummaryPayload(payload) {
			err = tx.GetContext(ctx, &ok, `
				SELECT 1 FROM audio_transcriptions
				WHERE id = $1::uuid
				  AND status = 'completed'
				FOR SHARE`, resourceID)
		} else {
			err = tx.GetContext(ctx, &ok, `
				SELECT 1 FROM audio_transcriptions
				WHERE id = $1::uuid
				  AND status = 'completed'
				  AND summary_status IN ('pending', 'processing')
				FOR SHARE`, resourceID)
		}
	case "audio_transcript_formatting":
		err = tx.GetContext(ctx, &ok, `
			SELECT 1 FROM audio_transcriptions
			WHERE id = $1::uuid
			  AND status = 'completed'
			  AND transcript_text <> ''
			  AND formatting_status IN ('pending', 'processing')
			FOR SHARE`, resourceID)
	case "audio_waveform":
		err = tx.GetContext(ctx, &ok, `
			SELECT 1 FROM audio_transcriptions
			WHERE id = $1::uuid
			  AND status = 'completed'
			  AND audio_s3_key <> ''
			  AND waveform_status IN ('pending', 'processing')
			FOR SHARE`, resourceID)
	case "account_deletion":
		err = tx.GetContext(ctx, &ok, `
			SELECT 1 FROM account_deletion_requests
			WHERE id = $1::uuid
			  AND status IN ('pending', 'processing')
			FOR SHARE`, resourceID)
	case "auth_email":
		err = tx.GetContext(ctx, &ok, `
			SELECT 1 FROM auth_email_outbox
			WHERE id = $1::uuid
			  AND sent_at IS NULL
			  AND expires_at > NOW()
			FOR SHARE`, resourceID)
	case "admin_backfill":
		err = tx.GetContext(ctx, &ok, `
			SELECT 1 FROM backfill_runs
			WHERE id = $1::uuid
			  AND dispatch_status IN ('queued', 'running')
			FOR SHARE`, resourceID)
	default:
		return false, fmt.Errorf("unsupported background job type %q", jobType)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
