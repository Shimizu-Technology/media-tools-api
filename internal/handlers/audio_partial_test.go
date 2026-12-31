package handlers

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

func strPtr(s string) *string { return &s }

func TestResolveAudioRenameName(t *testing.T) {
	decorated := models.DecoratePartialDisplayTitle("Board meeting")
	longCanonical := strings.Repeat("a", 495)
	longDecorated := models.DecoratePartialDisplayTitle(longCanonical)

	tests := []struct {
		name        string
		req         models.RenameAudioTranscriptionRequest
		wantName    string
		wantErrCode string
	}{
		{
			name:     "legacy text before warning",
			req:      models.RenameAudioTranscriptionRequest{Name: "Call with Bob " + decorated},
			wantName: "Call with Bob Board meeting",
		}, {
			name:     "visible warning deleted",
			req:      models.RenameAudioTranscriptionRequest{Name: "\u2060\u200C\u2060 Meeting"},
			wantName: "Meeting",
		}, {
			name:     "legacy edited label retains typed words",
			req:      models.RenameAudioTranscriptionRequest{Name: "\u2060\u200CNotes\u200C\u2060 Meeting"},
			wantName: "Notes Meeting",
		}, {
			name:     "Unicode title at database character limit",
			req:      models.RenameAudioTranscriptionRequest{CanonicalName: strPtr(strings.Repeat("会", 500))},
			wantName: strings.Repeat("会", 500),
		}, {
			name:        "legacy title over database character limit",
			req:         models.RenameAudioTranscriptionRequest{Name: models.DecoratePartialDisplayTitle(strings.Repeat("会", 501))},
			wantErrCode: "invalid_name",
		}, {
			name:     "legacy echo strips server decoration",
			req:      models.RenameAudioTranscriptionRequest{Name: decorated},
			wantName: "Board meeting",
		},
		{
			name:     "legacy appended edit strips server decoration",
			req:      models.RenameAudioTranscriptionRequest{Name: decorated + " — Q4"},
			wantName: "Board meeting — Q4",
		},
		{
			name:     "legacy replace all keeps new title",
			req:      models.RenameAudioTranscriptionRequest{Name: "Fresh title"},
			wantName: "Fresh title",
		},
		{
			name:     "legacy deliberate lookalike preserved",
			req:      models.RenameAudioTranscriptionRequest{Name: "[Partial transcript] Board meeting"},
			wantName: "[Partial transcript] Board meeting",
		},
		{
			name:     "legacy deliberate exact warning preserved",
			req:      models.RenameAudioTranscriptionRequest{Name: "[Partial transcript]"},
			wantName: "[Partial transcript]",
		},
		{
			name:     "legacy double warning keeps user prefix",
			req:      models.RenameAudioTranscriptionRequest{Name: models.DecoratePartialDisplayTitle("[Partial transcript] Notes")},
			wantName: "[Partial transcript] Notes",
		},
		{
			name:     "legacy stale cached label after repair still stripped",
			req:      models.RenameAudioTranscriptionRequest{Name: models.DecoratePartialDisplayTitle("Repaired meeting") + " v2"},
			wantName: "Repaired meeting v2",
		},
		{
			name:     "legacy long 495-char title with server decoration succeeds",
			req:      models.RenameAudioTranscriptionRequest{Name: longDecorated},
			wantName: longCanonical,
		},
		{
			name:        "legacy decoration only rejected as invalid_name",
			req:         models.RenameAudioTranscriptionRequest{Name: strings.TrimSpace(models.DecoratePartialDisplayTitle("x"))[:len(models.DecoratePartialDisplayTitle("x"))-2]},
			wantErrCode: "invalid_name",
		},
		{
			name:     "explicit canonical_name stored verbatim even with lookalike",
			req:      models.RenameAudioTranscriptionRequest{Name: "[Partial transcript] Ignored", CanonicalName: strPtr("[Partial transcript] Exact")},
			wantName: "[Partial transcript] Exact",
		},
		{
			name:     "explicit canonical_name handles unicode",
			req:      models.RenameAudioTranscriptionRequest{CanonicalName: strPtr("会議メモ — Guam café")},
			wantName: "会議メモ — Guam café",
		},
		{
			name:        "explicit empty canonical_name rejected",
			req:         models.RenameAudioTranscriptionRequest{Name: "Fallback", CanonicalName: strPtr("   ")},
			wantErrCode: "invalid_name",
		},
		{
			name:        "empty request rejected",
			req:         models.RenameAudioTranscriptionRequest{},
			wantErrCode: "invalid_request",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, errCode, _ := resolveAudioRenameName(tt.req)
			if errCode != tt.wantErrCode {
				t.Fatalf("errCode = %q, want %q (name=%q)", errCode, tt.wantErrCode, got)
			}
			if got != tt.wantName {
				t.Fatalf("name = %q, want %q", got, tt.wantName)
			}
		})
	}
}

func TestMarkdownExportPartialCoverageNotices(t *testing.T) {
	createdAt := time.Date(2026, 12, 31, 14, 30, 0, 0, time.UTC)

	t.Run("partial with exact ranges warns before summary and preserves words", func(t *testing.T) {
		item := &models.AudioTranscription{
			ID:             "77777777-7777-7777-7777-777777777777",
			OriginalName:   "Weekly Sync.m4a",
			Duration:       320,
			Language:       "en",
			WordCount:      42,
			Status:         "completed",
			TranscriptText: "Exact original spoken words.",
			SummaryText:    "Summary of available speech.",
			QualityWarning: "Recovered usable speech.\r\nOmitted 2 sections.",
			OmittedRanges:  json.RawMessage(`[{"start":12.5,"end":45,"reason":"silence"},{"start":130,"end":160,"reason":"low confidence"}]`),
			CreatedAt:      createdAt,
		}
		md := buildMarkdownExportWithSource(item, "readable", "https://web.example")

		if !strings.HasPrefix(md, "# Weekly Sync.m4a\n") {
			t.Fatalf("expected canonical heading without decoration, got prefix: %q", md[:min(60, len(md))])
		}
		warnIdx := strings.Index(md, "> **Partial transcript warning:**")
		summaryIdx := strings.Index(md, "## Summary")
		transcriptIdx := strings.Index(md, "## Full Transcript")
		if warnIdx < 0 || summaryIdx < 0 || transcriptIdx < 0 || !(warnIdx < summaryIdx && summaryIdx < transcriptIdx) {
			t.Fatalf("expected warning before summary and transcript, got:\n%s", md)
		}
		if !strings.Contains(md, "0:12–0:45 (silence)") || !strings.Contains(md, "2:10–2:40 (low confidence)") {
			t.Fatalf("expected formatted missing ranges in markdown export:\n%s", md)
		}
		const link = "https://web.example/app/items/audio/77777777-7777-7777-7777-777777777777"
		if !strings.Contains(md, "\n> Omitted 2 sections.") || !strings.Contains(md, "]("+link+"?t=12.5)") || !strings.Contains(md, "]("+link+"?t=130)") || !strings.Contains(md, "]("+link+")") {
			t.Fatalf("expected web detail path in markdown export:\n%s", md)
		}
		if !strings.Contains(md, "Exact original spoken words.") || !strings.Contains(md, "Summary of available speech.") {
			t.Fatalf("expected source words and summary untouched:\n%s", md)
		}
		// Raw plain-text transcript stays untouched.
		if raw := audioTranscriptText(item, "original"); raw != "Exact original spoken words." {
			t.Fatalf("raw transcript mutated: %q", raw)
		}
	})

	t.Run("partial warning only states timecodes unavailable", func(t *testing.T) {
		item := &models.AudioTranscription{
			ID:             "88888888-8888-8888-8888-888888888888",
			OriginalName:   "Old recording.m4a",
			Status:         "completed",
			TranscriptText: "Spoken text.",
			QualityWarning: "Some audio was skipped.",
			OmittedRanges:  json.RawMessage(`[]`),
			CreatedAt:      createdAt,
		}
		md := buildMarkdownExportWithSource(item, "readable", "https://web.example")
		if !strings.Contains(md, "Exact missing time ranges are not available") {
			t.Fatalf("expected honest no-timecodes fallback:\n%s", md)
		}
	})

	t.Run("complete recording omits partial warning", func(t *testing.T) {
		item := &models.AudioTranscription{
			ID:             "99999999-9999-9999-9999-999999999999",
			OriginalName:   "Complete call.m4a",
			Status:         "completed",
			TranscriptText: "All speech present.",
			OmittedRanges:  json.RawMessage(`[]`),
			CreatedAt:      createdAt,
		}
		md := buildMarkdownExportWithSource(item, "readable", "https://web.example")
		if strings.Contains(md, "Partial transcript warning") {
			t.Fatalf("did not expect partial warning on complete export:\n%s", md)
		}
	})
}

func TestExportWebOrigin(t *testing.T) {
	if got := ExportWebOrigin([]string{"*", "https://*.example", "http://localhost:5173", "https://web.example/", "https://other.example"}); got != "https://web.example" {
		t.Fatal(got)
	}
	if got := ExportWebOrigin([]string{"http://localhost:5173"}); got != "http://localhost:5173" {
		t.Fatal(got)
	}
	if got := ExportWebOrigin([]string{"invalid", "https://example.test/files"}); got != "" {
		t.Fatal(got)
	}
}
