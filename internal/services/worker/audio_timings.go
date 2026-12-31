package worker

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/diagnostics"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
)

// SetAudioTimingTracker replaces the worker pool's timing diagnostics tracker.
// Tests use this to inject a deterministic clock or tighter retention bounds.
func (p *Pool) SetAudioTimingTracker(tracker *diagnostics.AudioTimingTracker) {
	if p == nil {
		return
	}
	p.timings = tracker
}

// AudioTimingTracker returns the worker pool's timing diagnostics tracker.
func (p *Pool) AudioTimingTracker() *diagnostics.AudioTimingTracker {
	if p == nil {
		return nil
	}
	return p.timings
}

type chunkTimingStats struct {
	providerDuration   time.Duration
	checkpointDuration time.Duration
	providerCalls      int
	checkpointHits     int
	checkpointWrites   int
	checkpointObserved bool
}

func classifyAudioTimingError(err error, stage string) (diagnostics.Outcome, diagnostics.ErrorCategory) {
	if err == nil {
		return diagnostics.OutcomeSucceeded, diagnostics.ErrorNone
	}
	if errors.Is(err, context.Canceled) {
		return diagnostics.OutcomeCancelled, diagnostics.ErrorCancelled
	}
	if errors.Is(err, database.ErrUsageClaimLost) || errors.Is(err, database.ErrSummaryLeaseLost) {
		return diagnostics.OutcomeFailed, diagnostics.ErrorLeaseLost
	}
	if modelpolicy.Refused(err) {
		return diagnostics.OutcomeUnavailable, diagnostics.ErrorModelUnavailable
	}
	if isOutOfCredits(err) {
		return diagnostics.OutcomeUnavailable, diagnostics.ErrorProviderOutOfCredits
	}
	if database.IsUsageCap(err) {
		return diagnostics.OutcomeFailed, diagnostics.ErrorUsageCap
	}
	if IsInvalidAudioSourceError(err) {
		return diagnostics.OutcomeFailed, diagnostics.ErrorInvalidSource
	}

	var whisperErr *audio.WhisperAPIError
	if errors.As(err, &whisperErr) {
		switch {
		case whisperErr.OutOfCredits():
			return diagnostics.OutcomeUnavailable, diagnostics.ErrorProviderOutOfCredits
		case whisperErr.StatusCode == 429:
			return diagnostics.OutcomeRetryableError, diagnostics.ErrorProviderRateLimit
		case whisperErr.StatusCode >= 500:
			return diagnostics.OutcomeRetryableError, diagnostics.ErrorProviderServer
		case whisperErr.StatusCode >= 400:
			return diagnostics.OutcomeFailed, diagnostics.ErrorProviderClient
		}
	}

	var netErr net.Error
	if errors.As(err, &netErr) {
		return diagnostics.OutcomeRetryableError, diagnostics.ErrorProviderNetwork
	}

	lower := strings.ToLower(err.Error())
	switch {
	case stage == "save":
		return diagnostics.OutcomeFailed, diagnostics.ErrorSave
	case stage == "checkpoint":
		return diagnostics.OutcomeFailed, diagnostics.ErrorCheckpoint
	case stage == "quality":
		return diagnostics.OutcomeFailed, diagnostics.ErrorQualityRejected
	case stage == "storage":
		if isRetryableError(err) {
			return diagnostics.OutcomeRetryableError, diagnostics.ErrorStorage
		}
		return diagnostics.OutcomeFailed, diagnostics.ErrorStorage
	case stage == "preparation":
		if strings.Contains(lower, "monthly transcription limit") {
			return diagnostics.OutcomeFailed, diagnostics.ErrorUsageCap
		}
		return diagnostics.OutcomeFailed, diagnostics.ErrorPreparation
	case strings.Contains(lower, "stopped before completion"):
		return diagnostics.OutcomeCancelled, diagnostics.ErrorCancelled
	case isRetryableError(err):
		return diagnostics.OutcomeRetryableError, diagnostics.ErrorProviderNetwork
	default:
		return diagnostics.OutcomeFailed, diagnostics.ErrorUnknown
	}
}

func classifySummaryTimingError(err error) (diagnostics.Outcome, diagnostics.ErrorCategory) {
	if err == nil {
		return diagnostics.OutcomeSucceeded, diagnostics.ErrorNone
	}
	if errors.Is(err, context.Canceled) {
		return diagnostics.OutcomeCancelled, diagnostics.ErrorCancelled
	}
	if errors.Is(err, database.ErrSummaryLeaseLost) || errors.Is(err, database.ErrUsageClaimLost) {
		return diagnostics.OutcomeFailed, diagnostics.ErrorLeaseLost
	}
	if modelpolicy.Refused(err) {
		return diagnostics.OutcomeUnavailable, diagnostics.ErrorModelUnavailable
	}
	if database.IsUsageCap(err) {
		return diagnostics.OutcomeFailed, diagnostics.ErrorUsageCap
	}

	var providerErr *summary.ProviderError
	if errors.As(err, &providerErr) {
		switch {
		case providerErr.StatusCode == 429:
			return diagnostics.OutcomeRetryableError, diagnostics.ErrorProviderRateLimit
		case providerErr.StatusCode >= 500:
			return diagnostics.OutcomeRetryableError, diagnostics.ErrorProviderServer
		case providerErr.StatusCode >= 400:
			return diagnostics.OutcomeFailed, diagnostics.ErrorProviderClient
		}
	}

	var transportErr *summary.ProviderTransportError
	if errors.As(err, &transportErr) {
		return diagnostics.OutcomeRetryableError, diagnostics.ErrorProviderNetwork
	}

	if isRetryableError(err) {
		return diagnostics.OutcomeRetryableError, diagnostics.ErrorProviderNetwork
	}
	return diagnostics.OutcomeFailed, diagnostics.ErrorSummary
}

func (p *Pool) timingAttemptKind(jobType JobType) (diagnostics.AttemptKind, bool) {
	switch jobType {
	case JobAudioTranscription:
		return diagnostics.AttemptTranscription, true
	case JobAudioSummary:
		return diagnostics.AttemptSummary, true
	default:
		return "", false
	}
}

func (p *Pool) recordClaimedJobOutcome(job Job, outcome diagnostics.Outcome, errCat diagnostics.ErrorCategory) {
	if p == nil || p.timings == nil {
		return
	}
	kind, ok := p.timingAttemptKind(job.Type)
	if !ok {
		return
	}
	p.timings.UpdateLatestAttemptOutcome(job.ID, kind, outcome, errCat)
}

func (p *Pool) recordClaimedJobRequeued(job Job) {
	if p == nil || p.timings == nil {
		return
	}
	kind, ok := p.timingAttemptKind(job.Type)
	if !ok {
		return
	}
	p.timings.UpdateLatestAttemptOutcome(job.ID, kind, diagnostics.OutcomeRetryableError, diagnostics.ErrorNone)
	p.timings.RecordQueued(job.ID, kind, p.timings.Now())
}

func (p *Pool) recordClaimedJobTerminalFailure(job Job, err error) {
	if p == nil || p.timings == nil {
		return
	}
	kind, ok := p.timingAttemptKind(job.Type)
	if !ok {
		return
	}
	outcome := diagnostics.OutcomeFailed
	var errCat diagnostics.ErrorCategory
	if kind == diagnostics.AttemptSummary {
		outcome, errCat = classifySummaryTimingError(err)
	} else {
		outcome, errCat = classifyAudioTimingError(err, "")
	}
	// When the worker loop marks a job terminally failed (attempts exhausted),
	// a previously retryable error becomes a terminal failed outcome.
	if outcome == diagnostics.OutcomeRetryableError {
		outcome = diagnostics.OutcomeFailed
	}
	p.timings.UpdateLatestAttemptOutcome(job.ID, kind, outcome, errCat)
}
