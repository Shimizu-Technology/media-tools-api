package models

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode"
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

// EmptyReplacementReason explains a retry that produced no usable speech
// while an earlier transcript exists.
const EmptyReplacementReason = "The new transcription attempt produced no usable speech, so your earlier transcript was kept."

// QualityRejectedReplacementReason explains a retry whose words failed the
// transcription quality check while an earlier transcript exists.
func QualityRejectedReplacementReason(detail string) string {
	detail = strings.TrimSpace(detail)
	if detail == "" {
		return "The new transcription attempt failed the quality check, so your earlier transcript was kept."
	}
	return "The new transcription attempt failed the quality check (" + detail + "), so your earlier transcript was kept."
}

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
			Reason:   EmptyReplacementReason,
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

	// A complete, non-empty candidate declares no gaps. Whether it actually
	// kept the earlier speech is checked separately by EvaluateSpeechRetention,
	// because repeated-segment cleanup can drop speech without declaring a gap.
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

// HasUsableTranscript reports whether new questions and collection evidence
// may use this recording's words. A completed recording qualifies. So does a
// recording whose latest retry failed, stopped or was rejected while its
// earlier transcript was kept: the attempt stays failed for the CLI and API,
// but the earlier words remain usable (#150). Recordings with an active retry
// stay read-only until it settles, so an answer cannot straddle a replacement.
func (a *AudioTranscription) HasUsableTranscript() bool {
	if a == nil || strings.TrimSpace(a.TranscriptText) == "" {
		return false
	}
	return a.Status == "completed" || a.Status == "failed"
}

// Speech retention thresholds. Whisper's segment timestamps and pause
// boundaries shift between runs, so short pauses are bridged and only a
// sizeable uncovered span counts as lost speech. A span only counts when the
// earlier segments put real speech in it: an earlier segment stretched over
// silence, or a hallucination such as "Thank you." over music, spreads few
// words across many seconds, and a retry that drops it is not losing speech.
// Word counts catch losses on recordings without timestamps.
const (
	speechPauseBridgeSeconds = 5.0
	// One uncovered span this long, with real earlier speech in it, rejects.
	minLostSpeechSeconds = 8.0
	// Uncovered slivers shorter than this are timestamp jitter, not loss.
	minCountedLostSeconds = 2.0
	// Earlier words per second inside an uncovered span for it to count as
	// speech. Conversational speech runs at roughly two to three; a segment
	// stretched over silence or a "Thank you." hallucination runs well under one.
	minLostSpeechWordsPerSecond = 0.75
	// Many shorter uncovered spans together reject once they held this share
	// of the earlier transcript's timed words.
	maxLostSpeechShare = 0.15
	minLostWords       = 5
	// A retry can also keep the time covered while losing the words, for
	// example a filler phrase over a full 30s segment. Sliding windows compare
	// earlier and new words over the same stretch of time: a window with
	// steady earlier speech collapses when the retry keeps under 30% of it.
	speechWindowSeconds           = 30.0
	speechWindowStepSeconds       = 10.0
	minWindowSpeechWordsPerSecond = 1.0
	minWindowKeptShare            = 0.3
	// Transcripts saved before repeat cleanup existed can hold a Whisper
	// loop. Stored rows have no compression or no-speech scores, so only the
	// text-only rule applies: a short phrase repeated this many times in a
	// row is a loop, not speech a retry must keep.
	storedRepeatRunMin          = 16
	storedRepeatPhraseWordLimit = 8
)

// EvaluateSpeechRetention rejects a retry that dropped earlier speech without
// declaring a gap (#150). The worker removes repeated or hallucinated segments
// without recording a missing range, so a candidate can look complete while
// covering only a fraction of the earlier speaking time. It compares the time
// spans the earlier and new segments cover, weighted by the earlier words in
// each uncovered span, and the word counts. Call it only when an earlier
// usable transcript exists.
func EvaluateSpeechRetention(priorWords int, priorSegments []MediaSegment, candidateWords int, candidateSegments []MediaSegment) ReplacementCoverageDecision {
	// Compare against the earlier transcript without any stored loop, so a
	// retry that correctly drops a hallucination is not "losing speech".
	priorSegments, loopWords := dropStoredRepeatLoops(priorSegments)
	priorWords = max(priorWords-loopWords, 0)
	priorSpeech := speechIntervals(priorSegments)
	candidateSpeech := speechIntervals(candidateSegments)
	if len(priorSpeech) > 0 && len(candidateSpeech) == 0 {
		// Replacing timed segments with untimed text would silently remove
		// seeking and timestamped citations.
		return ReplacementCoverageDecision{
			Accepted: false,
			Reason:   "The new transcription attempt came back without timestamps, so your earlier transcript was kept.",
		}
	}
	if len(priorSpeech) > 0 {
		priorTimedWords := 0
		for _, segment := range priorSegments {
			if _, _, ok := segmentSeconds(segment); ok {
				priorTimedWords += len(strings.Fields(segment.Text))
			}
		}
		var single, counted []OmittedAudioRange
		lostWords, lostSeconds := 0.0, 0.0
		for _, span := range subtractOmittedRanges(priorSpeech, candidateSpeech, coverageIntervalEpsilon) {
			duration := span.End - span.Start
			if duration < minCountedLostSeconds {
				continue
			}
			words := priorWordsWithin(priorSegments, span)
			if words < minLostSpeechWordsPerSecond*duration {
				continue
			}
			lost := OmittedAudioRange{Start: span.Start, End: span.End}
			counted = append(counted, lost)
			lostWords += words
			lostSeconds += duration
			if duration >= minLostSpeechSeconds && words >= minLostWords {
				single = append(single, lost)
			}
		}
		reject := single
		if len(reject) == 0 && lostSeconds >= minLostSpeechSeconds && lostWords >= minLostWords &&
			lostWords >= maxLostSpeechShare*float64(priorTimedWords) {
			reject = counted
		}
		if len(reject) == 0 {
			reject = collapsedSpeechWindows(priorSegments, priorSpeech[len(priorSpeech)-1].End, candidateSegments)
		}
		if len(reject) > 0 {
			return ReplacementCoverageDecision{
				Accepted:       false,
				NewlyUncovered: reject,
				Reason: fmt.Sprintf(
					"The new transcription attempt left out speech that your earlier transcript covered (%s), so your earlier transcript was kept.",
					FormatOmittedRangesSummary(reject),
				),
			}
		}
	}
	if priorWords-candidateWords >= minLostWords && candidateWords*2 < priorWords {
		return ReplacementCoverageDecision{
			Accepted: false,
			Reason: fmt.Sprintf(
				"The new transcription attempt found %d words where your earlier transcript had %d, so your earlier transcript was kept.",
				candidateWords, priorWords,
			),
		}
	}
	return ReplacementCoverageDecision{Accepted: true}
}

// collapsedSpeechWindows returns the stretches where the earlier transcript
// had steady speech and the candidate kept under minWindowKeptShare of its
// words, merged into ranges.
func collapsedSpeechWindows(priorSegments []MediaSegment, speechEnd float64, candidateSegments []MediaSegment) []OmittedAudioRange {
	var starts []float64
	if speechEnd <= speechWindowSeconds {
		starts = []float64{0}
	} else {
		for start := 0.0; start+speechWindowSeconds < speechEnd; start += speechWindowStepSeconds {
			starts = append(starts, start)
		}
		starts = append(starts, speechEnd-speechWindowSeconds)
	}
	var collapsed []OmittedAudioRange
	for _, start := range starts {
		window := OmittedAudioRange{Start: start, End: math.Min(start+speechWindowSeconds, speechEnd)}
		earlier := priorWordsWithin(priorSegments, window)
		if earlier < minLostWords || earlier < minWindowSpeechWordsPerSecond*(window.End-window.Start) {
			continue
		}
		if priorWordsWithin(candidateSegments, window) < minWindowKeptShare*earlier {
			collapsed = append(collapsed, window)
		}
	}
	return mergeOmittedRanges(collapsed)
}

// dropStoredRepeatLoops keeps one copy of each long run of a repeated short
// phrase and reports how many words the dropped copies held.
func dropStoredRepeatLoops(segments []MediaSegment) ([]MediaSegment, int) {
	kept := make([]MediaSegment, 0, len(segments))
	dropped := 0
	for i := 0; i < len(segments); {
		key := strings.Join(segmentKeyWords(segments[i].Text), " ")
		j := i + 1
		for key != "" && j < len(segments) && strings.Join(segmentKeyWords(segments[j].Text), " ") == key {
			j++
		}
		if key != "" && j-i >= storedRepeatRunMin && len(strings.Fields(key)) <= storedRepeatPhraseWordLimit {
			kept = append(kept, segments[i])
			for _, segment := range segments[i+1 : j] {
				dropped += len(strings.Fields(segment.Text))
			}
		} else {
			kept = append(kept, segments[i:j]...)
		}
		i = j
	}
	return kept, dropped
}

// segmentKeyWords lowercases text and drops punctuation so "Thank you." and
// "thank you" compare equal.
func segmentKeyWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\''
	})
}

// priorWordsWithin estimates how many earlier words fall inside span, giving
// each timed segment's words to the span in proportion to their overlap.
func priorWordsWithin(segments []MediaSegment, span OmittedAudioRange) float64 {
	total := 0.0
	for _, segment := range segments {
		start, end, ok := segmentSeconds(segment)
		if !ok {
			continue
		}
		overlap := math.Min(end, span.End) - math.Max(start, span.Start)
		if overlap <= 0 {
			continue
		}
		total += float64(len(strings.Fields(segment.Text))) * overlap / (end - start)
	}
	return total
}

// segmentSeconds returns a segment's span in seconds when its timestamps are
// usable.
func segmentSeconds(segment MediaSegment) (float64, float64, bool) {
	if segment.StartMS == nil || segment.EndMS == nil || *segment.EndMS <= *segment.StartMS || *segment.StartMS < 0 {
		return 0, 0, false
	}
	return float64(*segment.StartMS) / 1000, float64(*segment.EndMS) / 1000, true
}

// speechIntervals merges timestamped segments into speaking spans in seconds,
// bridging pauses shorter than speechPauseBridgeSeconds. Segments without
// usable timestamps are ignored.
func speechIntervals(segments []MediaSegment) []OmittedAudioRange {
	spans := make([]OmittedAudioRange, 0, len(segments))
	for _, segment := range segments {
		start, end, ok := segmentSeconds(segment)
		if !ok {
			continue
		}
		spans = append(spans, OmittedAudioRange{Start: start, End: end})
	}
	merged := mergeOmittedRanges(spans)
	if len(merged) == 0 {
		return nil
	}
	bridged := []OmittedAudioRange{merged[0]}
	for _, next := range merged[1:] {
		last := &bridged[len(bridged)-1]
		if next.Start-last.End < speechPauseBridgeSeconds {
			if next.End > last.End {
				last.End = next.End
			}
			continue
		}
		bridged = append(bridged, next)
	}
	return bridged
}
