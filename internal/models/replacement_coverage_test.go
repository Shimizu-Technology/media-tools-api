package models

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestEvaluateAudioReplacementCoverage(t *testing.T) {
	tests := []struct {
		name         string
		prior        ReplacementCoverageSnapshot
		candidate    ReplacementCoverageSnapshot
		wantAccepted bool
		wantContains string
	}{
		{
			name:         "first complete transcript publishes",
			prior:        ReplacementCoverageSnapshot{},
			candidate:    ReplacementCoverageSnapshot{TranscriptText: "Hello world.", WordCount: 2},
			wantAccepted: true,
		},
		{
			name:  "first partial transcript publishes with visible gaps",
			prior: ReplacementCoverageSnapshot{},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "Hello world.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":20,"reason":"silence"}]`),
			},
			wantAccepted: true,
		},
		{
			name:         "complete to complete replacement accepted",
			prior:        ReplacementCoverageSnapshot{TranscriptText: "Earlier complete words.", WordCount: 3},
			candidate:    ReplacementCoverageSnapshot{TranscriptText: "Updated complete words.", WordCount: 3},
			wantAccepted: true,
		},
		{
			name: "partial to complete full repair accepted",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Earlier partial words.",
				WordCount:      3,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":30,"reason":"silence"}]`),
			},
			candidate:    ReplacementCoverageSnapshot{TranscriptText: "Full repaired words.", WordCount: 3},
			wantAccepted: true,
		},
		{
			name: "partial to narrower subset partial accepted",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Earlier partial words.",
				WordCount:      3,
				QualityWarning: "Omitted 2 sections.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":30},{"start":60,"end":90}]`),
			},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "Better partial words.",
				WordCount:      3,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":65,"end":85}]`),
			},
			wantAccepted: true,
		},
		{
			name: "partial to identical gaps accepted",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Earlier partial words.",
				WordCount:      3,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":30}]`),
			},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "Retranscribed partial words.",
				WordCount:      3,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":30}]`),
			},
			wantAccepted: true,
		},
		{
			name:  "complete to partial rejected",
			prior: ReplacementCoverageSnapshot{TranscriptText: "Full earlier meeting.", WordCount: 3},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "Partial retry.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":30,"end":60,"reason":"low confidence"}]`),
			},
			wantAccepted: false,
			wantContains: "0:30–1:00",
		},
		{
			name: "shifted gap rejected even with same total missing length",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Earlier partial.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":20}]`),
			},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "Shifted partial.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":15,"end":25}]`),
			},
			wantAccepted: false,
			wantContains: "0:20–0:25",
		},
		{
			name: "repaired large gap but introduced new small gap rejected",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Earlier partial.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":50}]`),
			},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "Mostly repaired.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":70,"end":75}]`),
			},
			wantAccepted: false,
			wantContains: "1:10–1:15",
		},
		{
			name: "expanded gap rejected",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Earlier partial.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":20,"end":30}]`),
			},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "Worse partial.",
				WordCount:      2,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":15,"end":35}]`),
			},
			wantAccepted: false,
			wantContains: "0:15–0:20, 0:30–0:35",
		},
		{
			name:  "uncertain candidate with warning only and no ranges rejected",
			prior: ReplacementCoverageSnapshot{TranscriptText: "Earlier words.", WordCount: 2},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "New words.",
				WordCount:      2,
				QualityWarning: "Some speech was skipped.",
				OmittedRanges:  json.RawMessage(`[]`),
			},
			wantAccepted: false,
			wantContains: "uncertain coverage",
		},
		{
			name:  "uncertain candidate with malformed omitted ranges rejected",
			prior: ReplacementCoverageSnapshot{TranscriptText: "Earlier words.", WordCount: 2},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "New words.",
				WordCount:      2,
				OmittedRanges:  json.RawMessage(`not-json`),
			},
			wantAccepted: false,
			wantContains: "uncertain coverage",
		},
		{
			name:  "uncertain candidate with inverted omitted range rejected",
			prior: ReplacementCoverageSnapshot{TranscriptText: "Earlier words.", WordCount: 2},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "New words.",
				WordCount:      2,
				OmittedRanges:  json.RawMessage(`[{"start":30,"end":20}]`),
			},
			wantAccepted: false,
			wantContains: "uncertain coverage",
		},
		{
			name: "warning-only prior cannot accept still-partial candidate",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Legacy partial words.",
				WordCount:      3,
				QualityWarning: "Some speech missing.",
				OmittedRanges:  json.RawMessage(`[]`),
			},
			candidate: ReplacementCoverageSnapshot{
				TranscriptText: "New partial words.",
				WordCount:      3,
				QualityWarning: "Omitted 1 section.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":20}]`),
			},
			wantAccepted: false,
			wantContains: "earlier transcript did not have exact missing time ranges",
		},
		{
			name: "warning-only prior accepts complete candidate",
			prior: ReplacementCoverageSnapshot{
				TranscriptText: "Legacy partial words.",
				WordCount:      3,
				QualityWarning: "Some speech missing.",
				OmittedRanges:  json.RawMessage(`[]`),
			},
			candidate:    ReplacementCoverageSnapshot{TranscriptText: "Full repaired words.", WordCount: 3},
			wantAccepted: true,
		},
		{
			name:         "empty candidate rejected",
			prior:        ReplacementCoverageSnapshot{TranscriptText: "Earlier words.", WordCount: 2},
			candidate:    ReplacementCoverageSnapshot{TranscriptText: "   ", WordCount: 0},
			wantAccepted: false,
			wantContains: "no usable speech",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := EvaluateAudioReplacementCoverage(tt.prior, tt.candidate)
			if got.Accepted != tt.wantAccepted {
				t.Fatalf("Accepted = %v, want %v (reason=%q)", got.Accepted, tt.wantAccepted, got.Reason)
			}
			if !tt.wantAccepted && strings.TrimSpace(got.Reason) == "" {
				t.Fatal("expected non-empty rejection reason")
			}
			if tt.wantContains != "" && !strings.Contains(got.Reason, tt.wantContains) {
				t.Fatalf("reason = %q, want substring %q", got.Reason, tt.wantContains)
			}
		})
	}
}

func TestHasUsableTranscript(t *testing.T) {
	words := "Earlier verified words."
	for _, tc := range []struct {
		name string
		at   *AudioTranscription
		want bool
	}{
		{"nil", nil, false},
		{"completed", &AudioTranscription{Status: "completed", TranscriptText: words}, true},
		{"failed retry kept words", &AudioTranscription{Status: "failed", TranscriptText: words}, true},
		{"active retry", &AudioTranscription{Status: "processing", TranscriptText: words}, false},
		{"queued retry", &AudioTranscription{Status: "pending", TranscriptText: words}, false},
		{"failed first attempt", &AudioTranscription{Status: "failed"}, false},
		{"whitespace only", &AudioTranscription{Status: "completed", TranscriptText: " \n\t"}, false},
	} {
		if got := tc.at.HasUsableTranscript(); got != tc.want {
			t.Errorf("%s: HasUsableTranscript() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestEffectiveCoverageReportsKeptTranscript(t *testing.T) {
	kept := AudioTranscription{ID: "a1", Status: "failed", TranscriptText: "Earlier complete words.", OmittedRanges: json.RawMessage(`[]`)}
	if got := kept.EffectiveCoverage(); got.Status != "complete" || got.IsPartial {
		t.Fatalf("kept complete transcript coverage = %+v, want complete", got)
	}
	keptPartial := kept
	keptPartial.OmittedRanges = json.RawMessage(`[{"start":45,"end":70,"reason":"silence"}]`)
	if got := keptPartial.EffectiveCoverage(); got.Status != "partial" || got.MissingCount != 1 {
		t.Fatalf("kept partial transcript coverage = %+v, want partial with one gap", got)
	}
	firstFailure := AudioTranscription{ID: "a2", Status: "failed"}
	if got := firstFailure.EffectiveCoverage(); got.Status != "unknown" {
		t.Fatalf("first failure coverage = %+v, want unknown", got)
	}
}
