package database

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/jackc/pgx/v5/pgconn"
)

var ErrAccountDeletionAlreadyRequested = errors.New("account deletion already requested")

const accountDeletionColumns = `
	id, app_user_id, clerk_user_id, COALESCE(clerk_user_hash, '') AS clerk_user_hash, object_keys, status,
	cleanup_after, clerk_deleted_at, completed_at, last_error,
	requested_at, updated_at, COALESCE(deletion_receipt_hash, '') AS deletion_receipt_hash
`

func providerUserHash(retiredProviderID string) string {
	sum := sha256.Sum256([]byte(retiredProviderID))
	return hex.EncodeToString(sum[:])
}

func deletionReceiptHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// HasAccountDeletionTombstone prevents a valid but already-issued retired provider token
// from recreating an application account after deletion was requested.
func (db *DB) HasAccountDeletionTombstone(ctx context.Context, retiredProviderID string) (bool, error) {
	if strings.TrimSpace(retiredProviderID) == "" {
		return false, nil
	}
	var exists bool
	if err := db.GetContext(ctx, &exists, `
		SELECT EXISTS (
			SELECT 1 FROM account_deletion_requests
			WHERE clerk_user_hash = $1
		)`, providerUserHash(retiredProviderID)); err != nil {
		return false, fmt.Errorf("check account deletion tombstone: %w", err)
	}
	return exists, nil
}

// RequestAccountDeletion atomically records the durable deletion request and
// removes every account-owned database row. Object storage cleanup finishes
// asynchronously; retained provider metadata needs no remote call.
func (db *DB) RequestAccountDeletion(
	ctx context.Context,
	userID string,
	retiredProviderID *string,
	cleanupAfter time.Time,
) (*models.AccountDeletionRequest, error) {
	return db.RequestAccountDeletionWithReceipt(ctx, userID, retiredProviderID, cleanupAfter, "")
}

func (db *DB) RequestAccountDeletionWithReceipt(
	ctx context.Context,
	userID string,
	retiredProviderID *string,
	cleanupAfter time.Time,
	receiptToken string,
	verifiedPassword ...string,
) (*models.AccountDeletionRequest, error) {
	// A late derivative can hold its job lock and be waiting for a parent
	// in the purge. Release all locks and take a fresh account snapshot
	// rather than waiting for that job while holding the parent.
	for attempt := 0; ; attempt++ {
		request, err := db.deleteAccountAttempt(ctx, userID, retiredProviderID, cleanupAfter, receiptToken, verifiedPassword...)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" || attempt >= 3 {
			return request, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After((5 * time.Millisecond) << attempt):
		}
	}
}

func (db *DB) deleteAccountAttempt(
	ctx context.Context,
	userID string,
	retiredProviderID *string,
	cleanupAfter time.Time,
	receiptToken string,
	verifiedPassword ...string,
) (*models.AccountDeletionRequest, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin account deletion: %w", err)
	}
	defer tx.Rollback()

	var storedProviderID sql.NullString
	if err := tx.GetContext(ctx, &storedProviderID, `
		SELECT clerk_id FROM users WHERE id = $1 FOR UPDATE`, userID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			var existing string
			if lookupErr := tx.GetContext(ctx, &existing, `
				SELECT id FROM account_deletion_requests WHERE app_user_id = $1`, userID); lookupErr == nil {
				return nil, ErrAccountDeletionAlreadyRequested
			}
		}
		return nil, fmt.Errorf("lock account for deletion: %w", err)
	}
	if len(verifiedPassword) > 0 {
		var current string
		err := tx.GetContext(ctx, &current, `SELECT password_hash FROM auth_password_credentials WHERE user_id=$1`, userID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if current != verifiedPassword[0] {
			return nil, ErrPasswordCredentialChanged
		}
	}
	var providerID any
	var providerHash any
	var identityDeletedAt any
	var receiptHash any
	if strings.TrimSpace(receiptToken) != "" {
		receiptHash = deletionReceiptHash(receiptToken)
	}
	// Preserve rollout metadata while treating the retired provider as complete.
	if storedProviderID.Valid && storedProviderID.String != "" {
		providerID = storedProviderID.String
		providerHash = providerUserHash(storedProviderID.String)
	}
	identityDeletedAt = time.Now().UTC()

	if cleanupAfter.Before(time.Now().UTC()) {
		cleanupAfter = time.Now().UTC()
	}

	var objectKeys []string
	if err := tx.SelectContext(ctx, &objectKeys, `
		SELECT DISTINCT object_key
		FROM (
			SELECT audio_s3_key AS object_key
			FROM audio_transcriptions
			WHERE audio_s3_key <> ''
			  AND (user_id = $1 OR api_key_id IN (SELECT id FROM api_keys WHERE user_id = $1))
			UNION
			SELECT object_key
			FROM audio_upload_sessions
			WHERE user_id = $1 OR api_key_id IN (SELECT id FROM api_keys WHERE user_id = $1)
		) owned_objects
		WHERE object_key <> ''
		ORDER BY object_key`, userID); err != nil {
		return nil, fmt.Errorf("collect account storage objects: %w", err)
	}
	if objectKeys == nil {
		objectKeys = []string{}
	}
	encodedKeys, err := json.Marshal(objectKeys)
	if err != nil {
		return nil, fmt.Errorf("encode account storage objects: %w", err)
	}

	request := &models.AccountDeletionRequest{}
	err = tx.GetContext(ctx, request, `
		INSERT INTO account_deletion_requests (
			app_user_id, clerk_user_id, clerk_user_hash, object_keys, cleanup_after, clerk_deleted_at,
			deletion_receipt_hash
		)
		VALUES ($1, $2, $3, $4::jsonb, $5, $6, $7)
		RETURNING `+accountDeletionColumns,
		userID, providerID, providerHash, string(encodedKeys), cleanupAfter, identityDeletedAt, receiptHash,
	)
	if err != nil {
		var existing string
		lookup := `SELECT id FROM account_deletion_requests WHERE app_user_id = $1`
		args := []any{userID}
		if providerHash != nil {
			lookup += ` OR clerk_user_hash = $2`
			args = append(args, providerHash)
		}
		if lookupErr := tx.GetContext(ctx, &existing, lookup, args...); lookupErr == nil {
			return nil, ErrAccountDeletionAlreadyRequested
		}
		return nil, fmt.Errorf("create account deletion request: %w", err)
	}

	// Snapshot every owned identifier before deleting anything. Temporary tables
	// keep the purge readable and ensure polymorphic rows cannot be orphaned.
	statements := []string{
		`CREATE TEMP TABLE delete_api_keys ON COMMIT DROP AS
			SELECT id FROM api_keys WHERE user_id = $1`,
		`CREATE TEMP TABLE delete_transcripts ON COMMIT DROP AS
			SELECT id, batch_id FROM transcripts
			WHERE user_id = $1 OR api_key_id IN (SELECT id FROM delete_api_keys)`,
		`CREATE TEMP TABLE delete_audio ON COMMIT DROP AS
			SELECT id FROM audio_transcriptions
			WHERE user_id = $1 OR api_key_id IN (SELECT id FROM delete_api_keys)`,
		`CREATE TEMP TABLE delete_pdfs ON COMMIT DROP AS
			SELECT id FROM pdf_extractions
			WHERE user_id = $1 OR api_key_id IN (SELECT id FROM delete_api_keys)`,
		`CREATE TEMP TABLE delete_summaries ON COMMIT DROP AS
			SELECT id FROM summaries WHERE transcript_id IN (SELECT id FROM delete_transcripts)`,
		`CREATE TEMP TABLE delete_batches ON COMMIT DROP AS
			SELECT id FROM batches
			WHERE user_id = $1
			   OR api_key_id IN (SELECT id FROM delete_api_keys)
			   OR id IN (SELECT batch_id FROM delete_transcripts WHERE batch_id IS NOT NULL)`,
	}
	for _, statement := range statements {
		var execErr error
		if strings.Contains(statement, "$1") {
			_, execErr = tx.ExecContext(ctx, statement, userID)
		} else {
			_, execErr = tx.ExecContext(ctx, statement)
		}
		if execErr != nil {
			return nil, fmt.Errorf("snapshot account data for deletion: %w", execErr)
		}
	}

	// The bulk purge removes the durable job payloads too. Snapshot just
	// the local uploads owned by this account before dropping those rows.
	var uploads []localAudioSource
	if err := tx.SelectContext(ctx, &uploads, `
		SELECT DISTINCT a.filename, j.payload->>'temp_file_path' AS path
		FROM delete_audio d
		JOIN audio_transcriptions a ON a.id = d.id
		JOIN background_jobs j ON j.resource_id = a.id
		WHERE j.job_type = 'audio_transcription'
		  AND COALESCE(a.audio_s3_key, '') = ''
		  AND COALESCE(j.payload->>'audio_s3_key', '') = ''
		  AND COALESCE(j.payload->>'temp_file_path', '') <> ''`); err != nil {
		return nil, fmt.Errorf("collect account local uploads: %w", err)
	}

	const ownedJobs = `
			(job_type = 'transcript_extraction' AND resource_id IN (SELECT id FROM delete_transcripts))
			OR (job_type = 'summary_generation' AND resource_id IN (SELECT id FROM delete_summaries))
			OR (job_type IN ('audio_transcription', 'audio_summary', 'audio_transcript_formatting', 'audio_waveform')
				AND resource_id IN (SELECT id FROM delete_audio))`
	purgeStatements := []string{
		`DELETE FROM background_jobs WHERE ` + ownedJobs,
		`DELETE FROM collection_items WHERE
			(item_type = 'transcript' AND item_id IN (SELECT id FROM delete_transcripts))
			OR (item_type = 'audio' AND item_id IN (SELECT id FROM delete_audio))
			OR (item_type = 'pdf' AND item_id IN (SELECT id FROM delete_pdfs))`,
		`DELETE FROM transcript_chat_sessions WHERE
			user_id = $1 OR api_key_id IN (SELECT id FROM delete_api_keys)
			OR (item_type = 'transcript' AND item_id IN (SELECT id FROM delete_transcripts))
			OR (item_type = 'audio' AND item_id IN (SELECT id FROM delete_audio))
			OR (item_type = 'pdf' AND item_id IN (SELECT id FROM delete_pdfs))`,
		`DELETE FROM media_item_preferences WHERE
			user_id = $1 OR api_key_id IN (SELECT id FROM delete_api_keys)
			OR (item_type = 'youtube' AND item_id IN (SELECT id FROM delete_transcripts))
			OR (item_type = 'audio' AND item_id IN (SELECT id FROM delete_audio))
			OR (item_type = 'pdf' AND item_id IN (SELECT id FROM delete_pdfs))`,
		`DELETE FROM workspace_items WHERE user_id = $1
			OR (item_type = 'transcript' AND item_id IN (SELECT id FROM delete_transcripts))
			OR (item_type = 'audio' AND item_id IN (SELECT id FROM delete_audio))
			OR (item_type = 'pdf' AND item_id IN (SELECT id FROM delete_pdfs))`,
		`DELETE FROM collections WHERE user_id = $1 OR api_key_id IN (SELECT id FROM delete_api_keys)`,
		`DELETE FROM webhooks WHERE user_id = $1 OR api_key_id IN (SELECT id FROM delete_api_keys)`,
		`DELETE FROM audio_upload_sessions WHERE user_id = $1 OR api_key_id IN (SELECT id FROM delete_api_keys)`,
		`DELETE FROM transcripts WHERE id IN (SELECT id FROM delete_transcripts)`,
		`DELETE FROM audio_transcriptions WHERE id IN (SELECT id FROM delete_audio)`,
		// The first pass can wait for a publisher that commits new jobs
		// outside its snapshot. With the parents gone, a fresh statement
		// sees those jobs and no recovery transaction can add more.
		// A newly claimed derivative locks its job before its parent.
		// NOWAIT forces a fresh transaction if the claim is still busy.
		`WITH late AS MATERIALIZED (
			SELECT id FROM background_jobs WHERE ` + ownedJobs + `
			ORDER BY id FOR UPDATE NOWAIT
		)
		DELETE FROM background_jobs WHERE id IN (SELECT id FROM late)`,
		`DELETE FROM pdf_extractions WHERE id IN (SELECT id FROM delete_pdfs)`,
		`DELETE FROM batches WHERE id IN (SELECT id FROM delete_batches)`,
		`DELETE FROM api_keys WHERE id IN (SELECT id FROM delete_api_keys)`,
		`DELETE FROM users WHERE id = $1`,
	}
	for _, statement := range purgeStatements {
		var execErr error
		if strings.Contains(statement, "$1") {
			_, execErr = tx.ExecContext(ctx, statement, userID)
		} else {
			_, execErr = tx.ExecContext(ctx, statement)
		}
		if execErr != nil {
			return nil, fmt.Errorf("purge account data: %w", execErr)
		}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO background_jobs (
			job_type, resource_id, payload, max_attempts, run_at
		)
		VALUES ('account_deletion', $1, '{}'::jsonb, 12, NOW())`, request.ID); err != nil {
		return nil, fmt.Errorf("queue account deletion: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit account deletion: %w", err)
	}
	cleanupTrustedLocalAudioSources(uploads)
	return request, nil
}

func (db *DB) HasAccountDeletionReceipt(ctx context.Context, token string) (bool, error) {
	if strings.TrimSpace(token) == "" {
		return false, nil
	}
	var exists bool
	if err := db.GetContext(ctx, &exists, `
		SELECT EXISTS (
			SELECT 1 FROM account_deletion_requests
			WHERE deletion_receipt_hash = $1
		)`, deletionReceiptHash(token)); err != nil {
		return false, fmt.Errorf("check account deletion receipt: %w", err)
	}
	return exists, nil
}

func (db *DB) GetAccountDeletionRequest(ctx context.Context, id string) (*models.AccountDeletionRequest, error) {
	var request models.AccountDeletionRequest
	if err := db.GetContext(ctx, &request, `
		SELECT `+accountDeletionColumns+`
		FROM account_deletion_requests WHERE id = $1`, id); err != nil {
		return nil, fmt.Errorf("get account deletion request: %w", err)
	}
	return &request, nil
}

func (db *DB) StartAccountDeletion(ctx context.Context, id string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE account_deletion_requests
		SET status = 'processing', last_error = ''
		WHERE id = $1 AND status IN ('pending', 'processing', 'failed')`, id)
	return err
}

func (db *DB) MarkAccountIdentityDeleted(ctx context.Context, id string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE account_deletion_requests
		SET clerk_deleted_at = COALESCE(clerk_deleted_at, NOW()), status = 'processing'
		WHERE id = $1`, id)
	return err
}

func (db *DB) RecordAccountDeletionError(ctx context.Context, id, message string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE account_deletion_requests
		SET status = 'pending', last_error = $2
		WHERE id = $1 AND status <> 'completed'`, id, message)
	return err
}

func (db *DB) FailAccountDeletion(ctx context.Context, id, message string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE account_deletion_requests
		SET status = 'failed', last_error = $2
		WHERE id = $1 AND status <> 'completed'`, id, message)
	return err
}

func (db *DB) CompleteAccountDeletion(ctx context.Context, id string) error {
	_, err := db.ExecContext(ctx, `
		UPDATE account_deletion_requests
		SET status = 'completed', completed_at = NOW(), clerk_user_id = NULL,
			object_keys = '[]'::jsonb, last_error = ''
		WHERE id = $1`, id)
	return err
}
