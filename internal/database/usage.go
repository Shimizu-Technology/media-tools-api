package database

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
)

var ErrMonthlyUsageCap = errors.New("monthly usage cap reached")

func IsUsageCap(err error) bool {
	var pg *pgconn.PgError
	return errors.Is(err, ErrMonthlyUsageCap) || (errors.As(err, &pg) && pg.Code == "P0402")
}

type Usage struct {
	Month                     time.Time `json:"month" db:"month"`
	TranscriptionSeconds      int64     `json:"transcription_seconds" db:"transcription_seconds"`
	TranscriptionLimitSeconds int64     `json:"transcription_limit_seconds" db:"transcription_limit_seconds"`
	AIRequests                int64     `json:"ai_requests" db:"ai_requests"`
	AIRequestLimit            int64     `json:"ai_request_limit" db:"ai_request_limit"`
	Exempt                    bool      `json:"exempt" db:"exempt"`
}

// Policy defaults are captured on first use, so a future per-account override
// is not overwritten by every request. Exemption is derived from explicit
// owner configuration, never an email, client flag, or first-created account.
// Every $1 is cast to uuid: with prepared statements, a lone $1::text would make
// Postgres infer text for all of them and reject the uuid comparison.
func (db *DB) EnsureUsagePolicy(ctx context.Context, userID string, minutes, ai int, ownerID, ownerKeyID string) error {
	if minutes <= 0 {
		minutes = 300
	}
	if ai <= 0 {
		ai = 1000
	}
	_, err := db.ExecContext(ctx, `INSERT INTO account_usage_policies(user_id,transcription_limit_seconds,ai_request_limit,exempt)
 VALUES($1::uuid,$2,$3, COALESCE($1::uuid::text=NULLIF($4,''),FALSE) OR EXISTS(SELECT 1 FROM api_keys WHERE user_id=$1::uuid AND id::text=NULLIF($5,'')))
 ON CONFLICT(user_id) DO UPDATE SET exempt=EXCLUDED.exempt`, userID, int64(minutes)*60, ai, ownerID, ownerKeyID)
	return err
}
func (db *DB) AccountUsage(ctx context.Context, userID string) (*Usage, error) {
	var usage Usage
	err := db.GetContext(ctx, &usage, `SELECT date_trunc('month',NOW() AT TIME ZONE 'UTC')::date AS month,p.transcription_limit_seconds,p.ai_request_limit,p.exempt,COALESCE(u.transcription_seconds,0) AS transcription_seconds,COALESCE(u.ai_requests,0) AS ai_requests FROM account_usage_policies p LEFT JOIN account_monthly_usage u ON u.user_id=p.user_id AND u.month=date_trunc('month',NOW() AT TIME ZONE 'UTC')::date WHERE p.user_id=$1`, userID)
	return &usage, err
}
func (db *DB) ReserveAIRequest(ctx context.Context, userID string) (time.Time, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()
	month, err := reserveAIRequestTx(ctx, tx, userID)
	if err != nil {
		return time.Time{}, err
	}
	if !month.IsZero() {
		modelpolicy.OnRefusal(ctx, func(cleanup context.Context) error { return db.RefundAIRequest(cleanup, userID, month) })
	}
	return month, commitUsage(ctx, tx)
}

// Check once the billing writes hold their locks. The caller defers rollback.
func commitUsage(ctx context.Context, tx *sqlx.Tx) error {
	// Waiting on account or monthly quota locks may outlast the claim.
	if err := lockUsageClaim(ctx, tx); err != nil {
		return err
	}
	if err := modelpolicy.CheckDispatch(ctx); err != nil {
		return err
	}
	return tx.Commit()
}

func reserveAIRequestTx(ctx context.Context, tx *sqlx.Tx, userID string) (time.Time, error) {
	var err error
	var exempt bool
	var limit int64
	if err = tx.QueryRowContext(ctx, `SELECT exempt,ai_request_limit FROM account_usage_policies WHERE user_id=$1 FOR UPDATE`, userID).Scan(&exempt, &limit); err != nil {
		return time.Time{}, err
	}
	if exempt {
		return time.Time{}, nil
	}
	var month time.Time
	err = tx.QueryRowContext(ctx, `INSERT INTO account_monthly_usage(user_id,month,ai_requests) VALUES($1,date_trunc('month',NOW() AT TIME ZONE 'UTC')::date,1) ON CONFLICT(user_id,month) DO UPDATE SET ai_requests=account_monthly_usage.ai_requests+1 WHERE account_monthly_usage.ai_requests<$2 RETURNING month`, userID, limit).Scan(&month)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrMonthlyUsageCap
	}
	if err != nil {
		return time.Time{}, err
	}
	return month, nil
}
func (db *DB) RefundAIRequest(ctx context.Context, userID string, month time.Time) error {
	_, err := db.ExecContext(ctx, `UPDATE account_monthly_usage SET ai_requests=GREATEST(ai_requests-1,0) WHERE user_id=$1 AND month=$2`, userID, month)
	return err
}

// CheckTranscriptionDuration uses the exact cap and retry arithmetic in the
// database, then rolls back. Downloading a video can take minutes, so only a
// later dispatch may commit the duration.
func (db *DB) CheckTranscriptionDuration(ctx context.Context, userID, apiKeyID *string, resourceID string, seconds float64, defaults UsageDefaults) error {
	return db.applyDuration(ctx, userID, apiKeyID, resourceID, seconds, true, defaults)
}

// ReserveTranscriptionDuration must precede paid transcription. Unknown or
// invalid duration fails closed for capped accounts; owner/legacy work keeps
// its existing recovery path. Each logical operation stays in the UTC month
// of its first durable usage reservation.
func (db *DB) ReserveTranscriptionDuration(ctx context.Context, userID *string, apiKeyID *string, resourceID string, seconds float64, defaults ...UsageDefaults) error {
	return db.applyDuration(ctx, userID, apiKeyID, resourceID, seconds, false, defaults...)
}

func (db *DB) applyDuration(ctx context.Context, userID, apiKeyID *string, resourceID string, seconds float64, preview bool, defaults ...UsageDefaults) error {
	var account string
	if userID != nil {
		account = *userID
	} else if apiKeyID != nil {
		if err := db.GetContext(ctx, &account, `SELECT COALESCE(user_id::text,'') FROM api_keys WHERE id=$1`, *apiKeyID); err != nil {
			return err
		}
	}
	if account == "" {
		return nil
	}
	if len(defaults) > 0 && defaults[0] != (UsageDefaults{}) {
		policy := defaults[0]
		if err := db.EnsureUsagePolicy(ctx, account, policy.MonthlyMinutes, policy.MonthlyAIRequests, policy.OwnerUserID, policy.OwnerKeyID); err != nil {
			return err
		}
	} else {
		if _, err := db.ExecContext(ctx, `INSERT INTO account_usage_policies(user_id,transcription_limit_seconds,ai_request_limit) VALUES($1,18000,1000) ON CONFLICT DO NOTHING`, account); err != nil {
			return err
		}
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockUsageClaim(ctx, tx); err != nil {
		return err
	}
	var exempt bool
	var limit int64
	if err := tx.QueryRowContext(ctx, `SELECT exempt, transcription_limit_seconds FROM account_usage_policies WHERE user_id=$1 FOR UPDATE`, account).Scan(&exempt, &limit); err != nil {
		return err
	}
	if exempt {
		return nil
	}
	if seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return ErrMonthlyUsageCap
	}
	// Anchor this resource to the UTC month of its first durable usage
	// reservation (paid row first, otherwise an unreleased provisional row).
	// Released provisional rows (seconds=0) leave no active reservation, so a
	// fresh retry after failure starts in the current UTC month without editing
	// historical totals.
	var month time.Time
	var previous int64
	var paid bool
	err = tx.QueryRowContext(ctx, `
		SELECT month, seconds, NOT provisional
		FROM account_transcription_usage
		WHERE user_id=$1 AND resource_id=$2
		  AND (NOT provisional OR seconds>0)
		ORDER BY provisional ASC, month ASC
		LIMIT 1`, account, resourceID).Scan(&month, &previous, &paid)
	if errors.Is(err, sql.ErrNoRows) {
		if err := tx.GetContext(ctx, &month, `SELECT date_trunc('month', NOW() AT TIME ZONE 'UTC')::date`); err != nil {
			return err
		}
		previous = 0
		paid = false
	} else if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO account_monthly_usage(user_id,month) VALUES($1,$2) ON CONFLICT DO NOTHING`, account, month); err != nil {
		return err
	}
	var used int64
	if err := tx.GetContext(ctx, &used, `SELECT transcription_seconds FROM account_monthly_usage WHERE user_id=$1 AND month=$2 FOR UPDATE`, account, month); err != nil {
		return err
	}
	amount := int64(math.Ceil(seconds))
	if used-previous+amount > limit {
		return ErrMonthlyUsageCap
	}
	if preview {
		return tx.Rollback()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE account_monthly_usage SET transcription_seconds=$3 WHERE user_id=$1 AND month=$2`, account, month, used-previous+amount); err != nil {
		return err
	}
	// A new or provisional-upgraded charge has one reference. Reusing a paid
	// charge for another attempt must protect it from a late refusal by the
	// original worker.
	if paid {
		if _, err := tx.ExecContext(ctx, `UPDATE account_transcription_usage
			SET seconds=$4, provisional=FALSE, unrefused_attempts=unrefused_attempts+1
			WHERE user_id=$1 AND resource_id=$2 AND month=$3`, account, resourceID, month, amount); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `INSERT INTO account_transcription_usage(user_id,resource_id,month,seconds,provisional,unrefused_attempts)
			VALUES($1,$2,$3,$4,FALSE,1)
			ON CONFLICT(user_id,resource_id,month) DO UPDATE
			SET seconds=EXCLUDED.seconds, provisional=FALSE, unrefused_attempts=1`, account, resourceID, month, amount); err != nil {
			return err
		}
	}
	modelpolicy.OnRefusal(ctx, func(cleanup context.Context) error {
		return db.withAccountUsageTx(cleanup, account, func(tx *sqlx.Tx) error {
			// Both mutations use the same snapshot and disjoint predicates.
			_, err := tx.ExecContext(cleanup, `WITH kept AS (
				UPDATE account_transcription_usage SET unrefused_attempts=unrefused_attempts-1
				WHERE user_id=$1 AND resource_id=$2 AND month=$3 AND NOT provisional AND unrefused_attempts>1
			), released AS (
				DELETE FROM account_transcription_usage
				WHERE user_id=$1 AND resource_id=$2 AND month=$3 AND NOT provisional AND unrefused_attempts=1
				RETURNING user_id,month,seconds
			)
			UPDATE account_monthly_usage m SET transcription_seconds=m.transcription_seconds-r.seconds
			FROM released r WHERE m.user_id=r.user_id AND m.month=r.month`, account, resourceID, month)
			return err
		})
	})
	return commitUsage(ctx, tx)
}

// CreateBatchWithTranscripts makes the whole admission atomic. A quota failure
// on the last URL rolls back every earlier resource and its trigger-created
// outbox job instead of leaving invisible work after a rejected request.
func (db *DB) CreateBatchWithTranscripts(ctx context.Context, b *models.Batch, transcripts []models.Transcript) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = tx.QueryRowContext(ctx, `INSERT INTO batches(status,total_count,completed_count,failed_count,user_id,api_key_id) VALUES($1,$2,$3,$4,$5,$6) RETURNING id,created_at,updated_at`, b.Status, b.TotalCount, b.CompletedCount, b.FailedCount, b.UserID, b.APIKeyID).Scan(&b.ID, &b.CreatedAt, &b.UpdatedAt); err != nil {
		return err
	}
	for i := range transcripts {
		t := &transcripts[i]
		t.BatchID = &b.ID
		if err = tx.QueryRowContext(ctx, `INSERT INTO transcripts(youtube_url,youtube_id,title,channel_name,duration,language,transcript_text,word_count,status,error_message,batch_id,user_id,api_key_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) RETURNING id,created_at,updated_at`, t.YouTubeURL, t.YouTubeID, t.Title, t.ChannelName, t.Duration, t.Language, t.TranscriptText, t.WordCount, t.Status, t.ErrorMessage, t.BatchID, t.UserID, t.APIKeyID).Scan(&t.ID, &t.CreatedAt, &t.UpdatedAt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ReserveAutomaticAIRequest is the non-HTTP counterpart of ReserveAIRequest.
// The ledger insert and quota increment share one transaction, so a restarted
// worker can safely repeat a logical operation without spending a second unit.
type UsageDefaults struct {
	MonthlyMinutes    int
	MonthlyAIRequests int
	OwnerUserID       string
	OwnerKeyID        string
}

func (db *DB) ReserveAutomaticAIRequest(ctx context.Context, userID, apiKeyID *string, key string, defaults ...UsageDefaults) error {
	account := ""
	if userID != nil {
		account = *userID
	} else if apiKeyID != nil {
		if err := db.GetContext(ctx, &account, `SELECT COALESCE(user_id::text,'') FROM api_keys WHERE id=$1`, *apiKeyID); err != nil {
			return err
		}
	}
	if account == "" {
		return nil
	}
	if len(defaults) > 0 && defaults[0] != (UsageDefaults{}) {
		policy := defaults[0]
		if err := db.EnsureUsagePolicy(ctx, account, policy.MonthlyMinutes, policy.MonthlyAIRequests, policy.OwnerUserID, policy.OwnerKeyID); err != nil {
			return err
		}
	} else {
		// Jobs admitted before the quota rollout still need a policy. Preserve
		// existing overrides/exemptions for callers without server configuration.
		if _, err := db.ExecContext(ctx, `INSERT INTO account_usage_policies(user_id,transcription_limit_seconds,ai_request_limit) VALUES($1,18000,1000) ON CONFLICT DO NOTHING`, account); err != nil {
			return err
		}
	}

	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockUsageClaim(ctx, tx); err != nil {
		return err
	}
	var exempt bool
	var limit int64
	err = tx.QueryRowContext(ctx, `SELECT exempt,ai_request_limit FROM account_usage_policies WHERE user_id=$1 FOR UPDATE`, account).Scan(&exempt, &limit)
	if err != nil {
		return err
	}
	if exempt {
		return nil
	}
	// Keep one durable reservation per logical operation across UTC month-end.
	// Serialized by the account_usage_policies row lock above.
	var month time.Time
	var attempts int64
	err = tx.QueryRowContext(ctx, `
		SELECT month FROM account_ai_request_reservations
		WHERE user_id=$1 AND reservation_key=$2
		ORDER BY month ASC
		LIMIT 1`, account, key).Scan(&month)
	if err == nil {
		err = tx.QueryRowContext(ctx, `
			UPDATE account_ai_request_reservations
			SET unrefused_attempts=unrefused_attempts+1
			WHERE user_id=$1 AND reservation_key=$2 AND month=$3
			RETURNING month, unrefused_attempts`, account, key, month).Scan(&month, &attempts)
		if err != nil {
			return err
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, `
			INSERT INTO account_ai_request_reservations(user_id,reservation_key,month,unrefused_attempts)
			VALUES($1,$2,date_trunc('month',NOW() AT TIME ZONE 'UTC')::date,1)
			RETURNING month, unrefused_attempts`, account, key).Scan(&month, &attempts)
		if err != nil {
			return err
		}
		var count int64
		err = tx.QueryRowContext(ctx, `INSERT INTO account_monthly_usage(user_id,month,ai_requests)
			VALUES($1,$2,1) ON CONFLICT(user_id,month) DO UPDATE
			SET ai_requests=account_monthly_usage.ai_requests+1
			WHERE account_monthly_usage.ai_requests<$3 RETURNING ai_requests`, account, month, limit).Scan(&count)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrMonthlyUsageCap
		}
		if err != nil {
			return err
		}
	} else {
		return err
	}
	modelpolicy.OnRefusal(ctx, func(cleanup context.Context) error {
		return db.withAccountUsageTx(cleanup, account, func(tx *sqlx.Tx) error {
			_, err := tx.ExecContext(cleanup, `WITH kept AS (
				UPDATE account_ai_request_reservations SET unrefused_attempts=unrefused_attempts-1
				WHERE user_id=$1 AND reservation_key=$2 AND month=$3 AND unrefused_attempts>1
			), released AS (
				DELETE FROM account_ai_request_reservations
				WHERE user_id=$1 AND reservation_key=$2 AND month=$3 AND unrefused_attempts=1
				RETURNING user_id,month
			)
			UPDATE account_monthly_usage m SET ai_requests=m.ai_requests-1
			FROM released r WHERE m.user_id=r.user_id AND m.month=r.month`, account, key, month)
			return err
		})
	})
	return commitUsage(ctx, tx)
}
