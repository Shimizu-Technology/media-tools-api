package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
)

var ErrTitleChanged = errors.New("automatic title no longer needed")

type titleGuardKey struct{}

type titleGuard struct {
	id, source       string
	userID, apiKeyID *string
}

// WithAutomaticTitleGuard checks before each provider call and also inside
// the quota transaction. A rename during a quota wait must roll back the
// reservation, even if a later refund could not reach the database.
func (db *DB) WithAutomaticTitleGuard(ctx context.Context, id, source string, userID, apiKeyID *string) context.Context {
	guard := titleGuard{id, source, userID, apiKeyID}
	ctx = context.WithValue(ctx, titleGuardKey{}, guard)
	return modelpolicy.WithDispatchGuard(ctx, func(c context.Context) error {
		return guard.check(c, db, false)
	})
}

func (g titleGuard) check(ctx context.Context, q sqlx.QueryerContext, lock bool) error {
	query := `SELECT true FROM audio_transcriptions
		WHERE id=$1 AND original_name=$2 AND NOT title_manually_set
		  AND status='completed' AND user_id IS NOT DISTINCT FROM $3::uuid
		  AND api_key_id IS NOT DISTINCT FROM $4::uuid`
	if lock {
		// Hold only through commit. A concurrent editor may already own
		// the audio row and be waiting for a job or quota lock.
		query += " FOR SHARE NOWAIT"
	}
	var eligible bool
	err := sqlx.GetContext(ctx, q, &eligible, query, g.id, g.source, g.userID, g.apiKeyID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrTitleChanged
	}
	if err != nil {
		return fmt.Errorf("check automatic title eligibility: %w", err)
	}
	return nil
}
