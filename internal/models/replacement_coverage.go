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
	// List a few ranges so a stored error message stays readable.
	const shown = 5
	parts := make([]string, 0, min(len(ranges), shown)+1)
	for _, r := range ranges[:min(len(ranges), shown)] {
		parts = append(parts, fmt.Sprintf("%s–%s", FormatRangeClock(r.Start), FormatRangeClock(r.End)))
	}
	if len(ranges) > shown {
		parts = append(parts, fmt.Sprintf("and %d more", len(ranges)-shown))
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

// Speech retention. A retry can look complete while dropping speech the
// earlier transcript held: repeat cleanup removes segments without declaring
// a gap, and Whisper can put filler over real speech. Timestamps and pause
// boundaries also shift between runs, so every rule is judged by the earlier
// words a stretch held and whether the retry kept them nearby, not by time
// alone.
const (
	// Earlier pauses shorter than this count as speaking time.
	speechPauseBridgeSeconds = 5.0
	// One uncovered span this long, holding real earlier words the retry
	// did not keep nearby, rejects.
	minLostSpeechSeconds = 8.0
	// Earlier words per second inside an uncovered span for it to count as
	// speech. Conversational speech runs at roughly two to three; a segment
	// stretched over silence or a "Thank you." hallucination runs well under one.
	minLostSpeechWordsPerSecond = 0.75
	// Words that leave an uncovered span may reappear in the retry a few
	// seconds away (a pause split out of a long segment, shifted boundaries).
	// Only a shortfall of words over the span plus this much context on each
	// side counts as loss, and it must be at least half the span's words.
	lostSpeechContextSeconds  = 15.0
	minLostSpeechShortfallPct = 0.5
	// Many shorter losses together reject once they held this share of the
	// earlier transcript's timed words.
	maxLostSpeechShare = 0.15
	minLostWords       = 5
	// A retry can also keep the time covered while losing the words, for
	// example a filler phrase over a full 30s segment. Sliding windows compare
	// earlier and new words over the same stretch of time: a window with
	// steady earlier speech collapses when the retry keeps under 30% of it.
	// Recordings whose earlier speech spans under one window skip this rule
	// (leading silence aside); their word totals and uncovered spans decide.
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
	// Scripts written without spaces count this many characters as a word,
	// so Japanese, Chinese or Thai speech is not mistaken for silence.
	unspacedRunesPerWord = 2.0
)

// EvaluateSpeechRetention rejects a retry that dropped earlier speech without
// declaring a gap (#150). Call it only when an earlier usable transcript
// exists. priorWords and candidateWords are the stored word counts.
//
// Known limits. Each fails safe (the earlier transcript is kept) unless noted:
//   - An earlier transcript without timestamps is judged by word counts
//     alone, so a correct retry of an untimed stored loop can be rejected.
//   - Filler over less than about 20s of steady speech can pass (not safe:
//     the retry is accepted).
//   - A dropped stretch of about 10s, occasionally up to 20s, can pass
//     when, within lostSpeechContextSeconds of it, the retry heard many
//     more words in a sparse stretch than the earlier transcript did (not
//     safe: counts cannot tell new words from moved ones; see #188).
//   - Stored loops shorter than storedRepeatRunMin, or inside one segment,
//     still count as speech.
//   - Sparse speech just above minLostSpeechWordsPerSecond next to a long
//     pause can be rejected when a retry re-segments it.
//   - Speech that moves into an earlier pause of speechPauseBridgeSeconds or
//     more does not count as kept, so a uniform shift of about a second
//     around long pauses can reject a retry that kept every word.
//   - A small loss right beside a kept split-out pause rejects the retry.
//   - An earlier transcript whose segments stretch over long silences
//     (beyond about 8s) after most stretches of speech can reject a retry
//     that times those silences properly; so can shorter silences (about
//     4-9s) inside only some segments, when the retry also has 5-10% fewer
//     words.
//   - Segments without usable timestamps do not count toward a timed
//     retry's words.
func EvaluateSpeechRetention(priorWords int, priorSegments []MediaSegment, candidateWords int, candidateSegments []MediaSegment) ReplacementCoverageDecision {
	// Compare against the earlier transcript without any stored loop, so a
	// retry that correctly drops a hallucination is not "losing speech".
	priorSegments, loopWords := dropStoredRepeatLoops(priorSegments)
	priorWords = max(priorWords-loopWords, 0)
	priorSpeech := speechIntervals(priorSegments)
	// Only the earlier speech is bridged. Bridging the candidate too would
	// fill its short gaps and hide speech it dropped a few seconds at a time.
	candidateSpeech := timedIntervals(candidateSegments)
	if len(priorSpeech) > 0 && len(candidateSpeech) == 0 {
		// Replacing timed segments with untimed text would silently remove
		// seeking and timestamped citations.
		return ReplacementCoverageDecision{
			Accepted: false,
			Reason:   "The new transcription attempt came back without timestamps, so your earlier transcript was kept.",
		}
	}
	if len(priorSpeech) > 0 {
		prior := newTimedWordIndex(priorSegments)
		candidate := newTimedWordIndex(candidateSegments)
		// With timestamps, the word-count check below compares counted word
		// units, which handle scripts written without spaces; stored word
		// counts only split on spaces.
		priorWords = int(math.Round(prior.total))
		candidateWords = int(math.Round(candidate.total))
		reject := lostSpeechSpans(prior, candidate, priorSpeech, candidateSpeech)
		if len(reject) == 0 && priorSpeech[len(priorSpeech)-1].End-priorSpeech[0].Start >= speechWindowSeconds {
			reject = collapsedSpeechWindows(prior, candidate, priorSpeech, priorSpeech[len(priorSpeech)-1].End)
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

// lostSpeechSpans returns the earlier speaking time the candidate does not
// cover and did not make up nearby: one such span of minLostSpeechSeconds,
// or all of them once together they held maxLostSpeechShare of the earlier
// words.
//
// Two guards keep the word comparison honest. Candidate words only count
// where the earlier transcript had speech: words in a gap the retry
// repaired are new speech, not a replacement for speech it lost nearby. And
// spans whose context windows overlap share one shortfall, so a handful of
// missing words is not counted once per pause around them. A kept pause
// right beside a real loss shares that loss's shortfall and can be named in
// the rejection: the retry did lose speech there, so it fails safe. (Words
// cannot be told apart by count alone, so subtracting a neighbour's words
// would let kept pauses cancel real losses.)
func lostSpeechSpans(prior, candidate timedWordIndex, priorSpeech, candidateSpeech []OmittedAudioRange) []OmittedAudioRange {
	type lostSpan struct {
		span OmittedAudioRange
		lost float64
	}
	var spans []lostSpan
	for _, span := range subtractOmittedRanges(priorSpeech, candidateSpeech, coverageIntervalEpsilon) {
		duration := span.End - span.Start
		words := prior.within(span.Start, span.End)
		if words < minLostSpeechWordsPerSecond*duration {
			continue
		}
		from, to := span.Start-lostSpeechContextSeconds, span.End+lostSpeechContextSeconds
		shortfall := prior.within(from, to) - candidate.withinRanges(priorSpeech, from, to)
		if shortfall < minLostSpeechShortfallPct*words {
			continue
		}
		spans = append(spans, lostSpan{span: span, lost: math.Min(words, shortfall)})
	}
	var single, counted []OmittedAudioRange
	lostWords, lostSeconds := 0.0, 0.0
	// Spans come back in time order, so overlapping contexts are adjacent.
	for i := 0; i < len(spans); {
		from, to := spans[i].span.Start-lostSpeechContextSeconds, spans[i].span.End+lostSpeechContextSeconds
		j := i + 1
		for j < len(spans) && spans[j].span.Start-lostSpeechContextSeconds <= to {
			to = spans[j].span.End + lostSpeechContextSeconds
			j++
		}
		net := math.Max(prior.within(from, to)-candidate.withinRanges(priorSpeech, from, to), 0)
		groupLost := 0.0
		for _, s := range spans[i:j] {
			groupLost += s.lost
		}
		// The group's net shortfall caps only the summed loss, so words
		// counted by several spans add up once. A long span is judged on
		// its own context: surpluses further away in the group must not
		// cancel it.
		groupLost = math.Min(groupLost, net)
		for _, s := range spans[i:j] {
			if s.span.End-s.span.Start >= minLostSpeechSeconds && s.lost >= minLostWords {
				single = append(single, s.span)
			}
		}
		if groupLost > 0 {
			lostWords += groupLost
			for _, s := range spans[i:j] {
				counted = append(counted, s.span)
				lostSeconds += s.span.End - s.span.Start
			}
		}
		i = j
	}
	if len(single) > 0 {
		return single
	}
	if lostSeconds >= minLostSpeechSeconds && lostWords >= minLostWords && lostWords >= maxLostSpeechShare*prior.total {
		return counted
	}
	return nil
}

// collapsedSpeechWindows returns the stretches where the earlier transcript
// had steady speech and the candidate kept under minWindowKeptShare of its
// words, merged into ranges. Candidate words count only within the earlier
// speaking time, as in lostSpeechSpans. speechEnd is at least
// speechWindowSeconds.
func collapsedSpeechWindows(prior, candidate timedWordIndex, priorSpeech []OmittedAudioRange, speechEnd float64) []OmittedAudioRange {
	starts := []float64{}
	for start := 0.0; start+speechWindowSeconds < speechEnd; start += speechWindowStepSeconds {
		starts = append(starts, start)
	}
	starts = append(starts, speechEnd-speechWindowSeconds)
	var collapsed []OmittedAudioRange
	for _, start := range starts {
		end := start + speechWindowSeconds
		earlier := prior.within(start, end)
		if earlier < minLostWords || earlier < minWindowSpeechWordsPerSecond*speechWindowSeconds {
			continue
		}
		if candidate.withinRanges(priorSpeech, start, end) < minWindowKeptShare*earlier {
			collapsed = append(collapsed, OmittedAudioRange{Start: start, End: end})
		}
	}
	return mergeOmittedRanges(collapsed)
}

// timedWords is one timed segment's span and estimated word count.
type timedWords struct {
	start, end, words float64
}

// timedWordIndex answers "how many words fall between two times" for a set
// of timed segments, giving each segment's words to the range in proportion
// to their overlap. Segments are sorted by start once, so each query only
// visits segments that can overlap it.
type timedWordIndex struct {
	segments    []timedWords
	maxDuration float64
	total       float64
}

func newTimedWordIndex(segments []MediaSegment) timedWordIndex {
	index := timedWordIndex{segments: make([]timedWords, 0, len(segments))}
	for _, segment := range segments {
		start, end, ok := segmentSeconds(segment)
		if !ok {
			continue
		}
		words := segmentWordUnits(segment.Text)
		index.segments = append(index.segments, timedWords{start: start, end: end, words: words})
		index.maxDuration = math.Max(index.maxDuration, end-start)
		index.total += words
	}
	sort.Slice(index.segments, func(i, j int) bool { return index.segments[i].start < index.segments[j].start })
	return index
}

func (index timedWordIndex) within(from, to float64) float64 {
	first := sort.Search(len(index.segments), func(i int) bool {
		return index.segments[i].start >= from-index.maxDuration
	})
	total := 0.0
	for _, segment := range index.segments[first:] {
		if segment.start >= to {
			break
		}
		overlap := math.Min(segment.end, to) - math.Max(segment.start, from)
		if overlap > 0 {
			total += segment.words * overlap / (segment.end - segment.start)
		}
	}
	return total
}

// withinRanges counts words between from and to that also fall inside one
// of ranges, which are sorted and do not overlap.
func (index timedWordIndex) withinRanges(ranges []OmittedAudioRange, from, to float64) float64 {
	total := 0.0
	for _, r := range ranges {
		if r.End <= from {
			continue
		}
		if r.Start >= to {
			break
		}
		total += index.within(math.Max(from, r.Start), math.Min(to, r.End))
	}
	return total
}

// segmentWordUnits counts words, treating each unspacedRunesPerWord
// characters of a script written without spaces as one word.
func segmentWordUnits(text string) float64 {
	unspaced := 0
	words := 0
	inWord := false
	for _, r := range text {
		switch {
		case isUnspacedScript(r):
			unspaced++
			inWord = false
		case unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || unicode.IsControl(r):
			// Zero-width spaces mark word breaks in Thai or Khmer text.
			inWord = false
		case unicode.IsPunct(r) || unicode.IsSymbol(r):
			// Punctuation and symbols neither start nor end a word, so
			// "don't" is one word and "。。。" or "♪" adds none.
		default:
			if !inWord {
				words++
				inWord = true
			}
		}
	}
	return float64(words) + float64(unspaced)/unspacedRunesPerWord
}

func isUnspacedScript(r rune) bool {
	// The Katakana prolonged sound mark (as in コーヒー) is in Unicode's
	// Common script but is part of the word.
	return r == 'ー' || unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar)
}

// dropStoredRepeatLoops removes each long run of a repeated short phrase and
// reports how many stored words (as word_count counts them) the run held.
// The whole run goes: keeping one copy would leave a stretch of hallucinated
// text the retry is then blamed for dropping.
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
			for _, segment := range segments[i:j] {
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
// "thank you" compare equal. Combining marks stay with their letters, so a
// Thai or Khmer phrase is not split into many short tokens.
func segmentKeyWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && r != '\''
	})
}

// segmentSeconds returns a segment's span in seconds when its timestamps are
// usable.
func segmentSeconds(segment MediaSegment) (float64, float64, bool) {
	if segment.StartMS == nil || segment.EndMS == nil || *segment.EndMS <= *segment.StartMS || *segment.StartMS < 0 {
		return 0, 0, false
	}
	return float64(*segment.StartMS) / 1000, float64(*segment.EndMS) / 1000, true
}

// timedIntervals merges overlapping timestamped segments into spans in
// seconds without bridging pauses. Segments without usable timestamps are
// ignored.
func timedIntervals(segments []MediaSegment) []OmittedAudioRange {
	spans := make([]OmittedAudioRange, 0, len(segments))
	for _, segment := range segments {
		start, end, ok := segmentSeconds(segment)
		if !ok {
			continue
		}
		spans = append(spans, OmittedAudioRange{Start: start, End: end})
	}
	return mergeOmittedRanges(spans)
}

// speechIntervals merges timestamped segments into speaking spans in seconds,
// bridging pauses shorter than speechPauseBridgeSeconds.
func speechIntervals(segments []MediaSegment) []OmittedAudioRange {
	merged := timedIntervals(segments)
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
