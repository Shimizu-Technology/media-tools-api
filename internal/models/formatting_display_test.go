package models

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAudioTranscriptionRetiresObsoleteFormattingCapSkipMessageInJSON(t *testing.T) {
	raw := AudioTranscription{
		ID:               "audio-legacy-skip",
		Status:           "completed",
		TranscriptText:   "Original spoken words remain intact.",
		FormattingStatus: "skipped",
		FormattingError:  "Skipped: monthly AI limit reached; try again next month. The original transcript is available.",
	}

	encoded, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}

	if got := decoded["formatting_status"]; got != "skipped" {
		t.Fatalf("formatting_status = %v, want skipped", got)
	}
	msg, _ := decoded["formatting_error_message"].(string)
	if strings.Contains(strings.ToLower(msg), "next month") {
		t.Fatalf("obsolete wait-a-month message leaked into JSON: %q", msg)
	}
	if msg != LegacyFormattingCapSkipMessage {
		t.Fatalf("formatting_error_message = %q, want %q", msg, LegacyFormattingCapSkipMessage)
	}
	// Original struct must remain unmutated (no silent backfill).
	if !strings.Contains(raw.FormattingError, "next month") {
		t.Fatalf("input struct was mutated: %q", raw.FormattingError)
	}
}

func TestNormalizeLegacyFormattingSkipMessagePreservesNonSkippedErrors(t *testing.T) {
	errMsg := "Paragraph layout could not finish. The original transcript is still available."
	if got := NormalizeLegacyFormattingSkipMessage("failed", errMsg); got != errMsg {
		t.Fatalf("failed message changed: got %q, want %q", got, errMsg)
	}
	if got := NormalizeLegacyFormattingSkipMessage("completed", ""); got != "" {
		t.Fatalf("completed message changed: got %q", got)
	}
}
