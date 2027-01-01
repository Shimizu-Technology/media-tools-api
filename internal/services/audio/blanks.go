package audio

import (
	"context"
	"log"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// gpt-transcribe sometimes returns nothing for a piece with clear speech. Asking
// again about the same audio gives the same blank. With a few seconds of the
// audio around it, the words usually come back. So a blank piece next to words
// gets one wider request. Its answer also repeats some of the neighbours' words,
// which are in the transcript already. We keep only what lies between them, and
// only when it is clear where they end and begin.
const (
	minContextSeconds = 5 // Taken from each neighbour with words.
	maxContextSeconds = 7

	// This many words of each neighbour must come back exactly, right next to the
	// blank piece. Fewer could match by accident somewhere else.
	anchorWords = 3

	// A blank piece is a quiet stretch, not lost speech, when its mean energy is
	// over 20 dB below that of the neighbours with words.
	quietStretch = 100
)

// RecoverBlanks sends one wider request for each blank piece that may hide
// words. The normal pass has to be over, and answers holds what it gave: nil for
// a piece whose words are not in the transcript. send gets a span that exists on
// disk until it returns. done gets the recovered words of piece i, timed from
// the start of that piece, or an error. It may run concurrently. When it returns
// false, no more requests start, but those already sent finish.
//
// Words found here never help another blank piece, so nothing is sent twice.
func RecoverBlanks(ctx context.Context, pieces []Piece, answers []*TranscriptionResult, concurrency int,
	send func(context.Context, Piece) (*TranscriptionResult, error), done func(i int, result *TranscriptionResult, err error) bool) {
	slots := make(chan struct{}, max(1, concurrency))
	var stopped atomic.Bool
	var wg sync.WaitGroup
	defer wg.Wait()
	for i := range pieces {
		span, before, after := widen(pieces, answers, i)
		if before == nil && after == nil {
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil || stopped.Load() {
			return
		}
		if err := cutSpan(ctx, span); err != nil {
			// The piece stays a gap, as if the request had found nothing.
			log.Printf("⚠️  Could not cut the audio around a blank piece: %v", err)
			<-slots
			continue
		}
		wg.Go(func() {
			defer func() { <-slots }()
			defer span.Discard()
			result, err := send(ctx, span)
			if err == nil {
				text := textBetween(result, before, after)
				if text == "" {
					return
				}
				// We do not know where in the span the words are, so they get all of
				// it. It overlaps the neighbours' citations.
				result = &TranscriptionResult{Text: text, Language: result.Language, Model: result.Model, Segments: []TranscriptionSegment{
					{Text: text, Start: span.Start - pieces[i].Start, End: span.End - pieces[i].Start},
				}}
			}
			if !done(i, result, err) {
				stopped.Store(true)
			}
		})
	}
}

// widen returns the span to send for piece i, and the words of its neighbours
// that the answer should repeat. Without any, there is nothing to ask. A side
// without words is not included, because we could not tell its words apart.
// Nor is a side that says the words we look for twice: the answer may write one
// of them differently, and then we would find the wrong one.
func widen(pieces []Piece, answers []*TranscriptionResult, i int) (span Piece, before, after []string) {
	span = pieces[i]
	if span.Source == "" || span.Sound != SoundHeard || answers[i] == nil || !isBlank(answers[i]) {
		return span, nil, nil
	}
	loudest := 0.0
	if i > 0 {
		if words, _ := spokenWords(answers[i-1]); len(words) >= anchorWords && isUnique(words, words[len(words)-anchorWords:]) {
			before = words[len(words)-anchorWords:]
			span.Start, loudest = pieces[i-1].tailStart, pieces[i-1].level
		}
	}
	if i+1 < len(pieces) {
		if words, _ := spokenWords(answers[i+1]); len(words) >= anchorWords && isUnique(words, words[:anchorWords]) {
			after = words[:anchorWords]
			span.End, loudest = pieces[i+1].headEnd, max(loudest, pieces[i+1].level)
		}
	}
	if span.level*quietStretch < loudest {
		return span, nil, nil
	}
	span.Path = strings.TrimSuffix(span.Path, ".wav") + ".wide.wav"
	return span, before, after
}

func cutSpan(ctx context.Context, span Piece) error {
	cutter, err := NewCutter(ctx, []Piece{span})
	if err != nil {
		return err
	}
	defer cutter.Close()
	return cutter.Cut(span)
}

// textBetween returns the part of an answer after the words in before and ahead
// of the words in after. It returns "" if either is missing or appears more than
// once, because then a neighbour's words could be doubled or new ones lost.
func textBetween(answer *TranscriptionResult, before, after []string) string {
	words, places := spokenWords(answer)
	if len(words) == 0 {
		return ""
	}
	first, last := 0, len(words)
	if before != nil {
		at, ok := onlyPlace(words, before)
		if !ok {
			return ""
		}
		first = at + len(before)
	}
	if after != nil {
		at, ok := onlyPlace(words, after)
		if !ok {
			return ""
		}
		last = at
	}
	if first >= last {
		return ""
	}
	from, to := 0, len(answer.Text)
	if before != nil {
		from = places[first-1][1]
	}
	if after != nil {
		to = places[last][0]
	}
	// Punctuation that belongs to the neighbours' words stays with them.
	between := answer.Text[from:to]
	text := strings.TrimLeft(between, " \t\r\n.,;:!?…%)]}”’\"'-–—")
	// The sign of "-5" and the point of ".5" are part of the number. In "4-5" the
	// dash follows the neighbour's word, so it is not a sign.
	cut := between[:len(between)-len(text)]
	if before == nil {
		cut = " " + cut
	}
	if sign := strings.TrimSpace(numberSign.FindString(cut)); sign != "" && startsWithNumber.MatchString(text) {
		text = sign + text
	}
	return strings.TrimRight(text, " \t\r\n([{“‘$€£¥#-–—")
}

var (
	numberSign       = regexp.MustCompile(`\s[-–]?\.?$`)
	startsWithNumber = regexp.MustCompile(`^[$€£¥]?\d`)
)

func isUnique(words, wanted []string) bool {
	_, ok := onlyPlace(words, wanted)
	return ok
}

// onlyPlace finds wanted in words, if it is there exactly once.
func onlyPlace(words, wanted []string) (at int, ok bool) {
	for i := 0; i+len(wanted) <= len(words); i++ {
		if slices.Equal(words[i:i+len(wanted)], wanted) {
			if ok {
				return 0, false
			}
			at, ok = i, true
		}
	}
	return at, ok
}

var spokenWord = regexp.MustCompile(`[\p{L}\p{M}\p{N}]+(?:['’][\p{L}\p{M}\p{N}]+)*`)

// spokenWords returns an answer's words without case and punctuation, which vary
// between two answers for the same speech, and where each word is in the text.
func spokenWords(answer *TranscriptionResult) (words []string, places [][]int) {
	if answer == nil {
		return nil, nil
	}
	places = spokenWord.FindAllStringIndex(answer.Text, -1)
	for _, place := range places {
		words = append(words, strings.ReplaceAll(strings.ToLower(answer.Text[place[0]:place[1]]), "’", "'"))
	}
	return words, places
}
