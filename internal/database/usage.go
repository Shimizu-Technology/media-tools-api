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

// Resolve new usage in a statement AFTER locking the account policy.
// NOW() would retain the transaction's pre-lock month across midnight.
// statement_timestamp() also keeps every branch of one lookup consistent.
const usageClockSQL = `statement_timestamp()`
const usageMonthSQL = `date_trunc('month',` + usageClockSQL + ` AT TIME ZONE 'UTC')::date`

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
	err := db.GetContext(ctx, &usage, `SELECT `+usageMonthSQL+` AS month,p.transcription_limit_seconds,p.ai_request_limit,p.exempt,COALESCE(u.transcription_seconds,0) AS transcription_seconds,COALESCE(u.ai_requests,0) AS ai_requests FROM account_usage_policies p LEFT JOIN account_monthly_usage u ON u.user_id=p.user_id AND u.month=`+usageMonthSQL+` WHERE p.user_id=$1`, userID)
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
	err = tx.QueryRowContext(ctx, `INSERT INTO account_monthly_usage(user_id,month,ai_requests) VALUES($1,`+usageMonthSQL+`,1) ON CONFLICT(user_id,month) DO UPDATE SET ai_requests=account_monthly_usage.ai_requests+1 WHERE account_monthly_usage.ai_requests<$2 RETURNING month`, userID, limit).Scan(&month)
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
	period, err := lockUsagePeriod(ctx, tx, "speech")
	if err != nil {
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
	if seconds <= 0 || math.IsNaN(seconds) || seconds >= float64(math.MaxInt64) {
		return ErrMonthlyUsageCap
	}
	// The policy lock serializes admissions, reclaims and refunds. Read the
	// anchor after obtaining it so we see any reservation the last holder made.
	// Admission never creates a provisional hold after a paid row. An old
	// hold next to a paid row is legacy history, not a new job's reservation.
	// A zeroed provisional row was released and cannot anchor a fresh retry.
	var month time.Time
	var previous, used int64
	var paid bool
	err = tx.QueryRowContext(ctx, `
		WITH ledger AS (
			SELECT month, seconds, NOT provisional AS paid
			FROM account_transcription_usage
			WHERE user_id=$1 AND resource_id=$2 AND (NOT provisional OR seconds>0)
		), anchor AS (
			SELECT * FROM ledger
			WHERE CASE
				-- A saved operation month always wins, including after refund.
				WHEN $3::date IS NOT NULL THEN month=$3::date
				-- Only pre-upgrade recoveries may reuse earlier paid months.
				WHEN paid THEN month>=COALESCE($4::date,`+usageMonthSQL+`)
				-- A provisional hold belongs to the admission transaction.
				ELSE month=COALESCE($5::date,`+usageMonthSQL+`)
					AND NOT EXISTS(SELECT 1 FROM ledger WHERE paid)
			END
			ORDER BY month LIMIT 1
		), period AS (
			SELECT COALESCE($3::date,(SELECT month FROM anchor), `+usageMonthSQL+`) AS month
		)
		SELECT p.month, COALESCE(a.seconds,0), COALESCE(a.paid,FALSE), COALESCE(m.transcription_seconds,0)
		FROM period p LEFT JOIN anchor a USING(month)
		LEFT JOIN account_monthly_usage m ON m.user_id=$1 AND m.month=p.month`,
		account, resourceID, period.month, period.legacyStart, period.admission).Scan(&month, &previous, &paid, &used)
	if err != nil {
		return err
	}
	amount := int64(math.Ceil(seconds))
	// Subtract before adding to keep even a very large probe from wrapping.
	if used < previous || used-previous > limit-amount {
		return ErrMonthlyUsageCap
	}
	if preview {
		return tx.Rollback()
	}
	if paid {
		// A repeat can observe a different duration. Only count its dispatch
		// reference, never reprice an already metered call on a later probe.
		if _, err := tx.ExecContext(ctx, `UPDATE account_transcription_usage
			SET unrefused_attempts=unrefused_attempts+1
			WHERE user_id=$1 AND resource_id=$2 AND month=$3`, account, resourceID, month); err != nil {
			return err
		}
	} else {
		// Replace only the provisional amount. Keep both ledger writes atomic
		// and avoid a separate database round trip for the monthly total.
		if _, err := tx.ExecContext(ctx, `WITH charge AS (
			INSERT INTO account_transcription_usage(user_id,resource_id,month,seconds,provisional,unrefused_attempts)
			VALUES($1,$2,$3,$4,FALSE,1)
			ON CONFLICT(user_id,resource_id,month) DO UPDATE
			SET seconds=EXCLUDED.seconds, provisional=FALSE, unrefused_attempts=1
		)
		INSERT INTO account_monthly_usage(user_id,month,transcription_seconds)
		VALUES($1,$3,$5) ON CONFLICT(user_id,month) DO UPDATE
		SET transcription_seconds=EXCLUDED.transcription_seconds`, account, resourceID, month, amount, used-previous+amount); err != nil {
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
	return period.commit(ctx, tx, month)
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
	period, err := lockUsagePeriod(ctx, tx, "automatic:"+key)
	if err != nil {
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
	// Resolve the original month inside the existing upsert. The policy
	// lock above serializes first use even on opposite sides of midnight.
	var month time.Time
	var attempts int64
	err = tx.QueryRowContext(ctx, `INSERT INTO account_ai_request_reservations(user_id,reservation_key,month)
		VALUES($1,$2,COALESCE($3::date,
			(SELECT min(month) FROM account_ai_request_reservations WHERE user_id=$1 AND reservation_key=$2),
			`+usageMonthSQL+`))
		ON CONFLICT(user_id,reservation_key,month) DO UPDATE
		SET unrefused_attempts=account_ai_request_reservations.unrefused_attempts+1
		RETURNING month,unrefused_attempts`, account, key, period.month).Scan(&month, &attempts)
	if err != nil {
		return err
	}
	if attempts == 1 {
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
	}
	if guard, ok := ctx.Value(titleGuardKey{}).(titleGuard); ok {
		if err := guard.check(ctx, tx, true); err != nil {
			return err
		}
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
	return period.commit(ctx, tx, month)
}
