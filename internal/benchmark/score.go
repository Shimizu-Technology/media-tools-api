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
	Sample      string    `json:"sample"`
	Checked     bool      `json:"checked"`
	CheckedBy   string    `json:"checked_by"`
	DurationSec float64   `json:"duration_sec"`
	Speakers    int       `json:"speakers"`
	Excerpts    []Excerpt `json:"excerpts"`
	Entities    []Entity  `json:"entities"`
	Silence     []Span    `json:"silence"`
	Anchors     []Anchor  `json:"anchors"`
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
type Entity struct {
	Text     string `json:"text"`
	Critical bool   `json:"critical"`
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

// ScoreSample scores one completed attempt against its reference. Speed and
// cost are scored by the runner because they depend on timing and the whole
// candidate.
func ScoreSample(ref Reference, h Hypothesis, caps Capabilities, sc Scoring) SampleScore {
	out := SampleScore{Categories: map[string]float64{}}
	out.Disqualify = append(out.Disqualify, structuralProblems(h, ref.DurationSec)...)

	// Words and coverage over checked excerpts only.
	var refToks, hypToks []string
	represented, speechSpans := 0, 0
	for _, ex := range ref.Excerpts {
		segs := segmentsIn(h, ex.Start, ex.End)
		gapDeclared := false
		for _, g := range h.Gaps {
			if overlaps(g.Start, g.End, ex.Start, ex.End) > 0 {
				gapDeclared = true
			}
		}
		if gapDeclared {
			out.DeclaredGaps++
		}
		if ex.Inaudible {
			continue
		}
		speechSpans++
		refToks = append(refToks, normalize(ex.Text)...)
		var exHyp []string
		for _, s := range segs {
			exHyp = append(exHyp, normalize(s.Text)...)
		}
		hypToks = append(hypToks, exHyp...)
		switch {
		case len(exHyp) > 0 || gapDeclared:
			represented++
		default:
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
	if speechSpans > 0 {
		coverage = 100 * float64(represented) / float64(speechSpans)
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

	out.Categories[CatEntities] = entityScore(ref, h, &out)
	scoreSpeakers(ref, h, caps, &out)
	scoreTiming(ref, h, caps, sc, &out)
	sort.Strings(out.Critical)
	return out
}

func entityScore(ref Reference, h Hypothesis, out *SampleScore) float64 {
	var all []string
	for _, s := range h.Segments {
		all = append(all, normalize(s.Text)...)
	}
	refNums := map[string]bool{}
	for _, ex := range ref.Excerpts {
		for _, t := range normalize(ex.Text) {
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
		if contains(all, toks) {
			found++
		} else if e.Critical {
			out.Critical = append(out.Critical, "missing critical entity "+strings.Join(toks, " "))
		}
	}
	recall := 1.0
	if len(ref.Entities) > 0 {
		recall = float64(found) / float64(len(ref.Entities))
	}
	// Precision over numbers: an amount or date the reference never says is a
	// fabricated figure and always critical.
	hypNums, goodNums := 0, 0
	for _, t := range all {
		if !isNumeric(t) {
			continue
		}
		hypNums++
		if refNums[t] {
			goodNums++
		} else {
			out.Critical = append(out.Critical, "unsupported figure "+t)
		}
	}
	precision := 1.0
	if hypNums > 0 {
		precision = float64(goodNums) / float64(hypNums)
	}
	if precision+recall == 0 {
		return 0
	}
	return 100 * 2 * precision * recall / (precision + recall)
}

// scoreSpeakers computes 100*(1-DER) on a 0.1 s grid over checked excerpts,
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
	const step = 0.1
	type frame struct{ ref, hyp string }
	var frames []frame
	for _, ex := range ref.Excerpts {
		if ex.Inaudible || ex.Speaker == "" {
			continue
		}
		for t := ex.Start + step/2; t < ex.End; t += step {
			hyp := ""
			for _, s := range h.Segments {
				if t >= s.Start && t < s.End {
					hyp = s.Speaker
				}
			}
			frames = append(frames, frame{ex.Speaker, hyp})
		}
	}
	if len(frames) == 0 {
		out.Excluded = append(out.Excluded, CatSpeakers)
		return
	}
	co := map[[2]string]int{}
	refSet, hypSet := map[string]bool{}, map[string]bool{}
	for _, f := range frames {
		refSet[f.ref] = true
		if f.hyp != "" {
			hypSet[f.hyp] = true
			co[[2]string{f.ref, f.hyp}]++
		}
	}
	refs, hyps := keys(refSet), keys(hypSet)
	best := bestAssignment(refs, hyps, co)
	der := 1 - float64(best)/float64(len(frames))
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
		want := strings.Join(normalize(a.Word), " ")
		ok := false
		for _, s := range h.Segments {
			if len(s.Words) > 0 {
				for _, w := range s.Words {
					if strings.Join(normalize(w.W), " ") == want && math.Abs(w.Start-a.Time) <= tol {
						ok = true
					}
				}
				continue
			}
			// Without word timing, estimate each word's time by its position in
			// the segment. Long segments therefore cannot claim precise timing.
			toks := normalize(s.Text)
			for i, t := range toks {
				est := s.Start + (s.End-s.Start)*float64(i)/float64(len(toks))
				if t == want && math.Abs(est-a.Time) <= tol {
					ok = true
				}
			}
		}
		if ok {
			hit++
		}
	}
	out.Categories[CatTiming] = 100 * float64(hit) / float64(len(ref.Anchors))
}
