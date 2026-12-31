// Package transcriptformat lays out readable transcript paragraphs locally on
// the server without calling any remote AI provider or changing what was spoken.
// Every spoken token — including capitalization, punctuation, numbers, and
// Unicode characters — is preserved in its exact original order.
package transcriptformat

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	Model   = "local-deterministic"
	Version = "local-paragraphs-v1"

	minSplitWords        = 45
	targetMinWords       = 60
	targetMaxWords       = 95
	targetSentences      = 3
	maxSentences         = 5
	maxUnpunctuatedWords = 110
	clauseSearchMinWords = 65
	clauseSearchMaxWords = 105
	defaultUnpunctChunk  = 90
	orphanTailWords      = 20
	orphanMergeLimit     = 115
	unpunctOrphanTail    = 25
)

var (
	ErrNotConfigured   = errors.New("transcript formatting is not configured")
	ErrUnsafeRewrite   = errors.New("formatted transcript changed the spoken words")
	ErrInvalidResponse = errors.New("transcript formatter returned an invalid response")
)

var nonTerminalAbbreviations = map[string]struct{}{
	"mr.": {}, "mrs.": {}, "ms.": {}, "dr.": {}, "prof.": {},
	"sr.": {}, "jr.": {}, "st.": {}, "vs.": {}, "etc.": {},
	"e.g.": {}, "i.e.": {}, "u.s.": {}, "u.k.": {},
	"a.m.": {}, "p.m.": {}, "no.": {}, "fig.": {}, "vol.": {},
	"inc.": {}, "ltd.": {}, "corp.": {}, "dept.": {}, "est.": {},
	"jan.": {}, "feb.": {}, "mar.": {}, "apr.": {}, "jun.": {},
	"jul.": {}, "aug.": {}, "sep.": {}, "sept.": {}, "oct.": {},
	"nov.": {}, "dec.": {},
}

type Result struct {
	Text    string
	Model   string
	Version string
}

// Formatter performs deterministic, word-preserving paragraph layout locally on
// the server. It holds no network client, API key, or remote endpoint.
type Formatter struct{}

// New returns a deterministic local paragraph formatter.
func New() *Formatter {
	return &Formatter{}
}

func (f *Formatter) IsConfigured() bool {
	return f != nil
}

func (f *Formatter) CheckAvailability() error {
	if !f.IsConfigured() {
		return ErrNotConfigured
	}
	return nil
}

// Format lays out source into readable paragraphs without altering any spoken
// word, punctuation mark, or Unicode character, and without making any remote
// provider call.
func (f *Formatter) Format(ctx context.Context, source string) (*Result, error) {
	if err := f.CheckAvailability(); err != nil {
		return nil, err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, fmt.Errorf("%w: source transcript is empty", ErrInvalidResponse)
	}

	blocks := splitExistingParagraphs(source)
	paragraphs := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		tokens := strings.Fields(block)
		if len(tokens) == 0 {
			continue
		}
		laidOut := layoutBlock(tokens)
		for _, p := range laidOut {
			if len(p) > 0 {
				paragraphs = append(paragraphs, strings.Join(p, " "))
			}
		}
	}

	resultText := normalizeLayout(strings.Join(paragraphs, "\n\n"))
	if resultText == "" {
		return nil, fmt.Errorf("%w: formatted transcript is empty", ErrInvalidResponse)
	}
	if !ExactTokensEqual(source, resultText) {
		return nil, ErrUnsafeRewrite
	}
	return &Result{
		Text:    resultText,
		Model:   Model,
		Version: Version,
	}, nil
}

// ExactTokensEqual verifies that formatted preserves every non-whitespace token
// from source — including exact spelling, casing, punctuation, numbers, and
// Unicode — in the exact same order.
func ExactTokensEqual(source, formatted string) bool {
	left := strings.Fields(source)
	right := strings.Fields(formatted)
	return len(left) > 0 && slices.Equal(left, right)
}

// LexicallyEquivalent ignores case and punctuation while requiring the exact
// same ordered sequence of letter/number tokens.
func LexicallyEquivalent(source, formatted string) bool {
	left := lexicalTokens(source)
	right := lexicalTokens(formatted)
	if len(left) == 0 || len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func lexicalTokens(value string) []string {
	var tokens []string
	var token []rune
	flush := func() {
		if len(token) == 0 {
			return
		}
		tokens = append(tokens, strings.ToLower(string(token)))
		token = token[:0]
	}
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			token = append(token, r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func splitExistingParagraphs(value string) []string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	lines := strings.Split(value, "\n")
	var blocks []string
	var current []string
	flush := func() {
		if len(current) == 0 {
			return
		}
		blocks = append(blocks, strings.Join(current, " "))
		current = current[:0]
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			flush()
			continue
		}
		current = append(current, trimmed)
	}
	flush()
	return blocks
}

func layoutBlock(tokens []string) [][]string {
	sentences := splitSentences(tokens)
	if len(tokens) <= minSplitWords && len(sentences) <= targetSentences {
		return [][]string{tokens}
	}

	// Expand any overly long single sentence / unpunctuated run before packing.
	units := make([][]string, 0, len(sentences))
	for _, sentence := range sentences {
		if len(sentence) > maxUnpunctuatedWords {
			units = append(units, splitLongUnpunctuated(sentence)...)
		} else if len(sentence) > 0 {
			units = append(units, sentence)
		}
	}
	if len(units) <= 1 {
		return units
	}

	type para struct {
		tokens    []string
		sentences int
	}
	var out []para
	var cur para
	flush := func() {
		if len(cur.tokens) == 0 {
			return
		}
		out = append(out, cur)
		cur = para{}
	}

	for _, unit := range units {
		if len(cur.tokens) > 0 {
			wouldExceedWords := len(cur.tokens)+len(unit) > targetMaxWords
			reachedComfortable := len(cur.tokens) >= targetMinWords && cur.sentences >= targetSentences
			reachedMaxSentences := cur.sentences >= maxSentences
			if wouldExceedWords || reachedComfortable || reachedMaxSentences {
				flush()
			}
		}
		cur.tokens = append(cur.tokens, unit...)
		cur.sentences++
	}
	flush()

	// Avoid a tiny trailing orphan paragraph when it fits cleanly on the prior one.
	if len(out) >= 2 {
		last := out[len(out)-1]
		prev := out[len(out)-2]
		if last.sentences == 1 && len(last.tokens) < orphanTailWords && len(prev.tokens)+len(last.tokens) <= orphanMergeLimit {
			out[len(out)-2].tokens = append(prev.tokens, last.tokens...)
			out[len(out)-2].sentences += last.sentences
			out = out[:len(out)-1]
		}
	}

	result := make([][]string, len(out))
	for i := range out {
		result[i] = out[i].tokens
	}
	return result
}

func splitSentences(tokens []string) [][]string {
	var sentences [][]string
	start := 0
	for i, tok := range tokens {
		if isSentenceEnd(tok) {
			sentences = append(sentences, tokens[start:i+1])
			start = i + 1
		}
	}
	if start < len(tokens) {
		sentences = append(sentences, tokens[start:])
	}
	return sentences
}

func isSentenceEnd(token string) bool {
	trimmed := strings.TrimRight(token, `"'”’)]»」』`)
	if trimmed == "" {
		return false
	}
	lastRune, _ := utf8.DecodeLastRuneInString(trimmed)
	switch lastRune {
	case '!', '?', '…', '。', '！', '？':
		return true
	case '.':
		lower := strings.ToLower(trimmed)
		if _, ok := nonTerminalAbbreviations[lower]; ok {
			return false
		}
		// Single initial like "J." or "A."
		withoutDot := strings.TrimSuffix(trimmed, ".")
		if utf8.RuneCountInString(withoutDot) == 1 {
			r, _ := utf8.DecodeRuneInString(withoutDot)
			if unicode.IsLetter(r) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func splitLongUnpunctuated(tokens []string) [][]string {
	var chunks [][]string
	start := 0
	for start < len(tokens) {
		remaining := len(tokens) - start
		if remaining <= maxUnpunctuatedWords {
			chunks = append(chunks, tokens[start:])
			break
		}
		splitAt := -1
		lo := start + clauseSearchMinWords - 1
		hi := min(start+clauseSearchMaxWords, len(tokens)-1)
		for i := lo; i < hi; i++ {
			if isClauseBreak(tokens[i]) {
				splitAt = i + 1
				if i+1-start >= defaultUnpunctChunk {
					break
				}
			}
		}
		if splitAt == -1 {
			splitAt = start + defaultUnpunctChunk
		}
		chunks = append(chunks, tokens[start:splitAt])
		start = splitAt
	}
	if len(chunks) >= 2 && len(chunks[len(chunks)-1]) < unpunctOrphanTail {
		chunks[len(chunks)-2] = append(chunks[len(chunks)-2], chunks[len(chunks)-1]...)
		chunks = chunks[:len(chunks)-1]
	}
	return chunks
}

func isClauseBreak(token string) bool {
	trimmed := strings.TrimRight(token, `"'”’)]»」』`)
	if trimmed == "" {
		return false
	}
	lastRune, _ := utf8.DecodeLastRuneInString(trimmed)
	switch lastRune {
	case ',', ';', ':', '—', '–', '、', '，', '；':
		return true
	default:
		return false
	}
}

func normalizeLayout(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	value = strings.ReplaceAll(value, "\r", "\n")
	lines := strings.Split(value, "\n")
	cleaned := make([]string, 0, len(lines))
	blank := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			if !blank && len(cleaned) > 0 {
				cleaned = append(cleaned, "")
			}
			blank = true
			continue
		}
		cleaned = append(cleaned, line)
		blank = false
	}
	return strings.TrimSpace(strings.Join(cleaned, "\n"))
}
