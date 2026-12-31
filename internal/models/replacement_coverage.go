package models

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
)

// ReplacementCoverageSnapshot captures the stored or candidate coverage inputs
// needed to decide whether a replacement audio transcript can safely supersede
// an earlier usable transcript.
type ReplacementCoverageSnapshot struct {
	TranscriptText string
	WordCount      int
	QualityWarning string
	OmittedRanges  json.RawMessage
}

// ReplacementCoverageDecision reports whether a candidate transcript preserves
// all previously covered speech and, when rejected, explains why the prior
// version remains in plain language.
type ReplacementCoverageDecision struct {
	Accepted       bool
	Reason         string
	NewlyUncovered []OmittedAudioRange
}

const coverageIntervalEpsilon = 1e-6

// EvaluateAudioReplacementCoverage enforces the #150 replacement invariant:
//   - A first usable result (including a first partial result) may publish.
//   - Once a usable transcript exists, any replacement that is empty, has
//     uncertain coverage, regresses from complete to partial, or omits any
//     interval that was previously covered (including shifted gaps, even if
//     another gap was repaired) is rejected so the prior version remains.
func EvaluateAudioReplacementCoverage(prior, candidate ReplacementCoverageSnapshot) ReplacementCoverageDecision {
	if strings.TrimSpace(prior.TranscriptText) == "" {
		return ReplacementCoverageDecision{Accepted: true}
	}

	if strings.TrimSpace(candidate.TranscriptText) == "" || candidate.WordCount < 0 {
		return ReplacementCoverageDecision{
			Accepted: false,
			Reason:   "The new transcription attempt produced no usable speech, so your earlier transcript was kept.",
		}
	}

	candRanges, candUncertain := parseStrictOmittedRanges(candidate.OmittedRanges)
	candHasWarning := strings.TrimSpace(candidate.QualityWarning) != ""
	candPartial := candHasWarning || len(candRanges) > 0 || candUncertain

	// A candidate with uncertain coverage (malformed/degenerate ranges, or a
	// quality warning without exact missing time ranges) cannot prove it
	// preserved previously covered speech.
	if candUncertain || (candHasWarning && len(candRanges) == 0) {
		return ReplacementCoverageDecision{
			Accepted: false,
			Reason:   "The new transcription attempt had uncertain coverage without exact missing time ranges, so your earlier transcript was kept.",
		}
	}

	// A complete, non-empty candidate always preserves or improves coverage.
	if !candPartial {
		return ReplacementCoverageDecision{Accepted: true}
	}

	priorRanges, priorUncertain := parseStrictOmittedRanges(prior.OmittedRanges)
	priorHasWarning := strings.TrimSpace(prior.QualityWarning) != ""
	priorPartial := priorHasWarning || len(priorRanges) > 0 || priorUncertain

	// Complete -> partial regression.
	if !priorPartial {
		return ReplacementCoverageDecision{
			Accepted:       false,
			NewlyUncovered: mergeOmittedRanges(candRanges),
			Reason: fmt.Sprintf(
				"The new transcription attempt was incomplete (missing %s), so your earlier complete transcript was kept.",
				FormatOmittedRangesSummary(mergeOmittedRanges(candRanges)),
			),
		}
	}

	// Prior partial lacked exact missing intervals, so we cannot verify that a
	// still-partial replacement did not lose previously covered speech.
	if priorUncertain || (priorHasWarning && len(priorRanges) == 0) {
		return ReplacementCoverageDecision{
			Accepted: false,
			Reason:   "Your earlier transcript did not have exact missing time ranges, so Media Tools could not confirm the new partial attempt preserved all earlier speech. Your earlier transcript was kept.",
		}
	}

	// Both prior and candidate are partial with exact missing ranges.
	// Accept only when every candidate missing interval is already contained in
	// the prior missing intervals (C ⊆ P); otherwise the candidate lost
	// previously covered speech (shifted, expanded, or newly introduced gap).
	priorMerged := mergeOmittedRanges(priorRanges)
	candMerged := mergeOmittedRanges(candRanges)
	newlyUncovered := subtractOmittedRanges(candMerged, priorMerged, coverageIntervalEpsilon)
	if len(newlyUncovered) > 0 {
		return ReplacementCoverageDecision{
			Accepted:       false,
			NewlyUncovered: newlyUncovered,
			Reason: fmt.Sprintf(
				"The new transcription attempt missed speech that was already covered in your earlier transcript (%s), so your earlier transcript was kept.",
				FormatOmittedRangesSummary(newlyUncovered),
			),
		}
	}

	return ReplacementCoverageDecision{Accepted: true}
}

// FormatOmittedRangesSummary formats one or more omitted intervals as compact
// human-readable clock ranges (e.g., "0:15–0:25, 1:00–1:30").
func FormatOmittedRangesSummary(ranges []OmittedAudioRange) string {
	if len(ranges) == 0 {
		return "an unspecified section"
	}
	parts := make([]string, 0, len(ranges))
	for _, r := range ranges {
		parts = append(parts, fmt.Sprintf("%s–%s", FormatRangeClock(r.Start), FormatRangeClock(r.End)))
	}
	return strings.Join(parts, ", ")
}

func parseStrictOmittedRanges(raw json.RawMessage) ([]OmittedAudioRange, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "[]" {
		return nil, false
	}
	var decoded []OmittedAudioRange
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, true
	}
	if len(decoded) == 0 {
		return nil, false
	}
	out := make([]OmittedAudioRange, 0, len(decoded))
	for _, r := range decoded {
		if math.IsNaN(r.Start) || math.IsInf(r.Start, 0) ||
			math.IsNaN(r.End) || math.IsInf(r.End, 0) ||
			r.Start < 0 || r.End <= r.Start {
			return nil, true
		}
		out = append(out, OmittedAudioRange{
			Start:  r.Start,
			End:    r.End,
			Reason: strings.TrimSpace(r.Reason),
		})
	}
	return out, false
}

func mergeOmittedRanges(ranges []OmittedAudioRange) []OmittedAudioRange {
	if len(ranges) == 0 {
		return nil
	}
	sorted := make([]OmittedAudioRange, len(ranges))
	copy(sorted, ranges)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Start == sorted[j].Start {
			return sorted[i].End < sorted[j].End
		}
		return sorted[i].Start < sorted[j].Start
	})
	merged := []OmittedAudioRange{sorted[0]}
	for _, next := range sorted[1:] {
		last := &merged[len(merged)-1]
		if next.Start <= last.End+coverageIntervalEpsilon {
			if next.End > last.End {
				last.End = next.End
			}
			continue
		}
		merged = append(merged, next)
	}
	return merged
}

// subtractOmittedRanges returns all sub-intervals of candidate that are NOT
// covered by any interval in prior (C \ P). Both inputs must be sorted and
// merged.
func subtractOmittedRanges(candidate, prior []OmittedAudioRange, eps float64) []OmittedAudioRange {
	var diff []OmittedAudioRange
	pIdx := 0
	for _, c := range candidate {
		curStart := c.Start
		for pIdx < len(prior) && prior[pIdx].End <= curStart+eps {
			pIdx++
		}
		j := pIdx
		for j < len(prior) && prior[j].Start < c.End-eps {
			if prior[j].Start > curStart+eps {
				diff = append(diff, OmittedAudioRange{
					Start:  curStart,
					End:    prior[j].Start,
					Reason: c.Reason,
				})
			}
			if prior[j].End > curStart {
				curStart = prior[j].End
			}
			if curStart >= c.End-eps {
				break
			}
			j++
		}
		if curStart < c.End-eps {
			diff = append(diff, OmittedAudioRange{
				Start:  curStart,
				End:    c.End,
				Reason: c.Reason,
			})
		}
	}
	return diff
}
