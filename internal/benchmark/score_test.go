package benchmark

import (
	"math"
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
	h.Segments[0].Words = []Word{{W: "budget", Start: 11}} // 2.67 s off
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
