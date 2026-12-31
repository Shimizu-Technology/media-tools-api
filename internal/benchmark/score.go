package benchmark

import (
	"math"
	"sort"
	"strings"
	"unicode"
)

// Reference is the human-checked ground truth for one sample. Long sources
// carry checked excerpts (opening, middle, late, speaker changes, a seeded
// random span); short clips carry one excerpt covering the whole clip.
type Reference struct {
	Sample        string    `json:"sample"`
	Checked       bool      `json:"checked"`
	CheckedBy     string    `json:"checked_by"`
	DurationSec   float64   `json:"duration_sec"`
	Speakers      int       `json:"speakers"`
	Excerpts      []Excerpt `json:"excerpts"`
	Entities      []Entity  `json:"entities"`
	FigureAliases []string  `json:"figure_aliases,omitempty"`
	Silence       []Span    `json:"silence"`
	Anchors       []Anchor  `json:"anchors"`
}

// Excerpt is one checked span of reference speech.
type Excerpt struct {
	Start   float64 `json:"start"`
	End     float64 `json:"end"`
	Text    string  `json:"text"`
	Speaker string  `json:"speaker"`
	// Inaudible marks a checked span with no reliable words. A candidate must
	// declare a gap here or stay silent; it is excluded from word scoring.
	Inaudible bool `json:"inaudible"`
}

// Entity is a name, place, amount or date that must survive exactly.
// Aliases lists human-pinned normalized equivalents (for example "2027" when
// the verbatim reference reads "twenty twenty seven").
type Entity struct {
	Text     string   `json:"text"`
	Aliases  []string `json:"aliases,omitempty"`
	Critical bool     `json:"critical"`
}

// Span is a time range in source seconds.
type Span struct {
	Start  float64 `json:"start"`
	End    float64 `json:"end"`
	Reason string  `json:"reason,omitempty"`
}

// Anchor is a checked word at a checked source time.
type Anchor struct {
	Word string  `json:"word"`
	Time float64 `json:"time"`
}

// Hypothesis is the normalized output of one attempt.
type Hypothesis struct {
	Segments []Segment `json:"segments"`
	Gaps     []Span    `json:"gaps"`
}

// Segment is one span of recognized speech in source-relative seconds.
type Segment struct {
	Start   float64 `json:"start"`
	End     float64 `json:"end"`
	Text    string  `json:"text"`
	Speaker string  `json:"speaker,omitempty"`
	Words   []Word  `json:"words,omitempty"`
}

// Word carries optional word-level timing.
type Word struct {
	W     string  `json:"w"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// SampleScore is the per-sample result of one completed attempt.
type SampleScore struct {
	Categories     map[string]float64 `json:"categories"`
	Unsupported    []string           `json:"unsupported,omitempty"`
	Excluded       []string           `json:"excluded,omitempty"`
	WER            float64            `json:"wer"`
	Critical       []string           `json:"critical,omitempty"`
	Disqualify     []string           `json:"disqualify,omitempty"`
	Duplicates     int                `json:"duplicates"`
	HiddenOmission int                `json:"hidden_omissions"`
	DeclaredGaps   int                `json:"declared_gaps"`
}

// normalize lowercases, strips surrounding punctuation and joins digit
// groupings so "$1,250." and "1250" match. Letters with diacritics are kept:
// local spellings are meaning-bearing.
func normalize(text string) []string {
	var out []string
	for _, raw := range strings.Fields(strings.ToLower(text)) {
		var b strings.Builder
		rs := []rune(raw)
		for i, r := range rs {
			switch {
			case unicode.IsLetter(r) || unicode.IsDigit(r):
				b.WriteRune(r)
			case (r == ',' || r == '.') && i > 0 && i < len(rs)-1 && unicode.IsDigit(rs[i-1]) && unicode.IsDigit(rs[i+1]):
				if r == '.' {
					b.WriteRune(r)
				}
			case r == '\'' || r == '’':
				// keep contractions together: "don't" -> "dont"
			}
		}
		if b.Len() > 0 {
			out = append(out, b.String())
		}
	}
	return out
}

func isNumeric(tok string) bool {
	for _, r := range tok {
		if unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// wordErrors is the Levenshtein distance over tokens.
func wordErrors(ref, hyp []string) int {
	prev := make([]int, len(hyp)+1)
	cur := make([]int, len(hyp)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ref); i++ {
		cur[0] = i
		for j := 1; j <= len(hyp); j++ {
			cost := 1
			if ref[i-1] == hyp[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(hyp)]
}

func contains(haystack, needle []string) bool {
	if len(needle) == 0 {
		return false
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func overlaps(a0, a1, b0, b1 float64) float64 {
	return math.Max(0, math.Min(a1, b1)-math.Max(a0, b0))
}

// segmentsIn returns segments whose midpoint lies inside [start, end).
func segmentsIn(h Hypothesis, start, end float64) []Segment {
	var out []Segment
	for _, s := range h.Segments {
		mid := (s.Start + s.End) / 2
		if mid >= start && mid < end {
			out = append(out, s)
		}
	}
	return out
}

// structuralProblems finds output that cannot be cited safely: spans outside
// the source, reversed spans, or segments out of order.
func structuralProblems(h Hypothesis, duration float64) []string {
	var out []string
	last := -1.0
	for _, s := range h.Segments {
		if s.Start < 0 || s.End > duration+0.5 || s.End < s.Start {
			out = append(out, "broken citation: segment outside source or reversed")
			break
		}
		if s.Start < last {
			out = append(out, "broken citation: segments out of order")
			break
		}
		last = s.Start
	}
	return out
}

// unionDuration counts each second in the excerpt once. The input slice
// is scratch space, never the original gap list from the recording.
func unionDuration(ex Excerpt, spans []Span) float64 {
	sort.Slice(spans, func(i, j int) bool { return spans[i].Start < spans[j].Start })
	end := ex.Start
	var covered float64
	for _, span := range spans {
		next := min(ex.End, span.End)
		covered += max(0, next-max(end, span.Start))
		end = max(end, next)
	}
	return covered
}

// excerptCoverage distinguishes a missing interval from ordinary recognition
// errors. Boundary drift affects measured coverage, but a small trim alone
// does not disqualify a run. Never forgive a missing interior interval.
// words and segSpans come from the one-word-one-reference allocator so
// overlapping speakers cannot share the same output words.
func excerptCoverage(ex Excerpt, segSpans []Span, words int, gaps []Span, tolerance float64) (covered float64, declared, hidden bool) {
	spans := make([]Span, 0, len(gaps)+len(segSpans))
	spans = append(spans, gaps...)
	gapSeconds := unionDuration(ex, spans)
	duration := ex.End - ex.Start
	first, last := ex.End, ex.Start
	if words > 0 {
		for _, seg := range segSpans {
			if seg.End <= seg.Start {
				continue
			}
			first = min(first, max(ex.Start, seg.Start))
			last = max(last, min(ex.End, seg.End))
			spans = append(spans, seg)
		}
	}
	covered = unionDuration(ex, spans)
	// A full-width segment can contain almost no speech. Estimate the
	// expected words only for the time not explained by a declared gap.
	// Round to whole words so a token gap cannot change a borderline verdict.
	refWords := float64(len(normalize(ex.Text)))
	expected := int(math.Round(refWords * (duration - gapSeconds) / duration))
	if expected-words >= 2 && 2*words <= expected {
		covered = min(covered, gapSeconds+duration*float64(words)/refWords)
		return covered, gapSeconds > 0, true
	}
	if covered+1e-6 >= duration || words == 0 {
		return covered, gapSeconds > 0, covered+1e-6 < duration
	}
	// Allow at most the manifest tolerance and 10% of the excerpt per edge.
	// Expand only the outer speech boundaries, keeping real gaps in the middle.
	limit := min(tolerance, duration/10)
	if first > ex.Start && first-ex.Start <= limit {
		spans = append(spans, Span{Start: ex.Start, End: first})
	}
	if last < ex.End && ex.End-last <= limit {
		spans = append(spans, Span{Start: last, End: ex.End})
	}
	return covered, gapSeconds > 0, unionDuration(ex, spans)+1e-6 < duration
}

type speechUnit struct {
	start, end float64
	span       Span
	words      int
	wordTimed  bool
}

func hasCompleteWords(seg Segment, segToks []string) bool {
	if len(seg.Words) == 0 || len(segToks) == 0 {
		return false
	}
	count := 0
	for _, w := range seg.Words {
		toks := normalize(w.W)
		if len(toks) == 0 {
			continue
		}
		if w.Start < seg.Start-1e-6 || w.Start > seg.End+1e-6 {
			return false
		}
		count += len(toks)
	}
	return count == len(segToks)
}

func wordMid(w Word) float64 {
	if w.End > w.Start {
		return (w.Start + w.End) / 2
	}
	return w.Start
}

func extractSpeechUnits(h Hypothesis) []speechUnit {
	var units []speechUnit
	for _, seg := range h.Segments {
		segToks := normalize(seg.Text)
		if len(segToks) == 0 || seg.End <= seg.Start {
			continue
		}
		segSpan := Span{Start: seg.Start, End: seg.End}
		if hasCompleteWords(seg, segToks) {
			for _, w := range seg.Words {
				toks := normalize(w.W)
				if len(toks) == 0 {
					continue
				}
				end := w.End
				if end < w.Start {
					end = w.Start
				}
				units = append(units, speechUnit{
					start: w.Start, end: end, span: segSpan,
					words: len(toks), wordTimed: true,
				})
			}
			continue
		}
		units = append(units, speechUnit{
			start: seg.Start, end: seg.End, span: segSpan,
			words: len(segToks),
		})
	}
	return units
}

func unitMatchesExcerpt(u speechUnit, ex Excerpt) (bool, float64) {
	if u.wordTimed {
		mid := (u.start + u.end) / 2
		if mid >= ex.Start && mid < ex.End {
			return true, max(1e-6, u.end-u.start)
		}
		return false, 0
	}
	ov := overlaps(u.start, u.end, ex.Start, ex.End)
	return ov > 0, ov
}

// allocateCoverage assigns each hypothesis word to at most one audible
// reference excerpt using maximum flow, so overlapping speakers cannot share
// the same tokens and a single segment straddling consecutive checked windows
// can support both windows proportionally to their expected words.
func allocateCoverage(excerpts []Excerpt, h Hypothesis) (wordsByEx []int, spansByEx [][]Span) {
	nEx := len(excerpts)
	wordsByEx = make([]int, nEx)
	spansByEx = make([][]Span, nEx)
	units := extractSpeechUnits(h)
	nU := len(units)
	if nEx == 0 || nU == 0 {
		return wordsByEx, spansByEx
	}

	need := make([]int, nEx)
	for i, ex := range excerpts {
		if ex.Inaudible {
			continue
		}
		duration := ex.End - ex.Start
		gapSeconds := unionDuration(ex, append([]Span(nil), h.Gaps...))
		refWords := float64(len(normalize(ex.Text)))
		need[i] = max(0, int(math.Round(refWords*(duration-gapSeconds)/duration)))
	}

	type match struct {
		ex int
		ov float64
	}
	matches := make([][]match, nU)
	for uIdx, u := range units {
		for eIdx, ex := range excerpts {
			if ex.Inaudible {
				continue
			}
			if ok, ov := unitMatchesExcerpt(u, ex); ok {
				matches[uIdx] = append(matches[uIdx], match{ex: eIdx, ov: ov})
			}
		}
		sort.SliceStable(matches[uIdx], func(i, j int) bool {
			if matches[uIdx][i].ov != matches[uIdx][j].ov {
				return matches[uIdx][i].ov > matches[uIdx][j].ov
			}
			return matches[uIdx][i].ex < matches[uIdx][j].ex
		})
	}

	// Build flow network: 0 = source, 1..nU = units, nU+1..nU+nEx = excerpts, last = sink.
	type edge struct{ to, rev, cap int }
	sink := 1 + nU + nEx
	adj := make([][]edge, sink+1)
	addEdge := func(u, v, cap int) int {
		idx := len(adj[u])
		adj[u] = append(adj[u], edge{to: v, rev: len(adj[v]), cap: cap})
		adj[v] = append(adj[v], edge{to: u, rev: idx, cap: 0})
		return idx
	}

	uSrcEdge := make([]int, nU)
	for i, u := range units {
		uSrcEdge[i] = addEdge(0, 1+i, u.words)
	}
	type ueRef struct{ uIdx, eIdx, edgeIdx int }
	var ueRefs []ueRef
	for i := range units {
		for _, m := range matches[i] {
			idx := addEdge(1+i, 1+nU+m.ex, units[i].words)
			ueRefs = append(ueRefs, ueRef{uIdx: i, eIdx: m.ex, edgeIdx: idx})
		}
	}
	eSinkEdge := make([]int, nEx)
	for i := range excerpts {
		eSinkEdge[i] = addEdge(1+nU+i, sink, need[i])
	}

	// Phase 1: greedy initial flow preferring excerpts not yet covering the unit's span.
	coveredSoFar := make([][]Span, nEx)
	for i, u := range units {
		srcIdx := uSrcEdge[i]
		if adj[0][srcIdx].cap == 0 || len(matches[i]) == 0 {
			continue
		}
		// Order matching excerpts by how much new span time this unit adds.
		order := make([]int, len(matches[i]))
		for k := range order {
			order[k] = k
		}
		sort.SliceStable(order, func(a, b int) bool {
			ea, eb := matches[i][order[a]].ex, matches[i][order[b]].ex
			baseA := unionDuration(excerpts[ea], append([]Span(nil), coveredSoFar[ea]...))
			addA := unionDuration(excerpts[ea], append(append([]Span(nil), coveredSoFar[ea]...), u.span)) - baseA
			baseB := unionDuration(excerpts[eb], append([]Span(nil), coveredSoFar[eb]...))
			addB := unionDuration(excerpts[eb], append(append([]Span(nil), coveredSoFar[eb]...), u.span)) - baseB
			if math.Abs(addA-addB) > 1e-6 {
				return addA > addB
			}
			return matches[i][order[a]].ov > matches[i][order[b]].ov
		})
		for _, k := range order {
			remU := adj[0][srcIdx].cap
			if remU == 0 {
				break
			}
			eIdx := matches[i][k].ex
			sEdge := &adj[1+nU+eIdx][eSinkEdge[eIdx]]
			if sEdge.cap == 0 {
				continue
			}
			push := min(remU, sEdge.cap)
			// Find the unit->excerpt edge.
			for j := range adj[1+i] {
				if adj[1+i][j].to == 1+nU+eIdx {
					adj[0][srcIdx].cap -= push
					adj[1+i][adj[0][srcIdx].rev].cap += push
					adj[1+i][j].cap -= push
					adj[1+nU+eIdx][adj[1+i][j].rev].cap += push
					sEdge.cap -= push
					adj[sink][sEdge.rev].cap += push
					coveredSoFar[eIdx] = append(coveredSoFar[eIdx], u.span)
					break
				}
			}
		}
	}

	// Phase 2: DFS augmenting paths to guarantee maximum total word allocation.
	var dfs func(v, pushed int, seen []bool) int
	dfs = func(v, pushed int, seen []bool) int {
		if v == sink || pushed == 0 {
			return pushed
		}
		seen[v] = true
		for i := range adj[v] {
			e := &adj[v][i]
			if seen[e.to] || e.cap == 0 {
				continue
			}
			if tr := dfs(e.to, min(pushed, e.cap), seen); tr > 0 {
				e.cap -= tr
				adj[e.to][e.rev].cap += tr
				return tr
			}
		}
		return 0
	}
	for {
		seen := make([]bool, sink+1)
		if dfs(0, math.MaxInt, seen) == 0 {
			break
		}
	}

	for _, r := range ueRefs {
		used := units[r.uIdx].words - adj[1+r.uIdx][r.edgeIdx].cap
		if used > 0 {
			wordsByEx[r.eIdx] += used
			spansByEx[r.eIdx] = append(spansByEx[r.eIdx], units[r.uIdx].span)
		}
	}

	// Phase 3: assign any surplus words from units whose matching excerpts are
	// already at expected capacity so extra segments still contribute their span.
	for i, u := range units {
		rem := adj[0][uSrcEdge[i]].cap
		if rem == 0 || len(matches[i]) == 0 {
			continue
		}
		bestEx := matches[i][0].ex
		bestGain := -1.0
		for _, m := range matches[i] {
			base := unionDuration(excerpts[m.ex], append([]Span(nil), spansByEx[m.ex]...))
			gain := unionDuration(excerpts[m.ex], append(append([]Span(nil), spansByEx[m.ex]...), u.span)) - base
			if gain > bestGain+1e-6 {
				bestGain = gain
				bestEx = m.ex
			}
		}
		wordsByEx[bestEx] += rem
		spansByEx[bestEx] = append(spansByEx[bestEx], u.span)
	}
	return wordsByEx, spansByEx
}

// inaudibleOnlySpeech reports whether any hypothesis speech falls inside a
// checked inaudible excerpt where no audible excerpt is active.
func inaudibleOnlySpeech(ref Reference, h Hypothesis) bool {
	inAudible := func(at float64) bool {
		for _, ex := range ref.Excerpts {
			if !ex.Inaudible && at >= ex.Start && at < ex.End {
				return true
			}
		}
		return false
	}
	inInaudible := func(at float64) bool {
		for _, ex := range ref.Excerpts {
			if ex.Inaudible && at >= ex.Start && at < ex.End {
				return true
			}
		}
		return false
	}
	for _, seg := range h.Segments {
		segToks := normalize(seg.Text)
		if len(segToks) == 0 || seg.End <= seg.Start {
			continue
		}
		if hasCompleteWords(seg, segToks) {
			for _, w := range seg.Words {
				if len(normalize(w.W)) == 0 {
					continue
				}
				at := wordMid(w)
				if inInaudible(at) && !inAudible(at) {
					return true
				}
			}
			continue
		}
		mid := (seg.Start + seg.End) / 2
		if inInaudible(mid) && !inAudible(mid) {
			return true
		}
	}
	return false
}

// ScoreSample scores one completed attempt against its reference. Speed and
// cost are scored by the runner because they depend on timing and the whole
// candidate.
func ScoreSample(ref Reference, h Hypothesis, caps Capabilities, sc Scoring) SampleScore {
	out := SampleScore{Categories: map[string]float64{}}
	out.Disqualify = append(out.Disqualify, structuralProblems(h, ref.DurationSec)...)

	// Words and coverage over checked excerpts only.
	var refToks []string
	hypToks := checkedWords(ref, h)
	wordsByEx, spansByEx := allocateCoverage(ref.Excerpts, h)
	var represented, speechSeconds float64
	for i, ex := range ref.Excerpts {
		if ex.Inaudible {
			if unionDuration(ex, append([]Span(nil), h.Gaps...)) > 0 {
				out.DeclaredGaps++
			}
			continue
		}
		covered, declared, hidden := excerptCoverage(ex, spansByEx[i], wordsByEx[i], h.Gaps, sc.TimingToleranceSec)
		if declared {
			out.DeclaredGaps++
		}
		speechSeconds += ex.End - ex.Start
		refToks = append(refToks, normalize(ex.Text)...)
		represented += covered
		if hidden {
			out.HiddenOmission++
		}
	}
	if out.HiddenOmission > 0 {
		out.Disqualify = append(out.Disqualify, "hidden omission: checked speech missing without a declared gap")
	}
	if len(refToks) > 0 {
		out.WER = float64(wordErrors(refToks, hypToks)) / float64(len(refToks))
	}
	out.Categories[CatWords] = 100 * math.Max(0, 1-out.WER)
	coverage := 100.0
	if speechSeconds > 0 {
		coverage = 100 * represented / speechSeconds
	}
	// The other half of reliability (first-attempt completion) is added by
	// the runner; store coverage alone for now.
	out.Categories[CatReliable] = coverage

	// Duplicated boundaries: overlapping neighbours with identical text.
	for i := 1; i < len(h.Segments); i++ {
		a, b := h.Segments[i-1], h.Segments[i]
		if overlaps(a.Start, a.End, b.Start, b.End) > 0.5 && strings.Join(normalize(a.Text), " ") == strings.Join(normalize(b.Text), " ") {
			out.Duplicates++
		}
	}

	// Speech inside a checked silence control is fabricated.
	for _, sil := range ref.Silence {
		for _, s := range segmentsIn(h, sil.Start, sil.End) {
			if len(normalize(s.Text)) > 0 {
				out.Disqualify = append(out.Disqualify, "fabricated speech inside a silence control")
				break
			}
		}
	}
	if inaudibleOnlySpeech(ref, h) {
		out.Disqualify = append(out.Disqualify, "fabricated speech inside an inaudible span")
	}

	out.Categories[CatEntities] = entityScore(ref, hypToks, &out)
	scoreSpeakers(ref, h, caps, &out)
	scoreTiming(ref, h, caps, sc, &out)
	sort.Strings(out.Critical)
	return out
}

// excerptHypothesisText returns the hypothesis words falling inside ex for
// manual inspection, using word-level timestamps when complete and segment
// overlap otherwise.
func excerptHypothesisText(h Hypothesis, ex Excerpt) string {
	var parts []string
	for _, seg := range h.Segments {
		segToks := normalize(seg.Text)
		if len(segToks) == 0 || seg.End <= seg.Start {
			continue
		}
		if hasCompleteWords(seg, segToks) {
			for _, w := range seg.Words {
				if len(normalize(w.W)) == 0 {
					continue
				}
				at := wordMid(w)
				if at >= ex.Start && at < ex.End {
					parts = append(parts, w.W)
				}
			}
			continue
		}
		if overlaps(seg.Start, seg.End, ex.Start, ex.End) > 0 {
			parts = append(parts, seg.Text)
		}
	}
	return strings.Join(parts, " ")
}

// checkedWords walks output in transcript order. A segment whose span overlaps
// two simultaneous or adjacent audible speaker excerpts still contributes its
// tokens only once; when complete word-level timings are present, only words
// landing inside an audible excerpt are included.
func checkedWords(ref Reference, h Hypothesis) []string {
	// Unchecked portions of long recordings have no ground truth. A number
	// outside the annotated windows is neither a match nor a fabrication.
	var all []string
	for _, seg := range h.Segments {
		segToks := normalize(seg.Text)
		if len(segToks) == 0 || seg.End <= seg.Start {
			continue
		}
		if hasCompleteWords(seg, segToks) {
			for _, w := range seg.Words {
				wt := normalize(w.W)
				if len(wt) == 0 {
					continue
				}
				at := wordMid(w)
				for _, ex := range ref.Excerpts {
					if !ex.Inaudible && at >= ex.Start && at < ex.End {
						all = append(all, wt...)
						break
					}
				}
			}
			continue
		}
		for _, ex := range ref.Excerpts {
			if !ex.Inaudible && overlaps(seg.Start, seg.End, ex.Start, ex.End) > 0 {
				all = append(all, segToks...)
				break
			}
		}
	}
	return all
}

func entityScore(ref Reference, all []string, out *SampleScore) float64 {
	refNums := map[string]bool{}
	for _, ex := range ref.Excerpts {
		if ex.Inaudible {
			continue
		}
		for _, t := range normalize(ex.Text) {
			if isNumeric(t) {
				refNums[t] = true
			}
		}
	}
	for _, alias := range ref.FigureAliases {
		for _, t := range normalize(alias) {
			if isNumeric(t) {
				refNums[t] = true
			}
		}
	}
	found := 0
	for _, e := range ref.Entities {
		toks := normalize(e.Text)
		for _, t := range toks {
			if isNumeric(t) {
				refNums[t] = true
			}
		}
		matched := contains(all, toks)
		for _, alias := range e.Aliases {
			aliasToks := normalize(alias)
			for _, t := range aliasToks {
				if isNumeric(t) {
					refNums[t] = true
				}
			}
			if !matched && contains(all, aliasToks) {
				matched = true
			}
		}
		if matched {
			found++
		} else if e.Critical {
			out.Critical = append(out.Critical, "missing critical entity "+strings.Join(toks, " "))
		}
	}
	unexpected := 0
	for _, token := range all {
		if isNumeric(token) && !refNums[token] {
			unexpected++
			out.Critical = append(out.Critical, "unsupported figure "+token)
			out.Disqualify = append(out.Disqualify, "fabricated figure in checked speech: "+token)
		}
	}
	// F1 = 2TP / (2TP + FP + FN). Only annotated entities are expected.
	if len(ref.Entities)+unexpected == 0 {
		return 100
	}
	return 200 * float64(found) / float64(len(ref.Entities)+found+unexpected)
}

// scoreSpeakers computes 100*(1-DER) over checked speaker time,
// mapping anonymous hypothesis labels to reference speakers with the best
// one-to-one assignment. Single-speaker references are excluded for every
// candidate.
func scoreSpeakers(ref Reference, h Hypothesis, caps Capabilities, out *SampleScore) {
	if ref.Speakers < 2 {
		out.Excluded = append(out.Excluded, CatSpeakers)
		return
	}
	labeled := false
	for _, s := range h.Segments {
		labeled = labeled || s.Speaker != ""
	}
	if !caps.Speakers || !labeled {
		out.Unsupported = append(out.Unsupported, CatSpeakers)
		out.Categories[CatSpeakers] = 0
		return
	}
	// Keep every active speaker in each 100 ms frame. Overlap contributes
	// one unit of reference time per speaker, not just the last label seen.
	const step = 0.1
	frames := map[int]map[string]bool{}
	for _, ex := range ref.Excerpts {
		if ex.Inaudible || ex.Speaker == "" {
			continue
		}
		for k := int(math.Ceil(ex.Start/step - 0.5)); (float64(k)+0.5)*step < ex.End; k++ {
			if frames[k] == nil {
				frames[k] = map[string]bool{}
			}
			frames[k][ex.Speaker] = true
		}
	}
	if len(frames) == 0 {
		out.Excluded = append(out.Excluded, CatSpeakers)
		return
	}
	co := map[[2]string]int{}
	refSet, hypSet := map[string]bool{}, map[string]bool{}
	reference, total := 0, 0
	for k, active := range frames {
		at := (float64(k) + 0.5) * step
		predicted := map[string]bool{}
		for _, seg := range h.Segments {
			if seg.Speaker != "" && seg.Start <= at && at < seg.End {
				predicted[seg.Speaker] = true
			}
		}
		reference += len(active)
		total += max(len(active), len(predicted))
		for r := range active {
			refSet[r] = true
			for h := range predicted {
				hypSet[h] = true
				co[[2]string{r, h}]++
			}
		}
	}
	best := bestAssignment(keys(refSet), keys(hypSet), co)
	der := float64(total-best) / float64(reference)
	out.Categories[CatSpeakers] = 100 * math.Max(0, 1-der)
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// bestAssignment maximizes matched frames over one-to-one label mappings by
// exhaustive search. Checked excerpts rarely hold more than a handful of
// speakers; beyond eight labels it falls back to greedy matching.
func bestAssignment(refs, hyps []string, co map[[2]string]int) int {
	if len(hyps) > 8 || len(refs) > 8 {
		used := map[string]bool{}
		total := 0
		for _, r := range refs {
			bestH, bestN := "", 0
			for _, h := range hyps {
				if !used[h] && co[[2]string{r, h}] > bestN {
					bestH, bestN = h, co[[2]string{r, h}]
				}
			}
			if bestH != "" {
				used[bestH] = true
				total += bestN
			}
		}
		return total
	}
	used := make([]bool, len(hyps))
	var rec func(i int) int
	rec = func(i int) int {
		if i == len(refs) {
			return 0
		}
		best := rec(i + 1) // leave this reference speaker unmatched
		for j, h := range hyps {
			if used[j] {
				continue
			}
			used[j] = true
			if v := co[[2]string{refs[i], h}] + rec(i+1); v > best {
				best = v
			}
			used[j] = false
		}
		return best
	}
	return rec(0)
}

// scoreTiming is the fraction of checked anchors whose word appears within the
// tolerance of its reference time.
func scoreTiming(ref Reference, h Hypothesis, caps Capabilities, sc Scoring, out *SampleScore) {
	if len(ref.Anchors) == 0 {
		out.Excluded = append(out.Excluded, CatTiming)
		return
	}
	if !caps.Timestamps {
		out.Unsupported = append(out.Unsupported, CatTiming)
		out.Categories[CatTiming] = 0
		return
	}
	tol := sc.TimingToleranceSec
	hit := 0
	for _, a := range ref.Anchors {
		best := nearestAnchor(h, a)
		if math.Abs(best-a.Time) <= tol {
			hit++
		}
	}
	out.Categories[CatTiming] = 100 * float64(hit) / float64(len(ref.Anchors))
}

// Inspection and scoring must pick the same occurrence of a repeated word.
func nearestAnchor(h Hypothesis, a Anchor) float64 {
	want := strings.Join(normalize(a.Word), " ")
	best := math.Inf(1)
	consider := func(word string, at float64) {
		if word == want && math.Abs(at-a.Time) < math.Abs(best-a.Time) {
			best = at
		}
	}
	for _, seg := range h.Segments {
		if len(seg.Words) > 0 {
			for _, word := range seg.Words {
				consider(strings.Join(normalize(word.W), " "), word.Start)
			}
			continue
		}
		tokens := normalize(seg.Text)
		for i, t := range tokens {
			consider(t, seg.Start+(seg.End-seg.Start)*float64(i)/float64(len(tokens)))
		}
	}
	return best
}
