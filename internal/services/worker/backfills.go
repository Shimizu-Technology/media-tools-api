package worker

import (
	"context"
	"fmt"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
)

// RunBackfill reuses AudioSummaryPayload/Automatic and the normal worker path.
// Dry runs perform only SELECTs, including no job, usage or state writes.
func (p *Pool) RunBackfill(ctx context.Context, kind, userID string, dryRun bool) (database.BackfillResult, error) {
	return p.runBackfill(ctx, kind, userID, dryRun, nil)
}

func (p *Pool) runBackfill(ctx context.Context, kind, userID string, dryRun bool, dispatch *database.BackfillDispatch) (database.BackfillResult, error) {
	result := database.BackfillResult{Kind: kind, DryRun: dryRun, TitleNames: []string{}}
	candidates, err := p.db.ListBackfillCandidates(ctx, kind, userID)
	if err != nil {
		return result, err
	}
	for _, candidate := range candidates {
		title := ""
		// The flag on old rows came from migration 055, so only the exact placeholder
		// formats qualify. It stays set for anything a person may have typed.
		candidate.LegacyFlag = candidate.LegacyFlag && candidate.Manual && isLegacyPlaceholderName(candidate.Name)
		if kind == "enrichment" && candidate.Manual && !candidate.LegacyFlag && isGeneratedRecordingName(candidate.Name) {
			result.ProtectedTitles++
		}
		summary := candidate.NeedsSummary && candidate.AutomaticSummaries
		if kind == "enrichment" && (!candidate.Manual || candidate.LegacyFlag) && !candidate.FinishedTitle && isGeneratedRecordingName(candidate.Name) {
			title = candidate.Name
		}
		if kind == "enrichment" && !summary && title == "" {
			continue
		}
		result.Eligible++
		if summary {
			result.Summaries++
		}
		if title != "" {
			result.Titles++
			if dryRun {
				result.TitleNames = append(result.TitleNames, title)
			}
		}
		if dryRun {
			continue
		}
		queued, err := p.db.QueueBackfillCandidate(ctx, kind, userID, candidate, title, summary, dispatch)
		if err != nil {
			p.Wake()
			return result, err
		}
		if queued {
			result.Enqueued++
		}
	}
	if !dryRun {
		p.Wake()
	}
	return result, nil
}

func (p *Pool) processBackfill(job Job) error {
	ctx := job.context(p.ctx)
	dispatch := database.BackfillDispatch{RunID: job.ID, Lease: job.lease()}
	kind, user, err := p.db.StartBackfillDispatch(ctx, dispatch)
	if err != nil {
		return &retryableJobError{err: err, delay: 5 * time.Second}
	}
	if kind == "enrichment" && user == "" {
		return fmt.Errorf("backfill account no longer exists")
	}
	if _, err := p.runBackfill(ctx, kind, user, false, &dispatch); err != nil {
		return &retryableJobError{err: err, delay: 5 * time.Second}
	}
	if err := p.db.CompleteBackfillDispatch(ctx, dispatch); err != nil {
		return err
	}
	job.markClosed()
	return nil
}
