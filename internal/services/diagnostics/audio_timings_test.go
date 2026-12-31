package diagnostics

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestAudioTimingTracker_SuccessAndZeroVsUnknownVsOmitted(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC))
	tracker := NewAudioTimingTracker(AudioTimingOptions{
		MaxEntries:  16,
		MaxAttempts: 5,
		TTL:         time.Hour,
		Now:         clock.Now,
	})

	recID := uuid.NewString()
	tracker.RecordAccepted(recID, clock.Now(), Int64Ptr(1_500_000))

	// Zero-millisecond queue wait is an actual observed 0ms, NOT unknown.
	attempt := tracker.StartAttempt(recID, AttemptTranscription, time.Time{})
	if attempt.number != 1 {
		t.Fatalf("attempt = %d, want 1", attempt.number)
	}

	// Simulate stages: preparation 120ms, provider 450ms, checkpoint omitted (single file), save 30ms.
	clock.Advance(600 * time.Millisecond)
	stages := NewUnknownStageBreakdown()
	stages.Preparation = ObservedDuration(120 * time.Millisecond)
	stages.Provider = ObservedDuration(450 * time.Millisecond)
	stages.Checkpoint = OmittedStage()
	stages.Save = ObservedDuration(30 * time.Millisecond)

	attempt.Finish(AttemptUpdate{
		Stages:    stages,
		HasStages: true,
		Outcome:   OutcomeSucceeded,
		Readable:  true,
		Metrics: AttemptMetrics{
			SourceBytes:      Int64Ptr(1_500_000),
			SourceDurationMS: Int64Ptr(42_000),
			ChunkCount:       IntPtr(0),
			ProviderCalls:    IntPtr(1),
			SegmentCount:     IntPtr(12),
			OmittedRanges:    IntPtr(0),
		},
	})

	// Summary has not run yet -> summary stage & acceptance_to_summary must be unknown (nil), never 0.
	trace, ok := tracker.Get(recID)
	if !ok {
		t.Fatal("expected trace to be present")
	}
	if trace.Stages.Queue.Status != StageObserved || trace.Stages.Queue.DurationMS == nil || *trace.Stages.Queue.DurationMS != 0 {
		t.Fatalf("queue = %+v, want observed 0ms", trace.Stages.Queue)
	}
	if trace.Stages.Preparation.Status != StageObserved || *trace.Stages.Preparation.DurationMS != 120 {
		t.Fatalf("preparation = %+v, want observed 120ms", trace.Stages.Preparation)
	}
	if trace.Stages.Provider.Status != StageObserved || *trace.Stages.Provider.DurationMS != 450 {
		t.Fatalf("provider = %+v, want observed 450ms", trace.Stages.Provider)
	}
	if trace.Stages.Checkpoint.Status != StageOmitted || trace.Stages.Checkpoint.DurationMS != nil {
		t.Fatalf("checkpoint = %+v, want omitted nil", trace.Stages.Checkpoint)
	}
	if trace.Stages.Save.Status != StageObserved || *trace.Stages.Save.DurationMS != 30 {
		t.Fatalf("save = %+v, want observed 30ms", trace.Stages.Save)
	}
	if trace.Stages.Summary.Status != StageUnknown || trace.Stages.Summary.DurationMS != nil {
		t.Fatalf("summary = %+v, want unknown nil", trace.Stages.Summary)
	}
	if trace.AcceptanceToReadable.Status != StageObserved || *trace.AcceptanceToReadable.DurationMS != 600 {
		t.Fatalf("acceptance_to_readable = %+v, want observed 600ms", trace.AcceptanceToReadable)
	}
	if trace.AcceptanceToSummary.Status != StageUnknown || trace.AcceptanceToSummary.DurationMS != nil {
		t.Fatalf("acceptance_to_summary = %+v, want unknown nil", trace.AcceptanceToSummary)
	}

	// Now run summary 200ms later, taking 350ms.
	tracker.RecordQueued(recID, AttemptSummary, clock.Now())
	clock.Advance(200 * time.Millisecond)
	sumAttempt := tracker.StartAttempt(recID, AttemptSummary, time.Time{})
	clock.Advance(350 * time.Millisecond)
	sumStages := NewUnknownStageBreakdown()
	sumStages.Summary = ObservedDuration(350 * time.Millisecond)
	sumAttempt.Finish(AttemptUpdate{
		Stages:       sumStages,
		HasStages:    true,
		Outcome:      OutcomeSucceeded,
		SummarySaved: true,
	})

	trace, ok = tracker.Get(trace.TraceID)
	if !ok {
		t.Fatal("expected lookup by trace_id to succeed")
	}
	if trace.Stages.Summary.Status != StageObserved || *trace.Stages.Summary.DurationMS != 350 {
		t.Fatalf("summary = %+v, want observed 350ms", trace.Stages.Summary)
	}
	if trace.AcceptanceToSummary.Status != StageObserved || *trace.AcceptanceToSummary.DurationMS != 1150 {
		t.Fatalf("acceptance_to_summary = %+v, want observed 1150ms", trace.AcceptanceToSummary)
	}
	if trace.FirstAttemptOutcome != OutcomeSucceeded || trace.EventualOutcome != OutcomeSucceeded {
		t.Fatalf("outcomes = (%s, %s), want (succeeded, succeeded)", trace.FirstAttemptOutcome, trace.EventualOutcome)
	}
	if trace.SummaryFirstAttemptOutcome != OutcomeSucceeded || trace.SummaryEventualOutcome != OutcomeSucceeded {
		t.Fatalf("summary outcomes = (%s, %s), want (succeeded, succeeded)", trace.SummaryFirstAttemptOutcome, trace.SummaryEventualOutcome)
	}
}

func TestAudioTimingTracker_RetryAndEventualOutcome(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 31, 11, 0, 0, 0, time.UTC))
	tracker := NewAudioTimingTracker(AudioTimingOptions{Now: clock.Now})

	recID := uuid.NewString()
	tracker.RecordAccepted(recID, clock.Now(), Int64Ptr(8_000_000))

	// Attempt 1: queued 500ms, prep 1000ms, provider fails with 503 after 2000ms, save never reached.
	clock.Advance(500 * time.Millisecond)
	a1 := tracker.StartAttempt(recID, AttemptTranscription, time.Time{})
	clock.Advance(3000 * time.Millisecond)
	s1 := NewUnknownStageBreakdown()
	s1.Preparation = ObservedDuration(1000 * time.Millisecond)
	s1.Provider = ObservedDuration(2000 * time.Millisecond)
	s1.Checkpoint = ObservedDuration(40 * time.Millisecond)
	a1.Finish(AttemptUpdate{
		Stages:        s1,
		HasStages:     true,
		Outcome:       OutcomeFailed,
		ErrorCategory: ErrorProviderServer,
		Metrics: AttemptMetrics{
			ChunkCount:       IntPtr(3),
			CheckpointHits:   IntPtr(0),
			CheckpointWrites: IntPtr(1),
			ProviderCalls:    IntPtr(2),
		},
	})
	// Durable worker loop requeues attempt 1 as retryable.
	a1.Refine(OutcomeRetryableError, ErrorProviderServer, true)
	tracker.RecordQueued(recID, AttemptTranscription, clock.Now())

	// Attempt 2: queued 1500ms, prep 900ms, checkpoint hit saves provider work, save succeeds.
	clock.Advance(1500 * time.Millisecond)
	a2 := tracker.StartAttempt(recID, AttemptTranscription, time.Time{})
	clock.Advance(2500 * time.Millisecond)
	s2 := NewUnknownStageBreakdown()
	s2.Preparation = ObservedDuration(900 * time.Millisecond)
	s2.Checkpoint = ObservedDuration(65 * time.Millisecond)
	s2.Provider = ObservedDuration(1400 * time.Millisecond)
	s2.Save = ObservedDuration(135 * time.Millisecond)
	a2.Finish(AttemptUpdate{
		Stages:    s2,
		HasStages: true,
		Outcome:   OutcomeSucceeded,
		Readable:  true,
		Metrics: AttemptMetrics{
			ChunkCount:       IntPtr(3),
			CheckpointHits:   IntPtr(1),
			CheckpointWrites: IntPtr(2),
			ProviderCalls:    IntPtr(2),
			SegmentCount:     IntPtr(48),
		},
	})

	trace, ok := tracker.Get(recID)
	if !ok {
		t.Fatal("missing trace")
	}
	if trace.AttemptCount != 2 {
		t.Fatalf("attempt_count = %d, want 2", trace.AttemptCount)
	}
	if trace.FirstAttemptOutcome != OutcomeRetryableError {
		t.Fatalf("first_attempt_outcome = %s, want retryable_error", trace.FirstAttemptOutcome)
	}
	if trace.EventualOutcome != OutcomeSucceeded {
		t.Fatalf("eventual_outcome = %s, want succeeded", trace.EventualOutcome)
	}
	if trace.Attempts[0].Stages.Save.Status != StageUnknown {
		t.Fatalf("attempt 1 save = %+v, want unknown", trace.Attempts[0].Stages.Save)
	}
	if trace.Attempts[1].Stages.Save.Status != StageObserved || *trace.Attempts[1].Stages.Save.DurationMS != 135 {
		t.Fatalf("attempt 2 save = %+v, want observed 135ms", trace.Attempts[1].Stages.Save)
	}
	if trace.AcceptanceToReadable.Status != StageObserved || *trace.AcceptanceToReadable.DurationMS != 7500 {
		t.Fatalf("acceptance_to_readable = %+v, want observed 7500ms", trace.AcceptanceToReadable)
	}

	report := tracker.Report(10)
	if report.FirstAttemptOutcomes[OutcomeRetryableError] != 1 {
		t.Fatalf("first_attempt_outcomes = %+v, want retryable_error=1", report.FirstAttemptOutcomes)
	}
	if report.EventualOutcomes[OutcomeSucceeded] != 1 {
		t.Fatalf("eventual_outcomes = %+v, want succeeded=1", report.EventualOutcomes)
	}
}

func TestAudioTimingTracker_MissingObservationsAreUnknown(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC))
	tracker := NewAudioTimingTracker(AudioTimingOptions{Now: clock.Now})

	// Worker picks up a recovered recording without RecordAccepted or queuedAt.
	recID := uuid.NewString()
	a := tracker.StartAttempt(recID, AttemptTranscription, time.Time{})
	clock.Advance(400 * time.Millisecond)

	stages := NewUnknownStageBreakdown()
	stages.Preparation = ObservedDuration(-5 * time.Millisecond) // skewed negative -> unknown
	stages.Provider = ObservedDuration(300 * time.Millisecond)
	stages.Save = ObservedDuration(50 * time.Millisecond)

	a.Finish(AttemptUpdate{
		Stages:    stages,
		HasStages: true,
		Outcome:   OutcomeSucceeded,
		Readable:  true,
	})

	trace, ok := tracker.Get(recID)
	if !ok {
		t.Fatal("missing trace")
	}
	if trace.Stages.Queue.Status != StageUnknown || trace.Stages.Queue.DurationMS != nil {
		t.Fatalf("queue = %+v, want unknown nil", trace.Stages.Queue)
	}
	if trace.Stages.Preparation.Status != StageUnknown || trace.Stages.Preparation.DurationMS != nil {
		t.Fatalf("preparation = %+v, want unknown nil on negative duration", trace.Stages.Preparation)
	}
	if trace.Stages.Checkpoint.Status != StageUnknown || trace.Stages.Checkpoint.DurationMS != nil {
		t.Fatalf("checkpoint = %+v, want unknown nil", trace.Stages.Checkpoint)
	}
	if trace.AcceptanceToReadable.Status != StageUnknown || trace.AcceptanceToReadable.DurationMS != nil {
		t.Fatalf("acceptance_to_readable = %+v, want unknown nil without accepted_at", trace.AcceptanceToReadable)
	}
}

func TestAudioTimingTracker_PrivacyAndOpaqueIDs(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 31, 13, 0, 0, 0, time.UTC))
	tracker := NewAudioTimingTracker(AudioTimingOptions{Now: clock.Now})

	sensitiveInput := "client-board-meeting-alice@example.com-https://s3.example.com/signed?X-Amz-Signature=secret123"
	tracker.RecordAccepted(sensitiveInput, clock.Now(), Int64Ptr(2048))
	a := tracker.StartAttempt(sensitiveInput, AttemptTranscription, clock.Now())
	a.Finish(AttemptUpdate{
		HasStages:     true,
		Stages:        StageBreakdown{Provider: StageTiming{Status: StageStatus(sensitiveInput)}},
		Outcome:       Outcome("Bearer sk-live-secret-token"),
		ErrorCategory: ErrorCategory("transcript text: confidential revenue numbers"),
	})

	report := tracker.Report(10)
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	body := string(encoded)

	forbidden := []string{
		"board-meeting",
		"alice@example.com",
		"https://s3.example.com",
		"X-Amz-Signature",
		"secret123",
		"sk-live-secret-token",
		"confidential revenue",
	}
	for _, needle := range forbidden {
		if strings.Contains(body, needle) {
			t.Fatalf("report leaked sensitive string %q: %s", needle, body)
		}
	}

	if len(report.Recordings) != 1 {
		t.Fatalf("recordings = %d, want 1", len(report.Recordings))
	}
	rec := report.Recordings[0]
	if !strings.HasPrefix(rec.RecordingID, "rec_") {
		t.Fatalf("non-UUID recording_id = %q, want opaque rec_ prefix", rec.RecordingID)
	}
	if rec.FirstAttemptOutcome != OutcomeUnknown {
		t.Fatalf("unsanitized outcome = %q, want unknown", rec.FirstAttemptOutcome)
	}
	if rec.Attempts[0].ErrorCategory != ErrorUnknown {
		t.Fatalf("unsanitized error_category = %q, want unknown", rec.Attempts[0].ErrorCategory)
	}
}

func TestAudioTimingTracker_BoundedRetentionAndTTLExpiry(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 31, 14, 0, 0, 0, time.UTC))
	tracker := NewAudioTimingTracker(AudioTimingOptions{
		MaxEntries:  3,
		MaxAttempts: 3,
		TTL:         10 * time.Minute,
		Now:         clock.Now,
	})

	ids := []string{uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()}
	for _, id := range ids {
		tracker.RecordAccepted(id, clock.Now(), nil)
		clock.Advance(1 * time.Minute)
	}

	// MaxEntries=3 -> oldest (ids[0]) must be evicted.
	if _, ok := tracker.Get(ids[0]); ok {
		t.Fatal("expected oldest entry to be evicted")
	}
	if _, ok := tracker.Get(ids[3]); !ok {
		t.Fatal("expected newest entry to remain")
	}
	rep := tracker.Report(10)
	if rep.Retention.RetainedEntries != 3 || rep.Retention.EvictedEntries != 1 {
		t.Fatalf("retention = %+v, want retained=3 evicted=1", rep.Retention)
	}

	// Exceed MaxAttempts=3 on ids[3] -> attempt #1 preserved, middle attempts truncated.
	for i := 0; i < 5; i++ {
		n := tracker.StartAttempt(ids[3], AttemptTranscription, clock.Now())
		outcome := OutcomeRetryableError
		if i == 4 {
			outcome = OutcomeSucceeded
		}
		n.Finish(AttemptUpdate{Outcome: outcome})
	}
	tr, ok := tracker.Get(ids[3])
	if !ok {
		t.Fatal("expected ids[3] to remain")
	}
	if len(tr.Attempts) != 3 || tr.AttemptsTruncated != 2 {
		t.Fatalf("attempts=%d truncated=%d, want 3 and 2", len(tr.Attempts), tr.AttemptsTruncated)
	}
	if tr.Attempts[0].AttemptNumber != 1 || tr.Attempts[2].AttemptNumber != 5 {
		t.Fatalf("preserved attempt numbers = [%d, ..., %d], want [1, ..., 5]", tr.Attempts[0].AttemptNumber, tr.Attempts[2].AttemptNumber)
	}
	if tr.FirstAttemptOutcome != OutcomeRetryableError || tr.EventualOutcome != OutcomeSucceeded {
		t.Fatalf("outcomes = (%s, %s), want (retryable_error, succeeded)", tr.FirstAttemptOutcome, tr.EventualOutcome)
	}

	// Advance past TTL -> all retained entries expire.
	clock.Advance(11 * time.Minute)
	rep = tracker.Report(10)
	if rep.Retention.RetainedEntries != 0 || rep.Retention.ExpiredEntries != 3 {
		t.Fatalf("after TTL retention = %+v, want retained=0 expired=3", rep.Retention)
	}
	if len(rep.Recordings) != 0 {
		t.Fatalf("recordings = %d, want 0 after expiry", len(rep.Recordings))
	}
}

func TestAudioTimingTracker_ConcurrentAccess(t *testing.T) {
	tracker := NewAudioTimingTracker(AudioTimingOptions{MaxEntries: 32, MaxAttempts: 4})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				id := uuid.NewString()
				now := time.Now().UTC()
				tracker.RecordAccepted(id, now, Int64Ptr(int64(1000+i)))
				a := tracker.StartAttempt(id, AttemptTranscription, now)
				stages := NewUnknownStageBreakdown()
				stages.Preparation = ObservedMS(int64(worker + i))
				stages.Provider = ObservedMS(int64(100 + i))
				stages.Checkpoint = OmittedStage()
				stages.Save = ObservedMS(25)
				a.Finish(AttemptUpdate{
					Stages:    stages,
					HasStages: true,
					Outcome:   OutcomeSucceeded,
					Readable:  true,
				})
				_ = tracker.Report(5)
				_, _ = tracker.Get(id)
			}
		}(g)
	}
	wg.Wait()
	rep := tracker.Report(10)
	if rep.Retention.RetainedEntries != 32 {
		t.Fatalf("retained = %d, want bounded 32", rep.Retention.RetainedEntries)
	}
	if rep.Scope != ScopeServerTimingsOnly {
		t.Fatalf("scope = %q, want %q", rep.Scope, ScopeServerTimingsOnly)
	}
	if rep.StageSummaries["provider"].Observed != 32 {
		t.Fatalf("provider observed = %d, want 32", rep.StageSummaries["provider"].Observed)
	}
	if fmt.Sprintf("%d", rep.Retention.MaxEntries) != "32" {
		t.Fatal("unexpected max entries")
	}
}

func TestRetryMeasuresOnlyCurrentQueueAndProtectsLatest(t *testing.T) {
	for _, kind := range []AttemptKind{AttemptTranscription, AttemptSummary} {
		t.Run(string(kind), func(t *testing.T) {
			start := time.Unix(100, 0)
			clock := newFakeClock(start)
			tracker := NewAudioTimingTracker(AudioTimingOptions{Now: clock.Now})
			id := uuid.NewString()
			tracker.RecordAccepted(id, start, nil)
			first := tracker.StartAttempt(id, kind, start)
			clock.Advance(time.Minute)
			tracker.RecordQueued(id, kind, clock.Now())
			clock.Advance(2 * time.Second)
			second := tracker.StartAttempt(id, kind, start)
			second.Finish(AttemptUpdate{Outcome: OutcomeSucceeded})
			first.Finish(AttemptUpdate{Outcome: OutcomeFailed, ErrorCategory: ErrorLeaseLost})
			tr, _ := tracker.Get(id)
			if q := tr.Attempts[1].Stages.Queue.DurationMS; q == nil || *q != 2000 {
				t.Error("queue must measure 2s since retry")
			}
			if tr.Attempts[0].Outcome != OutcomeFailed || tr.Attempts[1].Outcome != OutcomeSucceeded ||
				(kind == AttemptTranscription && tr.EventualOutcome != OutcomeSucceeded) ||
				(kind == AttemptSummary && tr.SummaryEventualOutcome != OutcomeSucceeded) {
				t.Error("stale completion replaced latest outcome")
			}
		})
	}
}

func TestExpiredAttemptCannotReviveOrReplaceTrace(t *testing.T) {
	clock := newFakeClock(time.Unix(100, 0))
	tracker := NewAudioTimingTracker(AudioTimingOptions{Now: clock.Now, TTL: time.Minute})
	id := uuid.NewString()
	first := tracker.StartAttempt(id, AttemptTranscription, time.Time{})
	clock.Advance(time.Minute)
	first.Finish(AttemptUpdate{Outcome: OutcomeFailed})
	if _, ok := tracker.Get(id); ok {
		t.Error("late callback revived expired trace")
	}
	clock.Advance(time.Minute)
	tracker.StartAttempt(id, AttemptTranscription, time.Time{})
	first.Finish(AttemptUpdate{Outcome: OutcomeFailed})
	if tr, _ := tracker.Get(id); tr.EventualOutcome != OutcomeInProgress {
		t.Error("old callback changed a new trace")
	}
}

func TestAttemptHistoryDoesNotSupplyMissingMeasurements(t *testing.T) {
	clock := newFakeClock(time.Unix(100, 0))
	tracker := NewAudioTimingTracker(AudioTimingOptions{Now: clock.Now})
	const id = "synthetic"
	tracker.RecordAccepted(id, clock.Now(), nil)
	a := tracker.StartAttempt(id, AttemptTranscription, time.Time{})
	stages := NewUnknownStageBreakdown()
	stages.Provider = ObservedMS(500)
	clock.Advance(time.Second)
	a.Finish(AttemptUpdate{Outcome: OutcomeSucceeded, Readable: true, HasStages: true, Stages: stages, Metrics: AttemptMetrics{ProviderCalls: IntPtr(2)}})
	b := tracker.StartAttempt(id, AttemptTranscription, time.Time{})
	tr, ok := tracker.Get(id)
	if !ok || tr.Stages.Provider.Status != StageUnknown || tr.ProviderCalls != nil || tr.Attempts[0].ProviderCalls == nil || *tr.Attempts[0].ProviderCalls != 2 {
		t.Fatalf("stale measurements: %+v", tr)
	}
	clock.Advance(time.Hour)
	b.Finish(AttemptUpdate{Outcome: OutcomeSucceeded, Readable: true})
	got, ok := tracker.Get(tr.RecordingID)
	if !ok || got.AcceptanceToReadable.DurationMS == nil || *got.AcceptanceToReadable.DurationMS != 1000 {
		t.Fatal("must preserve first durable publication and accept the opaque ID from the report")
	}
}

func TestTitleRetriesDoNotChangeSummaryTiming(t *testing.T) {
	clock := newFakeClock(time.Unix(100, 0))
	tracker := NewAudioTimingTracker(AudioTimingOptions{Now: clock.Now})
	id := uuid.NewString()
	tracker.RecordAccepted(id, clock.Now(), nil)
	tracker.RecordSummaryOmitted(id)
	tracker.RecordSummaryOmitted(id)
	if tr, _ := tracker.Get(id); tr.SummaryAttemptCount != 0 || tr.SummaryEventualOutcome != OutcomeSkipped || tr.AcceptanceToSummary.Status != StageOmitted {
		t.Fatalf("title job counted as a summary: %+v", tr)
	}
	a := tracker.StartAttempt(id, AttemptSummary, clock.Now())
	tracker.RecordSummaryOmitted(id)
	if tr, _ := tracker.Get(id); tr.SummaryEventualOutcome != OutcomeInProgress || tr.AcceptanceToSummary.Status != StageUnknown {
		t.Fatalf("title retry changed pending manual summary: %+v", tr)
	}
	clock.Advance(time.Second)
	a.Finish(AttemptUpdate{Outcome: OutcomeSucceeded, SummarySaved: true, HasStages: true, Stages: StageBreakdown{Summary: ObservedMS(900)}})
	a.Refine(OutcomeRetryableError, ErrorNone, true)
	tracker.RecordSummaryOmitted(id)
	if tr, _ := tracker.Get(id); tr.SummaryAttemptCount != 1 || tr.SummaryEventualOutcome != OutcomeSucceeded || tr.AcceptanceToSummary.DurationMS == nil || *tr.AcceptanceToSummary.DurationMS != 1000 {
		t.Fatalf("title retry changed published summary: %+v", tr)
	}
}

func TestQueueDecisionPreservesStageErrorAndSkippedSummary(t *testing.T) {
	tracker := NewAudioTimingTracker(AudioTimingOptions{})
	id := uuid.NewString()
	a := tracker.StartAttempt(id, AttemptTranscription, time.Time{})
	a.Finish(AttemptUpdate{Outcome: OutcomeFailed, ErrorCategory: ErrorSave})
	a.Refine(OutcomeRetryableError, ErrorNone, true)
	b := tracker.StartAttempt(id, AttemptSummary, time.Time{})
	b.Finish(AttemptUpdate{Outcome: OutcomeSkipped, HasStages: true, Stages: StageBreakdown{Summary: OmittedStage()}})
	b.Refine(OutcomeFailed, ErrorUnknown, false)
	tr, _ := tracker.Get(id)
	if tr.Attempts[0].ErrorCategory != ErrorSave || tr.EventualOutcome != OutcomeRetryableError || tr.SummaryEventualOutcome != OutcomeSkipped {
		t.Fatalf("queue decision lost the reason: %+v", tr)
	}
}

func TestSummaryAfterHistoryLoss(t *testing.T) {
	clock := newFakeClock(time.Unix(100, 0))
	tracker := NewAudioTimingTracker(AudioTimingOptions{Now: clock.Now, TTL: time.Hour})
	id := uuid.NewString()
	tracker.RecordAccepted(id, clock.Now(), nil)
	a := tracker.StartAttempt(id, AttemptSummary, clock.Now())
	a.Finish(AttemptUpdate{Outcome: OutcomeFailed})
	clock.Advance(24 * time.Hour)
	// A new summary job starts with a fresh durable claim count. The earlier
	// outcome disappeared with the original trace and can't be inferred.
	tracker.RecordQueued(id, AttemptSummary, clock.Now())
	b := tracker.StartClaim(id, AttemptSummary, clock.Now(), clock.Now(), 1)
	if tr, _ := tracker.Get(id); tr.SummaryFirstAttemptOutcome != OutcomeUnknown {
		t.Errorf("first summary reported %q after expiry", tr.SummaryFirstAttemptOutcome)
	}
	b.Finish(AttemptUpdate{Outcome: OutcomeSucceeded, SummarySaved: true})
	tr, _ := tracker.Get(id)
	if tr.SummaryFirstAttemptOutcome != OutcomeUnknown || tr.SummaryEventualOutcome != OutcomeSucceeded || tr.SummaryAttemptCount != 1 {
		t.Errorf("first = %s, eventual = %s, retained count = %d", tr.SummaryFirstAttemptOutcome, tr.SummaryEventualOutcome, tr.SummaryAttemptCount)
	}
}

func TestClaimBeforeEnqueueCallback(t *testing.T) {
	for _, kind := range []AttemptKind{AttemptSummary, AttemptTranscription} {
		t.Run(string(kind), func(t *testing.T) {
			clock := newFakeClock(time.Unix(100, 0))
			tracker := NewAudioTimingTracker(AudioTimingOptions{Now: clock.Now})
			id := uuid.NewString()
			start := clock.Now()
			clock.Advance(time.Second)
			tracker.StartClaim(id, kind, start, clock.Now(), 1)
			clock.Advance(time.Second)
			tracker.RecordQueued(id, kind, start)
			clock.Advance(time.Minute)
			tracker.StartClaim(id, kind, start, clock.Now(), 2)
			tr, _ := tracker.Get(id)
			if tr.Attempts[1].Stages.Queue.Status != StageUnknown {
				t.Error("a late enqueue callback timed a different claim")
			}
		})
	}
}

func TestLateAcceptance(t *testing.T) {
	for _, when := range []string{"during claim", "after publication"} {
		t.Run(when, func(t *testing.T) {
			clock := newFakeClock(time.Unix(100, 0))
			tracker := NewAudioTimingTracker(AudioTimingOptions{Now: clock.Now})
			id := uuid.NewString()
			accepted := clock.Now()
			clock.Advance(100 * time.Millisecond)
			a := tracker.StartClaim(id, AttemptTranscription, time.Time{}, clock.Now(), 1)
			if when == "during claim" {
				tracker.RecordAccepted(id, accepted, nil)
			}
			clock.Advance(900 * time.Millisecond)
			a.Finish(AttemptUpdate{Outcome: OutcomeSucceeded, Readable: true})
			b := tracker.StartAttempt(id, AttemptSummary, clock.Now())
			clock.Advance(time.Second)
			b.Finish(AttemptUpdate{Outcome: OutcomeSucceeded, SummarySaved: true})
			if when == "after publication" {
				tracker.RecordAccepted(id, accepted, nil)
			}
			tr, _ := tracker.Get(id)
			if tr.AcceptedAt == nil || !tr.AcceptedAt.Equal(accepted) ||
				tr.Stages.Queue.DurationMS == nil || *tr.Stages.Queue.DurationMS != 100 ||
				tr.AcceptanceToReadable.DurationMS == nil || *tr.AcceptanceToReadable.DurationMS != 1000 ||
				tr.AcceptanceToSummary.DurationMS == nil || *tr.AcceptanceToSummary.DurationMS != 2000 ||
				tr.SummaryFirstAttemptOutcome != OutcomeSucceeded {
				t.Errorf("missing first claim after delayed acceptance: accepted=%v queue=%s readable=%s summary=%s first=%s",
					tr.AcceptedAt, tr.Stages.Queue.Status, tr.AcceptanceToReadable.Status, tr.AcceptanceToSummary.Status, tr.SummaryFirstAttemptOutcome)
			}
			tracker.StartClaim(id, AttemptTranscription, accepted, clock.Now(), 2)
			if tr, _ := tracker.Get(id); tr.Stages.Queue.Status != StageUnknown {
				t.Error("the original acceptance clock timed a later claim")
			}
		})
	}
}

func TestIgnoredCallbacksDoNotExtendRetention(t *testing.T) {
	clock := newFakeClock(time.Unix(100, 0))
	tracker := NewAudioTimingTracker(AudioTimingOptions{Now: clock.Now, TTL: time.Minute})
	id := uuid.NewString()
	a := tracker.StartAttempt(id, AttemptSummary, clock.Now())
	a.Finish(AttemptUpdate{Outcome: OutcomeSucceeded, SummarySaved: true})
	clock.Advance(50 * time.Second)
	a.Finish(AttemptUpdate{Outcome: OutcomeFailed})
	a.Refine(OutcomeFailed, ErrorSummary, false)
	clock.Advance(10 * time.Second)
	if _, ok := tracker.Get(id); ok {
		t.Error("ignored title and completion callbacks kept the trace alive")
	}
}

func TestFirstPublicationSurvivesNewerClaim(t *testing.T) {
	for _, kind := range []AttemptKind{AttemptTranscription, AttemptSummary} {
		t.Run(string(kind), func(t *testing.T) {
			clock := newFakeClock(time.Unix(100, 0))
			tracker := NewAudioTimingTracker(AudioTimingOptions{Now: clock.Now})
			id := uuid.NewString()
			tracker.RecordAccepted(id, clock.Now(), nil)
			first := tracker.StartAttempt(id, kind, clock.Now())
			clock.Advance(time.Second)
			next := tracker.StartAttempt(id, kind, clock.Now())
			first.Finish(AttemptUpdate{Outcome: OutcomeSucceeded, Readable: kind == AttemptTranscription, SummarySaved: kind == AttemptSummary, Metrics: AttemptMetrics{ProviderCalls: IntPtr(4)}})
			check := func(want Outcome) {
				t.Helper()
				tr, _ := tracker.Get(id)
				elapsed, outcome := tr.AcceptanceToReadable, tr.EventualOutcome
				if kind == AttemptSummary {
					elapsed, outcome = tr.AcceptanceToSummary, tr.SummaryEventualOutcome
				}
				if elapsed.DurationMS == nil || *elapsed.DurationMS != 1000 || outcome != want || tr.ProviderCalls != nil {
					t.Fatalf("first publication=%+v latest outcome=%v provider calls=%v", elapsed, outcome, tr.ProviderCalls)
				}
			}
			check(OutcomeInProgress)
			clock.Advance(time.Second)
			next.Finish(AttemptUpdate{Outcome: OutcomeFailed})
			check(OutcomeFailed)
		})
	}
}
