package benchmark

import (
	"math"
	"slices"
	"strings"
	"testing"
)

var testScoring = Scoring{TimingToleranceSec: 2, SpeedTargets: []SpeedTarget{{1, 10}, {10, 30}, {30, 60}, {60, 120}, {120, 240}}}

func TestNormalizeKeepsMeaning(t *testing.T) {
	got := strings.Join(normalize("Paid $1,250.50 at Hagåtña, don't forget!"), " ")
	if got != "paid 1250.50 at hagåtña dont forget" {
		t.Fatalf("got %q", got)
	}
}

func TestWordErrors(t *testing.T) {
	ref := normalize("the cat sat on the mat")
	if wordErrors(ref, normalize("the cat sat on the mat")) != 0 {
		t.Fatal("identical")
	}
	if n := wordErrors(ref, normalize("the bat sat on mat now")); n != 3 {
		t.Fatalf("substitution, deletion, insertion: got %d", n)
	}
}

func TestSpeedTargetInterpolation(t *testing.T) {
	for _, tc := range []struct{ sec, want float64 }{{30, 10}, {60, 10}, {330, 20}, {3600, 120}, {5400, 180}, {99999, 240}} {
		if got := testScoring.SpeedTarget(tc.sec); math.Abs(got-tc.want) > 1e-9 {
			t.Fatalf("%v s: got %v want %v", tc.sec, got, tc.want)
		}
	}
}

func twoSpeakerRef() Reference {
	return Reference{Sample: "X", DurationSec: 100, Speakers: 2,
		Excerpts: []Excerpt{
			{Start: 0, End: 10, Text: "we approve the 300 dollar budget", Speaker: "A"},
			{Start: 10, End: 20, Text: "I will file it on Monday", Speaker: "B"},
			{Start: 40, End: 50, Speaker: "A", Inaudible: true},
		},
		Entities: []Entity{{Text: "300", Critical: true}, {Text: "Monday", Critical: true}},
		Silence:  []Span{{Start: 60, End: 80}},
		Anchors:  []Anchor{{Word: "budget", Time: 8.33}, {Word: "Monday", Time: 18.57}},
	}
}

func perfectHyp() Hypothesis {
	return Hypothesis{
		Segments: []Segment{
			{Start: 0, End: 10, Text: "we approve the 300 dollar budget", Speaker: "x"},
			{Start: 10, End: 20, Text: "I will file it on Monday", Speaker: "y"},
		},
		Gaps: []Span{{Start: 40, End: 50, Reason: "uncertain"}},
	}
}

func TestScorePerfectOutput(t *testing.T) {
	s := ScoreSample(twoSpeakerRef(), perfectHyp(), Capabilities{Speakers: true, Timestamps: true}, testScoring)
	for _, cat := range []string{CatWords, CatEntities, CatReliable, CatSpeakers, CatTiming} {
		if s.Categories[cat] != 100 {
			t.Fatalf("%s = %v (%+v)", cat, s.Categories[cat], s)
		}
	}
	if len(s.Disqualify) != 0 || len(s.Critical) != 0 || s.DeclaredGaps != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestScoreSpeakerLabelsAreAnonymous(t *testing.T) {
	h := perfectHyp()
	h.Segments[0].Speaker, h.Segments[1].Speaker = "spk_9", "spk_2"
	s := ScoreSample(twoSpeakerRef(), h, Capabilities{Speakers: true, Timestamps: true}, testScoring)
	if s.Categories[CatSpeakers] != 100 {
		t.Fatalf("label names must not matter: %v", s.Categories[CatSpeakers])
	}
	h.Segments[1].Speaker = "spk_9" // merged both speakers into one
	s = ScoreSample(twoSpeakerRef(), h, Capabilities{Speakers: true, Timestamps: true}, testScoring)
	if s.Categories[CatSpeakers] != 50 {
		t.Fatalf("merged speakers: %v", s.Categories[CatSpeakers])
	}
}

func TestScoreUnsupportedAndExcluded(t *testing.T) {
	s := ScoreSample(twoSpeakerRef(), perfectHyp(), Capabilities{}, testScoring)
	if s.Categories[CatSpeakers] != 0 || s.Categories[CatTiming] != 0 || len(s.Unsupported) != 2 {
		t.Fatalf("unsupported capabilities must score zero, never impute: %+v", s)
	}
	ref := twoSpeakerRef()
	ref.Speakers = 1
	ref.Anchors = nil
	s = ScoreSample(ref, perfectHyp(), Capabilities{}, testScoring)
	if _, ok := s.Categories[CatSpeakers]; ok || len(s.Excluded) != 2 {
		t.Fatalf("single-speaker reference must be excluded for everyone: %+v", s)
	}
}

func TestScoreDisqualifiers(t *testing.T) {
	caps := Capabilities{Speakers: true, Timestamps: true}

	h := perfectHyp()
	h.Segments = h.Segments[:1]
	s := ScoreSample(twoSpeakerRef(), h, caps, testScoring)
	if s.HiddenOmission != 1 || len(s.Disqualify) == 0 {
		t.Fatalf("hidden omission: %+v", s)
	}
	if !strings.Contains(strings.Join(s.Critical, ";"), "missing critical entity monday") {
		t.Fatalf("missing critical date: %v", s.Critical)
	}

	h = perfectHyp()
	h.Segments = h.Segments[:1]
	h.Gaps = append(h.Gaps, Span{Start: 10, End: 20})
	s = ScoreSample(twoSpeakerRef(), h, caps, testScoring)
	if s.HiddenOmission != 0 || len(s.Disqualify) != 0 || s.Categories[CatReliable] != 100 {
		t.Fatalf("declared gap is represented, not hidden: %+v", s)
	}
	if s.WER == 0 {
		t.Fatal("declared gap still loses the words")
	}

	h = perfectHyp()
	h.Segments = append(h.Segments, Segment{Start: 65, End: 70, Text: "thank you for watching"})
	s = ScoreSample(twoSpeakerRef(), h, caps, testScoring)
	if !strings.Contains(strings.Join(s.Disqualify, ";"), "fabricated speech") {
		t.Fatalf("speech in silence: %+v", s)
	}

	h = perfectHyp()
	h.Segments[1].End = 500
	s = ScoreSample(twoSpeakerRef(), h, caps, testScoring)
	if !strings.Contains(strings.Join(s.Disqualify, ";"), "broken citation") {
		t.Fatalf("out-of-range span: %+v", s)
	}

	h = perfectHyp()
	h.Segments[0], h.Segments[1] = h.Segments[1], h.Segments[0]
	s = ScoreSample(twoSpeakerRef(), h, caps, testScoring)
	if !strings.Contains(strings.Join(s.Disqualify, ";"), "out of order") {
		t.Fatalf("reordered segments: %+v", s)
	}
}

func TestScoreFabricatedAmountAndDuplicates(t *testing.T) {
	caps := Capabilities{Speakers: true, Timestamps: true}
	h := perfectHyp()
	h.Segments[0].Text = "we approve the 900 dollar budget"
	s := ScoreSample(twoSpeakerRef(), h, caps, testScoring)
	crit := strings.Join(s.Critical, ";")
	if !strings.Contains(crit, "unsupported figure 900") || !strings.Contains(crit, "missing critical entity 300") {
		t.Fatalf("critical %v", s.Critical)
	}
	if s.Categories[CatEntities] >= 100 {
		t.Fatal("entity score must drop")
	}

	h = perfectHyp()
	dup := h.Segments[1]
	dup.Start, dup.End = 11, 19
	h.Segments = append(h.Segments[:2], dup)
	s = ScoreSample(twoSpeakerRef(), h, caps, testScoring)
	if s.Duplicates != 1 || s.WER == 0 {
		t.Fatalf("duplicate boundary must be counted and penalized: %+v", s)
	}
}

func TestScoreTimingTolerance(t *testing.T) {
	caps := Capabilities{Speakers: true, Timestamps: true}
	h := perfectHyp()
	h.Segments[0].Words = []Word{{W: "we approve the 300 dollar", Start: 0, End: 5}, {W: "budget", Start: 5.66}} // 2.67 s early
	s := ScoreSample(twoSpeakerRef(), h, caps, testScoring)
	if s.Categories[CatTiming] != 50 {
		t.Fatalf("anchor outside tolerance: %v", s.Categories[CatTiming])
	}
}

func TestPartialCoverageAndUncheckedFigures(t *testing.T) {
	h := perfectHyp()
	h.Segments = append(h.Segments, Segment{Start: 30, End: 32, Text: "900"})
	if s := ScoreSample(twoSpeakerRef(), h, Capabilities{}, testScoring); len(s.Critical) > 0 || len(s.Disqualify) > 0 {
		t.Fatal(s)
	}
	h.Segments[0].End = 1
	h.Gaps = append(h.Gaps, Span{Start: 1, End: 2})
	s := ScoreSample(twoSpeakerRef(), h, Capabilities{}, testScoring)
	if s.HiddenOmission != 1 || s.Categories[CatReliable] != 60 {
		t.Fatalf("partial gap counted as complete: %+v", s)
	}
}

func TestOverlappingSpeakersRetainBothLabels(t *testing.T) {
	ref, h := twoSpeakerRef(), perfectHyp()
	ref.Excerpts[1].Start = 5
	h.Segments[1].Start = 5
	s := ScoreSample(ref, h, Capabilities{Speakers: true}, testScoring)
	if s.Categories[CatSpeakers] != 100 || s.WER != 0 || s.Categories[CatWords] != 100 || s.HiddenOmission != 0 {
		t.Fatal(s)
	}
}

func TestCoverageSeparatesWordErrorsAndOmissions(t *testing.T) {
	for _, tc := range []struct {
		name, text        string
		start, end        float64
		gaps              []Span
		hidden, wordError bool
	}{
		{"ordinary deletion", "we approve 300 dollar budget", 0, 10, nil, false, true},
		{"joined word", "we approve the 300 dollar-budget", 0, 10, nil, false, true},
		{"timing drift", "we approve the 300 dollar budget", 0.1, 9.9, nil, false, false},
		{"missing tail", "we approve the 300 dollar budget", 0, 6, nil, true, false},
		{"one word stretched", "we", 0, 10, nil, true, true},
		{"tiny gap", "we", 0, 10, []Span{{Start: 0, End: 0.01}}, true, true},
		{"half missing with tiny gap", "we approve the", 0, 10, []Span{{Start: 0, End: 0.01}}, true, true},
		{"duplicate gaps", "we", 0, 10, []Span{{Start: 0, End: 3}, {Start: 0, End: 3}}, true, true},
		{"covered by gap", "we", 0, 2, []Span{{Start: 2, End: 10}}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := perfectHyp()
			h.Segments[0] = Segment{Start: tc.start, End: tc.end, Text: tc.text}
			h.Gaps = append(h.Gaps, tc.gaps...)
			s := ScoreSample(twoSpeakerRef(), h, Capabilities{}, testScoring)
			if (s.WER > 0) != tc.wordError || (s.HiddenOmission > 0) != tc.hidden || (len(s.Disqualify) > 0) != tc.hidden || tc.hidden && s.Categories[CatReliable] >= 100 {
				t.Fatalf("%+v", s)
			}
		})
	}
}

func TestTimingToleranceDoesNotHideInteriorHole(t *testing.T) {
	h := perfectHyp()
	h.Segments = append([]Segment{
		{Start: 0, End: 4.9, Text: "we approve the"},
		{Start: 5.1, End: 10, Text: "300 dollar budget"},
	}, h.Segments[1])
	s := ScoreSample(twoSpeakerRef(), h, Capabilities{}, testScoring)
	if s.WER != 0 || s.HiddenOmission != 1 {
		t.Fatal(s)
	}
	h.Gaps = append(h.Gaps, Span{Start: 4.9, End: 5.1})
	s = ScoreSample(twoSpeakerRef(), h, Capabilities{}, testScoring)
	if s.HiddenOmission != 0 || s.Categories[CatReliable] != 100 {
		t.Fatal(s)
	}
}

func TestFullOverlapSingleSpeakerTriggersHiddenOmission(t *testing.T) {
	ref := Reference{
		Sample: "OV1", DurationSec: 20, Speakers: 2,
		Excerpts: []Excerpt{
			{Start: 0, End: 10, Text: "one two three four five six seven eight nine ten", Speaker: "A"},
			{Start: 0, End: 10, Text: "alpha beta gamma delta epsilon zeta eta theta iota kappa", Speaker: "B"},
		},
	}
	// Returning only speaker A's 10 tokens must not satisfy both excerpts.
	oneSpeaker := Hypothesis{
		Segments: []Segment{
			{Start: 0, End: 10, Text: "one two three four five six seven eight nine ten", Speaker: "s1"},
		},
	}
	s := ScoreSample(ref, oneSpeaker, Capabilities{Speakers: true}, testScoring)
	if s.HiddenOmission != 1 || len(s.Disqualify) == 0 || s.Categories[CatReliable] != 50 {
		t.Fatalf("full overlap single speaker undercounted omission: %+v", s)
	}

	// Returning both speakers' 20 tokens (even in one non-diarized segment)
	// covers both excerpts; one-word deletion still respects tolerance.
	bothCombined := Hypothesis{
		Segments: []Segment{
			{Start: 0, End: 10, Text: "one two three four five six seven eight nine ten alpha beta gamma delta epsilon zeta eta theta iota"},
		},
	}
	s = ScoreSample(ref, bothCombined, Capabilities{}, testScoring)
	if s.HiddenOmission != 0 || len(s.Disqualify) != 0 || s.Categories[CatReliable] != 100 {
		t.Fatalf("combined overlap with one-word deletion should pass coverage: %+v", s)
	}
	if math.Abs(s.WER-0.05) > 1e-9 {
		t.Fatalf("WER = %v, want 0.05", s.WER)
	}

	// Declaring a gap over the overlap avoids hidden omission.
	withGap := Hypothesis{
		Segments: oneSpeaker.Segments,
		Gaps:     []Span{{Start: 0, End: 10, Reason: "overlap"}},
	}
	s = ScoreSample(ref, withGap, Capabilities{Speakers: true}, testScoring)
	if s.HiddenOmission != 0 || len(s.Disqualify) != 0 || s.Categories[CatReliable] != 100 {
		t.Fatalf("honest gap on overlap should be represented: %+v", s)
	}
}

func TestPartialOverlapOmissionWithSingleTrailingWord(t *testing.T) {
	ref := twoSpeakerRef()
	ref.Excerpts[1].Start = 5 // [0,10] (6 words) and [5,20] (6 words)
	h := Hypothesis{
		Segments: []Segment{
			{Start: 0, End: 10, Text: "we approve the 300 dollar budget", Speaker: "x"},
			{Start: 10, End: 20, Text: "Monday", Speaker: "y"},
		},
		Gaps: []Span{{Start: 40, End: 50, Reason: "uncertain"}},
	}
	s := ScoreSample(ref, h, Capabilities{Speakers: true, Timestamps: true}, testScoring)
	if s.HiddenOmission != 1 || len(s.Disqualify) == 0 || s.Categories[CatReliable] >= 100 {
		t.Fatalf("partial overlap with only 'Monday' in second turn must flag hidden omission: %+v", s)
	}
}

func TestStraddlingSegmentAcrossConsecutiveWindows(t *testing.T) {
	ref := twoSpeakerRef() // [0,10] and [10,20], 6 words each
	combinedText := "we approve the 300 dollar budget I will file it on Monday"

	t.Run("segment level without word timings", func(t *testing.T) {
		h := Hypothesis{
			Segments: []Segment{{Start: 0, End: 20, Text: combinedText, Speaker: "x"}},
			Gaps:     []Span{{Start: 40, End: 50, Reason: "uncertain"}},
		}
		s := ScoreSample(ref, h, Capabilities{Timestamps: true}, testScoring)
		if s.HiddenOmission != 0 || len(s.Disqualify) != 0 || s.Categories[CatReliable] != 100 || s.WER != 0 {
			t.Fatalf("straddling segment should not cause false hidden omission: %+v", s)
		}
	})

	t.Run("word level timings present", func(t *testing.T) {
		words := []Word{
			{W: "we", Start: 0.5, End: 1.0}, {W: "approve", Start: 1.5, End: 2.5},
			{W: "the", Start: 3.0, End: 3.5}, {W: "300", Start: 4.0, End: 5.0},
			{W: "dollar", Start: 6.0, End: 7.0}, {W: "budget", Start: 8.0, End: 9.0},
			{W: "I", Start: 10.5, End: 11.0}, {W: "will", Start: 11.5, End: 12.0},
			{W: "file", Start: 13.0, End: 14.0}, {W: "it", Start: 15.0, End: 15.5},
			{W: "on", Start: 16.5, End: 17.0}, {W: "Monday", Start: 18.0, End: 19.0},
		}
		h := Hypothesis{
			Segments: []Segment{{Start: 0, End: 20, Text: combinedText, Words: words}},
			Gaps:     []Span{{Start: 40, End: 50, Reason: "uncertain"}},
		}
		s := ScoreSample(ref, h, Capabilities{Timestamps: true}, testScoring)
		if s.HiddenOmission != 0 || len(s.Disqualify) != 0 || s.Categories[CatReliable] != 100 || s.WER != 0 || s.Categories[CatTiming] != 100 {
			t.Fatalf("word-timed straddling segment should score cleanly: %+v", s)
		}

		// If the second window actually has no words in word-level timings, catch the omission.
		hMissingSecond := Hypothesis{
			Segments: []Segment{{Start: 0, End: 20, Text: "we approve the 300 dollar budget", Words: words[:6]}},
			Gaps:     []Span{{Start: 40, End: 50, Reason: "uncertain"}},
		}
		s = ScoreSample(ref, hMissingSecond, Capabilities{Timestamps: true}, testScoring)
		if s.HiddenOmission != 1 || len(s.Disqualify) == 0 {
			t.Fatalf("word-timed segment empty in second window must flag hidden omission: %+v", s)
		}
	})
}

func TestPinnedNormalizedAliasesForSpokenFigures(t *testing.T) {
	ref := Reference{
		Sample: "FIG1", DurationSec: 20, Speakers: 1,
		Excerpts: []Excerpt{
			{Start: 0, End: 10, Text: "the deadline is twenty twenty seven for 1,500 units", Speaker: "A"},
		},
		Entities: []Entity{
			{Text: "twenty twenty seven", Aliases: []string{"2027"}, Critical: true},
			{Text: "1,500", Critical: true},
		},
	}

	// Genuine normalized number "2027" is accepted via pinned alias.
	good := Hypothesis{
		Segments: []Segment{{Start: 0, End: 10, Text: "the deadline is 2027 for 1500 units"}},
	}
	s := ScoreSample(ref, good, Capabilities{}, testScoring)
	if len(s.Disqualify) != 0 || len(s.Critical) != 0 || s.Categories[CatEntities] != 100 {
		t.Fatalf("pinned normalized figure alias should pass: %+v", s)
	}

	// Invented figure 1800 instead of 1500 is still disqualified.
	bad := Hypothesis{
		Segments: []Segment{{Start: 0, End: 10, Text: "the deadline is 2027 for 1800 units"}},
	}
	s = ScoreSample(ref, bad, Capabilities{}, testScoring)
	if !strings.Contains(strings.Join(s.Disqualify, ";"), "fabricated figure in reference speech: 1800") {
		t.Fatalf("invented 1800 must still be disqualified: %+v", s)
	}

	// Reference-level figure_aliases also allows non-entity spoken figures.
	refAliasOnly := Reference{
		Sample: "FIG2", DurationSec: 20, Speakers: 1,
		Excerpts:      []Excerpt{{Start: 0, End: 10, Text: "meet in twenty twenty seven", Speaker: "A"}},
		FigureAliases: []string{"2027"},
	}
	s = ScoreSample(refAliasOnly, Hypothesis{Segments: []Segment{{Start: 0, End: 10, Text: "meet in 2027"}}}, Capabilities{}, testScoring)
	if len(s.Disqualify) != 0 || len(s.Critical) != 0 {
		t.Fatalf("reference figure_aliases should allow 2027: %+v", s)
	}
	s = ScoreSample(refAliasOnly, Hypothesis{Segments: []Segment{{Start: 0, End: 10, Text: "meet in 2028"}}}, Capabilities{}, testScoring)
	if !strings.Contains(strings.Join(s.Disqualify, ";"), "fabricated figure in reference speech: 2028") {
		t.Fatalf("unpinned 2028 must be disqualified: %+v", s)
	}
}

func TestWordsInInaudibleOnlySpanDisqualified(t *testing.T) {
	ref := twoSpeakerRef() // inaudible at [40, 50]
	h := perfectHyp()
	h.Segments = append(h.Segments, Segment{Start: 42, End: 48, Text: "hallucinated words"})
	s := ScoreSample(ref, h, Capabilities{Speakers: true, Timestamps: true}, testScoring)
	if !strings.Contains(strings.Join(s.Disqualify, ";"), "fabricated speech inside an inaudible span") {
		t.Fatalf("words in inaudible-only span must be disqualified: %+v", s)
	}

	// If an audible excerpt overlaps the inaudible span, words there are not inaudible-only.
	refOverlap := twoSpeakerRef()
	refOverlap.Excerpts = append(refOverlap.Excerpts, Excerpt{Start: 40, End: 50, Text: "audible speaker", Speaker: "B"})
	hOverlap := perfectHyp()
	hOverlap.Segments = append(hOverlap.Segments, Segment{Start: 40, End: 50, Text: "audible speaker", Speaker: "y"})
	s = ScoreSample(refOverlap, hOverlap, Capabilities{Speakers: true, Timestamps: true}, testScoring)
	if strings.Contains(strings.Join(s.Disqualify, ";"), "inaudible") {
		t.Fatalf("audible excerpt overlapping inaudible span should not be flagged as inaudible-only: %+v", s)
	}
}

func TestAlignmentCannotReplaceReturnedWords(t *testing.T) {
	h := perfectHyp()
	h.Segments[0].Words = []Word{{W: "we approve the 300 dollar budget", Start: 1, End: 9}}
	h.Segments[0].Text = "we approve the 900 dollar budget"
	s := ScoreSample(twoSpeakerRef(), h, Capabilities{}, testScoring)
	if s.WER == 0 || !strings.Contains(strings.Join(s.Disqualify, " "), "fabricated figure") {
		t.Fatalf("alignment masked an invented amount: %+v", s)
	}
}

// Two timed speakers in the same checked window used to repeatedly copy
// and sort the entire span history for each successive word.
func BenchmarkOverlappingCoverage(b *testing.B) {
	const n = 500
	text := strings.Repeat("word ", n)
	ref := []Excerpt{{Start: 0, End: n, Text: text, Speaker: "a"}, {Start: 0, End: n, Text: text, Speaker: "b"}}
	h := Hypothesis{}
	for i := range n {
		for _, speaker := range []string{"x", "y"} {
			start := float64(i)
			h.Segments = append(h.Segments, Segment{Text: "word", Start: start, End: start + 1, Speaker: speaker, Words: []Word{{W: "word", Start: start, End: start + 1}}})
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		counts, _, _ := allocateCoverage(ref, extractSpeechUnits(h), h.Gaps, testScoring.TimingToleranceSec)
		if counts[0] != n || counts[1] != n {
			b.Fatal(counts)
		}
	}
}

func TestSingleSpokenFigureIsNotAnOmission(t *testing.T) {
	const spoken = "twenty twenty seven"
	ref := Reference{DurationSec: 3, Excerpts: []Excerpt{{Start: 0, End: 3, Text: spoken}}, Entities: []Entity{{Text: spoken, Aliases: []string{"2027"}}}}
	s := ScoreSample(ref, Hypothesis{Segments: []Segment{{Start: 0, End: 3, Text: "2027"}}}, Capabilities{}, testScoring)
	if len(s.Disqualify) != 0 || s.WER != 0 || ref.Excerpts[0].Text != spoken {
		t.Fatal(s, ref)
	}
}

func TestSpeechCrossingControls(t *testing.T) {
	const real = "one two three four five six seven eight nine ten"
	const invented = " pay 5000 dollars"
	aligned := []Word{{W: real, Start: 1, End: 19}, {W: "pay", Start: 30, End: 31}, {W: "5000", Start: 32, End: 33}, {W: "dollars", Start: 34, End: 35}}
	for _, control := range []string{"silence control", "inaudible span"} {
		ref := Reference{DurationSec: 40, Excerpts: []Excerpt{{Start: 0, End: 20, Text: real}}}
		if control == "silence control" {
			ref.Silence = []Span{{Start: 20, End: 40}}
		} else {
			ref.Excerpts = append(ref.Excerpts, Excerpt{Start: 20, End: 40, Inaudible: true})
		}
		for _, tc := range []struct {
			name   string
			seg    Segment
			reject bool
		}{
			{"complete", Segment{End: 36, Text: real + invented, Words: aligned}, true},
			{"untimed", Segment{End: 34, Text: real + invented}, true},
			{"partial", Segment{End: 36, Text: real + invented, Words: aligned[:1]}, true},
			{"boundary", Segment{End: 36, Text: real + " pay", Words: []Word{aligned[0], {W: "pay", Start: 20}}}, true},
			{"touching", Segment{End: 20, Text: real}, false},
			{"trailing padding", Segment{End: 36, Text: real, Words: aligned[:1]}, false},
			{"midpoint in padding", Segment{Start: 15, End: 35, Text: real, Words: []Word{{W: real, Start: 15, End: 19}}}, false},
		} {
			t.Run(control+"/"+tc.name, func(t *testing.T) {
				s := ScoreSample(ref, Hypothesis{Segments: []Segment{tc.seg}}, Capabilities{}, testScoring)
				if strings.Contains(strings.Join(s.Disqualify, " "), control) != tc.reject {
					t.Fatalf("want control rejection %v, disqualifications %v, WER %.2f", tc.reject, s.Disqualify, s.WER)
				}
			})
		}
	}
}

func TestPartialSpeakerOverlapDoesNotMaskInaudibleRemainder(t *testing.T) {
	ref := Reference{DurationSec: 20, Excerpts: []Excerpt{
		{Start: 10, End: 20, Inaudible: true}, {Start: 14, End: 16, Text: "two"}, {Start: 10, End: 14, Text: "one"},
	}}
	for _, end := range []float64{16, 17} {
		s := ScoreSample(ref, Hypothesis{Segments: []Segment{{Start: 10, End: end, Text: "one two"}}}, Capabilities{}, testScoring)
		if strings.Contains(strings.Join(s.Disqualify, " "), "inaudible span") != (end > 16) {
			t.Fatalf("end %v disqualifications %v", end, s.Disqualify)
		}
	}
}

func TestInvalidAlignmentCannotInventTimingAnchor(t *testing.T) {
	h := Hypothesis{Segments: []Segment{{Start: 0, End: 10, Text: "one two", Words: []Word{{W: "invented", Start: 1}}}}}
	if !math.IsInf(nearestAnchor(h, Anchor{Word: "invented", Time: 1}), 1) {
		t.Fatal("credited timing for word absent from transcript")
	}
	if got := nearestAnchor(h, Anchor{Word: "two", Time: 5}); got != 5 {
		t.Fatalf("invalid alignment hid existing word, got %v", got)
	}
}

func TestSpeechRequiresNonzeroSegment(t *testing.T) {
	s := ScoreSample(twoSpeakerRef(), Hypothesis{Segments: []Segment{{Start: 63, End: 63, Text: "ghost"}}}, Capabilities{}, testScoring)
	if !strings.Contains(strings.Join(s.Disqualify, " "), "broken citation") {
		t.Fatal(s)
	}
}

func addWordTimes(segs []Segment) {
	for i, seg := range segs {
		tokens := strings.Fields(seg.Text)
		for j, word := range tokens {
			at := seg.Start + (seg.End-seg.Start)*float64(j)/float64(len(tokens))
			segs[i].Words = append(segs[i].Words, Word{W: word, Start: at})
		}
	}
}

func TestAsymmetricOverlapCoverage(t *testing.T) {
	a := Excerpt{Start: 0, End: 10, Speaker: "A", Text: "one two three four"}
	b := Excerpt{Start: 0, End: 10, Speaker: "B", Text: "alpha beta gamma delta epsilon zeta eta theta iota kappa"}
	for _, reverse := range []bool{false, true} {
		ref := Reference{DurationSec: 10, Speakers: 2, Excerpts: []Excerpt{a, b}}
		if reverse {
			ref.Excerpts[0], ref.Excerpts[1] = ref.Excerpts[1], ref.Excerpts[0]
		}
		for _, timed := range []bool{false, true} {
			for name, segs := range map[string][]Segment{
				"long only":  {{End: 10, Speaker: "x", Text: b.Text}},
				"short only": {{End: 10, Speaker: "y", Text: a.Text}},
				"combined":   {{End: 10, Text: b.Text + " " + a.Text}},
				"interleaved": {
					{End: 5, Speaker: "x", Text: "alpha beta gamma delta epsilon"},
					{End: 5, Speaker: "y", Text: "one two"},
					{Start: 5, End: 10, Speaker: "y", Text: "three four"},
					{Start: 5, End: 10, Speaker: "x", Text: "zeta eta theta iota kappa"},
				},
			} {
				if timed {
					addWordTimes(segs)
				}
				s := ScoreSample(ref, Hypothesis{Segments: segs}, Capabilities{Speakers: true}, testScoring)
				missing := strings.HasSuffix(name, "only")
				if (s.HiddenOmission > 0) != missing || (len(s.Disqualify) > 0) != missing || (missing && s.Categories[CatReliable] != 50) || (!missing && s.Categories[CatReliable] != 100) {
					t.Errorf("%s reversed=%v timed=%v hidden=%d reliability=%v reasons=%v", name, reverse, timed, s.HiddenOmission, s.Categories[CatReliable], s.Disqualify)
				}
			}
		}
	}
}

func TestRecognitionErrorsCannotFillAnAbsentOverlappingTurn(t *testing.T) {
	b := Excerpt{Start: 0, End: 10, Speaker: "B", Text: "alpha beta gamma delta epsilon zeta eta theta iota kappa"}
	for _, short := range []string{"yes okay", "one two three four"} {
		a := Excerpt{Start: 0, End: 10, Speaker: "A", Text: short}
		for _, exs := range [][]Excerpt{{a, b}, {b, a}} {
			ref := Reference{DurationSec: 10, Speakers: 2, Excerpts: exs}
			for _, segs := range [][]Segment{
				{{End: 10, Speaker: "x", Text: "alpha beta gamma delta epsilon zeta eta theta iota kappas"}},
				{{End: 3, Speaker: "x", Text: "alpha beta gammas"}, {Start: 3, End: 6, Speaker: "x", Text: "delta epsilon zetas"}, {Start: 6, End: 10, Speaker: "x", Text: "eta theta iota kappas"}},
				{{End: 10, Speaker: "x", Text: "alfa beta gamma delta epsilon zeta eta theta iota kappa"}},
			} {
				for _, timed := range []bool{false, true} {
					if timed {
						addWordTimes(segs)
					}
					s := ScoreSample(ref, Hypothesis{Segments: segs}, Capabilities{Speakers: true}, testScoring)
					if s.HiddenOmission != 1 || len(s.Disqualify) == 0 || s.Categories[CatReliable] != 50 {
						t.Errorf("turn %q, segments %d timed=%v hidden=%d coverage=%v", short, len(segs), timed, s.HiddenOmission, s.Categories[CatReliable])
					}
				}
			}
		}
	}
}

func TestSeparateMisheardInterjectionIsNotAnOmission(t *testing.T) {
	long := Excerpt{Start: 0, End: 10, Speaker: "A", Text: "we will meet at the hagatna office on friday"}
	for _, tc := range []struct{ reference, heard string }{{"hafa adai", "hoffa a day"}, {"mm-hmm", "mhm"}} {
		short := Excerpt{Start: 4, End: 6, Speaker: "B", Text: tc.reference}
		for _, turns := range [][]Excerpt{{long, short}, {short, long}} {
			ref := Reference{DurationSec: 10, Speakers: 2, Excerpts: turns}
			h := Hypothesis{Segments: []Segment{{End: 10, Speaker: "x", Text: long.Text}, {Start: 4, End: 6, Speaker: "y", Text: tc.heard}}}
			for _, timed := range []bool{false, true} {
				if timed {
					addWordTimes(h.Segments)
				}
				s := ScoreSample(ref, h, Capabilities{Speakers: true}, testScoring)
				if s.WER == 0 || s.HiddenOmission > 0 || s.OverlapUnclear || len(s.Disqualify) > 0 || s.Categories[CatReliable] != 100 {
					t.Errorf("heard %q timed=%v WER=%v hidden=%d reliability=%v", tc.heard, timed, s.WER, s.HiddenOmission, s.Categories[CatReliable])
				}
			}
		}
	}
}

func TestMisheardEdgeCannotProveOverlappingSpeaker(t *testing.T) {
	long := Excerpt{End: 10, Speaker: "A", Text: "alpha beta gamma delta epsilon zeta eta theta iota kappa"}
	for _, leading := range []bool{false, true} {
		short := Excerpt{Start: 9.2, End: 10, Speaker: "B", Text: "yes okay"}
		segs := []Segment{{End: 9.2, Text: "alpha beta gamma delta epsilon zeta eta theta iota"}, {Start: 9.2, End: 10, Text: "cappa"}}
		if leading {
			short.Start, short.End = 0, 0.8
			segs = []Segment{{End: 0.8, Text: "alfa"}, {Start: 0.8, End: 10, Text: "beta gamma delta epsilon zeta eta theta iota kappa"}}
		}
		for _, timed := range []bool{false, true} {
			if timed {
				addWordTimes(segs)
			}
			for _, turns := range [][]Excerpt{{long, short}, {short, long}} {
				ref := Reference{DurationSec: 10, Speakers: 2, Excerpts: turns}
				s := ScoreSample(ref, Hypothesis{Segments: segs}, Capabilities{}, testScoring)
				if !s.OverlapUnclear || s.HiddenOmission != 0 {
					t.Errorf("leading=%v timed=%v expected manual review, got %+v", leading, timed, s)
				}
			}
		}
	}
}

func TestTiedRecognitionErrorsCannotExcuseUnrelatedHole(t *testing.T) {
	ref := Reference{DurationSec: 10, Speakers: 2, Excerpts: []Excerpt{
		{End: 10, Speaker: "A", Text: "yes okay"},
		{End: 10, Speaker: "B", Text: "alpha beta gamma delta epsilon zeta eta theta iota kappa"},
	}}
	h := Hypothesis{Segments: []Segment{{End: 3, Text: "alfa betta gammas"}, {Start: 3, End: 6, Text: "delta epsilon zeta"}, {Start: 6, End: 10, Text: "eta theta iota kappa"}}}
	s := ScoreSample(ref, h, Capabilities{}, testScoring)
	if s.HiddenOmission != 1 || len(s.Disqualify) == 0 {
		t.Fatalf("even assigning all ambiguous words to A leaves 3–10s missing, got %+v", s)
	}
}

func TestTiedTurnsDoNotDonateWordsAcrossABoundary(t *testing.T) {
	a := Excerpt{End: 10, Speaker: "A", Text: "one two three four"}
	b := Excerpt{End: 10, Speaker: "B", Text: "hafa adai"}
	next := Excerpt{Start: 10, End: 12, Speaker: "A", Text: "five six"}
	for _, turns := range [][]Excerpt{{a, b, next}, {b, a, next}, {next, a, b}} {
		ref := Reference{DurationSec: 12, Speakers: 2, Excerpts: turns}
		for _, tc := range []struct {
			name   string
			end    float64
			last   string
			hidden int
		}{
			{"slight drift", 10.1, "five six", 0},
			{"missing next turn", 12, "", 1},
			{"closer adjacent speech", 9.95, "fife sicks", 0},
		} {
			h := Hypothesis{Segments: []Segment{{End: 10, Speaker: "x", Text: a.Text}, {End: tc.end, Speaker: "y", Text: "hoffa a day"}}}
			if tc.last != "" {
				h.Segments = append(h.Segments, Segment{Start: tc.end, End: 12, Speaker: "x", Text: tc.last})
			}
			s := ScoreSample(ref, h, Capabilities{Speakers: true}, testScoring)
			counts, _, _ := allocateCoverage(turns, extractSpeechUnits(h), nil, testScoring.TimingToleranceSec)
			if tc.hidden == 1 && counts[slices.IndexFunc(turns, func(e Excerpt) bool { return e.Start == 10 })] != 0 {
				t.Error("unmatched overlapping words filled the missing next turn")
			}
			if !s.OverlapUnclear || s.HiddenOmission != tc.hidden || (len(s.Disqualify) > 0) != (tc.hidden > 0) {
				t.Errorf("%s: hidden=%d unclear=%v disqualified=%v", tc.name, s.HiddenOmission, s.OverlapUnclear, s.Disqualify)
			}
		}
	}
}

func TestTiedTimingKeepsDirectMatchesAndUnrelatedOmissions(t *testing.T) {
	a := Excerpt{End: 10, Speaker: "A", Text: "one two three four"}
	b := Excerpt{End: 10, Speaker: "B", Text: "hafa adai"}
	next := Excerpt{Start: 10, End: 12, Speaker: "A", Text: "five six"}
	ref := Reference{DurationSec: 12, Speakers: 2, Excerpts: []Excerpt{a, b, next}}
	h := Hypothesis{Segments: []Segment{{End: 10, Text: a.Text}, {End: 12, Text: "hoffa a day five six"}}}
	counts, _, _ := allocateCoverage(ref.Excerpts, extractSpeechUnits(h), nil, testScoring.TimingToleranceSec)
	if counts[2] != 2 {
		t.Fatalf("adjacent turn should get only its two matching words, got %v", counts)
	}
	s := ScoreSample(ref, h, Capabilities{}, testScoring)
	if !s.OverlapUnclear || s.HiddenOmission != 0 {
		t.Fatalf("overlap should require review while adjacent words are present: %+v", s)
	}
	// A third simultaneous turn is too far from the tied boundaries
	// to be explained by the same unresolved segment.
	ref.Excerpts[2] = Excerpt{Start: 4, End: 6, Speaker: "C", Text: "separate turn"}
	ref.Speakers = 3
	h.Segments[1] = Segment{End: 10, Text: "hoffa a day"}
	s = ScoreSample(ref, h, Capabilities{}, testScoring)
	if !s.OverlapUnclear || s.HiddenOmission != 1 || len(s.Disqualify) == 0 {
		t.Fatalf("missing third turn must still disqualify: %+v", s)
	}
}

func TestPartlyRecognizedAdjacentTurnWithTiedSpeakers(t *testing.T) {
	a := Excerpt{End: 10, Speaker: "A", Text: "one two three four"}
	b := Excerpt{End: 10, Speaker: "B", Text: "hafa adai"}
	next := Excerpt{Start: 10, End: 12, Speaker: "A", Text: "five six seven eight"}
	for _, turns := range [][]Excerpt{{a, b, next}, {next, b, a}, {b, a, next}} {
		ref := Reference{DurationSec: 12, Speakers: 2, Excerpts: turns}
		for _, separate := range []bool{false, true} {
			for _, timed := range []bool{false, true} {
				segs := []Segment{{End: 10, Text: a.Text}}
				if separate {
					segs = append(segs, Segment{End: 10, Text: b.Text})
				}
				merged := Segment{End: 12, Text: "hoffa a day five six sevan ate"}
				if timed {
					starts := []float64{1, 4, 8, 10, 10.5, 11, 11.5}
					for i, w := range strings.Fields(merged.Text) {
						merged.Words = append(merged.Words, Word{W: w, Start: starts[i]})
					}
				}
				h := Hypothesis{Segments: append(segs, merged)}
				s := ScoreSample(ref, h, Capabilities{}, testScoring)
				if s.HiddenOmission != 0 || len(s.Disqualify) != 0 || s.WER == 0 || s.OverlapUnclear != (!timed || !separate) {
					t.Errorf("separate=%v timed=%v hidden=%d unclear=%v WER=%v disqualified=%v", separate, timed, s.HiddenOmission, s.OverlapUnclear, s.WER, s.Disqualify)
				}
				counts, _, _ := allocateCoverage(turns, extractSpeechUnits(h), nil, testScoring.TimingToleranceSec)
				want := 2
				if timed {
					want = 4
				}
				if n := counts[slices.IndexFunc(turns, func(e Excerpt) bool { return e.Start == 10 })]; n != want {
					t.Errorf("timed=%v assigned %d words to adjacent speaker, want %d", timed, n, want)
				}
			}
		}
	}
}

func TestAdjacentTurnEquidistantWithTiedSpeakers(t *testing.T) {
	ref := Reference{DurationSec: 20, Speakers: 3, Excerpts: []Excerpt{
		{End: 10, Speaker: "A", Text: "one two"},
		{Start: 10, End: 20, Speaker: "B", Text: "three four"},
		{Start: 10, End: 20, Speaker: "C", Text: "five six"},
	}}
	h := Hypothesis{Segments: []Segment{{End: 20, Text: "wun too tree for fife sicks"}}}
	s := ScoreSample(ref, h, Capabilities{}, testScoring)
	if !s.OverlapUnclear || s.HiddenOmission != 0 || len(s.Disqualify) > 0 {
		t.Fatalf("equally plausible adjacent turn must be reviewed: %+v", s)
	}
}

func TestLongAdjacentTurnCannotWinByDurationAlone(t *testing.T) {
	a := Excerpt{End: 4, Speaker: "A", Text: "one two three four"}
	b := Excerpt{End: 4, Speaker: "B", Text: "hafa adai"}
	next := Excerpt{Start: 4, End: 12, Speaker: "A", Text: "five six seven eight"}
	for _, turns := range [][]Excerpt{{a, b, next}, {next, b, a}} {
		ref := Reference{DurationSec: 12, Speakers: 2, Excerpts: turns}
		h := Hypothesis{Segments: []Segment{{End: 4, Text: a.Text}, {End: 12, Text: "hoffa a day five six seven eight"}}}
		s := ScoreSample(ref, h, Capabilities{}, testScoring)
		if !s.OverlapUnclear || s.HiddenOmission != 0 || len(s.Disqualify) > 0 {
			t.Errorf("merged segment must leave the interjection unclear: %+v", s)
		}
		h.Segments = []Segment{{End: 4, Text: a.Text}, {End: 4, Text: b.Text}, {End: 12, Text: "hoffa a day"}}
		s = ScoreSample(ref, h, Capabilities{}, testScoring)
		if !s.OverlapUnclear || s.Categories[CatReliable] >= 100 {
			t.Errorf("unmatched words cannot prove the longer turn: %+v", s)
		}
	}
}

func TestTieDoesNotGiveCoverageForTrimmedMergedSpeech(t *testing.T) {
	a := Excerpt{End: 4, Speaker: "A", Text: "one two three four"}
	b := Excerpt{End: 4, Speaker: "B", Text: "hafa adai"}
	next := Excerpt{Start: 4, End: 12, Speaker: "A", Text: "five six seven eight"}
	for _, turns := range [][]Excerpt{{a, b, next}, {next, b, a}} {
		ref := Reference{DurationSec: 12, Speakers: 2, Excerpts: turns}
		for _, trim := range []float64{0, 0.001, 0.1, 0.39, 0.4} {
			for _, separate := range []bool{false, true} {
				h := Hypothesis{Segments: []Segment{{End: 4, Text: a.Text}}}
				text := "hoffa a day five six seven eight"
				if separate {
					h.Segments = append(h.Segments, Segment{End: 4, Text: b.Text})
					text = "hoffa a day"
				}
				h.Segments = append(h.Segments, Segment{Start: trim, End: 12, Text: text})
				s := ScoreSample(ref, h, Capabilities{}, testScoring)
				want := 75.0
				if separate {
					want = 50
				}
				if s.HiddenOmission != 0 || len(s.Disqualify) != 0 || !s.OverlapUnclear || s.Categories[CatReliable] != want {
					t.Errorf("trim %.3f separate=%v hidden=%d unclear=%v coverage=%.2f want %.2f", trim, separate, s.HiddenOmission, s.OverlapUnclear, s.Categories[CatReliable], want)
				}
			}
		}
	}
}

func TestAmbiguitySurvivesTrailingTrimAndConsecutiveTies(t *testing.T) {
	for _, split := range []float64{4, 10, 16} {
		for _, trim := range []float64{0, 0.001, 0.1} {
			turns := []Excerpt{
				{End: split, Speaker: "A", Text: "one two"},
				{Start: split, End: 20, Speaker: "B", Text: "three four"},
				{Start: split, End: 20, Speaker: "C", Text: "five six"},
			}
			// Equal-length passages with drift, or two consecutive tied pairs.
			if split != 10 {
				turns = append(turns, Excerpt{End: split, Speaker: "D", Text: "seven eight"})
			}
			ref := Reference{DurationSec: 20, Speakers: len(turns), Excerpts: turns}
			h := Hypothesis{Segments: []Segment{{End: 20 - trim, Text: "wun too tree for fife sicks sevan ate"}}}
			s := ScoreSample(ref, h, Capabilities{}, testScoring)
			if !s.OverlapUnclear || s.HiddenOmission != 0 || len(s.Disqualify) != 0 || s.Categories[CatReliable] != 0 {
				t.Errorf("split %.1f trim %.3f hidden=%d unclear=%v coverage=%.2f", split, trim, s.HiddenOmission, s.OverlapUnclear, s.Categories[CatReliable])
			}
		}
	}
}

func TestSignedFigures(t *testing.T) {
	ref := Reference{DurationSec: 3, Excerpts: []Excerpt{{End: 3, Text: "the balance is -300 dollars"}}, Entities: []Entity{{Text: "-300", Critical: true}}}
	for _, v := range []string{"-300", "−300", "-$300", "$−300", "300"} {
		s := ScoreSample(ref, Hypothesis{Segments: []Segment{{End: 3, Text: "the balance is " + v + " dollars"}}}, Capabilities{}, testScoring)
		if v == "300" {
			if s.WER == 0 || s.Categories[CatEntities] == 100 || len(s.Critical) == 0 || len(s.Disqualify) == 0 {
				t.Errorf("sign loss accepted: %+v", s)
			}
		} else if s.WER != 0 || len(s.Critical) > 0 {
			t.Errorf("%s: %+v", v, s)
		}
	}
	if got := strings.Join(normalize("2027-01-02 10-20 -1,250.50"), " "); got != "2027-01-02 10-20 -1250.50" {
		t.Error(got)
	}
}

func TestSharedWordAtTrimmedEdge(t *testing.T) {
	words := "alpha beta gamma delta epsilon zeta eta theta iota"
	a := Excerpt{End: 10, Speaker: "A", Text: words + " okay"}
	b := Excerpt{Start: 9.2, End: 10, Speaker: "B", Text: "okay"}
	for _, turns := range [][]Excerpt{{a, b}, {b, a}} {
		for _, timed := range []bool{false, true} {
			ref := Reference{DurationSec: 10, Checked: true, Speakers: 2, Excerpts: turns}
			h := Hypothesis{Segments: []Segment{{End: 9.2, Speaker: "x", Text: words}, {Start: 9.2, End: 10, Speaker: "x", Text: "okay"}}}
			if timed {
				addWordTimes(h.Segments)
			}
			assertUnrankedOverlap(t, ref, ScoreSample(ref, h, Capabilities{Speakers: true}, testScoring))
			h.Segments = append(h.Segments, Segment{Start: 9.2, End: 10, Speaker: "y", Text: "okay"})
			s := ScoreSample(ref, h, Capabilities{Speakers: true}, testScoring)
			if s.OverlapUnclear || s.HiddenOmission != 0 || s.Categories[CatReliable] != 100 {
				t.Errorf("two distinct words: %+v", s)
			}
		}
	}
}

func TestRepeatedAliasOccurrences(t *testing.T) {
	const p = "twenty twenty seven"
	ref := Reference{DurationSec: 3, Excerpts: []Excerpt{{End: 3, Text: p + " " + p}}, Entities: []Entity{{Text: p, Aliases: []string{"2027", "two thousand"}}}}
	for _, heard := range []string{"2027 2027", p + " 2027", "2027 " + p, "two thousand 2027", "2027"} {
		s := ScoreSample(ref, Hypothesis{Segments: []Segment{{End: 3, Text: heard}}}, Capabilities{}, testScoring)
		if heard == "2027" {
			if s.WER == 0 || s.HiddenOmission == 0 {
				t.Errorf("missing repeat: %+v", s)
			}
		} else if s.WER != 0 || s.HiddenOmission != 0 || s.Categories[CatReliable] != 100 {
			t.Errorf("%q: %+v", heard, s)
		}
	}
}

func TestMultiTokenAnchor(t *testing.T) {
	h := Hypothesis{Segments: []Segment{{End: 9, Text: "one two", Words: []Word{{W: "one two", Start: 1, End: 8}}}}}
	for _, a := range []Anchor{{Word: "one", Time: 1}, {Word: "two", Time: 4.5}} {
		if got := nearestAnchor(h, a); got != a.Time {
			t.Errorf("anchor %q at %v", a.Word, got)
		}
	}
}

func TestMixedLiteralAndAliasOmission(t *testing.T) {
	const phrase = "twenty twenty seven"
	for _, text := range []string{"2027 " + phrase, phrase + " 2027"} {
		ref := Reference{DurationSec: 3, Excerpts: []Excerpt{{End: 3, Text: text}}, Entities: []Entity{{Text: phrase, Aliases: []string{"2027"}}}}
		for _, heard := range []string{text, "2027 2027", "2027"} {
			s := ScoreSample(ref, Hypothesis{Segments: []Segment{{End: 3, Text: heard}}}, Capabilities{}, testScoring)
			if heard == "2027" {
				if s.HiddenOmission == 0 || s.WER != 0.75 {
					t.Errorf("%q -> %q: hidden=%d WER=%g", text, heard, s.HiddenOmission, s.WER)
				}
			} else if s.WER != 0 || s.HiddenOmission != 0 {
				t.Errorf("%q -> %q: hidden=%d WER=%g", text, heard, s.HiddenOmission, s.WER)
			}
		}
	}
}

func TestNumericDashVariants(t *testing.T) {
	// A typographic change must not disqualify a candidate for inventing
	// a figure. Losing the sign or collapsing a range is still an error.
	for _, pair := range [][2]string{{"-300", "300"}, {"10-20", "1020"}, {"2027-01-02", "20270102"}} {
		for _, dash := range []string{"-", "−", "\u2010", "\u2011", "\u2012", "\u2013"} {
			variant := strings.ReplaceAll(pair[0], "-", dash)
			for _, inputs := range [][2]string{{pair[0], variant}, {variant, pair[0]}, {variant, pair[1]}} {
				want, heard := inputs[0], inputs[1]
				ref := Reference{DurationSec: 3, Excerpts: []Excerpt{{End: 3, Text: want}}, Entities: []Entity{{Text: want, Critical: true}}}
				s := ScoreSample(ref, Hypothesis{Segments: []Segment{{End: 3, Text: heard}}}, Capabilities{}, testScoring)
				if heard == pair[1] {
					if s.WER == 0 || len(s.Disqualify) == 0 {
						t.Errorf("%q -> %q: changed figure accepted", want, heard)
					}
				} else if s.WER != 0 || len(s.Disqualify) > 0 || len(s.Critical) > 0 {
					t.Errorf("%q -> %q: WER=%g disqualified=%v", want, heard, s.WER, s.Disqualify)
				}
			}
		}
	}
}

func TestExtraAliasCannotMaskOmission(t *testing.T) {
	const phrase = "twenty twenty seven"
	ref := Reference{DurationSec: 5, Excerpts: []Excerpt{{End: 5, Text: phrase + " a b c d e f"}}, Entities: []Entity{{Text: phrase, Aliases: []string{"2027"}}}}
	for _, heard := range []string{"2027 " + phrase, phrase + " 2027"} {
		s := ScoreSample(ref, Hypothesis{Segments: []Segment{{End: 5, Text: heard}}}, Capabilities{}, testScoring)
		if s.HiddenOmission == 0 || len(s.Disqualify) == 0 {
			t.Errorf("%q: extra alias hid missing words", heard)
		}
	}
}

func TestReservedLiteralDoesNotBlockAnotherAlias(t *testing.T) {
	const phrase = "twenty twenty seven"
	ref := Reference{DurationSec: 5, Excerpts: []Excerpt{{End: 5, Text: phrase + " " + phrase + " 2027"}}, Entities: []Entity{{Text: phrase, Aliases: []string{"2027", "27"}}}}
	for _, heard := range []string{"2027 27 eight", "27 2027 eight"} {
		h := Hypothesis{Segments: []Segment{{End: 5, Text: heard}}}
		s := ScoreSample(ref, h, Capabilities{}, testScoring)
		if s.HiddenOmission != 0 || len(s.Disqualify) != 0 || s.WER != 0.8 {
			t.Errorf("%q: reference %q, WER %g, disqualified %v", heard, scoringExcerpts(ref, h)[0].Text, s.WER, s.Disqualify)
		}
	}
}
