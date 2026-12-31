package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

// Use the same types and legacy rules as the API. A client may still be
// talking to an older server, or reading a result saved before gap times.
type omittedAudioRange = models.OmittedAudioRange
type transcriptCoverage = models.TranscriptCoverage

func normalizeCoverage(id, status, warning string, omitted json.RawMessage, server *transcriptCoverage) *transcriptCoverage {
	cov := models.BuildTranscriptCoverage(id, status, warning, omitted)
	if server == nil {
		return &cov
	}
	if path := strings.TrimSpace(server.DetailPath); path != "" {
		cov.DetailPath = path
	}
	if len(server.MissingRanges) > 0 {
		cov.MissingRanges = server.MissingRanges
		cov.MissingCount = len(cov.MissingRanges)
	}
	if msg := strings.TrimSpace(server.Warning); msg != "" {
		cov.Warning = msg
	}
	// A newer server can report an incomplete or unknown result even when
	// legacy fields are blank. Never infer completeness from a false flag.
	switch {
	case server.IsPartial || server.Status == "partial" || server.MissingCount > 0 || cov.MissingCount > 0 || cov.Warning != "":
		cov.IsPartial, cov.Status = true, "partial"
		if cov.Warning == "" {
			cov.Warning = "Some speech is missing. Check the saved recording before relying on this transcript."
		}
	case server.Status == "complete":
		cov.Status = "complete"
	default:
		cov.Status = "unknown"
	}
	return &cov
}

// Before coverage was added, list and collection responses omitted even the
// legacy warning fields. Only detail responses can infer completeness from
// the job status. A positive warning still proves a partial result here.
func listingCoverage(id, warning string, omitted json.RawMessage, server *transcriptCoverage) *transcriptCoverage {
	return normalizeCoverage(id, "", warning, omitted, server)
}

func listingTitle(title, status string, cov *transcriptCoverage) string {
	if cov != nil {
		if cov.IsPartial {
			return "[partial] " + title
		}
		if status == "completed" && cov.Status == "unknown" {
			return "[coverage unknown] " + title
		}
	}
	return title
}

func stripServerPartialDecoration(input string) string {
	cleaned, _ := models.StripServerPartialDecoration(input)
	return cleaned
}

func formatMissingRanges(ranges []omittedAudioRange) string {
	if len(ranges) == 0 {
		return ""
	}
	parts := make([]string, 0, len(ranges))
	for _, r := range ranges {
		label := fmt.Sprintf("%s–%s", models.FormatRangeClock(r.Start), models.FormatRangeClock(r.End))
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
	fmt.Fprintf(stderr, "Warning: partial transcript for %s: %s\n", ref, warning)
	if len(cov.MissingRanges) > 0 {
		fmt.Fprintf(stderr, "Missing ranges: %s\n", formatMissingRanges(cov.MissingRanges))
	} else {
		fmt.Fprintln(stderr, "Missing ranges: exact missing time ranges are not available for this recording.")
	}
	if cov.DetailPath != "" {
		fmt.Fprintf(stderr, "Review in Media Tools: %s\n", cov.DetailPath)
	}
}

func writePartialCoverageMarkdown(b *strings.Builder, cov *transcriptCoverage) {
	if cov == nil || !cov.IsPartial {
		return
	}
	warning := strings.TrimSpace(cov.Warning)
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
