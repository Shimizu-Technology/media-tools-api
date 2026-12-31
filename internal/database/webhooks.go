// webhooks.go handles webhook-related database operations (MTA-18).
package database

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/lib/pq"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

const webhookSelectColumns = `id, user_id, api_key_id, url, events, secret, active, created_at`

type rowScanner interface {
	Scan(dest ...interface{}) error
}

func scanWebhook(row rowScanner, w *models.Webhook) error {
	return row.Scan(&w.ID, &w.UserID, &w.APIKeyID, &w.URL, pq.Array(&w.Events), &w.Secret, &w.Active, &w.CreatedAt)
}

// CreateWebhook inserts a new webhook record.
func (db *DB) CreateWebhook(ctx context.Context, w *models.Webhook) error {
	query := `
		INSERT INTO webhooks (user_id, api_key_id, url, events, secret, active)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING id, created_at`

	return db.QueryRowContext(ctx, query,
		w.UserID, w.APIKeyID, w.URL, pq.Array(w.Events), w.Secret, w.Active,
	).Scan(&w.ID, &w.CreatedAt)
}

// GetWebhook retrieves a single webhook by ID.
func (db *DB) GetWebhook(ctx context.Context, id string) (*models.Webhook, error) {
	var w models.Webhook
	query := `SELECT ` + webhookSelectColumns + ` FROM webhooks WHERE id = $1`
	row := db.QueryRowContext(ctx, query, id)
	err := scanWebhook(row, &w)
	if err != nil {
		return nil, fmt.Errorf("webhook not found: %w", err)
	}
	return &w, nil
}

// ListWebhooksForActor returns webhooks owned by the current auth principal.
func (db *DB) ListWebhooksForActor(ctx context.Context, userID, apiKeyID *string) ([]models.Webhook, error) {
	var query string
	var owner string
	switch {
	case apiKeyID != nil:
		query = `SELECT ` + webhookSelectColumns + ` FROM webhooks WHERE api_key_id = $1 ORDER BY created_at DESC`
		owner = *apiKeyID
	case userID != nil:
		query = `SELECT ` + webhookSelectColumns + ` FROM webhooks WHERE user_id = $1 ORDER BY created_at DESC`
		owner = *userID
	default:
		return []models.Webhook{}, nil
	}
	rows, err := db.QueryContext(ctx, query, owner)
	if err != nil {
		return nil, fmt.Errorf("failed to list webhooks: %w", err)
	}
	defer rows.Close()

	var webhooks []models.Webhook
	for rows.Next() {
		var w models.Webhook
		if err := scanWebhook(rows, &w); err != nil {
			return nil, fmt.Errorf("failed to scan webhook: %w", err)
		}
		webhooks = append(webhooks, w)
	}
	return webhooks, nil
}

// UpdateWebhookActive toggles a webhook's active state.
func (db *DB) UpdateWebhookActive(ctx context.Context, id string, userID, apiKeyID *string, active bool) error {
	var result sql.Result
	var err error
	switch {
	case apiKeyID != nil:
		result, err = db.ExecContext(ctx, `UPDATE webhooks SET active = $3 WHERE id = $1 AND api_key_id = $2`, id, *apiKeyID, active)
	case userID != nil:
		result, err = db.ExecContext(ctx, `UPDATE webhooks SET active = $3 WHERE id = $1 AND user_id = $2`, id, *userID, active)
	default:
		return fmt.Errorf("webhook owner is required")
	}
	if err != nil {
		return fmt.Errorf("failed to update webhook: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("webhook not found")
	}
	return nil
}

// DeleteWebhook removes a webhook by ID.
func (db *DB) DeleteWebhook(ctx context.Context, id string, userID, apiKeyID *string) error {
	var result sql.Result
	var err error
	switch {
	case apiKeyID != nil:
		result, err = db.ExecContext(ctx, `DELETE FROM webhooks WHERE id = $1 AND api_key_id = $2`, id, *apiKeyID)
	case userID != nil:
		result, err = db.ExecContext(ctx, `DELETE FROM webhooks WHERE id = $1 AND user_id = $2`, id, *userID)
	default:
		return fmt.Errorf("webhook owner is required")
	}
	if err != nil {
		return fmt.Errorf("failed to delete webhook: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("webhook not found")
	}
	return nil
}

// GetActiveWebhooksForEvent returns all active webhooks that subscribe to a given event.
func (db *DB) GetActiveWebhooksForEvent(ctx context.Context, event string, userID, apiKeyID *string) ([]models.Webhook, error) {
	if userID == nil && apiKeyID == nil {
		return []models.Webhook{}, nil
	}
	if apiKeyID != nil {
		userID = nil
	}
	query := `SELECT ` + webhookSelectColumns + ` FROM webhooks
		WHERE active = true AND $1 = ANY(events)
		  AND (($2::uuid IS NOT NULL AND user_id = $2) OR ($3::uuid IS NOT NULL AND api_key_id = $3))`
	rows, err := db.QueryContext(ctx, query, event, userID, apiKeyID)
	if err != nil {
		return nil, fmt.Errorf("failed to get webhooks for event: %w", err)
	}
	defer rows.Close()

	var webhooks []models.Webhook
	for rows.Next() {
		var w models.Webhook
		if err := scanWebhook(rows, &w); err != nil {
			return nil, fmt.Errorf("failed to scan webhook: %w", err)
		}
		webhooks = append(webhooks, w)
	}
	return webhooks, nil
}

// Both initial admission and each HTTP attempt use the ID in the same
// committed event. A retry may have changed the live text or error, so
// never reconstruct the payload from the current item. FOR KEY SHARE
// orders admission against DELETE without holding locks across network I/O.
func webhookSourceLock(event string) (string, error) {
	// Only fixed SQL fragments can reach the query. The failed summary
	// payload uses summary_id, whereas a successful one is a Summary.
	switch event {
	case "audio.completed", "audio.failed":
		return `SELECT FROM audio_transcriptions WHERE id=(d.payload #>> '{data,id}')::uuid FOR KEY SHARE`, nil
	case "transcript.completed", "transcript.failed":
		return `SELECT FROM transcripts WHERE id=(d.payload #>> '{data,id}')::uuid FOR KEY SHARE`, nil
	case "summary.completed":
		return `SELECT FROM summaries WHERE id=(d.payload #>> '{data,id}')::uuid FOR KEY SHARE`, nil
	case "summary.failed":
		return `SELECT FROM summaries WHERE id=(d.payload #>> '{data,summary_id}')::uuid FOR KEY SHARE`, nil
	case "batch.completed":
		return `SELECT FROM batches WHERE id=(d.payload #>> '{data,id}')::uuid FOR KEY SHARE`, nil
	case "pdf.completed", "pdf.failed":
		return `SELECT FROM pdf_extractions WHERE id=(d.payload #>> '{data,id}')::uuid FOR KEY SHARE`, nil
	default:
		return "", fmt.Errorf("unknown webhook event %q", event)
	}
}

// CreateWebhookDelivery returns sql.ErrNoRows if deletion won the race.
func (db *DB) CreateWebhookDelivery(ctx context.Context, d *models.WebhookDelivery) error {
	source, err := webhookSourceLock(d.Event)
	if err != nil {
		return err
	}
	// Set the writer version within this statement only. An older extractor
	// could ignore a failed publication and still attempt a delivery.
	query := `
		INSERT INTO webhook_deliveries (webhook_id, event, payload, status, attempts, last_error, response_code)
		SELECT $1, $2, d.payload, $4, $5, $6, $7
		FROM (SELECT $3::jsonb AS payload) d, set_config('app.processing_delivery', '061', true)
		WHERE EXISTS (` + source + `)
		RETURNING id, created_at`

	return db.QueryRowContext(ctx, query,
		d.WebhookID, d.Event, d.Payload, d.Status, d.Attempts, d.LastError, d.ResponseCode,
	).Scan(&d.ID, &d.CreatedAt)
}

// WebhookDeliveryActive rechecks the stored event after queue and retry
// delays. A deleted item or a revoked subscription stops further sends.
func (db *DB) WebhookDeliveryActive(ctx context.Context, d *models.WebhookDelivery) (bool, error) {
	source, err := webhookSourceLock(d.Event)
	if err != nil {
		return false, err
	}
	var active bool
	err = db.GetContext(ctx, &active, `SELECT EXISTS (
		SELECT FROM webhook_deliveries d JOIN webhooks w ON w.id=d.webhook_id
		WHERE d.id=$1 AND w.id=$2 AND d.event=$3 AND d.status='pending'
		  AND w.active AND d.event=ANY(w.events) AND EXISTS (`+source+`)
	)`, d.ID, d.WebhookID, d.Event)
	return active, err
}

// UpdateWebhookDelivery updates a delivery record after an attempt.
func (db *DB) UpdateWebhookDelivery(ctx context.Context, d *models.WebhookDelivery) error {
	query := `
		UPDATE webhook_deliveries
		SET status = $2, attempts = $3, last_error = $4, response_code = $5, delivered_at = $6
		WHERE id = $1`

	_, err := db.ExecContext(ctx, query,
		d.ID, d.Status, d.Attempts, d.LastError, d.ResponseCode, d.DeliveredAt,
	)
	return err
}

// ListWebhookDeliveries returns recent deliveries for a webhook.
func (db *DB) ListWebhookDeliveries(ctx context.Context, webhookID string, limit int) ([]models.WebhookDelivery, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var deliveries []models.WebhookDelivery
	err := db.SelectContext(ctx, &deliveries,
		`SELECT * FROM webhook_deliveries WHERE webhook_id = $1 ORDER BY created_at DESC LIMIT $2`,
		webhookID, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to list webhook deliveries: %w", err)
	}
	return deliveries, nil
}

// ListAllDeliveriesForActor returns recent deliveries for the principal's webhooks.
func (db *DB) ListAllDeliveriesForActor(ctx context.Context, userID, apiKeyID *string, limit int) ([]models.WebhookDelivery, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var query string
	var owner string
	switch {
	case apiKeyID != nil:
		query = `SELECT wd.* FROM webhook_deliveries wd JOIN webhooks w ON w.id = wd.webhook_id WHERE w.api_key_id = $1 ORDER BY wd.created_at DESC LIMIT $2`
		owner = *apiKeyID
	case userID != nil:
		query = `SELECT wd.* FROM webhook_deliveries wd JOIN webhooks w ON w.id = wd.webhook_id WHERE w.user_id = $1 ORDER BY wd.created_at DESC LIMIT $2`
		owner = *userID
	default:
		return []models.WebhookDelivery{}, nil
	}
	var deliveries []models.WebhookDelivery
	err := db.SelectContext(ctx, &deliveries, query, owner, limit)
	if err != nil {
		return nil, fmt.Errorf("failed to list deliveries: %w", err)
	}
	return deliveries, nil
}
