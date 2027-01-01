package evidence

import (
	"cmp"
	"math"
	"math/bits"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
)

// maxQuestionTerms bounds the search when someone pastes a page of text.
const maxQuestionTerms = 200

// Term is one word of a question and how much finding it counts.
type Term struct {
	// Forms are spellings that count as this word. PostgreSQL handles regular
	// endings, so these are only the ones its English stemmer keeps apart.
	Forms  []string
	Weight float64
	// Name is set for a capitalized word inside a sentence. English search
	// drops a name such as "Will" as a stop word, so Select looks for it itself.
	Name string
}

// irregularWords are common words whose forms do not share a stem.
var irregularWords = func() map[string][]string {
	groups := map[string][]string{}
	for _, line := range strings.Split(`pay paid|buy bought|sell sold|say said|tell told|send sent|spend spent
build built|give gave given|take took taken|go went gone|come came|get got gotten|make made|bring brought
think thought|find found|leave left|meet met|run ran|write wrote written|speak spoke spoken|choose chose chosen
hold held|keep kept|lose lost|teach taught|begin began begun|drive drove driven|know knew known|see saw seen
hear heard|break broke broken|win won|child children|person people|man men|woman women|foot feet`, "\n") {
		for _, group := range strings.Split(line, "|") {
			forms := strings.Fields(group)
			for _, form := range forms {
				groups[form] = forms
			}
		}
	}
	return groups
}()

// wordForms lists the spellings that stemming alone would miss, such as
// "shelf" for "shelves" and "paid" for "pays". A wrong guess is harmless: it
// is not a word, so it matches nothing.
func wordForms(word string) []string {
	forms := []string{word}
	if base, ok := strings.CutSuffix(word, "ves"); ok && len(base) > 1 {
		forms = append(forms, base+"f", base+"fe")
	} else if base, ok := strings.CutSuffix(strings.TrimSuffix(word, "e"), "f"); ok && len(base) > 1 {
		forms = append(forms, base+"ves")
	}
	for _, ending := range [][2]string{{"", ""}, {"s", ""}, {"es", ""}, {"ing", ""}, {"ing", "e"}} {
		if base, ok := strings.CutSuffix(word, ending[0]); ok {
			if group := irregularWords[base+ending[1]]; group != nil {
				return append(forms, group...)
			}
		}
	}
	return forms
}

// QuestionTerms splits questions into words to look for. The newest question
// comes first, and each earlier one counts half as much as the one after it.
func QuestionTerms(questions []string) []Term {
	terms := []Term{}
	seen := map[string]int{} // where each word is in terms
	for age, question := range questions {
		startsSentence := true
		for _, field := range strings.Fields(question) {
			word := strings.TrimFunc(field, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
			if word == "" {
				continue
			}
			inSentence := !startsSentence
			startsSentence = strings.ContainsAny(field[len(field)-1:], ".?!:")
			name, _, _ := strings.Cut(strings.ReplaceAll(word, "’", "'"), "'")
			if first, size := utf8.DecodeRuneInString(name); !inSentence || !unicode.IsUpper(first) || len(name) == size {
				name = ""
			}
			if index, ok := seen[word]; ok {
				// "Will we open? Ask Will." has the name only the second time.
				terms[index].Name = cmp.Or(terms[index].Name, name)
				continue
			}
			if len(terms) == maxQuestionTerms {
				return terms
			}
			seen[word] = len(terms)
			terms = append(terms, Term{Forms: wordForms(strings.ToLower(word)), Weight: 1 / float64(int(1)<<age), Name: name})
		}
	}
	return terms
}

// Size is the room the passages take in the prompt.
func Size(passages []summary.EvidenceSegment) int {
	total := 0
	for _, passage := range passages {
		total += summary.EvidenceBytes(passage)
	}
	return total
}

// Select picks the passages of one item that suit the question best and fills
// the budget with them, in their original order. matches maps a passage ID to
// the indexes of the terms it contains.
//
// Passages that match are taken first, each with its neighbors, because an
// answer is often in the sentence after the one that matches. Any room left
// goes to passages spread over the whole item, which is also what a question
// with no match gets.
func Select(passages []summary.EvidenceSegment, terms []Term, matches map[string][]int, budget int) []summary.EvidenceSegment {
	if len(passages) == 0 {
		return nil
	}
	found := make([][]int, len(passages))
	counts := make([]int, len(terms))
	for i, passage := range passages {
		found[i] = slices.Clone(matches[passage.ID])
		for _, term := range found[i] {
			counts[term]++
		}
	}
	for index, term := range terms {
		if term.Name == "" || counts[index] > 0 {
			continue
		}
		name := regexp.MustCompile(`\b` + regexp.QuoteMeta(term.Name) + `\b`)
		for i, passage := range passages {
			if name.MatchString(passage.Text) {
				found[i] = append(found[i], index)
				counts[index]++
			}
		}
	}

	// A word that is in few passages says more about where the answer is than
	// one that is everywhere.
	scores := make([]float64, len(passages))
	for i := range passages {
		for _, term := range found[i] {
			scores[i] += terms[term].Weight * math.Log(1+float64(len(passages))/float64(counts[term]))
		}
	}
	// Equal scores keep the spread order, so a word said all through a long
	// recording does not fill the budget from its start.
	order := spreadOrder(len(passages))
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(scores[b], scores[a]) })
	hits := slices.IndexFunc(order, func(i int) bool { return scores[i] == 0 })
	if hits < 0 {
		hits = len(order)
	}

	// A long passage can be larger than an item's part of a collection budget.
	// Its beginning is better than leaving the item out.
	best := passages[order[0]]
	if over := summary.EvidenceBytes(best) - budget; over > 0 {
		if over >= len(best.Text) {
			return nil
		}
		best.Text = strings.ToValidUTF8(best.Text[:len(best.Text)-over], "")
		return []summary.EvidenceSegment{best}
	}

	chosen := make([]bool, len(passages))
	take := func(i int) {
		if i < 0 || i >= len(passages) || chosen[i] {
			return
		}
		if size := summary.EvidenceBytes(passages[i]); size <= budget {
			chosen[i] = true
			budget -= size
		}
	}
	takeAround := func(centers []int, distance int) {
		for _, center := range centers {
			take(center)
			for d := 1; d <= distance; d++ {
				take(center - d)
				take(center + d)
			}
		}
	}
	// Every match gets a little context before the best ones get more.
	for _, distance := range []int{1, 4, 8} {
		takeAround(order[:hits], distance)
	}
	takeAround(order[hits:], 1)

	selected := []summary.EvidenceSegment{}
	for i, passage := range passages {
		if chosen[i] {
			selected = append(selected, passage)
		}
	}
	return selected
}

// spreadOrder lists 0 to n-1 so that any beginning of the list covers the
// whole range evenly: the start, the middle, the quarters, and so on. Reading
// the bits of a counter backwards does exactly that.
func spreadOrder(n int) []int {
	order := make([]int, 0, n)
	width := bits.Len(uint(n - 1))
	for i := range 1 << width {
		if position := int(bits.Reverse64(uint64(i)) >> (64 - width)); position < n {
			order = append(order, position)
		}
	}
	return order
}
