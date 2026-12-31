package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
)

const (
	partialDisplaySentinelStart   = "\u2060\u200C"
	partialDisplaySentinelEnd     = "\u200C\u2060"
	partialDisplayVisibleLabel    = "[Partial transcript]"
	partialDisplayTaggedLabel     = partialDisplaySentinelStart + partialDisplayVisibleLabel + partialDisplaySentinelEnd
	defaultPartialCoverageWarning = "Part of this recording could not be transcribed. Review the missing time ranges alongside the saved recording."
)

// omittedAudioRange mirrors the API's structured missing-time interval in seconds.
type omittedAudioRange struct {
	Start  float64 `json:"start"`
	End    float64 `json:"end"`
	Reason string  `json:"reason,omitempty"`
}

// transcriptCoverage mirrors the API's additive coverage contract for audio items.
type transcriptCoverage struct {
	Status        string              `json:"status"`
	IsPartial     bool                `json:"is_partial"`
	Warning       string              `json:"warning,omitempty"`
	MissingRanges []omittedAudioRange `json:"missing_ranges"`
	MissingCount  int                 `json:"missing_count"`
	DetailPath    string              `json:"detail_path,omitempty"`
}

func parseOmittedAudioRanges(raw json.RawMessage) []omittedAudioRange {
	if len(raw) == 0 {
		return []omittedAudioRange{}
	}
	var decoded []omittedAudioRange
	if err := json.Unmarshal(raw, &decoded); err != nil || len(decoded) == 0 {
		return []omittedAudioRange{}
	}
	return normalizeOmittedRanges(decoded)
}

func normalizeOmittedRanges(in []omittedAudioRange) []omittedAudioRange {
	if len(in) == 0 {
		return []omittedAudioRange{}
	}
	out := make([]omittedAudioRange, 0, len(in))
	for _, r := range in {
		start := r.Start
		end := r.End
		if math.IsNaN(start) || math.IsInf(start, 0) || start < 0 {
			start = 0
		}
		if math.IsNaN(end) || math.IsInf(end, 0) || end < start {
			end = start
		}
		out = append(out, omittedAudioRange{
			Start:  start,
			End:    end,
			Reason: strings.TrimSpace(r.Reason),
		})
	}
	return out
}

// normalizeCoverage returns a consistent transcriptCoverage from either the
// server's additive coverage object or legacy quality_warning / omitted_ranges
// fields so older server responses and legacy fixtures degrade cleanly.
func normalizeCoverage(audioID, itemStatus, qualityWarning string, omittedRaw json.RawMessage, serverCoverage *transcriptCoverage) *transcriptCoverage {
	parsedRanges := parseOmittedAudioRanges(omittedRaw)
	trimmedWarning := strings.TrimSpace(qualityWarning)

	if serverCoverage != nil {
		cov := *serverCoverage
		cov.Warning = strings.TrimSpace(cov.Warning)
		cov.MissingRanges = normalizeOmittedRanges(cov.MissingRanges)
		if len(cov.MissingRanges) == 0 && len(parsedRanges) > 0 {
			cov.MissingRanges = parsedRanges
		}
		cov.MissingCount = len(cov.MissingRanges)
		if cov.Warning == "" && trimmedWarning != "" {
			cov.Warning = trimmedWarning
		}
		if cov.Warning != "" || len(cov.MissingRanges) > 0 {
			cov.IsPartial = true
		}
		if cov.IsPartial {
			cov.Status = "partial"
			if cov.Warning == "" {
				cov.Warning = defaultPartialCoverageWarning
			}
		} else if cov.Status == "" {
			if itemStatus == "completed" {
				cov.Status = "complete"
			} else {
				cov.Status = "unknown"
			}
		}
		if strings.TrimSpace(cov.DetailPath) == "" && strings.TrimSpace(audioID) != "" {
			cov.DetailPath = "/app/items/audio/" + strings.TrimSpace(audioID)
		}
		return &cov
	}

	isPartial := trimmedWarning != "" || len(parsedRanges) > 0
	status := "unknown"
	warning := trimmedWarning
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
	return &transcriptCoverage{
		Status:        status,
		IsPartial:     isPartial,
		Warning:       warning,
		MissingRanges: parsedRanges,
		MissingCount:  len(parsedRanges),
		DetailPath:    detailPath,
	}
}

// stripServerPartialDecoration removes at most one server-injected compatibility
// prefix wrapped in nonprinting markers without touching deliberate user text.
func stripServerPartialDecoration(input string) string {
	trimmed := strings.TrimSpace(input)
	for _, label := range []string{
		partialDisplayTaggedLabel,
		partialDisplaySentinelStart + partialDisplayVisibleLabel,
		partialDisplayVisibleLabel + partialDisplaySentinelEnd,
		partialDisplaySentinelStart + partialDisplaySentinelEnd,
		partialDisplaySentinelStart + "\u2060",
	} {
		if before, after, found := strings.Cut(trimmed, label); found {
			return strings.TrimSpace(before + strings.TrimPrefix(after, " "))
		}
	}
	cleaned := strings.Replace(trimmed, partialDisplaySentinelStart, "", 1)
	cleaned = strings.Replace(cleaned, partialDisplaySentinelEnd, "", 1)
	return strings.TrimSpace(cleaned)
}

func formatRangeClock(seconds float64) string {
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

func formatMissingRanges(ranges []omittedAudioRange) string {
	if len(ranges) == 0 {
		return ""
	}
	parts := make([]string, 0, len(ranges))
	for _, r := range ranges {
		label := fmt.Sprintf("%s–%s", formatRangeClock(r.Start), formatRangeClock(r.End))
		if reason := strings.Join(strings.Fields(r.Reason), " "); reason != "" {
			label = fmt.Sprintf("%s (%s)", label, reason)
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, ", ")
}

// writePartialCoverageWarning writes a human-readable coverage warning to
// stderr without altering stdout.
func writePartialCoverageWarning(stderr io.Writer, ref string, cov *transcriptCoverage) {
	if cov == nil || !cov.IsPartial {
		return
	}
	warning := strings.Join(strings.Fields(cov.Warning), " ")
	if warning == "" {
		warning = defaultPartialCoverageWarning
	}
	fmt.Fprintf(stderr, "Warning: partial transcript for %s: %s\n", ref, warning)
	if len(cov.MissingRanges) > 0 {
		fmt.Fprintf(stderr, "Missing ranges: %s\n", formatMissingRanges(cov.MissingRanges))
	} else {
		fmt.Fprintln(stderr, "Missing ranges: exact missing time ranges are not available for this recording.")
	}
	if cov.DetailPath != "" {
		fmt.Fprintf(stderr, "Review in Media Tools: %s (or run: mta items get %s)\n", cov.DetailPath, ref)
	} else {
		fmt.Fprintf(stderr, "Inspect details with: mta items get %s\n", ref)
	}
}

func writePartialCoverageMarkdown(b *strings.Builder, cov *transcriptCoverage) {
	if cov == nil || !cov.IsPartial {
		return
	}
	warning := strings.TrimSpace(cov.Warning)
	if warning == "" {
		warning = defaultPartialCoverageWarning
	}
	warning = strings.ReplaceAll(warning, "\r\n", "\n")
	warning = strings.ReplaceAll(warning, "\r", "\n")
	b.WriteString("> **Partial transcript warning:** ")
	b.WriteString(strings.ReplaceAll(warning, "\n", "\n> "))
	b.WriteString("\n>\n")
	if len(cov.MissingRanges) > 0 {
		b.WriteString("> **Missing ranges:** ")
		b.WriteString(formatMissingRanges(cov.MissingRanges))
		b.WriteString("\n")
	} else {
		b.WriteString("> **Missing ranges:** Exact missing time ranges are not available for this recording.\n")
	}
	if cov.DetailPath != "" {
		fmt.Fprintf(b, "> **Recording detail:** `%s`\n", cov.DetailPath)
	}
	b.WriteString("\n")
}
