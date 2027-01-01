package evidence

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
)

func passagesOf(texts ...string) []summary.EvidenceSegment {
	passages := make([]summary.EvidenceSegment, len(texts))
	for i, text := range texts {
		passages[i] = summary.EvidenceSegment{ID: fmt.Sprintf("p%03d", i), Ordinal: i, Text: text}
	}
	return passages
}

func ordinals(passages []summary.EvidenceSegment) []int {
	result := []int{}
	for _, passage := range passages {
		result = append(result, passage.Ordinal)
	}
	return result
}

func TestSelectPutsRareWordsFirstAndKeepsOrder(t *testing.T) {
	texts := slices.Repeat([]string{"filler text"}, 100)
	passages := passagesOf(texts...)
	// Term 0 is in every passage and term 1 in one, near the end.
	matches := map[string][]int{}
	for _, passage := range passages {
		matches[passage.ID] = []int{0}
	}
	matches["p090"] = []int{0, 1}
	terms := []Term{{Weight: 1}, {Weight: 1}}
	room := 9 * summary.EvidenceBytes(passages[0])

	got := ordinals(Select(passages, terms, matches, room))
	if len(got) != 9 || !slices.IsSorted(got) {
		t.Fatalf("selected %v, want nine passages in order", got)
	}
	for _, want := range []int{89, 90, 91} {
		if !slices.Contains(got, want) {
			t.Errorf("selected %v, without %d", got, want)
		}
	}
	// The word that is everywhere must not fill the rest from the start.
	if got[len(got)-4] < 40 {
		t.Errorf("selected %v, mostly from the beginning", got)
	}
}

func TestSelectSamplesTheWholeItemWhenNothingMatches(t *testing.T) {
	passages := passagesOf(slices.Repeat([]string{"filler text"}, 1000)...)
	got := ordinals(Select(passages, nil, nil, 48*summary.EvidenceBytes(passages[0])))
	tenths := map[int]bool{}
	for _, ordinal := range got {
		tenths[ordinal/100] = true
	}
	if len(got) != 48 || len(tenths) != 10 {
		t.Errorf("selected %v, want 48 passages from every tenth of the item", got)
	}
}

func TestSelectCutsAPassageLargerThanTheBudget(t *testing.T) {
	passages := passagesOf(strings.Repeat("å", 5_000))
	got := Select(passages, nil, nil, 1_001)
	if len(got) != 1 || Size(got) > 1_001 || Size(got) < 990 || strings.Trim(got[0].Text, "å") != "" {
		t.Errorf("selected %d passages, %d bytes", len(got), Size(got))
	}
}

// English search drops "will" as a stop word, so the name needs its own look.
func TestSelectFindsANameThatIsAStopWord(t *testing.T) {
	texts := slices.Repeat([]string{"they will wait"}, 100)
	texts[70] = "Will has the keys"
	passages := passagesOf(texts...)
	for _, question := range []string{"What does Will have?", "Will we open? Ask Will."} {
		got := ordinals(Select(passages, QuestionTerms([]string{question}), nil, 3*summary.EvidenceBytes(passages[0])+20))
		if !slices.Equal(got, []int{69, 70, 71}) {
			t.Errorf("%q selected %v, want the passage about Will and its neighbors", question, got)
		}
	}
}

func TestQuestionTermsWeighTheNewestQuestionMost(t *testing.T) {
	weights := map[string]float64{}
	for _, term := range QuestionTerms([]string{"and who pays for it?", "Who orders the shelves?"}) {
		for _, form := range term.Forms {
			weights[form] = max(weights[form], term.Weight) // the search counts the first
		}
	}
	for form, want := range map[string]float64{"pays": 1, "paid": 1, "who": 1, "orders": 0.5, "shelves": 0.5, "shelf": 0.5} {
		if weights[form] != want {
			t.Errorf("weight of %q = %v, want %v", form, weights[form], want)
		}
	}
}
