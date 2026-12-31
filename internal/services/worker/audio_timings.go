package worker

import (
	"context"
	"errors"
	"net/http"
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

// Preserve the original error for retry classification while distinguishing
// checkpoint I/O from an upstream provider failure in a parallel chunk.
type checkpointError struct{ error }

func (e *checkpointError) Unwrap() error { return e.error }

func classifyAudioTimingError(err error, stage string) (diagnostics.Outcome, diagnostics.ErrorCategory) {
	if err == nil {
		return diagnostics.OutcomeSucceeded, diagnostics.ErrorNone
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, errAudioStopped) {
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
	// Probe and conversion replace low-level errors with this public message.
	var public *publicAudioError
	if IsInvalidAudioSourceError(err) || (errors.As(err, &public) && public.message == InvalidAudioSourceMessage()) {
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

	var checkpoint *checkpointError
	if errors.As(err, &checkpoint) || stage == "checkpoint" {
		return diagnostics.OutcomeFailed, diagnostics.ErrorCheckpoint
	}
	if stage == "save" {
		return diagnostics.OutcomeFailed, diagnostics.ErrorSave
	}
	if stage == "storage" {
		if isRetryableError(err) {
			return diagnostics.OutcomeRetryableError, diagnostics.ErrorStorage
		}
		return diagnostics.OutcomeFailed, diagnostics.ErrorStorage
	}
	lower := strings.ToLower(err.Error())
	switch {
	case stage == "quality":
		return diagnostics.OutcomeFailed, diagnostics.ErrorQualityRejected
	case strings.Contains(lower, "monthly transcription limit"):
		return diagnostics.OutcomeFailed, diagnostics.ErrorUsageCap
	case stage == "preparation":
		if isRetryableError(err) {
			return diagnostics.OutcomeRetryableError, diagnostics.ErrorPreparation
		}
		return diagnostics.OutcomeFailed, diagnostics.ErrorPreparation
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
		case providerErr.StatusCode == http.StatusPaymentRequired:
			return diagnostics.OutcomeUnavailable, diagnostics.ErrorProviderOutOfCredits
		case providerErr.StatusCode == http.StatusTooManyRequests:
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

// A worker may be processing a retry after a restart. The durable counters
// tell us the first outcome is missing, not that the retry was attempt one.
func (p *Pool) startTiming(job Job, id string, kind diagnostics.AttemptKind, number int) diagnostics.Attempt {
	attempt := p.timings.StartClaim(id, kind, job.CreatedAt, job.claimedAt, max(number, job.claimNumber))
	if job.timing != nil {
		*job.timing = attempt
	}
	return attempt
}
