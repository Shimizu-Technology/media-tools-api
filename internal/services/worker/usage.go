package worker

import (
	"context"
	"fmt"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
)

func (j Job) usageContext(ctx context.Context) context.Context {
	return database.WithUsageClaim(ctx, j.QueueID, j.leaseOwner)
}

func (p *Pool) withJobUsage(ctx context.Context, job Job, userID, apiKeyID *string, operation string) context.Context {
	key := job.QueueID
	if key == "" {
		key = job.ID
	}
	return modelpolicy.WithReservation(job.usageContext(ctx), func(ctx context.Context) error {
		err := p.db.ReserveAutomaticAIRequest(ctx, userID, apiKeyID, key+":"+operation, p.usageDefaults)
		if database.IsUsageCap(err) {
			return fmt.Errorf("Monthly summary and chat limit reached. Try again next month: %w", database.ErrMonthlyUsageCap)
		}
		return err
	})
}

const aiCapSkipMessage = "Skipped: monthly AI limit reached; try again next month. The original transcript is available."

func (p *Pool) skipCappedFormatting(itemID string, err error) error {
	if !database.IsUsageCap(err) {
		return err
	}
	query := `UPDATE audio_transcriptions SET formatting_status='skipped',formatting_error_message=$2 WHERE id=$1`
	_, saveErr := p.db.ExecContext(p.ctx, query, itemID, aiCapSkipMessage)
	return saveErr
}

// ConfigureUsage must be called before Start, just like other pool configuration.
func (p *Pool) ConfigureUsage(defaults database.UsageDefaults) { p.usageDefaults = defaults }

// Confirm the admission reservation once across parallel evidence batches.
func (p *Pool) withSummarySlot(ctx context.Context, job Job) context.Context {
	return modelpolicy.WithReservation(ctx, func(ctx context.Context) error {
		return p.db.ConsumeSummarySlot(ctx, job.QueueID, job.leaseOwner)
	})
}
