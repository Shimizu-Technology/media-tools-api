package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/diagnostics"
)

func TestChunkFailurePrioritizesLeaseLoss(t *testing.T) {
	results := []chunkTranscription{
		{Index: 0, Err: &audio.WhisperAPIError{StatusCode: http.StatusServiceUnavailable, Body: "temporary"}},
		{Index: 1, Err: fmt.Errorf("chunk transcription failed (2): %w", database.ErrJobLeaseLost)},
		{Index: 2, Err: context.Canceled},
	}
	err := chunkFailure(results)
	if !errors.Is(err, database.ErrJobLeaseLost) {
		t.Fatalf("chunkFailure() = %v, want ErrJobLeaseLost", err)
	}
}

func TestIsRetryableErrorRejectsLeaseLoss(t *testing.T) {
	for _, err := range []error{
		database.ErrJobLeaseLost,
		database.ErrSummaryLeaseLost,
		database.ErrUsageClaimLost,
		fmt.Errorf("wrapped: %w", database.ErrJobLeaseLost),
	} {
		if isRetryableError(err) {
			t.Fatalf("isRetryableError(%v) = true, want false", err)
		}
	}
}

func TestClassifyAudioTimingErrorLeaseLost(t *testing.T) {
	outcome, category := classifyAudioTimingError(fmt.Errorf("save: %w", database.ErrJobLeaseLost), "save")
	if outcome != diagnostics.OutcomeFailed || category != diagnostics.ErrorLeaseLost {
		t.Fatalf("classifyAudioTimingError(ErrJobLeaseLost) = (%q, %q), want (failed, lease_lost)", outcome, category)
	}
	summaryOutcome, summaryCategory := classifySummaryTimingError(database.ErrJobLeaseLost)
	if summaryOutcome != diagnostics.OutcomeFailed || summaryCategory != diagnostics.ErrorLeaseLost {
		t.Fatalf("classifySummaryTimingError(ErrJobLeaseLost) = (%q, %q), want (failed, lease_lost)", summaryOutcome, summaryCategory)
	}
}
