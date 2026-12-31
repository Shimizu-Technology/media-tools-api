package benchmark

import (
	"cmp"
	"math"
	"slices"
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
	OverlapUnclear bool               `json:"overlap_unclear,omitempty"`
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
			case r == '-' || r == '−' || (r >= '\u2010' && r <= '\u2013'):
				// Treat typographic hyphens, figure dashes and en dashes
				// like ASCII hyphens when they precede a number.
				// Keep negative amounts (including -$300) and preserve
				// digit separators so 10-20 cannot become 1020.
				next := i + 1
				if next < len(rs) && unicode.Is(unicode.Sc, rs[next]) {
					next++
				}
				if next < len(rs) && unicode.IsDigit(rs[next]) && (b.Len() == 0 || i > 0 && unicode.IsDigit(rs[i-1])) {
					b.WriteByte('-')
				}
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
		if s.Start == s.End && len(normalize(s.Text)) > 0 {
			out = append(out, "broken citation: speech segment has no duration")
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

const boundaryEpsilon = 1e-6 // floating-point rounding in seconds

func edgeAllowance(ex Excerpt, tolerance float64) float64 {
	return min(tolerance, (ex.End-ex.Start)/10)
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
	if covered+boundaryEpsilon >= duration || words == 0 {
		return covered, gapSeconds > 0, covered+boundaryEpsilon < duration
	}
	// Allow at most the manifest tolerance and 10% of the excerpt per edge.
	// Expand only the outer speech boundaries, keeping real gaps in the middle.
	limit := edgeAllowance(ex, tolerance)
	if first > ex.Start && first-ex.Start <= limit+boundaryEpsilon {
		spans = append(spans, Span{Start: ex.Start, End: first})
	}
	if last < ex.End && ex.End-last <= limit+boundaryEpsilon {
		spans = append(spans, Span{Start: last, End: ex.End})
	}
	return covered, gapSeconds > 0, unionDuration(ex, spans)+boundaryEpsilon < duration
}

type speechUnit struct {
	start, end    float64
	span          Span
	token, phrase string
	segment       int
	wordTimed     bool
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
		if w.Start < seg.Start-1e-6 || w.Start > seg.End+1e-6 || w.End != 0 && (w.End < w.Start || w.End > seg.End+1e-6) {
			return false
		}
		// An alignment can locate the transcript, never rewrite its words.
		for _, token := range toks {
			if count >= len(segToks) || segToks[count] != token {
				return false
			}
			count++
		}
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
	for index, seg := range h.Segments {
		segToks := normalize(seg.Text)
		if len(segToks) == 0 || seg.End <= seg.Start {
			continue
		}
		segSpan := Span{Start: seg.Start, End: seg.End}
		// Keep the phrase to distinguish overlapping speakers, including
		// turns split across multiple segments or sharing common words.
		phrase := " " + strings.Join(segToks, " ") + " "
		if hasCompleteWords(seg, segToks) {
			for _, w := range seg.Words {
				for _, token := range normalize(w.W) {
					units = append(units, speechUnit{
						start: w.Start, end: max(w.Start, w.End), span: segSpan,
						segment: index, token: token, phrase: phrase, wordTimed: true,
					})
				}
			}
			continue
		}
		for _, token := range segToks {
			units = append(units, speechUnit{
				start: seg.Start, end: seg.End, span: segSpan,
				segment: index, token: token, phrase: phrase,
			})
		}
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

// Keep ambiguous words separate from the measured coverage. A tied
// word could explain a gap, but cannot excuse missing speech elsewhere.
// A word placed by timing alone may instead belong to a trimmed neighbour.
type overlapEvidence struct {
	tied        []Span
	alternative []Span
}

type coverageMatch struct {
	excerpt, edge, affinity        int
	gain, overlap, distance, drift float64
}

// A merged segment can straddle a speaker tie and an adjacent turn.
// Only a word match resolves that ambiguity. Raw distance would favour
// longer turns and let tiny trims change measured coverage.
func resolveCoverageTie(eligible, tied []coverageMatch, segmentHits []int, evidence []overlapEvidence, span Span) []coverageMatch {
	if slices.ContainsFunc(eligible, func(m coverageMatch) bool { return m.affinity > 0 }) {
		return slices.DeleteFunc(eligible, func(m coverageMatch) bool { return m.affinity == 0 })
	}

	// Every tied group is plausible independently. The two boundary
	// distances can each drift by the same allowance as excerptCoverage.
	// Timing can justify review of an adjacent turn, never award it words.
	reviewLimit := 0.0
	for _, m := range tied {
		evidence[m.excerpt].tied = append(evidence[m.excerpt].tied, span)
		reviewLimit = max(reviewLimit, m.distance+m.drift)
	}
	for _, m := range eligible {
		if segmentHits[m.excerpt] > 0 || m.distance-m.drift <= reviewLimit+boundaryEpsilon {
			evidence[m.excerpt].tied = append(evidence[m.excerpt].tied, span)
		}
	}
	return nil
}

// allocateCoverage assigns each hypothesis word to at most one audible
// reference excerpt using maximum flow, so overlapping speakers cannot share
// the same tokens and a single segment straddling consecutive checked windows
// can support both windows proportionally to their expected words.
func allocateCoverage(excerpts []Excerpt, units []speechUnit, gaps []Span, tolerance float64) (wordsByEx []int, spansByEx [][]Span, overlapHints []overlapEvidence) {
	nEx := len(excerpts)
	wordsByEx = make([]int, nEx)
	spansByEx = make([][]Span, nEx)
	overlapHints = make([]overlapEvidence, nEx)
	nU := len(units)
	if nEx == 0 || nU == 0 {
		return wordsByEx, spansByEx, overlapHints
	}

	need := make([]int, nEx)
	phrases := make([]string, nEx)
	vocab := make([]map[string]bool, nEx)
	for i, ex := range excerpts {
		if ex.Inaudible {
			continue
		}
		duration := ex.End - ex.Start
		gapSeconds := unionDuration(ex, slices.Clone(gaps))
		tokens := normalize(ex.Text)
		phrases[i] = " " + strings.Join(tokens, " ") + " "
		vocab[i] = make(map[string]bool, len(tokens))
		for _, token := range tokens {
			vocab[i][token] = true
		}
		refWords := float64(len(tokens))
		need[i] = max(0, int(math.Round(refWords*(duration-gapSeconds)/duration)))
	}

	// Each source edge represents one word. A sink edge
	// caps the words assigned to an excerpt at its expected count.
	type edge struct{ to, rev, cap int }
	sink := 1 + nU + nEx
	adj := make([][]edge, sink+1)
	addEdge := func(u, v, cap int) int {
		idx := len(adj[u])
		adj[u] = append(adj[u], edge{to: v, rev: len(adj[v]), cap: cap})
		adj[v] = append(adj[v], edge{to: u, rev: idx, cap: 0})
		return idx
	}
	push := func(from, index, amount int) {
		e := &adj[from][index]
		e.cap -= amount
		adj[e.to][e.rev].cap += amount
	}

	// Segments arrive in start-time order. Only the furthest end of
	// previously assigned speech can overlap the next segment. Prefer
	// turns gaining the most checked time, then the closest timing match.
	lastEnd := make([]float64, nEx)
	toSink := make([]int, nEx)
	for i := range excerpts {
		toSink[i] = addEdge(1+nU+i, sink, need[i])
		lastEnd[i] = excerpts[i].Start
	}
	fromSource := make([]int, nU)
	matches := make([][]coverageMatch, nU)
	// A recognition error cannot by itself prove that a second speaker
	// was present. Count matching words across the whole segment first,
	// so an error at the start and one at the end get the same treatment.
	segmentHits := make([]int, nEx)
	segmentEnd := 0
	for i, u := range units {
		if i == segmentEnd {
			clear(segmentHits)
			for segmentEnd < nU && units[segmentEnd].segment == u.segment {
				word := units[segmentEnd]
				for j, ex := range excerpts {
					if vocab[j][word.token] {
						if ok, _ := unitMatchesExcerpt(word, ex); ok {
							segmentHits[j]++
						}
					}
				}
				segmentEnd++
			}
		}
		for j, ex := range excerpts {
			if ex.Inaudible {
				continue
			}
			if ok, ov := unitMatchesExcerpt(u, ex); ok {
				gain := overlaps(u.span.Start, u.span.End, lastEnd[j], ex.End)
				affinity := 0
				if vocab[j][u.token] {
					affinity = 1
					if u.phrase == phrases[j] {
						affinity = 3
					} else if strings.Contains(phrases[j], u.phrase) {
						affinity = 2
					}
				}
				matches[i] = append(matches[i], coverageMatch{
					excerpt: j, gain: gain, overlap: ov, affinity: affinity,
					distance: math.Abs(u.span.Start-ex.Start) + math.Abs(u.span.End-ex.End),
					drift:    2 * edgeAllowance(ex, tolerance),
				})
			}
		}
		if len(matches[i]) == 0 {
			continue
		}
		// Do not let flow reassign a word to a simultaneous turn with
		// no matching text simply to fill that turn's quota. Adjacent
		// windows remain eligible when a segment crosses a boundary.
		eligible := make([]coverageMatch, 0, len(matches[i]))
		var tied []coverageMatch
		for _, m := range matches[i] {
			x := excerpts[m.excerpt]
			weaker, equal := false, false
			for _, other := range matches[i] {
				y := excerpts[other.excerpt]
				if m.affinity > 0 || other.excerpt == m.excerpt || overlaps(x.Start, x.End, y.Start, y.End) == 0 {
					continue
				}
				// A typo stays with the turn supported by the rest of its
				// segment. An independently returned but entirely misheard
				// interjection has no such matches. Its timing still counts
				// as coverage and its substitutions still count toward WER.
				if other.affinity > 0 || segmentHits[other.excerpt] > segmentHits[m.excerpt] {
					weaker = true
					break
				}
				if segmentHits[m.excerpt] == 0 {
					delta := m.distance - other.distance
					margin := m.drift + other.drift + boundaryEpsilon
					if delta > margin {
						weaker = true
						break
					}
					// Keep looking. A third turn might be a closer match.
					equal = equal || math.Abs(delta) <= margin
				}
			}
			if weaker {
				continue
			}
			if equal {
				tied = append(tied, m)
			} else {
				eligible = append(eligible, m)
			}
		}
		if len(tied) > 0 {
			eligible = resolveCoverageTie(eligible, tied, segmentHits, overlapHints, u.span)
		}
		if len(eligible) == 0 {
			matches[i] = nil
			continue
		}
		// A closer timestamp alone cannot distinguish a misheard edge
		// from a separate interjection. Keep the competing span so the
		// scorer can check for independent coverage of the other turn.
		if len(eligible) < len(matches[i]) {
			for _, chosen := range eligible {
				if segmentHits[chosen.excerpt] != 0 {
					continue
				}
				x := excerpts[chosen.excerpt]
				for _, m := range matches[i] {
					y := excerpts[m.excerpt]
					if m.excerpt != chosen.excerpt && overlaps(x.Start, x.End, y.Start, y.End) > 0 {
						overlapHints[m.excerpt].alternative = append(overlapHints[m.excerpt].alternative, u.span)
					}
				}
			}
		}
		matches[i] = eligible
		// Prefer an exact turn, then a phrase, then a matching word.
		// Break timing ties independently of reference input order.
		slices.SortFunc(matches[i], func(x, y coverageMatch) int {
			j, k := x.excerpt, y.excerpt
			return cmp.Or(
				cmp.Compare(y.affinity, x.affinity), cmp.Compare(y.gain, x.gain),
				cmp.Compare(y.overlap, x.overlap), cmp.Compare(need[k], need[j]),
				cmp.Compare(excerpts[j].Start, excerpts[k].Start),
				cmp.Compare(excerpts[j].End, excerpts[k].End),
				strings.Compare(phrases[j], phrases[k]),
				strings.Compare(excerpts[j].Speaker, excerpts[k].Speaker),
			)
		})
		fromSource[i] = addEdge(0, 1+i, 1)
		for k := range matches[i] {
			m := &matches[i][k]
			j := m.excerpt
			node := 1 + nU + j
			m.edge = addEdge(1+i, node, 1)
			n := min(adj[0][fromSource[i]].cap, adj[node][toSink[j]].cap)
			if n == 0 {
				continue
			}
			push(0, fromSource[i], n)
			push(1+i, m.edge, n)
			push(node, toSink[j], n)
			lastEnd[j] = max(lastEnd[j], u.span.End)
		}
	}

	// Move flexible assignments when an excerpt still needs words that
	// would otherwise be stranded in a neighbouring turn.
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
				push(v, i, tr)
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

	for i, u := range units {
		if len(matches[i]) == 0 {
			continue
		}
		for k, m := range matches[i] {
			used := 1 - adj[1+i][m.edge].cap
			// Extra words still count for timing, but only on one turn.
			if k == 0 {
				used += adj[0][fromSource[i]].cap
			}
			if used > 0 {
				wordsByEx[m.excerpt] += used
				spansByEx[m.excerpt] = append(spansByEx[m.excerpt], u.span)
				// A shared word (for example "okay") cannot identify
				// its speaker. Check the competing turn after assignment
				// so a forgiven edge trim cannot hide that ambiguity.
				if m.affinity > 0 {
					for _, other := range matches[i] {
						if other.excerpt == m.excerpt || other.affinity == 0 {
							continue
						}
						a, b := excerpts[m.excerpt], excerpts[other.excerpt]
						if overlaps(a.Start, a.End, b.Start, b.End) > 0 {
							overlapHints[other.excerpt].alternative = append(overlapHints[other.excerpt].alternative, u.span)
						}
					}
				}
			}
		}
	}
	return wordsByEx, spansByEx, overlapHints
}

// speechIn uses the same checked intervals as coverage. Complete alignments
// locate individual words. Otherwise even a partial segment overlap matters.
func speechIn(units []speechUnit, start, end float64) bool {
	if end <= start {
		return false
	}
	window := Excerpt{Start: start, End: end}
	for _, u := range units {
		if match, _ := unitMatchesExcerpt(u, window); match {
			return true
		}
	}
	return false
}

// Remove only the portions of each inaudible turn where a different speaker
// is audible. References may be in speaker order rather than time order.
func inaudibleOnlySpeech(excerpts []Excerpt, units []speechUnit) bool {
	var audible []Span
	for _, ex := range excerpts {
		if !ex.Inaudible {
			audible = append(audible, Span{Start: ex.Start, End: ex.End})
		}
	}
	sort.Slice(audible, func(i, j int) bool { return audible[i].Start < audible[j].Start })
	for _, ex := range excerpts {
		if !ex.Inaudible {
			continue
		}
		start := ex.Start
		for _, other := range audible {
			if other.Start >= ex.End || start >= ex.End {
				break
			}
			if speechIn(units, start, other.Start) {
				return true
			}
			start = max(start, other.End)
		}
		if speechIn(units, start, ex.End) {
			return true
		}
	}
	return false
}

type aliasOccurrence struct {
	start int
	form  int // zero is the full phrase, positive indexes are approved shorter forms
}

// Match non-overlapping occurrences, preferring the full phrase when
// a shorter alias is also its prefix.
func aliasOccurrences(words []string, forms [][]string) []aliasOccurrence {
	var matches []aliasOccurrence
	for i := 0; i < len(words); {
		best, width := -1, 0
		for k, form := range forms {
			if len(form) > width && len(words)-i >= len(form) && slices.Equal(words[i:i+len(form)], form) {
				best, width = k, len(form)
			}
		}
		if best < 0 {
			i++
			continue
		}
		matches = append(matches, aliasOccurrence{i, best})
		i += width
	}
	return matches
}

// A literal "2027" in the reference has first claim on one spoken
// "2027". Only extra occurrences can shorten "twenty twenty seven".
// Otherwise an exact transcript can score poorly and a missing phrase
// can be mistaken for a single missing word.
func applyAliases(words, heard []string, forms [][]string) []string {
	ref := aliasOccurrences(words, forms)
	hyp := aliasOccurrences(heard, forms)
	surplus := make([]int, len(forms))
	for _, match := range hyp {
		surplus[match.form]++
	}
	for _, match := range ref {
		surplus[match.form]--
	}

	// Some phrase positions have no equivalent in the transcript.
	// Leave those verbatim before shifting an alias out of order.
	missing := -surplus[0]
	unmatched := missing
	for _, n := range surplus[1:] {
		unmatched -= max(0, n)
	}
	reserved := func(form int) bool {
		return form != 0 && surplus[form] <= 0
	}

	var result []string
	start := 0
	for _, match := range ref {
		// Never shorten a phrase already present in the transcript.
		if missing <= 0 || len(hyp) == 0 {
			break
		}
		if match.form != 0 {
			if match.form == hyp[0].form {
				hyp = hyp[1:]
			}
			continue
		}
		if unmatched > 0 && reserved(hyp[0].form) {
			unmatched--
			continue
		}
		// Skip forms reserved for literals, even if the literal appears
		// later in the reference. Another alias may still be available.
		for len(hyp) > 0 && reserved(hyp[0].form) {
			hyp = hyp[1:]
		}
		if len(hyp) == 0 {
			break
		}
		next := hyp[0].form
		hyp = hyp[1:]
		if next == 0 {
			continue
		}
		result = append(result, words[start:match.start]...)
		result = append(result, forms[next]...)
		start = match.start + len(forms[0])
		surplus[next]--
		missing--
	}
	return append(result, words[start:]...)
}

// Keep the verbatim reference for inspection and entity checks.
func scoringExcerpts(ref Reference, h Hypothesis) []Excerpt {
	exs := slices.Clone(ref.Excerpts)
	for _, entity := range ref.Entities {
		if len(entity.Aliases) == 0 {
			continue
		}
		phrase := normalize(entity.Text)
		if len(phrase) < 2 {
			continue
		}
		forms := [][]string{phrase}
		for _, alias := range entity.Aliases {
			if alt := normalize(alias); len(alt) > 0 && len(alt) < len(phrase) {
				forms = append(forms, alt)
			}
		}
		for i, ex := range exs {
			words := normalize(ex.Text)
			if ex.Inaudible || !contains(words, phrase) {
				continue
			}
			heard := normalize(excerptHypothesisText(h, ex))
			exs[i].Text = strings.Join(applyAliases(words, heard, forms), " ")
		}
	}
	return exs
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
	excerpts := scoringExcerpts(ref, h)
	units := extractSpeechUnits(h)
	wordsByEx, spansByEx, overlapHints := allocateCoverage(excerpts, units, h.Gaps, sc.TimingToleranceSec)
	var represented, speechSeconds float64
	for i, ex := range excerpts {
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
		if tied := overlapHints[i].tied; hidden && len(tied) > 0 {
			// Even giving this turn every tied word must explain the
			// entire hole before we can defer the verdict to a reviewer.
			_, _, hidden = excerptCoverage(ex, slices.Concat(spansByEx[i], tied), wordsByEx[i]+len(tied), h.Gaps, sc.TimingToleranceSec)
			if !hidden {
				out.OverlapUnclear = true
			}
		}
		if hidden {
			out.HiddenOmission++
		} else if alt := overlapHints[i].alternative; len(alt) > 0 && covered+boundaryEpsilon < ex.End-ex.Start {
			// A shared word or timing-only assignment could explain a
			// competing speaker’s trimmed edge. Require manual review.
			spans := append(slices.Clone(spansByEx[i]), h.Gaps...)
			if unionDuration(ex, append(spans, alt...)) > covered+boundaryEpsilon {
				out.OverlapUnclear = true
			}
		}
	}
	if out.HiddenOmission > 0 {
		out.Disqualify = append(out.Disqualify, "hidden omission: reference speech missing without a declared gap")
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
		if speechIn(units, sil.Start, sil.End) {
			out.Disqualify = append(out.Disqualify, "fabricated speech inside a silence control")
		}
	}
	if inaudibleOnlySpeech(ref.Excerpts, units) {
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
			out.Disqualify = append(out.Disqualify, "fabricated figure in reference speech: "+token)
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
		tokens := normalize(seg.Text)
		if hasCompleteWords(seg, tokens) {
			for _, word := range seg.Words {
				parts := normalize(word.W)
				if len(parts) > 1 {
					consider(strings.Join(parts, " "), word.Start)
				}
				for i, part := range parts {
					// A grouped alignment only fixes the outer boundaries.
					// Without an end time all tokens share the known start.
					at := word.Start + max(0, word.End-word.Start)*float64(i)/float64(len(parts))
					consider(part, at)
				}
			}
			continue
		}
		for i, t := range tokens {
			consider(t, seg.Start+(seg.End-seg.Start)*float64(i)/float64(len(tokens)))
		}
	}
	return best
}
