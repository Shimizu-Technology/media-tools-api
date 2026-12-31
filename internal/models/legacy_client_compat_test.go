package models

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// Synthetic response consumers mirroring the exact decoding and display behavior
// of previous clients on upstream commit a3fffc1:
// - iOS: Models.swift (AudioTranscription.displayTitle, LibraryListItem.displayTitle)
//        and ItemDetailView.swift (RenameRecordingSheet prefilled with displayTitle)
// - Android: Models.kt + MediaToolsApi.kt (AudioDetail title ?: originalName, LibraryItem.title)
// - CLI: cmd/mta/items.go (items get decodes original_name only; items list decodes title)

type legacyIOSAudioDetail struct {
	ID             string  `json:"id"`
	Title          *string `json:"title"`
	OriginalName   *string `json:"original_name"`
	Filename       *string `json:"filename"`
	Status         string  `json:"status"`
	TranscriptText *string `json:"transcript_text"`
	SummaryText    *string `json:"summary_text"`
	QualityWarning *string `json:"quality_warning"`
}

func (a legacyIOSAudioDetail) displayTitle() string {
	if a.Title != nil {
		return *a.Title
	}
	if a.OriginalName != nil {
		return *a.OriginalName
	}
	if a.Filename != nil {
		return *a.Filename
	}
	return "(Untitled Recording)"
}

type legacyIOSLibraryListItem struct {
	ID       string `json:"id"`
	ItemType string `json:"item_type"`
	Title    string `json:"title"`
	Status   string `json:"status"`
}

func (li legacyIOSLibraryListItem) displayTitle() string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(li.Title), "."))
	switch ext {
	case "aac", "caf", "m4a", "mp3", "mp4", "mov", "qta", "wav":
		without := strings.TrimSpace(strings.TrimSuffix(li.Title, filepath.Ext(li.Title)))
		if without != "" {
			return without
		}
	}
	return li.Title
}

type legacyAndroidAudioDetail struct {
	ID             string  `json:"id"`
	Title          *string `json:"title"`
	OriginalName   *string `json:"original_name"`
	Status         string  `json:"status"`
	TranscriptText string  `json:"transcript_text"`
	SummaryText    string  `json:"summary_text"`
}

func (a legacyAndroidAudioDetail) displayTitle() string {
	if a.Title != nil {
		return *a.Title
	}
	if a.OriginalName != nil {
		return *a.OriginalName
	}
	return "Untitled recording"
}

type legacyCLIAudioGet struct {
	OriginalName        string `json:"original_name"`
	TranscriptText      string `json:"transcript_text"`
	FormattedTranscript string `json:"formatted_transcript_text"`
	Status              string `json:"status"`
	SummaryText         string `json:"summary_text"`
}

func TestPreviousClientSyntheticFixturesA3FFFC1(t *testing.T) {
	fixtures := []struct {
		name           string
		audio          AudioTranscription
		wantPartialLbl bool
	}{
		{
			name: "warning only",
			audio: AudioTranscription{
				ID:             "a1111111-1111-1111-1111-111111111111",
				Filename:       "stored.m4a",
				OriginalName:   "Design review.m4a",
				Status:         "completed",
				TranscriptText: "Spoken words.",
				SummaryText:    "Summary words.",
				QualityWarning: "Omitted low-confidence speech.",
				OmittedRanges:  json.RawMessage(`[]`),
			},
			wantPartialLbl: true,
		},
		{
			name: "ranges only",
			audio: AudioTranscription{
				ID:             "a2222222-2222-2222-2222-222222222222",
				Filename:       "stored.m4a",
				OriginalName:   "Standup.m4a",
				Status:         "completed",
				TranscriptText: "Spoken words.",
				OmittedRanges:  json.RawMessage(`[{"start":15,"end":40,"reason":"silence"}]`),
			},
			wantPartialLbl: true,
		},
		{
			name: "several gaps",
			audio: AudioTranscription{
				ID:             "a3333333-3333-3333-3333-333333333333",
				Filename:       "stored.m4a",
				OriginalName:   "Client call.m4a",
				Status:         "completed",
				TranscriptText: "Spoken words.",
				SummaryText:    "Summary words.",
				QualityWarning: "Omitted 2 sections.",
				OmittedRanges:  json.RawMessage(`[{"start":10,"end":20,"reason":"silence"},{"start":80,"end":110,"reason":"low confidence"}]`),
			},
			wantPartialLbl: true,
		},
		{
			name: "zero gaps full repair",
			audio: AudioTranscription{
				ID:             "a4444444-4444-4444-4444-444444444444",
				Filename:       "stored.m4a",
				OriginalName:   "Repaired call.m4a",
				Status:         "completed",
				TranscriptText: "Complete spoken words.",
				SummaryText:    "Complete summary.",
				OmittedRanges:  json.RawMessage(`[]`),
			},
			wantPartialLbl: false,
		},
		{
			name: "retained partial after failure",
			audio: AudioTranscription{
				ID:             "a5555555-5555-5555-5555-555555555555",
				Filename:       "stored.m4a",
				OriginalName:   "Retry failed.m4a",
				Status:         "failed",
				TranscriptText: "Prior partial words.",
				QualityWarning: "Earlier partial result kept.",
				OmittedRanges:  json.RawMessage(`[{"start":45,"end":75}]`),
			},
			wantPartialLbl: true,
		},
		{
			name: "deliberate user lookalike on partial item",
			audio: AudioTranscription{
				ID:             "a6666666-6666-6666-6666-666666666666",
				Filename:       "stored.m4a",
				OriginalName:   "[Partial transcript] Demo recording.m4a",
				Status:         "completed",
				TranscriptText: "Spoken words.",
				OmittedRanges:  json.RawMessage(`[{"start":1,"end":5}]`),
			},
			wantPartialLbl: true,
		},
	}

	for _, fx := range fixtures {
		t.Run(fx.name, func(t *testing.T) {
			raw, err := json.Marshal(fx.audio)
			if err != nil {
				t.Fatalf("marshal audio fixture: %v", err)
			}

			// 1. Previous iOS detail consumer
			var iosDetail legacyIOSAudioDetail
			if err := json.Unmarshal(raw, &iosDetail); err != nil {
				t.Fatalf("legacy iOS detail unmarshal: %v", err)
			}
			iosDisplayed := iosDetail.displayTitle()
			if fx.wantPartialLbl {
				if !strings.Contains(iosDisplayed, PartialDisplayVisibleLabel) {
					t.Fatalf("legacy iOS detail missing visible warning: %q", iosDisplayed)
				}
				// Simulate legacy iOS RenameRecordingSheet echo -> server strips at most one server decoration.
				cleaned, stripped := StripServerPartialDecoration(iosDisplayed)
				if !stripped || cleaned != fx.audio.OriginalName {
					t.Fatalf("legacy iOS rename echo = (%q, %v), want (%q, true)", cleaned, stripped, fx.audio.OriginalName)
				}
			} else if iosDisplayed != fx.audio.OriginalName {
				t.Fatalf("legacy iOS complete detail title = %q, want %q", iosDisplayed, fx.audio.OriginalName)
			}

			// 2. Previous Android detail consumer
			var androidDetail legacyAndroidAudioDetail
			if err := json.Unmarshal(raw, &androidDetail); err != nil {
				t.Fatalf("legacy Android detail unmarshal: %v", err)
			}
			androidDisplayed := androidDetail.displayTitle()
			if fx.wantPartialLbl && !strings.Contains(androidDisplayed, PartialDisplayVisibleLabel) {
				t.Fatalf("legacy Android detail missing visible warning: %q", androidDisplayed)
			}
			if !fx.wantPartialLbl && androidDisplayed != fx.audio.OriginalName {
				t.Fatalf("legacy Android complete detail title = %q, want %q", androidDisplayed, fx.audio.OriginalName)
			}

			// 3. Previous CLI `items get` / `sync` consumer (reads original_name only)
			var cliGet legacyCLIAudioGet
			if err := json.Unmarshal(raw, &cliGet); err != nil {
				t.Fatalf("legacy CLI get unmarshal: %v", err)
			}
			if cliGet.OriginalName != fx.audio.OriginalName {
				t.Fatalf("legacy CLI original_name mutated: %q != %q", cliGet.OriginalName, fx.audio.OriginalName)
			}
			if cliGet.TranscriptText != fx.audio.TranscriptText {
				t.Fatalf("legacy CLI transcript mutated: %q != %q", cliGet.TranscriptText, fx.audio.TranscriptText)
			}
			if cliGet.SummaryText != fx.audio.SummaryText {
				t.Fatalf("legacy CLI summary mutated: %q != %q", cliGet.SummaryText, fx.audio.SummaryText)
			}

			// 4. Previous iOS LibraryListItem consumer (strips .m4a extension while preserving warning prefix)
			li := LibraryItem{
				ID:             fx.audio.ID,
				ItemType:       "audio",
				Title:          fx.audio.OriginalName,
				Status:         fx.audio.Status,
				QualityWarning: fx.audio.QualityWarning,
				OmittedRanges:  fx.audio.OmittedRanges,
			}
			li.ApplyAudioCoverage()
			liRaw, err := json.Marshal(li)
			if err != nil {
				t.Fatalf("marshal library item: %v", err)
			}
			var iosRow legacyIOSLibraryListItem
			if err := json.Unmarshal(liRaw, &iosRow); err != nil {
				t.Fatalf("legacy iOS library unmarshal: %v", err)
			}
			rowDisplayed := iosRow.displayTitle()
			if fx.wantPartialLbl && !strings.Contains(rowDisplayed, PartialDisplayVisibleLabel) {
				t.Fatalf("legacy iOS library row missing visible warning after extension strip: %q", rowDisplayed)
			}
			if strings.HasSuffix(rowDisplayed, ".m4a") {
				t.Fatalf("expected legacy iOS library row to strip .m4a extension, got %q", rowDisplayed)
			}
		})
	}
}

// The previous iOS export sheet builds local files from displayTitle. Its
// filenames and headings include the warning but the raw text does not.
func TestLegacyIOSExportUsesDisplayTitle(t *testing.T) {
	item := AudioTranscription{OriginalName: "Project/Review", QualityWarning: "Gap", TranscriptText: "Original words"}
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	var detail legacyIOSAudioDetail
	if err := json.Unmarshal(raw, &detail); err != nil {
		t.Fatal(err)
	}
	title := detail.displayTitle()
	filename := strings.Map(func(r rune) rune {
		if strings.ContainsRune("/\\:?%*|\"<>", r) {
			return '-'
		}
		return r
	}, title)
	if filename != partialDisplayTaggedLabel+" Project-Review" || title != partialDisplayTaggedLabel+" Project/Review" {
		t.Fatalf("unexpected legacy filename %q or export title %q", filename, title)
	}
	if detail.TranscriptText == nil || *detail.TranscriptText != item.TranscriptText || detail.OriginalName == nil || *detail.OriginalName != item.OriginalName {
		t.Fatal("export changed canonical title or transcript")
	}
}
