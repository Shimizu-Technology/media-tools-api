package models

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestBuildTranscriptCoverageFixtures(t *testing.T) {
	tests := []struct {
		name           string
		status         string
		qualityWarning string
		omittedRaw     json.RawMessage
		wantStatus     string
		wantPartial    bool
		wantCount      int
		wantWarning    bool
	}{
		{
			name:           "warning only",
			status:         "completed",
			qualityWarning: "Recovered the usable speech, but omitted 1 section.",
			omittedRaw:     json.RawMessage(`[]`),
			wantStatus:     "partial",
			wantPartial:    true,
			wantCount:      0,
			wantWarning:    true,
		},
		{
			name:           "ranges only",
			status:         "completed",
			qualityWarning: "",
			omittedRaw:     json.RawMessage(`[{"start":12.5,"end":45.0,"reason":"silence"}]`),
			wantStatus:     "partial",
			wantPartial:    true,
			wantCount:      1,
			wantWarning:    true,
		},
		{
			name:           "several gaps",
			status:         "completed",
			qualityWarning: "Omitted 3 sections.",
			omittedRaw:     json.RawMessage(`[{"start":10,"end":25,"reason":"silence"},{"start":120,"end":185.5,"reason":"low confidence"},{"start":300,"end":340}]`),
			wantStatus:     "partial",
			wantPartial:    true,
			wantCount:      3,
			wantWarning:    true,
		},
		{
			name:           "zero gaps full repair",
			status:         "completed",
			qualityWarning: "",
			omittedRaw:     json.RawMessage(`[]`),
			wantStatus:     "complete",
			wantPartial:    false,
			wantCount:      0,
			wantWarning:    false,
		},
		{
			name:           "retained partial after failure",
			status:         "failed",
			qualityWarning: "Earlier partial transcript kept after retry failed.",
			omittedRaw:     json.RawMessage(`[{"start":60,"end":90,"reason":"low confidence"}]`),
			wantStatus:     "partial",
			wantPartial:    true,
			wantCount:      1,
			wantWarning:    true,
		},
		{
			name:           "pending without partial evidence",
			status:         "pending",
			qualityWarning: "",
			omittedRaw:     nil,
			wantStatus:     "unknown",
			wantPartial:    false,
			wantCount:      0,
			wantWarning:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cov := BuildTranscriptCoverage("11111111-1111-1111-1111-111111111111", tt.status, tt.qualityWarning, tt.omittedRaw)
			if cov.Status != tt.wantStatus {
				t.Fatalf("status = %q, want %q", cov.Status, tt.wantStatus)
			}
			if cov.IsPartial != tt.wantPartial {
				t.Fatalf("is_partial = %v, want %v", cov.IsPartial, tt.wantPartial)
			}
			if cov.MissingCount != tt.wantCount || len(cov.MissingRanges) != tt.wantCount {
				t.Fatalf("missing count = %d (len %d), want %d", cov.MissingCount, len(cov.MissingRanges), tt.wantCount)
			}
			if tt.wantWarning && strings.TrimSpace(cov.Warning) == "" {
				t.Fatalf("expected non-empty warning")
			}
			if !tt.wantWarning && cov.Warning != "" {
				t.Fatalf("expected empty warning, got %q", cov.Warning)
			}
			if cov.DetailPath != "/app/items/audio/11111111-1111-1111-1111-111111111111" {
				t.Fatalf("detail_path = %q", cov.DetailPath)
			}
		})
	}
}

func TestAudioTranscriptionMarshalJSONAndWebhookCoverage(t *testing.T) {
	at := &AudioTranscription{
		ID:             "22222222-2222-2222-2222-222222222222",
		Filename:       "rec.m4a",
		OriginalName:   "Board sync.m4a",
		Status:         "completed",
		Duration:       0, // no duration/playback fixture
		TranscriptText: "Exact spoken words stay untouched.",
		SummaryText:    "Exact summary text stays untouched.",
		QualityWarning: "Omitted 1 section.",
		OmittedRanges:  json.RawMessage(`[{"start":30,"end":45,"reason":"silence"}]`),
		CreatedAt:      time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC),
	}

	payload := WebhookPayload{
		Event:     "audio.completed",
		Data:      at,
		Timestamp: time.Date(2026, 12, 31, 10, 1, 0, 0, time.UTC),
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal webhook payload: %v", err)
	}

	var decoded struct {
		Event string `json:"event"`
		Data  struct {
			ID             string              `json:"id"`
			Title          string              `json:"title"`
			OriginalName   string              `json:"original_name"`
			TranscriptText string              `json:"transcript_text"`
			SummaryText    string              `json:"summary_text"`
			Status         string              `json:"status"`
			Coverage       *TranscriptCoverage `json:"coverage"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal webhook payload: %v", err)
	}

	if decoded.Data.OriginalName != "Board sync.m4a" {
		t.Fatalf("original_name mutated: %q", decoded.Data.OriginalName)
	}
	if decoded.Data.TranscriptText != "Exact spoken words stay untouched." {
		t.Fatalf("transcript_text mutated: %q", decoded.Data.TranscriptText)
	}
	if decoded.Data.SummaryText != "Exact summary text stays untouched." {
		t.Fatalf("summary_text mutated: %q", decoded.Data.SummaryText)
	}
	if decoded.Data.Status != "completed" {
		t.Fatalf("status mutated: %q", decoded.Data.Status)
	}
	if !strings.Contains(decoded.Data.Title, PartialDisplayVisibleLabel) {
		t.Fatalf("expected compatibility title to contain %q, got %q", PartialDisplayVisibleLabel, decoded.Data.Title)
	}
	if decoded.Data.Coverage == nil || !decoded.Data.Coverage.IsPartial || decoded.Data.Coverage.MissingCount != 1 {
		t.Fatalf("unexpected webhook coverage: %+v", decoded.Data.Coverage)
	}

	// Complete / repaired recording omits compatibility title and sets coverage.status=complete.
	repaired := AudioTranscription{
		ID:             "33333333-3333-3333-3333-333333333333",
		Filename:       "rec.m4a",
		OriginalName:   "Board sync.m4a",
		Status:         "completed",
		TranscriptText: "Full speech.",
		OmittedRanges:  json.RawMessage(`[]`),
	}
	repairedBytes, err := json.Marshal(repaired)
	if err != nil {
		t.Fatalf("marshal repaired audio: %v", err)
	}
	var repairedMap map[string]any
	if err := json.Unmarshal(repairedBytes, &repairedMap); err != nil {
		t.Fatalf("unmarshal repaired audio: %v", err)
	}
	if _, hasTitle := repairedMap["title"]; hasTitle {
		t.Fatalf("expected complete audio to omit compatibility title, got %v", repairedMap["title"])
	}
}

func TestStripServerPartialDecorationEdgeCases(t *testing.T) {
	decorated := DecoratePartialDisplayTitle("Weekly Standup")

	tests := []struct {
		name         string
		input        string
		want         string
		wantStripped bool
	}{
		{
			name:         "no-op echo",
			input:        decorated,
			want:         "Weekly Standup",
			wantStripped: true,
		},
		{
			name:         "appended edit",
			input:        decorated + " (Q4)",
			want:         "Weekly Standup (Q4)",
			wantStripped: true,
		},
		{
			name:         "replace all",
			input:        "Quarterly Planning",
			want:         "Quarterly Planning",
			wantStripped: false,
		},
		{
			name:         "deliberate lookalike prefix not stripped",
			input:        "[Partial transcript] Weekly Standup",
			want:         "[Partial transcript] Weekly Standup",
			wantStripped: false,
		},
		{
			name:         "deliberate lookalike identical to visible warning not stripped",
			input:        "[Partial transcript]",
			want:         "[Partial transcript]",
			wantStripped: false,
		},
		{
			name:         "double warning preserves user prefix",
			input:        DecoratePartialDisplayTitle("[Partial transcript] Weekly Standup"),
			want:         "[Partial transcript] Weekly Standup",
			wantStripped: true,
		},
		{
			name:         "double decorated strips at most one",
			input:        DecoratePartialDisplayTitle(decorated),
			want:         decorated,
			wantStripped: true,
		},
		{
			name:         "unicode preserved",
			input:        DecoratePartialDisplayTitle("会議メモ — Guam café 2026"),
			want:         "会議メモ — Guam café 2026",
			wantStripped: true,
		},
		{
			name:         "only server prefix yields empty string",
			input:        partialDisplayTaggedLabel + "   ",
			want:         "",
			wantStripped: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, stripped := StripServerPartialDecoration(tt.input)
			if got != tt.want || stripped != tt.wantStripped {
				t.Fatalf("StripServerPartialDecoration(%q) = (%q, %v), want (%q, %v)", tt.input, got, stripped, tt.want, tt.wantStripped)
			}
		})
	}
}

func TestLibraryAndCollectionItemApplyAudioCoverage(t *testing.T) {
	li := LibraryItem{
		ID:            "44444444-4444-4444-4444-444444444444",
		ItemType:      "audio",
		Title:         "Client call.m4a",
		Status:        "completed",
		OmittedRanges: json.RawMessage(`[{"start":5,"end":20,"reason":"silence"}]`),
	}
	li.ApplyAudioCoverage()
	if li.CanonicalTitle != "Client call.m4a" {
		t.Fatalf("CanonicalTitle = %q, want Client call.m4a", li.CanonicalTitle)
	}
	if !strings.Contains(li.Title, PartialDisplayVisibleLabel) {
		t.Fatalf("LibraryItem.Title missing partial label: %q", li.Title)
	}
	if li.Coverage == nil || !li.Coverage.IsPartial || li.Coverage.MissingCount != 1 {
		t.Fatalf("unexpected LibraryItem coverage: %+v", li.Coverage)
	}

	// Non-audio library item is untouched.
	video := LibraryItem{ID: "55555555-5555-5555-5555-555555555555", ItemType: "youtube", Title: "Talk", Status: "completed"}
	video.ApplyAudioCoverage()
	if video.Title != "Talk" || video.Coverage != nil {
		t.Fatalf("non-audio LibraryItem was modified: %+v", video)
	}

	// CollectionItem audio partial decoration.
	ci := CollectionItem{
		ID:         "66666666-6666-6666-6666-666666666666",
		ItemType:   "audio",
		ItemID:     "44444444-4444-4444-4444-444444444444",
		ItemTitle:  "Client call.m4a",
		ItemStatus: "completed",
	}
	ci.ApplyAudioCoverage("Omitted 1 section.", json.RawMessage(`[{"start":5,"end":20}]`), true)
	if ci.CanonicalTitle != "Client call.m4a" {
		t.Fatalf("CollectionItem.CanonicalTitle = %q", ci.CanonicalTitle)
	}
	if !strings.Contains(ci.ItemTitle, PartialDisplayVisibleLabel) {
		t.Fatalf("CollectionItem.ItemTitle missing partial label: %q", ci.ItemTitle)
	}
	if ci.Coverage == nil || !ci.Coverage.IsPartial {
		t.Fatalf("unexpected CollectionItem coverage: %+v", ci.Coverage)
	}
}

// A failed retry that kept a complete earlier transcript reports "complete"
// in Library and Collection rows, matching the detail response (#150). A
// failure with no words stays "unknown".
func TestListRowsReportKeptTranscriptCoverage(t *testing.T) {
	kept := LibraryItem{ID: "a1", ItemType: "audio", Status: "failed", AudioStatus: "failed", WordCount: 120}
	kept.ApplyAudioCoverage()
	if kept.Coverage == nil || kept.Coverage.Status != "complete" {
		t.Fatalf("kept library coverage = %+v, want complete", kept.Coverage)
	}
	empty := LibraryItem{ID: "a2", ItemType: "audio", Status: "failed", AudioStatus: "failed"}
	empty.ApplyAudioCoverage()
	if empty.Coverage == nil || empty.Coverage.Status != "unknown" {
		t.Fatalf("empty library coverage = %+v, want unknown", empty.Coverage)
	}

	keptItem := CollectionItem{ID: "c1", ItemType: "audio", ItemID: "a1", ItemStatus: "failed"}
	keptItem.ApplyAudioCoverage("", nil, true)
	if keptItem.Coverage == nil || keptItem.Coverage.Status != "complete" {
		t.Fatalf("kept collection coverage = %+v, want complete", keptItem.Coverage)
	}
	emptyItem := CollectionItem{ID: "c2", ItemType: "audio", ItemID: "a2", ItemStatus: "failed"}
	emptyItem.ApplyAudioCoverage("", nil, false)
	if emptyItem.Coverage == nil || emptyItem.Coverage.Status != "unknown" {
		t.Fatalf("empty collection coverage = %+v, want unknown", emptyItem.Coverage)
	}
}
