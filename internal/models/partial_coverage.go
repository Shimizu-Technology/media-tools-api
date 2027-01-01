package models

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

const (
	// partialDisplaySentinelStart and partialDisplaySentinelEnd wrap the server-injected
	// visible warning label with nonprinting, non-whitespace Unicode format characters
	// (WORD JOINER U+2060 + ZERO WIDTH NON-JOINER U+200C). This lets the server
	// unambiguously distinguish its own compatibility label from a user who literally
	// types "[Partial transcript]" as part of a recording's title.
	partialDisplaySentinelStart = "\u2060\u200C"
	partialDisplaySentinelEnd   = "\u200C\u2060"
	PartialDisplayVisibleLabel  = "[Partial transcript]"
	partialDisplayTaggedLabel   = partialDisplaySentinelStart + PartialDisplayVisibleLabel + partialDisplaySentinelEnd

	defaultPartialCoverageWarning = "Part of this recording could not be transcribed. Review the missing time ranges alongside the saved recording."
)

// OmittedAudioRange represents a time interval (in seconds) omitted from an audio transcript.
type OmittedAudioRange struct {
	Start  float64 `json:"start"`
	End    float64 `json:"end"`
	Reason string  `json:"reason,omitempty"`
	// Kind is "silence" when the speech model returned no words, or "uncertain"
	// when it returned words that failed quality checks. Older rows omit it.
	Kind string `json:"kind,omitempty"`
}

// TranscriptCoverage summarizes whether an audio transcript is complete or partial.
// Derived from stored quality_warning OR omitted_ranges so existing and newly
// processed recordings surface consistent warnings without a schema migration.
type TranscriptCoverage struct {
	Status        string              `json:"status"`
	IsPartial     bool                `json:"is_partial"`
	Warning       string              `json:"warning,omitempty"`
	MissingRanges []OmittedAudioRange `json:"missing_ranges"`
	MissingCount  int                 `json:"missing_count"`
	DetailPath    string              `json:"detail_path,omitempty"`
}

// ParseOmittedAudioRanges decodes raw omitted_ranges JSON into normalized ranges.
// Always returns a non-nil slice so JSON serialization emits [] rather than null.
func ParseOmittedAudioRanges(raw json.RawMessage) []OmittedAudioRange {
	if len(raw) == 0 {
		return []OmittedAudioRange{}
	}
	var decoded []OmittedAudioRange
	if err := json.Unmarshal(raw, &decoded); err != nil || len(decoded) == 0 {
		return []OmittedAudioRange{}
	}
	out := make([]OmittedAudioRange, 0, len(decoded))
	for _, r := range decoded {
		start := r.Start
		end := r.End
		if math.IsNaN(start) || math.IsInf(start, 0) || start < 0 {
			start = 0
		}
		if math.IsNaN(end) || math.IsInf(end, 0) || end < start {
			end = start
		}
		out = append(out, OmittedAudioRange{
			Start:  start,
			End:    end,
			Reason: strings.TrimSpace(r.Reason),
			Kind:   strings.TrimSpace(r.Kind),
		})
	}
	return out
}

// BuildTranscriptCoverage derives additive partial-coverage metadata from stored
// status, quality_warning, and omitted_ranges.
func BuildTranscriptCoverage(audioID, itemStatus, qualityWarning string, omittedRaw json.RawMessage) TranscriptCoverage {
	ranges := ParseOmittedAudioRanges(omittedRaw)
	warning := strings.TrimSpace(qualityWarning)
	isPartial := warning != "" || len(ranges) > 0

	status := "unknown"
	switch {
	case isPartial:
		status = "partial"
		if warning == "" {
			warning = defaultPartialCoverageWarning
		}
	case itemStatus == "completed":
		status = "complete"
	}

	detailPath := ""
	if trimmedID := strings.TrimSpace(audioID); trimmedID != "" {
		detailPath = "/app/items/audio/" + trimmedID
	}

	return TranscriptCoverage{
		Status:        status,
		IsPartial:     isPartial,
		Warning:       warning,
		MissingRanges: ranges,
		MissingCount:  len(ranges),
		DetailPath:    detailPath,
	}
}

// DecoratePartialDisplayTitle prepends the unambiguous reversible server partial
// indicator for older clients that display title/item_title without rendering
// structured coverage fields.
func DecoratePartialDisplayTitle(baseTitle string) string {
	trimmed := strings.TrimSpace(baseTitle)
	if trimmed == "" {
		trimmed = "Untitled recording"
	}
	return partialDisplayTaggedLabel + " " + trimmed
}

// StripServerPartialDecoration removes one compatibility label even if an
// older editor inserted text before it. Never strip plain user wording or
// individual joiners, which can be meaningful in a person's language.
func StripServerPartialDecoration(input string) (string, bool) {
	trimmed := strings.TrimSpace(input)
	for _, label := range []string{
		partialDisplayTaggedLabel,
		partialDisplaySentinelStart + PartialDisplayVisibleLabel,
		PartialDisplayVisibleLabel + partialDisplaySentinelEnd,
		// Deleting the visible label can also remove its final grapheme's
		// non-joiner. Match the longer sequences before their prefixes.
		partialDisplaySentinelStart + partialDisplaySentinelEnd,
		partialDisplaySentinelStart + "\u2060",
	} {
		if before, after, found := strings.Cut(trimmed, label); found {
			// The display label includes one trailing separator.
			return strings.TrimSpace(before + strings.TrimPrefix(after, " ")), true
		}
	}
	// If the user edited the words inside the markers, keep the edit.
	cleaned := strings.Replace(trimmed, partialDisplaySentinelStart, "", 1)
	cleaned = strings.Replace(cleaned, partialDisplaySentinelEnd, "", 1)
	return strings.TrimSpace(cleaned), cleaned != trimmed
}

// FormatRangeClock formats seconds as M:SS or H:MM:SS for human-readable range notices.
func FormatRangeClock(seconds float64) string {
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 {
		seconds = 0
	}
	total := int(math.Floor(seconds))
	h := total / 3600
	m := (total % 3600) / 60
	s := total % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// EffectiveCoverage derives the TranscriptCoverage for an AudioTranscription.
func (a AudioTranscription) EffectiveCoverage() TranscriptCoverage {
	status := keptTranscriptCoverageStatus(a.Status, a.HasUsableTranscript())
	return BuildTranscriptCoverage(a.ID, status, a.QualityWarning, a.OmittedRanges)
}

// keptTranscriptCoverageStatus reports a failed, stopped or rejected retry
// that kept its earlier transcript as that version's coverage instead of
// "unknown" (#150). The item status itself stays failed. Detail, Library and
// Collection responses share it so they describe the same row the same way.
func keptTranscriptCoverageStatus(status string, hasTranscript bool) string {
	if status == "failed" && hasTranscript {
		return "completed"
	}
	return status
}

// CompatibilityDisplayTitle returns the decorated display title when the recording
// is partial, or empty string otherwise so non-partial payloads stay unchanged.
func (a AudioTranscription) CompatibilityDisplayTitle() string {
	if !a.EffectiveCoverage().IsPartial {
		return ""
	}
	return a.partialDisplayTitle()
}

func (a AudioTranscription) partialDisplayTitle() string {
	base := strings.TrimSpace(a.OriginalName)
	if base == "" {
		base = strings.TrimSpace(a.Filename)
	}
	return DecoratePartialDisplayTitle(base)
}

// LegacyFormattingCapSkipMessage replaces obsolete "try again next month"
// formatting skip notices in API responses without mutating stored rows.
const LegacyFormattingCapSkipMessage = "Paragraph layout was skipped under an older AI limit. Layout now runs on our server without using your AI allowance, so you can format this transcript now."

// NormalizeLegacyFormattingSkipMessage retires obsolete wait-a-month messages
// on historical AI-cap-skipped formatting rows while leaving the database untouched.
func NormalizeLegacyFormattingSkipMessage(status, message string) string {
	if status != "skipped" {
		return message
	}
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" || strings.Contains(lower, "monthly ai limit") || strings.Contains(lower, "next month") {
		return LegacyFormattingCapSkipMessage
	}
	return message
}

// MarshalJSON ensures every serialized AudioTranscription—including detail, list,
// search, rename, retry, JSON export, and completion webhooks—includes consistent
// additive coverage and the display-only compatibility title when partial.
func (a AudioTranscription) MarshalJSON() ([]byte, error) {
	type audioTranscriptionJSON AudioTranscription
	out := audioTranscriptionJSON(a)
	out.FormattingError = NormalizeLegacyFormattingSkipMessage(out.FormattingStatus, out.FormattingError)
	cov := a.EffectiveCoverage()
	out.Coverage = &cov
	if cov.IsPartial {
		out.Title = a.partialDisplayTitle()
	} else {
		out.Title = ""
	}
	if len(out.OmittedRanges) == 0 {
		out.OmittedRanges = json.RawMessage("[]")
	}
	return json.Marshal(out)
}

// ApplyAudioCoverage populates additive coverage and compatibility display title
// on a LibraryItem representing an audio recording. Non-audio items are untouched.
func (li *LibraryItem) ApplyAudioCoverage() {
	if li == nil || li.ItemType != "audio" {
		return
	}
	status := li.AudioStatus
	if status == "" {
		status = li.Status
	}
	// Library rows carry no transcript text; word_count is the stored count
	// of the kept transcript and stays 0 when no attempt ever produced words.
	status = keptTranscriptCoverageStatus(status, li.WordCount > 0)
	cov := BuildTranscriptCoverage(li.ID, status, li.QualityWarning, li.OmittedRanges)
	li.Coverage = &cov
	li.CanonicalTitle = li.Title
	if cov.IsPartial {
		li.Title = DecoratePartialDisplayTitle(li.Title)
	} else {
		li.OmittedRanges = nil
	}
}

// ApplyAudioCoverage populates additive coverage and compatibility display title
// on a CollectionItem representing an audio recording. hasTranscript reports
// whether the row still holds non-blank transcript text.
func (ci *CollectionItem) ApplyAudioCoverage(qualityWarning string, omittedRaw json.RawMessage, hasTranscript bool) {
	if ci == nil || ci.ItemType != "audio" {
		return
	}
	status := keptTranscriptCoverageStatus(ci.ItemStatus, hasTranscript)
	cov := BuildTranscriptCoverage(ci.ItemID, status, qualityWarning, omittedRaw)
	ci.Coverage = &cov
	ci.CanonicalTitle = ci.ItemTitle
	if cov.IsPartial {
		ci.QualityWarning = strings.TrimSpace(qualityWarning)
		if len(omittedRaw) > 0 {
			ci.OmittedRanges = omittedRaw
		} else {
			ci.OmittedRanges = json.RawMessage("[]")
		}
		ci.ItemTitle = DecoratePartialDisplayTitle(ci.ItemTitle)
	}
}
