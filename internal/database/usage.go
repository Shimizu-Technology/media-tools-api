package database

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"time"

	"github.com/google/uuid"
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
	if err := lockUsageClaim(ctx, tx, false); err != nil {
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
// its existing recovery path. Each resource is charged once per UTC month.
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
	if err := lockUsageClaim(ctx, tx, false); err != nil {
		return err
	}
	var exempt bool
	if err := tx.GetContext(ctx, &exempt, `SELECT exempt FROM account_usage_policies WHERE user_id=$1 FOR UPDATE`, account); err != nil {
		return err
	}
	if exempt {
		return nil
	}
	if seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return ErrMonthlyUsageCap
	}
	// Save whether this resource was already metered. A refusal on a retry
	// must not refund a previous provider call, even at a month boundary.
	var month time.Time
	var paid bool
	amount := int64(math.Ceil(seconds))
	if err := tx.QueryRowContext(ctx, `WITH prior AS MATERIALIZED (
        SELECT date_trunc('month',NOW() AT TIME ZONE 'UTC')::date AS period,
          EXISTS(SELECT 1 FROM account_transcription_usage WHERE user_id=$1 AND resource_id=$2
            AND month=date_trunc('month',NOW() AT TIME ZONE 'UTC')::date AND NOT provisional) AS paid
        )
        SELECT period, paid, reserve_transcription_usage($1,$2,$3,FALSE) FROM prior`, account, resourceID, amount).Scan(&month, &paid, new(any)); err != nil {
		return err
	}
	if preview {
		return tx.Rollback()
	}
	// Track every overlapping pre-dispatch attempt on this resource+month row.
	// A charge is released only if this row was created by tracked attempts
	// (dispatch_settled=false) and every overlapping attempt reports refusal.
	// Pre-existing/legacy rows default to dispatch_settled=true and are
	// preserved conservatively.
	attemptToken := uuid.NewString()
	if !paid {
		if _, err := tx.ExecContext(ctx, `UPDATE account_transcription_usage
			SET dispatch_settled=FALSE, pending_attempt_tokens=ARRAY[$4::uuid]
			WHERE user_id=$1 AND resource_id=$2 AND month=$3 AND NOT provisional`, account, resourceID, month, attemptToken); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE account_transcription_usage
			SET pending_attempt_tokens=array_append(pending_attempt_tokens, $4::uuid)
			WHERE user_id=$1 AND resource_id=$2 AND month=$3 AND NOT provisional`, account, resourceID, month, attemptToken); err != nil {
			return err
		}
	}
	modelpolicy.OnRefusal(ctx, func(cleanup context.Context) error {
		return db.refuseTranscriptionAttempt(cleanup, account, resourceID, month, attemptToken)
	})
	return commitUsage(ctx, tx)
}

func (db *DB) refuseTranscriptionAttempt(ctx context.Context, account, resourceID string, month time.Time, attemptToken string) error {
	return db.withAccountUsageTx(ctx, account, func(tx *sqlx.Tx) error {
		var settled bool
		var remaining int
		err := tx.QueryRowContext(ctx, `UPDATE account_transcription_usage
			SET pending_attempt_tokens=array_remove(pending_attempt_tokens, $4::uuid)
			WHERE user_id=$1 AND resource_id=$2 AND month=$3 AND NOT provisional
			  AND $4::uuid = ANY(pending_attempt_tokens)
			RETURNING dispatch_settled, cardinality(pending_attempt_tokens)`, account, resourceID, month, attemptToken).Scan(&settled, &remaining)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if settled || remaining > 0 {
			return nil
		}
		_, err = tx.ExecContext(ctx, `WITH released AS (
			DELETE FROM account_transcription_usage
			WHERE user_id=$1 AND resource_id=$2 AND month=$3 AND NOT provisional
			  AND NOT dispatch_settled AND cardinality(pending_attempt_tokens)=0
			RETURNING user_id, month, seconds
		)
		UPDATE account_monthly_usage m
		SET transcription_seconds=GREATEST(m.transcription_seconds-r.seconds, 0)
		FROM released r
		WHERE m.user_id=r.user_id AND m.month=r.month`, account, resourceID, month)
		return err
	})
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
	if err := lockUsageClaim(ctx, tx, false); err != nil {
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
	attemptToken := uuid.NewString()
	var month time.Time
	err = tx.QueryRowContext(ctx, `INSERT INTO account_ai_request_reservations(user_id,reservation_key,month,pending_attempt_tokens,dispatch_settled)
 VALUES($1,$2,date_trunc('month',NOW() AT TIME ZONE 'UTC')::date,ARRAY[$3::uuid],FALSE)
 ON CONFLICT DO NOTHING RETURNING month`, account, key, attemptToken).Scan(&month)
	if errors.Is(err, sql.ErrNoRows) {
		// Another attempt already reserved this key in the current UTC month.
		// Record our attempt token without altering dispatch_settled so a prior
		// or unknown dispatch is preserved, while overlapping refusals release
		// the single charge once every attempt refuses.
		if err := tx.QueryRowContext(ctx, `UPDATE account_ai_request_reservations
			SET pending_attempt_tokens=array_append(pending_attempt_tokens, $3::uuid)
			WHERE user_id=$1 AND reservation_key=$2
			  AND month=date_trunc('month',NOW() AT TIME ZONE 'UTC')::date
			RETURNING month`, account, key, attemptToken).Scan(&month); err != nil {
			return err
		}
		modelpolicy.OnRefusal(ctx, func(cleanup context.Context) error {
			return db.refuseAutomaticAIRequestAttempt(cleanup, account, key, month, attemptToken)
		})
		return commitUsage(ctx, tx)
	}
	if err != nil {
		return err
	}
	var count int64
	err = tx.QueryRowContext(ctx, `INSERT INTO account_monthly_usage(user_id,month,ai_requests) VALUES($1,$2,1) ON CONFLICT(user_id,month) DO UPDATE SET ai_requests=account_monthly_usage.ai_requests+1 WHERE account_monthly_usage.ai_requests<$3 RETURNING ai_requests`, account, month, limit).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrMonthlyUsageCap
	}
	if err != nil {
		return err
	}
	modelpolicy.OnRefusal(ctx, func(cleanup context.Context) error {
		return db.refuseAutomaticAIRequestAttempt(cleanup, account, key, month, attemptToken)
	})
	return commitUsage(ctx, tx)
}

func (db *DB) refuseAutomaticAIRequestAttempt(ctx context.Context, account, key string, month time.Time, attemptToken string) error {
	return db.withAccountUsageTx(ctx, account, func(tx *sqlx.Tx) error {
		var settled bool
		var remaining int
		err := tx.QueryRowContext(ctx, `UPDATE account_ai_request_reservations
			SET pending_attempt_tokens=array_remove(pending_attempt_tokens, $4::uuid)
			WHERE user_id=$1 AND reservation_key=$2 AND month=$3
			  AND $4::uuid = ANY(pending_attempt_tokens)
			RETURNING dispatch_settled, cardinality(pending_attempt_tokens)`, account, key, month, attemptToken).Scan(&settled, &remaining)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if settled || remaining > 0 {
			return nil
		}
		_, err = tx.ExecContext(ctx, `WITH released AS (
			DELETE FROM account_ai_request_reservations
			WHERE user_id=$1 AND reservation_key=$2 AND month=$3
			  AND NOT dispatch_settled AND cardinality(pending_attempt_tokens)=0
			RETURNING user_id, month
		)
		UPDATE account_monthly_usage m
		SET ai_requests=GREATEST(m.ai_requests-1, 0)
		FROM released r
		WHERE m.user_id=r.user_id AND m.month=r.month`, account, key, month)
		return err
	})
}
