package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/diagnostics"
)

func setupOpsTimingsRouter(h *Handler, apiKey *models.APIKey) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if apiKey != nil {
			c.Set("api_key", apiKey)
		}
		c.Next()
	})
	r.GET("/api/v1/ops/audio/timings", h.GetAudioOpsTimings)
	r.GET("/api/v1/ops/audio/timings/:id", h.GetAudioOpsTimingByID)
	return r
}

func TestGetAudioOpsTimings_Authorization(t *testing.T) {
	tracker := diagnostics.NewAudioTimingTracker(diagnostics.AudioTimingOptions{})
	id := uuid.NewString()
	tracker.RecordAccepted(id, time.Now().UTC(), diagnostics.Int64Ptr(1024))

	h := &Handler{
		AudioTimings:  tracker,
		OwnerAPIKeyID: "owner-key-id",
	}

	cases := []struct {
		name     string
		apiKey   *models.APIKey
		path     string
		wantCode int
	}{
		{name: "no api key (browser user) forbidden on list", apiKey: nil, path: "/api/v1/ops/audio/timings", wantCode: http.StatusForbidden},
		{name: "non-owner api key forbidden on list", apiKey: &models.APIKey{ID: "other-key"}, path: "/api/v1/ops/audio/timings", wantCode: http.StatusForbidden},
		{name: "non-owner api key forbidden on detail", apiKey: &models.APIKey{ID: "other-key"}, path: "/api/v1/ops/audio/timings/" + id, wantCode: http.StatusForbidden},
		{name: "owner api key allowed on list", apiKey: &models.APIKey{ID: "owner-key-id"}, path: "/api/v1/ops/audio/timings", wantCode: http.StatusOK},
		{name: "owner api key allowed on detail", apiKey: &models.APIKey{ID: "owner-key-id"}, path: "/api/v1/ops/audio/timings/" + id, wantCode: http.StatusOK},
		{name: "owner api key 404 on unknown id", apiKey: &models.APIKey{ID: "owner-key-id"}, path: "/api/v1/ops/audio/timings/" + uuid.NewString(), wantCode: http.StatusNotFound},
		{name: "owner api key 400 on invalid limit", apiKey: &models.APIKey{ID: "owner-key-id"}, path: "/api/v1/ops/audio/timings?limit=0", wantCode: http.StatusBadRequest},
		{name: "negative limit", apiKey: &models.APIKey{ID: "owner-key-id"}, path: "/api/v1/ops/audio/timings?limit=-1", wantCode: http.StatusBadRequest},
		{name: "overflowing limit", apiKey: &models.APIKey{ID: "owner-key-id"}, path: "/api/v1/ops/audio/timings?limit=9999999999999999999999999", wantCode: http.StatusBadRequest},
		{name: "owner api key 400 on non-numeric limit", apiKey: &models.APIKey{ID: "owner-key-id"}, path: "/api/v1/ops/audio/timings?limit=abc", wantCode: http.StatusBadRequest},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := setupOpsTimingsRouter(h, tc.apiKey)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			r.ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantCode, rec.Body.String())
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Fatalf("Cache-Control = %q, want no-store", got)
			}
		})
	}
}

func TestGetAudioOpsTimings_QueryLimits(t *testing.T) {
	// Retain more than the endpoint limit to exercise the HTTP clamp independently.
	const capacity = diagnostics.DefaultMaxEntries + 1
	tracker := diagnostics.NewAudioTimingTracker(diagnostics.AudioTimingOptions{MaxEntries: capacity})
	for i := 0; i < capacity; i++ {
		tracker.RecordAccepted(uuid.NewString(), time.Now(), nil)
	}
	h := &Handler{AudioTimings: tracker, OwnerAPIKeyID: "owner-key-id"}
	r := setupOpsTimingsRouter(h, &models.APIKey{ID: h.OwnerAPIKeyID})
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"", defaultOpsTimingsLimit},
		{"?limit=", defaultOpsTimingsLimit},
		{"?limit=%205%20", 5},
		{"?limit=999", diagnostics.DefaultMaxEntries},
	} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/ops/audio/timings"+tc.query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("query %q returned %d", tc.query, rec.Code)
		}
		var report diagnostics.Report
		if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if len(report.Recordings) != tc.want {
			t.Errorf("query %q returned %d recordings, want %d", tc.query, len(report.Recordings), tc.want)
		}
	}
}

func TestGetAudioOpsTimings_SyntheticReportAndPrivacy(t *testing.T) {
	now := time.Date(2026, 12, 31, 16, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	tracker := diagnostics.NewAudioTimingTracker(diagnostics.AudioTimingOptions{
		MaxEntries:  10,
		MaxAttempts: 5,
		TTL:         time.Hour,
		Now:         clock,
	})

	// 1) Successful single-file recording with summary.
	rec1 := uuid.NewString()
	tracker.RecordAccepted(rec1, now, diagnostics.Int64Ptr(512_000))
	now = now.Add(120 * time.Millisecond)
	a1 := tracker.StartAttempt(rec1, diagnostics.AttemptTranscription, time.Time{})
	now = now.Add(980 * time.Millisecond)
	s1 := diagnostics.NewUnknownStageBreakdown()
	s1.Preparation = diagnostics.ObservedMS(140)
	s1.Provider = diagnostics.ObservedMS(790)
	s1.Checkpoint = diagnostics.OmittedStage()
	s1.Save = diagnostics.ObservedMS(50)
	a1.Finish(diagnostics.AttemptUpdate{
		Stages: s1, HasStages: true, Outcome: diagnostics.OutcomeSucceeded, Readable: true,
		Metrics: diagnostics.AttemptMetrics{SourceDurationMS: diagnostics.Int64Ptr(60_000), ChunkCount: diagnostics.IntPtr(0), ProviderCalls: diagnostics.IntPtr(1), SegmentCount: diagnostics.IntPtr(14)},
	})
	tracker.RecordQueued(rec1, diagnostics.AttemptSummary, now)
	now = now.Add(80 * time.Millisecond)
	sa1 := tracker.StartAttempt(rec1, diagnostics.AttemptSummary, time.Time{})
	now = now.Add(620 * time.Millisecond)
	ss1 := diagnostics.NewUnknownStageBreakdown()
	ss1.Summary = diagnostics.ObservedMS(620)
	sa1.Finish(diagnostics.AttemptUpdate{
		Stages: ss1, HasStages: true, Outcome: diagnostics.OutcomeSucceeded, SummarySaved: true,
	})

	// 2) Save rollback failure on attempt 1, then retry succeeds on attempt 2.
	rec2 := uuid.NewString()
	tracker.RecordAccepted(rec2, now, diagnostics.Int64Ptr(12_000_000))
	now = now.Add(250 * time.Millisecond)
	a21 := tracker.StartAttempt(rec2, diagnostics.AttemptTranscription, time.Time{})
	now = now.Add(4_200 * time.Millisecond)
	s21 := diagnostics.NewUnknownStageBreakdown()
	s21.Preparation = diagnostics.ObservedMS(900)
	s21.Checkpoint = diagnostics.ObservedMS(110)
	s21.Provider = diagnostics.ObservedMS(3_000)
	s21.Save = diagnostics.ObservedMS(190)
	a21.Finish(diagnostics.AttemptUpdate{
		Stages: s21, HasStages: true, Outcome: diagnostics.OutcomeFailed, ErrorCategory: diagnostics.ErrorSave, Readable: false,
		Metrics: diagnostics.AttemptMetrics{ChunkCount: diagnostics.IntPtr(4), CheckpointHits: diagnostics.IntPtr(0), CheckpointWrites: diagnostics.IntPtr(4), ProviderCalls: diagnostics.IntPtr(4)},
	})
	tracker.RecordQueued(rec2, diagnostics.AttemptTranscription, now)
	now = now.Add(300 * time.Millisecond)
	a22 := tracker.StartAttempt(rec2, diagnostics.AttemptTranscription, time.Time{})
	now = now.Add(1_150 * time.Millisecond)
	s22 := diagnostics.NewUnknownStageBreakdown()
	s22.Preparation = diagnostics.ObservedMS(850)
	s22.Checkpoint = diagnostics.ObservedMS(120)
	s22.Provider = diagnostics.OmittedStage() // all 4 chunks resumed from checkpoints
	s22.Save = diagnostics.ObservedMS(180)
	a22.Finish(diagnostics.AttemptUpdate{
		Stages: s22, HasStages: true, Outcome: diagnostics.OutcomeSucceeded, Readable: true,
		Metrics: diagnostics.AttemptMetrics{ChunkCount: diagnostics.IntPtr(4), CheckpointHits: diagnostics.IntPtr(4), CheckpointWrites: diagnostics.IntPtr(0), ProviderCalls: diagnostics.IntPtr(0), SegmentCount: diagnostics.IntPtr(96)},
	})

	h := &Handler{AudioTimings: tracker, OwnerAPIKeyID: "owner-key-id"}
	r := setupOpsTimingsRouter(h, &models.APIKey{ID: "owner-key-id"})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/ops/audio/timings?limit=5", nil)
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var report diagnostics.Report
	if err := json.Unmarshal(rec.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if report.Scope != diagnostics.ScopeServerTimingsOnly {
		t.Fatalf("scope = %q, want %q", report.Scope, diagnostics.ScopeServerTimingsOnly)
	}
	if len(report.Recordings) != 2 {
		t.Fatalf("recordings = %d, want 2", len(report.Recordings))
	}
	if report.FirstAttemptOutcomes[diagnostics.OutcomeFailed] != 1 || report.FirstAttemptOutcomes[diagnostics.OutcomeSucceeded] != 1 {
		t.Fatalf("first_attempt_outcomes = %+v", report.FirstAttemptOutcomes)
	}
	if report.EventualOutcomes[diagnostics.OutcomeSucceeded] != 2 {
		t.Fatalf("eventual_outcomes = %+v", report.EventualOutcomes)
	}
	if report.StageSummaries["checkpoint"].Observed != 1 || report.StageSummaries["checkpoint"].Omitted != 1 {
		t.Fatalf("checkpoint summary = %+v, want observed=1 omitted=1", report.StageSummaries["checkpoint"])
	}
	if report.StageSummaries["summary"].Observed != 1 || report.StageSummaries["summary"].Unknown != 1 {
		t.Fatalf("summary stage = %+v, want observed=1 unknown=1", report.StageSummaries["summary"])
	}

	// Ensure no unexpected private keys appear in JSON.
	body := rec.Body.String()
	for _, forbiddenKey := range []string{`"filename"`, `"original_name"`, `"transcript_text"`, `"summary_text"`, `"audio_s3_key"`, `"error_message"`} {
		if strings.Contains(body, forbiddenKey) {
			t.Fatalf("timing report must not contain field %s", forbiddenKey)
		}
	}
}
