// Package diagnostics provides bounded, short-lived, privacy-safe server timing
// diagnostics for audio recording processing.
//
// Go Pattern: All metadata uses explicit structs with opaque IDs, numeric
// durations/sizes, and allow-listed enum values. Structurally excluding names,
// content, credentials, and links prevents accidental PII or payload leakage.
package diagnostics

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	// DefaultMaxEntries bounds memory by retaining at most this many recordings.
	DefaultMaxEntries = 256
	// DefaultMaxAttemptsPerRecording bounds per-recording attempt history.
	DefaultMaxAttemptsPerRecording = 10
	// DefaultTTL keeps diagnostics short-lived in process memory.
	DefaultTTL = 24 * time.Hour

	// ScopeServerTimingsOnly identifies the diagnostic report scope.
	ScopeServerTimingsOnly = "server_timings_only"
)

// StageStatus distinguishes measured values (including actual 0ms) from missing
// observations and intentionally omitted stages.
type StageStatus string

const (
	StageObserved StageStatus = "observed"
	StageUnknown  StageStatus = "unknown"
	StageOmitted  StageStatus = "omitted"
)

// StageTiming represents a single stage duration measurement.
// When Status is StageObserved, DurationMS is non-nil (and may be 0).
// When Status is StageUnknown or StageOmitted, DurationMS is nil.
type StageTiming struct {
	Status     StageStatus `json:"status"`
	DurationMS *int64      `json:"duration_ms"`
}

// ObservedDuration returns an observed stage timing for a non-negative duration.
// Negative durations indicate invalid/skewed observations and are marked unknown.
func ObservedDuration(d time.Duration) StageTiming {
	if d < 0 {
		return UnknownStage()
	}
	ms := d.Milliseconds()
	return StageTiming{
		Status:     StageObserved,
		DurationMS: &ms,
	}
}

// ObservedMS returns an observed stage timing for a non-negative millisecond value.
func ObservedMS(ms int64) StageTiming {
	if ms < 0 {
		return UnknownStage()
	}
	v := ms
	return StageTiming{
		Status:     StageObserved,
		DurationMS: &v,
	}
}

// UnknownStage marks a stage whose observation is missing.
func UnknownStage() StageTiming {
	return StageTiming{Status: StageUnknown, DurationMS: nil}
}

// OmittedStage marks a stage that did not apply to the execution path
// (for example, chunk checkpoints on a single-file transcription).
func OmittedStage() StageTiming {
	return StageTiming{Status: StageOmitted, DurationMS: nil}
}

func (s StageTiming) clone() StageTiming {
	switch {
	case s.Status == StageOmitted:
		return OmittedStage()
	case s.Status == StageObserved && s.DurationMS != nil:
		return ObservedMS(*s.DurationMS)
	default:
		return UnknownStage()
	}
}

// Outcome is a safe, allow-listed attempt or recording outcome.
type Outcome string

const (
	OutcomeInProgress     Outcome = "in_progress"
	OutcomeSucceeded      Outcome = "succeeded"
	OutcomeRetryableError Outcome = "retryable_error"
	OutcomeFailed         Outcome = "failed"
	OutcomeCancelled      Outcome = "cancelled"
	OutcomeUnavailable    Outcome = "unavailable"
	OutcomeSkipped        Outcome = "skipped"
	OutcomeUnknown        Outcome = "unknown"
)

func sanitizeOutcome(o Outcome) Outcome {
	switch o {
	case OutcomeInProgress,
		OutcomeSucceeded,
		OutcomeRetryableError,
		OutcomeFailed,
		OutcomeCancelled,
		OutcomeUnavailable,
		OutcomeSkipped,
		OutcomeUnknown:
		return o
	default:
		return OutcomeUnknown
	}
}

// ErrorCategory is a safe, allow-listed coarse error classification.
// Raw provider responses, filenames, and paths are never stored here.
type ErrorCategory string

const (
	ErrorNone                 ErrorCategory = ""
	ErrorProviderRateLimit    ErrorCategory = "provider_rate_limit"
	ErrorProviderOutOfCredits ErrorCategory = "provider_out_of_credits"
	ErrorProviderServer       ErrorCategory = "provider_server_error"
	ErrorProviderClient       ErrorCategory = "provider_client_error"
	ErrorProviderNetwork      ErrorCategory = "provider_network"
	ErrorModelUnavailable     ErrorCategory = "model_unavailable"
	ErrorInvalidSource        ErrorCategory = "invalid_source"
	ErrorStorage              ErrorCategory = "storage_error"
	ErrorPreparation          ErrorCategory = "preparation_error"
	ErrorCheckpoint           ErrorCategory = "checkpoint_error"
	ErrorSave                 ErrorCategory = "save_error"
	ErrorQualityRejected      ErrorCategory = "quality_rejected"
	ErrorUsageCap             ErrorCategory = "usage_cap"
	ErrorCancelled            ErrorCategory = "cancelled"
	ErrorLeaseLost            ErrorCategory = "lease_lost"
	ErrorSummary              ErrorCategory = "summary_error"
	ErrorUnknown              ErrorCategory = "unknown"
)

func sanitizeErrorCategory(c ErrorCategory) ErrorCategory {
	switch c {
	case ErrorNone,
		ErrorProviderRateLimit,
		ErrorProviderOutOfCredits,
		ErrorProviderServer,
		ErrorProviderClient,
		ErrorProviderNetwork,
		ErrorModelUnavailable,
		ErrorInvalidSource,
		ErrorStorage,
		ErrorPreparation,
		ErrorCheckpoint,
		ErrorSave,
		ErrorQualityRejected,
		ErrorUsageCap,
		ErrorCancelled,
		ErrorLeaseLost,
		ErrorSummary,
		ErrorUnknown:
		return c
	default:
		return ErrorUnknown
	}
}

// StageBreakdown separates the six server-side processing stages.
type StageBreakdown struct {
	Queue       StageTiming `json:"queue"`
	Preparation StageTiming `json:"preparation"`
	Provider    StageTiming `json:"provider"`
	Checkpoint  StageTiming `json:"checkpoint"`
	Save        StageTiming `json:"save"`
	Summary     StageTiming `json:"summary"`
}

// NewUnknownStageBreakdown initializes every stage as unknown so missing
// observations are never reported as zero.
func NewUnknownStageBreakdown() StageBreakdown {
	return StageBreakdown{
		Queue:       UnknownStage(),
		Preparation: UnknownStage(),
		Provider:    UnknownStage(),
		Checkpoint:  UnknownStage(),
		Save:        UnknownStage(),
		Summary:     UnknownStage(),
	}
}

func (b StageBreakdown) clone() StageBreakdown {
	return StageBreakdown{
		Queue:       b.Queue.clone(),
		Preparation: b.Preparation.clone(),
		Provider:    b.Provider.clone(),
		Checkpoint:  b.Checkpoint.clone(),
		Save:        b.Save.clone(),
		Summary:     b.Summary.clone(),
	}
}

// AttemptKind identifies whether an attempt is for transcription or summary.
type AttemptKind string

const (
	AttemptTranscription AttemptKind = "transcription"
	AttemptSummary       AttemptKind = "summary"
)

// AttemptMetrics holds safe numeric measurements for an attempt.
type AttemptMetrics struct {
	SourceBytes      *int64
	SourceDurationMS *int64
	ChunkCount       *int
	CheckpointHits   *int
	CheckpointWrites *int
	ProviderCalls    *int
	OmittedRanges    *int
	SegmentCount     *int
}

// AttemptRecord captures one bounded attempt's stage timings and outcome.
type AttemptRecord struct {
	AttemptNumber    int            `json:"attempt_number"`
	Kind             AttemptKind    `json:"kind"`
	Outcome          Outcome        `json:"outcome"`
	ErrorCategory    ErrorCategory  `json:"error_category,omitempty"`
	StartedAt        *time.Time     `json:"started_at,omitempty"`
	FinishedAt       *time.Time     `json:"finished_at,omitempty"`
	Stages           StageBreakdown `json:"stages"`
	SourceBytes      *int64         `json:"source_bytes,omitempty"`
	SourceDurationMS *int64         `json:"source_duration_ms,omitempty"`
	ChunkCount       *int           `json:"chunk_count,omitempty"`
	CheckpointHits   *int           `json:"checkpoint_hits,omitempty"`
	CheckpointWrites *int           `json:"checkpoint_writes,omitempty"`
	ProviderCalls    *int           `json:"provider_calls,omitempty"`
	OmittedRanges    *int           `json:"omitted_ranges,omitempty"`
	SegmentCount     *int           `json:"segment_count,omitempty"`
}

func (a AttemptRecord) clone() AttemptRecord {
	out := a
	out.StartedAt = cloneTimePtr(a.StartedAt)
	out.FinishedAt = cloneTimePtr(a.FinishedAt)
	out.Stages = a.Stages.clone()
	out.SourceBytes = cloneInt64Ptr(a.SourceBytes)
	out.SourceDurationMS = cloneInt64Ptr(a.SourceDurationMS)
	out.ChunkCount = cloneIntPtr(a.ChunkCount)
	out.CheckpointHits = cloneIntPtr(a.CheckpointHits)
	out.CheckpointWrites = cloneIntPtr(a.CheckpointWrites)
	out.ProviderCalls = cloneIntPtr(a.ProviderCalls)
	out.OmittedRanges = cloneIntPtr(a.OmittedRanges)
	out.SegmentCount = cloneIntPtr(a.SegmentCount)
	return out
}

// RecordingTrace is the privacy-safe server timing trace for one recording.
type RecordingTrace struct {
	TraceID                    string          `json:"trace_id"`
	RecordingID                string          `json:"recording_id"`
	AcceptedAt                 *time.Time      `json:"accepted_at,omitempty"`
	ReadableAt                 *time.Time      `json:"readable_at,omitempty"`
	SummaryCompletedAt         *time.Time      `json:"summary_completed_at,omitempty"`
	UpdatedAt                  time.Time       `json:"updated_at"`
	FirstAttemptOutcome        Outcome         `json:"first_attempt_outcome"`
	EventualOutcome            Outcome         `json:"eventual_outcome"`
	AttemptCount               int             `json:"attempt_count"`
	SummaryFirstAttemptOutcome Outcome         `json:"summary_first_attempt_outcome"`
	SummaryEventualOutcome     Outcome         `json:"summary_eventual_outcome"`
	SummaryAttemptCount        int             `json:"summary_attempt_count"`
	AcceptanceToReadable       StageTiming     `json:"acceptance_to_readable"`
	AcceptanceToSummary        StageTiming     `json:"acceptance_to_summary"`
	Stages                     StageBreakdown  `json:"stages"`
	SourceBytes                *int64          `json:"source_bytes,omitempty"`
	SourceDurationMS           *int64          `json:"source_duration_ms,omitempty"`
	ChunkCount                 *int            `json:"chunk_count,omitempty"`
	CheckpointHits             *int            `json:"checkpoint_hits,omitempty"`
	CheckpointWrites           *int            `json:"checkpoint_writes,omitempty"`
	ProviderCalls              *int            `json:"provider_calls,omitempty"`
	OmittedRanges              *int            `json:"omitted_ranges,omitempty"`
	SegmentCount               *int            `json:"segment_count,omitempty"`
	Attempts                   []AttemptRecord `json:"attempts"`
	AttemptsTruncated          int             `json:"attempts_truncated,omitempty"`
}

func (r RecordingTrace) clone() RecordingTrace {
	out := r
	out.AcceptedAt = cloneTimePtr(r.AcceptedAt)
	out.ReadableAt = cloneTimePtr(r.ReadableAt)
	out.SummaryCompletedAt = cloneTimePtr(r.SummaryCompletedAt)
	out.AcceptanceToReadable = r.AcceptanceToReadable.clone()
	out.AcceptanceToSummary = r.AcceptanceToSummary.clone()
	out.Stages = r.Stages.clone()
	out.SourceBytes = cloneInt64Ptr(r.SourceBytes)
	out.SourceDurationMS = cloneInt64Ptr(r.SourceDurationMS)
	out.ChunkCount = cloneIntPtr(r.ChunkCount)
	out.CheckpointHits = cloneIntPtr(r.CheckpointHits)
	out.CheckpointWrites = cloneIntPtr(r.CheckpointWrites)
	out.ProviderCalls = cloneIntPtr(r.ProviderCalls)
	out.OmittedRanges = cloneIntPtr(r.OmittedRanges)
	out.SegmentCount = cloneIntPtr(r.SegmentCount)
	if len(r.Attempts) > 0 {
		out.Attempts = make([]AttemptRecord, len(r.Attempts))
		for i, a := range r.Attempts {
			out.Attempts[i] = a.clone()
		}
	} else {
		out.Attempts = []AttemptRecord{}
	}
	return out
}

// StageSummary aggregates observed, unknown, and omitted counts plus latency
// percentiles across retained recordings.
type StageSummary struct {
	Observed int    `json:"observed"`
	Unknown  int    `json:"unknown"`
	Omitted  int    `json:"omitted"`
	MinMS    *int64 `json:"min_ms"`
	MedianMS *int64 `json:"median_ms"`
	P95MS    *int64 `json:"p95_ms"`
	MaxMS    *int64 `json:"max_ms"`
}

// RetentionInfo documents the active memory and lifetime bounds.
type RetentionInfo struct {
	MaxEntries      int   `json:"max_entries"`
	MaxAttempts     int   `json:"max_attempts_per_recording"`
	TTLSeconds      int64 `json:"ttl_seconds"`
	RetainedEntries int   `json:"retained_entries"`
	EvictedEntries  int64 `json:"evicted_entries"`
	ExpiredEntries  int64 `json:"expired_entries"`
}

// Report is the operator-facing bounded server timing report.
type Report struct {
	GeneratedAt          time.Time               `json:"generated_at"`
	Scope                string                  `json:"scope"`
	Retention            RetentionInfo           `json:"retention"`
	FirstAttemptOutcomes map[Outcome]int         `json:"first_attempt_outcomes"`
	EventualOutcomes     map[Outcome]int         `json:"eventual_outcomes"`
	SummaryFirstOutcomes map[Outcome]int         `json:"summary_first_attempt_outcomes"`
	SummaryFinalOutcomes map[Outcome]int         `json:"summary_eventual_outcomes"`
	StageSummaries       map[string]StageSummary `json:"stage_summaries"`
	Recordings           []RecordingTrace        `json:"recordings"`
}

// AudioTimingOptions configures bounded retention and clock injection.
type AudioTimingOptions struct {
	MaxEntries  int
	MaxAttempts int
	TTL         time.Duration
	Now         func() time.Time
}

type traceEntry struct {
	trace         RecordingTrace
	queuedAt      *time.Time
	summaryQueued *time.Time
	expiresAt     time.Time
}

// AudioTimingTracker stores bounded, short-lived server timing diagnostics in
// memory without requiring extra infrastructure or schema changes.
type AudioTimingTracker struct {
	mu             sync.Mutex
	maxEntries     int
	maxAttempts    int
	ttl            time.Duration
	now            func() time.Time
	entries        map[string]*traceEntry
	byTraceID      map[string]string // trace_id -> opaque recording_id
	order          []string          // oldest to newest by update time
	evictedEntries int64
	expiredEntries int64
}

// NewAudioTimingTracker creates a bounded timing tracker with safe defaults.
func NewAudioTimingTracker(opts AudioTimingOptions) *AudioTimingTracker {
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttemptsPerRecording
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &AudioTimingTracker{
		maxEntries:  maxEntries,
		maxAttempts: maxAttempts,
		ttl:         ttl,
		now:         nowFn,
		entries:     make(map[string]*traceEntry),
		byTraceID:   make(map[string]string),
	}
}

// OpaqueRecordingID normalizes a recording identifier so filenames, emails,
// paths, or URLs can never be stored even if passed accidentally.
// Valid UUIDs are preserved verbatim; any other non-empty string is hashed
// into a deterministic opaque identifier.
func OpaqueRecordingID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if parsed, err := uuid.Parse(trimmed); err == nil {
		return parsed.String()
	}
	sum := sha256.Sum256([]byte(trimmed))
	return "rec_" + hex.EncodeToString(sum[:12])
}

// Now returns the tracker's current UTC timestamp.
func (t *AudioTimingTracker) Now() time.Time {
	if t == nil {
		return time.Now().UTC()
	}
	return t.now().UTC()
}

// RecordAccepted records server acceptance of a new audio recording.
func (t *AudioTimingTracker) RecordAccepted(recordingID string, acceptedAt time.Time, sourceBytes *int64) {
	if t == nil {
		return
	}
	id := OpaqueRecordingID(recordingID)
	if id == "" {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.now().UTC()
	t.purgeExpiredLocked(now)
	entry := t.getOrCreateLocked(id, now)
	tr := &entry.trace
	if !acceptedAt.IsZero() && tr.AcceptedAt == nil {
		ts := acceptedAt.UTC()
		tr.AcceptedAt = &ts
		if tr.AttemptCount == 0 {
			entry.queuedAt = &ts
		}
		// The durable queue becomes visible at commit. A worker can already
		// have claimed or even published the result when the handler returns.
		// Reconcile only observed events, never seed a future retry clock.
		for i := range tr.Attempts {
			a := &tr.Attempts[i]
			if a.AttemptNumber != 1 || a.StartedAt == nil || a.StartedAt.Before(ts) {
				continue
			}
			if a.Kind == AttemptSummary {
				tr.SummaryFirstAttemptOutcome = a.Outcome
			} else {
				a.Stages.Queue = ObservedDuration(a.StartedAt.Sub(ts))
				if tr.AttemptCount == 1 {
					tr.Stages.Queue = a.Stages.Queue.clone()
				}
			}
		}
		if tr.ReadableAt != nil {
			tr.AcceptanceToReadable = ObservedDuration(tr.ReadableAt.Sub(ts))
		}
		if tr.SummaryCompletedAt != nil {
			tr.AcceptanceToSummary = ObservedDuration(tr.SummaryCompletedAt.Sub(ts))
		}
	}
	if sourceBytes != nil && *sourceBytes >= 0 {
		v := *sourceBytes
		entry.trace.SourceBytes = &v
	}
	t.touchLocked(id, entry, now)
}

// RecordSummaryOmitted handles jobs enqueued solely for a title because
// summaries were disabled. A title retry is never a new summary attempt.
func (t *AudioTimingTracker) RecordSummaryOmitted(recordingID string) {
	if t == nil {
		return
	}
	id := OpaqueRecordingID(recordingID)
	if id == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now().UTC()
	t.purgeExpiredLocked(now)
	entry := t.getOrCreateLocked(id, now)
	tr := &entry.trace
	if tr.SummaryAttemptCount != 0 || tr.SummaryCompletedAt != nil {
		return
	}
	tr.Stages.Summary = OmittedStage()
	tr.AcceptanceToSummary = OmittedStage()
	tr.SummaryEventualOutcome = OutcomeSkipped
	t.touchLocked(id, entry, now)
}

// RecordQueued runs after a successful enqueue. The caller captures
// enqueueStarted before writing to the database. A worker can claim the
// committed job before this callback, in which case its timestamp must
// never be used for the next claim.
func (t *AudioTimingTracker) RecordQueued(recordingID string, kind AttemptKind, enqueueStarted time.Time) {
	if t == nil || enqueueStarted.IsZero() || (kind != AttemptTranscription && kind != AttemptSummary) {
		return
	}
	id := OpaqueRecordingID(recordingID)
	if id == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now().UTC()
	t.purgeExpiredLocked(now)
	entry := t.getOrCreateLocked(id, now)
	for _, attempt := range entry.trace.Attempts {
		if attempt.Kind == kind && attempt.StartedAt != nil && !attempt.StartedAt.Before(enqueueStarted) {
			return
		}
	}
	if kind == AttemptSummary {
		entry.summaryQueued = &now
	} else {
		entry.queuedAt = &now
	}
	t.touchLocked(id, entry, now)
}

// Attempt binds completion and queue callbacks to one trace generation.
// A late worker must never change a replacement worker's result, including
// after eviction when the same recording can start again at number one.
type Attempt struct {
	tracker     *AudioTimingTracker
	id, traceID string
	kind        AttemptKind
	number      int
}

func (t *AudioTimingTracker) StartAttempt(id string, kind AttemptKind, queuedAt time.Time) Attempt {
	return t.StartClaim(id, kind, queuedAt, time.Time{}, 1)
}

// StartClaim uses the durable attempt as a lower bound after a restart.
// createdAt belongs to the original job and cannot time a requeue.
func (t *AudioTimingTracker) StartClaim(recordingID string, kind AttemptKind, createdAt, claimedAt time.Time, durableNumber int) Attempt {
	if t == nil || (kind != AttemptTranscription && kind != AttemptSummary) {
		return Attempt{}
	}
	id := OpaqueRecordingID(recordingID)
	if id == "" {
		return Attempt{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now().UTC()
	t.purgeExpiredLocked(now)
	entry := t.getOrCreateLocked(id, now)
	tr := &entry.trace
	if claimedAt.IsZero() {
		claimedAt = now
	}
	queued := entry.queuedAt
	number := max(tr.AttemptCount+1, durableNumber)
	if kind == AttemptSummary {
		queued = entry.summaryQueued
		number = max(tr.SummaryAttemptCount+1, durableNumber)
		entry.summaryQueued = nil
		tr.SummaryAttemptCount = number
		tr.SummaryEventualOutcome = OutcomeInProgress
		// A regenerated summary gets a fresh job with claim number one.
		// Without the recording's acceptance we cannot tell which job was first.
		if number == 1 && tr.AcceptedAt != nil {
			tr.SummaryFirstAttemptOutcome = OutcomeInProgress
		}
		tr.Stages.Summary = UnknownStage()
		if tr.SummaryCompletedAt == nil {
			tr.AcceptanceToSummary = UnknownStage()
		}
	} else {
		entry.queuedAt = nil
		tr.AttemptCount = number
		tr.EventualOutcome = OutcomeInProgress
		if number == 1 {
			tr.FirstAttemptOutcome = OutcomeInProgress
		}
		// Keep prior measurements in attempt history, never as current data.
		summary := tr.Stages.Summary
		tr.Stages = NewUnknownStageBreakdown()
		tr.Stages.Summary = summary
		tr.ChunkCount, tr.CheckpointHits, tr.CheckpointWrites = nil, nil, nil
		tr.ProviderCalls, tr.OmittedRanges, tr.SegmentCount = nil, nil, nil
	}
	stages := NewUnknownStageBreakdown()
	if queued != nil {
		stages.Queue = ObservedDuration(claimedAt.Sub(*queued))
	} else if durableNumber <= 1 && !createdAt.IsZero() {
		stages.Queue = ObservedDuration(claimedAt.Sub(createdAt))
	}
	if kind == AttemptTranscription {
		tr.Stages.Queue = stages.Queue.clone()
	}
	t.appendAttemptLocked(entry, AttemptRecord{AttemptNumber: number, Kind: kind, Outcome: OutcomeInProgress, StartedAt: &claimedAt, Stages: stages})
	t.touchLocked(id, entry, now)
	return Attempt{tracker: t, id: id, traceID: tr.TraceID, kind: kind, number: number}
}

// AttemptUpdate carries observed stages, metrics, and outcome when finishing or
// updating an attempt.
type AttemptUpdate struct {
	Stages        StageBreakdown
	HasStages     bool
	Outcome       Outcome
	ErrorCategory ErrorCategory
	Metrics       AttemptMetrics
	Readable      bool // true when transcription+evidence were durably saved and readable
	SummarySaved  bool // true when summary was durably saved
}

// update holds the tracker lock for both the attempt and its aggregate.
// History can finish out of order. Only the latest attempt drives the report.
func (a Attempt) update(fn func(*traceEntry, *AttemptRecord, bool, time.Time) bool) {
	t := a.tracker
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now().UTC()
	t.purgeExpiredLocked(now)
	entry := t.entries[a.id]
	if entry == nil || entry.trace.TraceID != a.traceID {
		return
	}
	tr := &entry.trace
	latest := tr.AttemptCount
	if a.kind == AttemptSummary {
		latest = tr.SummaryAttemptCount
	}
	for i := len(tr.Attempts) - 1; i >= 0; i-- {
		rec := &tr.Attempts[i]
		if rec.Kind != a.kind || rec.AttemptNumber != a.number {
			continue
		}
		// Ignored callbacks must not refresh the trace's retention window.
		if !fn(entry, rec, latest == a.number, now) {
			return
		}
		if a.kind == AttemptSummary {
			if a.number == 1 && tr.AcceptedAt != nil {
				tr.SummaryFirstAttemptOutcome = rec.Outcome
			}
			if latest == a.number {
				tr.SummaryEventualOutcome = rec.Outcome
			}
		} else {
			if a.number == 1 {
				tr.FirstAttemptOutcome = rec.Outcome
			}
			if latest == a.number {
				tr.EventualOutcome = rec.Outcome
			}
		}
		t.touchLocked(a.id, entry, now)
		return
	}
}

// Finish snapshots one processing result. Preserve the first durable
// publication time even if a user later requests a fresh transcription.
func (a Attempt) Finish(u AttemptUpdate) {
	a.update(func(entry *traceEntry, rec *AttemptRecord, latest bool, now time.Time) bool {
		if rec.FinishedAt != nil {
			return false
		}
		rec.Outcome = sanitizeOutcome(u.Outcome)
		rec.ErrorCategory = sanitizeErrorCategory(u.ErrorCategory)
		rec.FinishedAt = &now
		if u.HasStages {
			u.Stages.Queue = rec.Stages.Queue
			rec.Stages = u.Stages.clone()
		}
		applyAttemptMetrics(rec, u.Metrics)
		// A replacement can start between a durable save and its timing callback.
		// Publication belongs to the recording, but stage metrics and outcomes
		// must still describe only the current attempt.
		tr := &entry.trace
		if a.kind == AttemptSummary {
			if latest {
				tr.Stages.Summary = rec.Stages.Summary.clone()
			}
			if tr.SummaryCompletedAt == nil {
				switch {
				case u.SummarySaved:
					tr.SummaryCompletedAt = &now
					tr.AcceptanceToSummary = UnknownStage()
					if tr.AcceptedAt != nil {
						tr.AcceptanceToSummary = ObservedDuration(now.Sub(*tr.AcceptedAt))
					}
				case latest && rec.Stages.Summary.Status == StageOmitted:
					tr.AcceptanceToSummary = OmittedStage()
				case latest:
					tr.AcceptanceToSummary = UnknownStage()
				}
			}
			return true
		}
		if u.Readable && tr.ReadableAt == nil {
			tr.ReadableAt = &now
			if tr.AcceptedAt != nil {
				tr.AcceptanceToReadable = ObservedDuration(now.Sub(*tr.AcceptedAt))
			}
		}
		if !latest {
			return true
		}
		applyTraceMetrics(tr, u.Metrics)
		summary := tr.Stages.Summary
		tr.Stages = rec.Stages.clone()
		tr.Stages.Summary = summary
		return true
	})
}

// Refine records a durable queue decision without erasing a more precise
// stage error. Optional title failures cannot undo a published summary.
func (a Attempt) Refine(outcome Outcome, category ErrorCategory, requeued bool) {
	a.update(func(entry *traceEntry, rec *AttemptRecord, latest bool, now time.Time) bool {
		if rec.Outcome == OutcomeSucceeded || rec.Outcome == OutcomeSkipped || (outcome == OutcomeFailed && (rec.Outcome == OutcomeUnavailable || rec.Outcome == OutcomeCancelled)) {
			return false
		}
		rec.Outcome = sanitizeOutcome(outcome)
		if category != ErrorNone && (rec.ErrorCategory == ErrorNone || rec.ErrorCategory == ErrorUnknown || category == ErrorLeaseLost || category == ErrorCancelled) {
			rec.ErrorCategory = sanitizeErrorCategory(category)
		}
		if latest && requeued {
			if a.kind == AttemptSummary {
				entry.summaryQueued = &now
			} else {
				entry.queuedAt = &now
			}
		}
		return true
	})
}

// Get returns the retained trace for a recording ID or trace ID.
func (t *AudioTimingTracker) Get(id string) (RecordingTrace, bool) {
	if t == nil {
		return RecordingTrace{}, false
	}
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return RecordingTrace{}, false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.now().UTC()
	t.purgeExpiredLocked(now)

	if recID, ok := t.byTraceID[trimmed]; ok {
		if entry, exists := t.entries[recID]; exists {
			return entry.trace.clone(), true
		}
	}
	if entry := t.entries[trimmed]; entry != nil {
		return entry.trace.clone(), true
	}
	opaque := OpaqueRecordingID(trimmed)
	if entry, ok := t.entries[opaque]; ok {
		return entry.trace.clone(), true
	}
	return RecordingTrace{}, false
}

// Report builds a bounded, privacy-safe operator timing report across retained
// recordings, ordered most recently updated first.
func (t *AudioTimingTracker) Report(limit int) Report {
	now := time.Now().UTC()
	if t == nil {
		return Report{
			GeneratedAt:          now,
			Scope:                ScopeServerTimingsOnly,
			FirstAttemptOutcomes: map[Outcome]int{},
			EventualOutcomes:     map[Outcome]int{},
			SummaryFirstOutcomes: map[Outcome]int{},
			SummaryFinalOutcomes: map[Outcome]int{},
			StageSummaries:       map[string]StageSummary{},
			Recordings:           []RecordingTrace{},
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	now = t.now().UTC()
	t.purgeExpiredLocked(now)

	if limit <= 0 || limit > t.maxEntries {
		limit = t.maxEntries
	}

	firstOutcomes := map[Outcome]int{}
	eventualOutcomes := map[Outcome]int{}
	summaryFirst := map[Outcome]int{}
	summaryFinal := map[Outcome]int{}

	stageKeys := []string{
		"queue",
		"preparation",
		"provider",
		"checkpoint",
		"save",
		"summary",
		"acceptance_to_readable",
		"acceptance_to_summary",
	}
	acc := make(map[string]*stageAccumulator, len(stageKeys))
	for _, k := range stageKeys {
		acc[k] = &stageAccumulator{}
	}

	recordings := make([]RecordingTrace, 0, min(limit, len(t.order)))
	for i := len(t.order) - 1; i >= 0; i-- {
		entry := t.entries[t.order[i]]
		if entry == nil {
			continue
		}
		tr := entry.trace
		firstOutcomes[tr.FirstAttemptOutcome]++
		eventualOutcomes[tr.EventualOutcome]++
		summaryFirst[tr.SummaryFirstAttemptOutcome]++
		summaryFinal[tr.SummaryEventualOutcome]++

		acc["queue"].add(tr.Stages.Queue)
		acc["preparation"].add(tr.Stages.Preparation)
		acc["provider"].add(tr.Stages.Provider)
		acc["checkpoint"].add(tr.Stages.Checkpoint)
		acc["save"].add(tr.Stages.Save)
		acc["summary"].add(tr.Stages.Summary)
		acc["acceptance_to_readable"].add(tr.AcceptanceToReadable)
		acc["acceptance_to_summary"].add(tr.AcceptanceToSummary)

		if len(recordings) < limit {
			recordings = append(recordings, tr.clone())
		}
	}

	summaries := make(map[string]StageSummary, len(stageKeys))
	for _, k := range stageKeys {
		summaries[k] = acc[k].summarize()
	}

	return Report{
		GeneratedAt: now,
		Scope:       ScopeServerTimingsOnly,
		Retention: RetentionInfo{
			MaxEntries:      t.maxEntries,
			MaxAttempts:     t.maxAttempts,
			TTLSeconds:      int64(t.ttl.Seconds()),
			RetainedEntries: len(t.entries),
			EvictedEntries:  t.evictedEntries,
			ExpiredEntries:  t.expiredEntries,
		},
		FirstAttemptOutcomes: firstOutcomes,
		EventualOutcomes:     eventualOutcomes,
		SummaryFirstOutcomes: summaryFirst,
		SummaryFinalOutcomes: summaryFinal,
		StageSummaries:       summaries,
		Recordings:           recordings,
	}
}

func (t *AudioTimingTracker) getOrCreateLocked(id string, now time.Time) *traceEntry {
	if existing, ok := t.entries[id]; ok {
		return existing
	}
	for len(t.entries) >= t.maxEntries && len(t.order) > 0 {
		oldest := t.order[0]
		t.order = t.order[1:]
		if oldEntry, ok := t.entries[oldest]; ok {
			delete(t.byTraceID, oldEntry.trace.TraceID)
			delete(t.entries, oldest)
			t.evictedEntries++
		}
	}

	traceID := uuid.NewString()
	entry := &traceEntry{
		trace: RecordingTrace{
			TraceID:                    traceID,
			RecordingID:                id,
			UpdatedAt:                  now,
			FirstAttemptOutcome:        OutcomeUnknown,
			EventualOutcome:            OutcomeUnknown,
			SummaryFirstAttemptOutcome: OutcomeUnknown,
			SummaryEventualOutcome:     OutcomeUnknown,
			AcceptanceToReadable:       UnknownStage(),
			AcceptanceToSummary:        UnknownStage(),
			Stages:                     NewUnknownStageBreakdown(),
			Attempts:                   []AttemptRecord{},
		},
		expiresAt: now.Add(t.ttl),
	}
	t.entries[id] = entry
	t.byTraceID[traceID] = id
	t.order = append(t.order, id)
	return entry
}

func (t *AudioTimingTracker) touchLocked(id string, entry *traceEntry, now time.Time) {
	entry.trace.UpdatedAt = now
	entry.expiresAt = now.Add(t.ttl)
	// Move id to the end of t.order (most recently updated).
	for i, existing := range t.order {
		if existing == id {
			if i == len(t.order)-1 {
				return
			}
			t.order = append(t.order[:i], t.order[i+1:]...)
			t.order = append(t.order, id)
			return
		}
	}
	t.order = append(t.order, id)
}

func (t *AudioTimingTracker) purgeExpiredLocked(now time.Time) {
	if len(t.order) == 0 {
		return
	}
	kept := t.order[:0]
	for _, id := range t.order {
		entry := t.entries[id]
		if entry == nil {
			continue
		}
		if !now.Before(entry.expiresAt) {
			delete(t.byTraceID, entry.trace.TraceID)
			delete(t.entries, id)
			t.expiredEntries++
			continue
		}
		kept = append(kept, id)
	}
	t.order = kept
}

func (t *AudioTimingTracker) appendAttemptLocked(entry *traceEntry, rec AttemptRecord) {
	if len(entry.trace.Attempts) >= t.maxAttempts {
		// Preserve attempt #1 (first-attempt history) when trimming if possible,
		// dropping the oldest middle attempt so first-attempt vs eventual remains clear.
		if t.maxAttempts > 1 && len(entry.trace.Attempts) > 1 {
			entry.trace.Attempts = append(entry.trace.Attempts[:1], entry.trace.Attempts[2:]...)
		} else {
			entry.trace.Attempts = entry.trace.Attempts[1:]
		}
		entry.trace.AttemptsTruncated++
	}
	entry.trace.Attempts = append(entry.trace.Attempts, rec)
}

func applyAttemptMetrics(a *AttemptRecord, m AttemptMetrics) {
	if m.SourceBytes != nil && *m.SourceBytes >= 0 {
		a.SourceBytes = cloneInt64Ptr(m.SourceBytes)
	}
	if m.SourceDurationMS != nil && *m.SourceDurationMS >= 0 {
		a.SourceDurationMS = cloneInt64Ptr(m.SourceDurationMS)
	}
	if m.ChunkCount != nil && *m.ChunkCount >= 0 {
		a.ChunkCount = cloneIntPtr(m.ChunkCount)
	}
	if m.CheckpointHits != nil && *m.CheckpointHits >= 0 {
		a.CheckpointHits = cloneIntPtr(m.CheckpointHits)
	}
	if m.CheckpointWrites != nil && *m.CheckpointWrites >= 0 {
		a.CheckpointWrites = cloneIntPtr(m.CheckpointWrites)
	}
	if m.ProviderCalls != nil && *m.ProviderCalls >= 0 {
		a.ProviderCalls = cloneIntPtr(m.ProviderCalls)
	}
	if m.OmittedRanges != nil && *m.OmittedRanges >= 0 {
		a.OmittedRanges = cloneIntPtr(m.OmittedRanges)
	}
	if m.SegmentCount != nil && *m.SegmentCount >= 0 {
		a.SegmentCount = cloneIntPtr(m.SegmentCount)
	}
}

func applyTraceMetrics(tr *RecordingTrace, m AttemptMetrics) {
	if m.SourceBytes != nil && *m.SourceBytes >= 0 {
		tr.SourceBytes = cloneInt64Ptr(m.SourceBytes)
	}
	if m.SourceDurationMS != nil && *m.SourceDurationMS >= 0 {
		tr.SourceDurationMS = cloneInt64Ptr(m.SourceDurationMS)
	}
	if m.ChunkCount != nil && *m.ChunkCount >= 0 {
		tr.ChunkCount = cloneIntPtr(m.ChunkCount)
	}
	if m.CheckpointHits != nil && *m.CheckpointHits >= 0 {
		tr.CheckpointHits = cloneIntPtr(m.CheckpointHits)
	}
	if m.CheckpointWrites != nil && *m.CheckpointWrites >= 0 {
		tr.CheckpointWrites = cloneIntPtr(m.CheckpointWrites)
	}
	if m.ProviderCalls != nil && *m.ProviderCalls >= 0 {
		tr.ProviderCalls = cloneIntPtr(m.ProviderCalls)
	}
	if m.OmittedRanges != nil && *m.OmittedRanges >= 0 {
		tr.OmittedRanges = cloneIntPtr(m.OmittedRanges)
	}
	if m.SegmentCount != nil && *m.SegmentCount >= 0 {
		tr.SegmentCount = cloneIntPtr(m.SegmentCount)
	}
}

type stageAccumulator struct {
	observed []int64
	unknown  int
	omitted  int
}

func (a *stageAccumulator) add(s StageTiming) {
	switch s.Status {
	case StageObserved:
		if s.DurationMS != nil {
			a.observed = append(a.observed, *s.DurationMS)
			return
		}
		a.unknown++
	case StageOmitted:
		a.omitted++
	default:
		a.unknown++
	}
}

func (a *stageAccumulator) summarize() StageSummary {
	out := StageSummary{
		Observed: len(a.observed),
		Unknown:  a.unknown,
		Omitted:  a.omitted,
	}
	if len(a.observed) == 0 {
		return out
	}
	vals := append([]int64(nil), a.observed...)
	sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })
	minVal := vals[0]
	maxVal := vals[len(vals)-1]
	medVal := percentileNearestRank(vals, 50)
	p95Val := percentileNearestRank(vals, 95)
	out.MinMS = &minVal
	out.MedianMS = &medVal
	out.P95MS = &p95Val
	out.MaxMS = &maxVal
	return out
}

func percentileNearestRank(sorted []int64, p int) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := (p*len(sorted) + 99) / 100
	if idx < 1 {
		idx = 1
	}
	if idx > len(sorted) {
		idx = len(sorted)
	}
	return sorted[idx-1]
}

func cloneTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

// Int64Ptr returns a pointer to v for optional numeric metrics.
func Int64Ptr(v int64) *int64 { return &v }

// IntPtr returns a pointer to v for optional integer metrics.
func IntPtr(v int) *int { return &v }
