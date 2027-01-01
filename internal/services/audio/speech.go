package audio

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// SpeechKind separates what a provider heard from what we can rely on. Silence
// means it transcribed that time and returned no words. Uncertain means it returned words that failed
// our quality checks, so the recording may hold real speech there.
type SpeechKind string

const (
	SpeechSilence   SpeechKind = "silence"
	SpeechUncertain SpeechKind = "uncertain"
)

const (
	// Word-only answers need passages short enough to cite and replay.
	maxWordPassageSeconds = 15.0
	wordPassageGapSeconds = 1.0

	// Two requests time the same word slightly differently. Estimated times
	// assume an even speaking pace, so they need a wider allowance.
	measuredWordSlack  = 0.5
	estimatedWordSlack = 2.0
)

// ChunkStart is where chunk index begins in the source recording.
func (p Preprocessing) ChunkStart(index int) float64 {
	return float64(index * (p.ChunkSeconds - p.OverlapSeconds))
}

// NormalizeResult gives every speech answer the same shape: one language
// spelling, ordered time ranges, and timed words inside the passage they
// belong to. It fills gaps only from what the provider returned. A missing
// language, speaker or confidence value stays missing.
//
// Changing what this returns changes saved checkpoints, so raise
// fingerprintVersion with it.
func NormalizeResult(result *TranscriptionResult, words []TranscriptionWord) *TranscriptionResult {
	if result == nil {
		return nil
	}
	out := *result
	out.Language = strings.ToLower(strings.TrimSpace(out.Language))
	out.Model = strings.TrimSpace(out.Model)

	cleanWords := make([]TranscriptionWord, 0, len(words))
	for _, word := range words {
		word.Word = strings.TrimSpace(word.Word)
		if word.Word == "" {
			continue
		}
		word.Start, word.End = orderedRange(word.Start, word.End)
		word.Speaker = anonymousSpeaker(word.Speaker)
		cleanWords = append(cleanWords, word)
	}

	if len(result.Segments) == 0 {
		out.Segments = passagesFromWords(cleanWords)
	} else {
		// Copy before editing. Go slices share memory with their source.
		out.Segments = append([]TranscriptionSegment(nil), result.Segments...)
		for i := range out.Segments {
			segment := &out.Segments[i]
			segment.Start, segment.End = orderedRange(segment.Start, segment.End)
			segment.Speaker = anonymousSpeaker(segment.Speaker)
			segment.SpeakerScope = 0
			segment.Words = nil
		}
		attachWords(out.Segments, cleanWords)
	}
	if strings.TrimSpace(out.Text) == "" {
		// Words that arrived only as passages are still words, not silence.
		texts := make([]string, 0, len(out.Segments))
		for _, segment := range out.Segments {
			texts = append(texts, strings.TrimSpace(segment.Text))
		}
		out.Text = joinSpeech(texts)
	}
	return &out
}

func orderedRange(start, end float64) (float64, float64) {
	start = max(start, 0)
	return start, max(start, end)
}

var anonymousSpeakerLabel = regexp.MustCompile(`(?i)^(?:(?:speaker|spk)[ _-]?(?:\d{1,3}|[a-z])|s?\d{1,3}|[a-z])$`)

// anonymousSpeaker keeps labels like "speaker_0" or "B" and drops the rest.
// A provider that returns a person's name has guessed at an identity, and we
// have nothing to check that guess against.
func anonymousSpeaker(label string) string {
	label = strings.TrimSpace(label)
	if !anonymousSpeakerLabel.MatchString(label) {
		return ""
	}
	return label
}

// attachWords files each timed word under the passage playing at its midpoint.
func attachWords(segments []TranscriptionSegment, words []TranscriptionWord) {
	current := 0
	for _, word := range words {
		middle := (word.Start + word.End) / 2
		for current+1 < len(segments) && middle >= segments[current+1].Start {
			current++
		}
		segments[current].Words = append(segments[current].Words, word)
	}
	for i := range segments {
		if segments[i].Speaker == "" {
			segments[i].Speaker = sharedSpeaker(segments[i].Words)
		}
	}
}

// sharedSpeaker names a passage's speaker only when all of its words agree.
func sharedSpeaker(words []TranscriptionWord) string {
	if len(words) == 0 {
		return ""
	}
	for _, word := range words[1:] {
		if word.Speaker != words[0].Speaker {
			return ""
		}
	}
	return words[0].Speaker
}

// passagesFromWords builds citable passages for a model whose times come from
// word alignment alone.
func passagesFromWords(words []TranscriptionWord) []TranscriptionSegment {
	var segments []TranscriptionSegment
	for start := 0; start < len(words); {
		end := start + 1
		for end < len(words) {
			previous, next := words[end-1], words[end]
			if next.Speaker != words[start].Speaker ||
				next.Start-previous.End > wordPassageGapSeconds ||
				next.End-words[start].Start > maxWordPassageSeconds ||
				strings.ContainsAny(previous.Word[len(previous.Word)-1:], ".?!") {
				break
			}
			end++
		}
		passage := append([]TranscriptionWord(nil), words[start:end]...)
		texts := make([]string, len(passage))
		for i, word := range passage {
			texts[i] = word.Word
		}
		segments = append(segments, TranscriptionSegment{
			Text: joinSpeech(texts), Start: passage[0].Start, End: passage[len(passage)-1].End,
			Speaker: passage[0].Speaker, Words: passage,
		})
		start = end
	}
	return segments
}

// joinSpeech adds spaces between words, except in scripts that do not use them.
func joinSpeech(parts []string) string {
	var text strings.Builder
	var last rune
	for _, part := range parts {
		if part == "" {
			continue
		}
		first, _ := utf8.DecodeRuneInString(part)
		if text.Len() > 0 && !(isUnspaced(last) && isUnspaced(first)) {
			text.WriteByte(' ')
		}
		text.WriteString(part)
		last, _ = utf8.DecodeLastRuneInString(part)
	}
	return text.String()
}

func isUnspaced(r rune) bool {
	return r == 'ー' || unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar)
}

// ShiftSegments moves chunk-relative times onto the source timeline. It returns
// copies, so a saved chunk result is never offset twice.
//
// Providers restart speaker labels with every request, so "A" in one chunk and
// "A" in the next may be different people. The scope records which request a
// label came from.
func ShiftSegments(segments []TranscriptionSegment, offset float64, scope int) []TranscriptionSegment {
	shifted := append([]TranscriptionSegment(nil), segments...)
	for i := range shifted {
		shifted[i].Start += offset
		shifted[i].End += offset
		// Words from two speakers leave the passage without one of its own,
		// but their labels need the scope just as much.
		if shifted[i].Speaker != "" || slices.ContainsFunc(shifted[i].Words, func(w TranscriptionWord) bool { return w.Speaker != "" }) {
			shifted[i].SpeakerScope = scope
		}
		if len(shifted[i].Words) == 0 {
			continue
		}
		shifted[i].Words = append([]TranscriptionWord(nil), shifted[i].Words...)
		for j := range shifted[i].Words {
			shifted[i].Words[j].Start += offset
			shifted[i].Words[j].End += offset
		}
	}
	return shifted
}

// CapSegments keeps citations inside audio that stops at end. Whisper can give
// the last passage of a chunk an end past the audio it was sent. It returns
// copies. An end of zero or less means the length is unknown, so nothing changes.
func CapSegments(segments []TranscriptionSegment, end float64) []TranscriptionSegment {
	if end <= 0 {
		return segments
	}
	capped := append([]TranscriptionSegment(nil), segments...)
	for i := range capped {
		capped[i].Start, capped[i].End = min(capped[i].Start, end), min(capped[i].End, end)
		capped[i].Words = append([]TranscriptionWord(nil), capped[i].Words...)
		for j := range capped[i].Words {
			word := &capped[i].Words[j]
			word.Start, word.End = min(word.Start, end), min(word.End, end)
		}
	}
	return capped
}

// SpeechChunk is one chunk's usable speech on the source timeline.
type SpeechChunk struct {
	Index    int
	Start    float64
	Duration float64
	Overlap  float64 // Seconds at the start that repeat the previous chunk's audio.
	Text     string
	Segments []TranscriptionSegment
}

// RemoveOverlap leaves speech that two neighbouring chunks both heard in only
// one of them. Chunks that share no audio come back unchanged, as on today's
// route. A chunk missing from the list, such as an omitted silent one, has
// nothing to compare, so its neighbours keep all of their words.
func RemoveOverlap(chunks []SpeechChunk) []SpeechChunk {
	out := append([]SpeechChunk(nil), chunks...)
	for i := 1; i < len(out); i++ {
		if out[i].Overlap > 0 && out[i].Index == out[i-1].Index+1 {
			out[i-1], out[i] = splitOverlap(out[i-1], out[i])
		}
	}
	return out
}

// splitOverlap decides which chunk keeps each word around their shared audio.
func splitOverlap(a, b SpeechChunk) (SpeechChunk, SpeechChunk) {
	left, right := chunkTokens(a), chunkTokens(b)
	if len(left) == 0 || len(right) == 0 {
		return a, b
	}
	overlapEnd := b.Start + b.Overlap

	// Prefer cutting right after words both chunks agree on. Earlier words come
	// from the chunk that heard the lead-in, and later ones from the chunk whose
	// audio does not stop mid-word.
	//
	// Both cuts always fall between two provider words. A word the provider
	// timed as a whole may span several tokens, and half of it has no time.
	keep, skip, byTime, agreed := sharedCut(left, right, b.Start, overlapEnd)
	if !agreed {
		// The chunks disagree, so cut by time in the middle of the shared
		// audio, where neither is working from a clipped edge.
		byTime = true
		middle := b.Start + b.Overlap/2
		for keep < len(left) && left[keep].start < middle {
			keep = nextWord(left, keep)
		}
		for keep > 0 && skip < len(right) && right[skip].start < overlapEnd {
			next := nextWord(right, skip)
			if (right[skip].start+right[next-1].end)/2 > min(left[keep-1].end, overlapEnd) {
				break
			}
			skip = next
		}
	}
	// Words only the earlier chunk heard stay. Estimated times cannot show that
	// the later chunk was silent, only that it has no words left.
	for keep < len(left) {
		next := nextWord(left, keep)
		if skip < len(right) && (!byTime || left[next-1].end > right[skip].start) {
			break
		}
		keep = next
	}
	boundary := b.Start
	if keep > 0 {
		boundary = left[keep-1].end
	}
	return keepHead(a, left, keep), keepTail(b, right, skip, boundary)
}

// nextWord returns where the provider word at tokens[at] ends. Tokens without a
// timed word of their own are single words.
func nextWord(tokens []speechToken, at int) int {
	next := at + 1
	for next < len(tokens) && insideWord(tokens, next) {
		next++
	}
	return next
}

// insideWord reports whether a cut before tokens[at] would split a provider word.
func insideWord(tokens []speechToken, at int) bool {
	if at <= 0 || at >= len(tokens) {
		return false
	}
	before, after := tokens[at-1], tokens[at]
	return after.word >= 0 && before.word == after.word && before.segment == after.segment
}

// sharedCut finds the longest stretch of words that both chunks place at about
// the same time within the shared audio. It returns the last point in it where
// both chunks are between words: keep left[:keep] and right[skip:]. ByTime says
// the providers timed the words there, so their times can be compared.
func sharedCut(left, right []speechToken, overlapStart, overlapEnd float64) (keep, skip int, byTime, found bool) {
	length, bestDrift := 0, 0.0
	for i := range left {
		for j := range right {
			run, drift := 0, 0.0
			for i+run < len(left) && j+run < len(right) {
				x, y := left[i+run], right[j+run]
				slack := estimatedWordSlack
				if x.measured && y.measured {
					slack = measuredWordSlack
				}
				apart := max(x.start-y.start, y.start-x.start)
				if x.norm != y.norm || apart > slack || x.end < overlapStart-slack || y.start > overlapEnd+slack {
					break
				}
				drift += apart
				run++
			}
			// With estimated times one matching word proves little: "the"
			// is common enough to line up by accident.
			if run == 0 || run == 1 && !(left[i].measured && right[j].measured) {
				continue
			}
			// Repeated words match in several places. The closest times win.
			if run < length || run == length && drift >= bestDrift {
				continue
			}
			cut := run
			for cut >= 0 && (insideWord(left, i+cut) || insideWord(right, j+cut)) {
				cut--
			}
			if cut < 0 {
				continue
			}
			last := max(cut, 1) - 1
			keep, skip, length, bestDrift, found = i+cut, j+cut, run, drift, true
			byTime = left[i+last].measured && right[j+last].measured
		}
	}
	return keep, skip, byTime, found
}

// speechToken is one comparable word and where it sits in its passage.
type speechToken struct {
	norm       string
	from       int // Byte offset in the passage text, including leading punctuation.
	segment    int
	word       int // Index into the passage's Words, or -1.
	start, end float64
	measured   bool // The provider timed this word, as opposed to our estimate.
}

// passages returns the chunk's timed passages, or its whole text as a stand-in
// when the provider returned no times at all.
func (c SpeechChunk) passages() []TranscriptionSegment {
	if len(c.Segments) > 0 {
		return c.Segments
	}
	return []TranscriptionSegment{{Text: c.Text, Start: c.Start, End: c.Start + c.Duration}}
}

func chunkTokens(chunk SpeechChunk) []speechToken {
	var tokens []speechToken
	for index, segment := range chunk.passages() {
		inText := textTokens(segment.Text)
		timed := wordTokens(segment.Words)
		measured := len(timed) == len(inText)
		for i := 0; measured && i < len(inText); i++ {
			measured = timed[i].norm == inText[i].norm
		}
		for i, token := range inText {
			token.segment, token.word = index, -1
			if measured {
				token.word, token.start, token.end, token.measured = timed[i].word, timed[i].start, timed[i].end, true
			} else {
				step := (segment.End - segment.Start) / float64(len(inText))
				token.start = segment.Start + float64(i)*step
				token.end = token.start + step
			}
			tokens = append(tokens, token)
		}
	}
	return tokens
}

// wordTokens splits timed words the same way as text, so both lists line up.
func wordTokens(words []TranscriptionWord) []speechToken {
	var tokens []speechToken
	for index, word := range words {
		parts := textTokens(word.Word)
		step := (word.End - word.Start) / float64(max(len(parts), 1))
		for i, part := range parts {
			part.word = index
			part.start = word.Start + float64(i)*step
			part.end = part.start + step
			tokens = append(tokens, part)
		}
	}
	return tokens
}

// textTokens splits text into comparable words, ignoring case and punctuation.
// Scripts written without spaces compare one character at a time, otherwise a
// whole sentence would count as a single word.
func textTokens(text string) []speechToken {
	var tokens []speechToken
	var norm strings.Builder
	from := -1 // Start of the current word, or -1 between words.
	afterUnspaced := false
	flush := func() {
		if norm.Len() > 0 {
			tokens = append(tokens, speechToken{norm: norm.String(), from: from})
			norm.Reset()
			from = -1
		}
	}
	for offset, r := range text {
		if unicode.IsSpace(r) {
			flush()
			from = -1
			continue
		}
		if (isUnspaced(r) || afterUnspaced && (unicode.IsLetter(r) || unicode.IsDigit(r))) && !unicode.IsMark(r) {
			flush()
		}
		afterUnspaced = isUnspaced(r)
		if from < 0 {
			from = offset
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) {
			norm.WriteRune(unicode.ToLower(r))
		}
	}
	flush()
	return tokens
}

// keepHead keeps the chunk's first keep words.
func keepHead(chunk SpeechChunk, tokens []speechToken, keep int) SpeechChunk {
	if keep == len(tokens) {
		return chunk
	}
	chunk.Text = dropWords(chunk.Text, 0, len(tokens)-keep)
	if len(chunk.Segments) == 0 {
		return chunk
	}
	if keep == 0 {
		chunk.Segments = nil
		return chunk
	}
	last, next := tokens[keep-1], tokens[keep]
	kept := append([]TranscriptionSegment(nil), chunk.Segments[:last.segment+1]...)
	if next.segment == last.segment {
		segment := &kept[last.segment]
		segment.Text = strings.TrimSpace(segment.Text[:next.from])
		end := last.end
		if last.measured {
			// Punctuation the provider timed by itself, such as a dash, is no
			// token of its own, so it can follow the last one that stays.
			segment.Words = segment.Words[:next.word:next.word]
			end = max(segment.Words[last.word].End, segment.Words[next.word-1].End)
		} else {
			// The word times never lined up with the text, so nothing says
			// which of them belong to the part that stays.
			segment.Words = nil
		}
		segment.End = max(segment.Start, end)
	}
	chunk.Segments = kept
	return chunk
}

// keepTail drops the chunk's first skip words. The cut passage starts where
// its remaining words do, so a citation does not replay the neighbour's audio.
func keepTail(chunk SpeechChunk, tokens []speechToken, skip int, boundary float64) SpeechChunk {
	if skip == 0 {
		return chunk
	}
	chunk.Text = dropWords(chunk.Text, skip, 0)
	if len(chunk.Segments) == 0 {
		return chunk
	}
	if skip == len(tokens) {
		chunk.Segments = nil
		return chunk
	}
	first, previous := tokens[skip], tokens[skip-1]
	kept := append([]TranscriptionSegment(nil), chunk.Segments[first.segment:]...)
	if previous.segment == first.segment {
		segment := &kept[0]
		segment.Text = strings.TrimSpace(segment.Text[first.from:])
		start := first.start
		if !first.measured {
			// An estimate can land after the word is spoken. The end of the
			// previous chunk's words is the safer place to start playback.
			start = min(start, boundary)
		}
		segment.Start = max(segment.Start, start)
		segment.End = max(segment.Start, segment.End)
		if first.measured {
			segment.Words = segment.Words[first.word:]
		} else {
			segment.Words = nil // As in keepHead.
		}
	}
	chunk.Segments = kept
	return chunk
}

// dropWords removes whole words from either end and keeps the provider's own
// punctuation and spacing for the rest.
func dropWords(text string, head, tail int) string {
	tokens := textTokens(text)
	if head+tail >= len(tokens) {
		return ""
	}
	end := len(text)
	if tail > 0 {
		end = tokens[len(tokens)-tail].from
	}
	return strings.TrimSpace(text[tokens[head].from:end])
}
