package worker

import (
	"context"
	"fmt"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
)

func (j Job) usageContext(ctx context.Context) context.Context {
	return database.WithUsageClaimLease(ctx, j.lease())
}

// dispatchContext binds a job's lease both to its one-time usage claim and to a
// per-dispatch live-lease check so retries, fallbacks, and parallel/later
// chunks cannot make fresh provider calls after Stop, Delete, expiry, or reclaim.
func (p *Pool) dispatchContext(ctx context.Context, job Job) context.Context {
	ctx = job.usageContext(ctx)
	if p.db == nil {
		return ctx
	}
	lease := job.lease()
	return modelpolicy.WithDispatchGuard(ctx, func(ctx context.Context) error {
		return p.db.VerifyJobLeaseActive(ctx, lease)
	})
}

func (p *Pool) withJobUsage(ctx context.Context, job Job, userID, apiKeyID *string, operation string) context.Context {
	key := job.QueueID
	if key == "" {
		key = job.ID
	}
	return modelpolicy.WithReservation(p.dispatchContext(ctx, job), func(ctx context.Context) error {
		err := p.db.ReserveAutomaticAIRequest(ctx, userID, apiKeyID, key+":"+operation, p.usageDefaults)
		if database.IsUsageCap(err) {
			return fmt.Errorf("Monthly summary and chat limit reached. Try again next month: %w", database.ErrMonthlyUsageCap)
		}
		return err
	})
}

const aiCapSkipMessage = "Skipped: monthly AI limit reached; try again next month. The original transcript is available."

func (p *Pool) skipCappedFormatting(ctx context.Context, job Job, itemID string, err error) error {
	if !database.IsUsageCap(err) {
		return err
	}
	return p.db.SkipAudioTranscriptFormattingWithLease(ctx, job.lease(), itemID, aiCapSkipMessage)
}

// ConfigureUsage must be called before Start, just like other pool configuration.
func (p *Pool) ConfigureUsage(defaults database.UsageDefaults) { p.usageDefaults = defaults }

// Confirm the admission reservation once across parallel evidence batches.
func (p *Pool) withSummarySlot(ctx context.Context, job Job) context.Context {
	return modelpolicy.WithReservation(p.dispatchContext(ctx, job), func(ctx context.Context) error {
		return p.db.ConsumeSummarySlotWithLease(ctx, job.lease())
	})
}
