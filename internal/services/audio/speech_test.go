package audio

import (
	"context"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

// answerWith sends one fake provider answer through the real adapter.
func answerWith(t *testing.T, body string) (*Transcriber, context.Context) {
	t.Helper()
	transcriber := NewTranscriberWithOptions("synthetic-key", TranscriberOptions{Model: "fixture-speech"})
	transcriber.Policy.Now = func() time.Time { return time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC) }
	transcriber.httpClient = &http.Client{Transport: fakeTranscriptionTransport(func(r *http.Request) (*http.Response, error) {
		_, _ = io.Copy(io.Discard, r.Body)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	return transcriber, context.Background()
}

func TestTodaysAnswerPassesThroughUnchanged(t *testing.T) {
	transcriber, ctx := answerWith(t, `{"text":" Håfa adai. Let's begin.","language":"english","duration":9.5,
		"segments":[{"text":" Håfa adai.","start":0.4,"end":2,"avg_logprob":-0.2,"compression_ratio":1.1,"no_speech_prob":0.01},
		            {"text":" Let's begin.","start":2,"end":11.3}]}`)
	got, err := transcriber.Transcribe(ctx, strings.NewReader("synthetic"), "a.mp3")
	if err != nil {
		t.Fatal(err)
	}
	want := &TranscriptionResult{Text: " Håfa adai. Let's begin.", Language: "english", Duration: 9.5, Segments: []TranscriptionSegment{
		{Text: " Håfa adai.", Start: 0.4, End: 2, AvgLogprob: -0.2, CompressionRatio: 1.1, NoSpeechProb: 0.01},
		{Text: " Let's begin.", Start: 2, End: 11.3},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}

	// Captionless videos read the same answer, so their times agree.
	video, err := NewWhisperAdapter(transcriber).TranscribeForYouTube(ctx, strings.NewReader("synthetic"), "a.mp3")
	if err != nil {
		t.Fatal(err)
	}
	if len(video.Segments) != 2 || video.Segments[0].StartMS != 400 || video.Segments[1].StartMS != 2000 || video.Language != "english" {
		t.Fatalf("video segments = %+v", video)
	}
}

func TestNormalizeWordOnlyAnswer(t *testing.T) {
	transcriber, ctx := answerWith(t, `{"text":"Good morning. We can start","language":" EN ","duration":8,"model":"fixture-speech",
		"words":[{"word":"Good","start":1,"end":1.2,"speaker":"speaker_0"},{"word":"morning.","start":1.2,"end":1.8,"speaker":"speaker_0"},
		         {"word":"We","start":2,"end":2.2,"speaker":"speaker_1"},{"word":"can","start":2.2,"end":2.4,"speaker":"speaker_1"},
		         {"word":"start","start":5,"end":4}]}`)
	got, err := transcriber.Transcribe(ctx, strings.NewReader("synthetic"), "a.mp3")
	if err != nil {
		t.Fatal(err)
	}
	if got.Language != "en" || got.Model != "fixture-speech" || len(got.Segments) != 3 {
		t.Fatalf("result = %+v", got)
	}
	for i, want := range []struct {
		text, speaker string
		start, end    float64
	}{{"Good morning.", "speaker_0", 1, 1.8}, {"We can", "speaker_1", 2, 2.4}, {"start", "", 5, 5}} {
		segment := got.Segments[i]
		if segment.Text != want.text || segment.Speaker != want.speaker || segment.Start != want.start || segment.End != want.end {
			t.Errorf("segment %d = %+v, want %+v", i, segment, want)
		}
	}
}

func TestSpeakersComeOnlyFromTheProviderAndStayAnonymous(t *testing.T) {
	for label, want := range map[string]string{
		"": "", "A": "A", " speaker_0 ": "speaker_0", "SPEAKER 12": "SPEAKER 12", "spk-1": "spk-1", "S2": "S2", "3": "3",
		"Maria": "", "Speaker Maria": "", "Jo": "", "John Cruz": "", "speaker": "",
	} {
		if got := anonymousSpeaker(label); got != want {
			t.Errorf("anonymousSpeaker(%q) = %q, want %q", label, got, want)
		}
	}

	segments := []TranscriptionSegment{{Text: "one two", End: 2}, {Text: "three four", Start: 2, End: 4}}
	plain := NormalizeResult(&TranscriptionResult{Text: "one two three four", Segments: segments}, nil)
	for _, segment := range ShiftSegments(plain.Segments, 60, 2) {
		if segment.Speaker != "" || segment.SpeakerScope != 0 {
			t.Fatalf("speaker invented: %+v", segment)
		}
	}
	mixed := NormalizeResult(&TranscriptionResult{Segments: segments}, []TranscriptionWord{
		{Word: "one", Start: 0, End: 1, Speaker: "A"}, {Word: "two", Start: 1, End: 2, Speaker: "B"},
		{Word: "three", Start: 2, End: 3, Speaker: "B"}, {Word: "four", Start: 3, End: 4, Speaker: "B"},
	})
	if mixed.Segments[0].Speaker != "" || mixed.Segments[1].Speaker != "B" {
		t.Fatalf("segments = %+v", mixed.Segments)
	}
	// "B" in another request may be someone else, so the label keeps its scope.
	first, second := ShiftSegments(mixed.Segments, 0, 1), ShiftSegments(mixed.Segments, 60, 2)
	if first[1].SpeakerScope != 1 || second[1].SpeakerScope != 2 {
		t.Fatalf("scopes = %d and %d, want 1 and 2", first[1].SpeakerScope, second[1].SpeakerScope)
	}
	// Two people share this passage, so only its words carry labels.
	if first[0].SpeakerScope != 1 || second[0].SpeakerScope != 2 || second[0].Words[0].Speaker != "A" {
		t.Fatalf("mixed passages = %+v and %+v, want scopes 1 and 2", first[0], second[0])
	}
}

func TestSilenceStaysEmptyAndPassageTextIsNotLost(t *testing.T) {
	silent := NormalizeResult(&TranscriptionResult{Duration: 60}, nil)
	if silent.Text != "" || len(silent.Segments) != 0 || silent.Language != "" {
		t.Fatalf("silence gained content: %+v", silent)
	}
	spoken := NormalizeResult(&TranscriptionResult{Segments: []TranscriptionSegment{{Text: " Still here.", End: 2}, {Text: "Yes.", Start: 2, End: 3}}}, nil)
	if spoken.Text != "Still here. Yes." {
		t.Fatalf("text = %q", spoken.Text)
	}
}

// A 200 without a transcription is a failed request, not a quiet recording.
func TestAnswerWithoutTranscriptionIsAnError(t *testing.T) {
	for _, body := range []string{
		`{}`, `null`, `{"status":"queued"}`, `{"text":null,"duration":60}`, `{"duration":60,"segments":[],"words":[]}`,
		`{"segments":[{}]}`, `{"words":[{"word":" "}]}`,
	} {
		transcriber, ctx := answerWith(t, body)
		if got, err := transcriber.Transcribe(ctx, strings.NewReader("synthetic"), "a.mp3"); err == nil {
			t.Errorf("%s was accepted as %+v", body, got)
		}
		if got, err := NewWhisperAdapter(transcriber).TranscribeForYouTube(ctx, strings.NewReader("synthetic"), "a.mp3"); err == nil {
			t.Errorf("%s was accepted for a video as %+v", body, got)
		}
	}
	for body, want := range map[string]string{
		`{"text":""}`: "",
		`{"text":"","duration":60,"segments":[]}`:         "",
		`{"segments":[{"text":"Hi.","start":0,"end":1}]}`: "Hi.",
		`{"words":[{"word":"Hi.","start":0,"end":1}]}`:    "Hi.",
	} {
		transcriber, ctx := answerWith(t, body)
		if got, err := transcriber.Transcribe(ctx, strings.NewReader("synthetic"), "a.mp3"); err != nil || got.Text != want {
			t.Errorf("%s: result = %+v, err = %v, want text %q", body, got, err, want)
		}
	}
}

func TestCapKeepsCitationsInsideTheAudio(t *testing.T) {
	saved := []TranscriptionSegment{
		{Text: "a", Start: 100, End: 110},
		{Text: "b", Start: 117, End: 131, Words: []TranscriptionWord{{Word: "b", Start: 118, End: 130}}},
		{Text: "c", Start: 125, End: 131},
	}
	got := CapSegments(saved, 120)
	want := []TranscriptionSegment{
		{Text: "a", Start: 100, End: 110},
		{Text: "b", Start: 117, End: 120, Words: []TranscriptionWord{{Word: "b", Start: 118, End: 120}}},
		{Text: "c", Start: 120, End: 120},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if saved[1].End != 131 || saved[1].Words[0].End != 130 {
		t.Fatalf("the saved result was modified: %+v", saved[1])
	}
	if got := CapSegments(saved, 0); !reflect.DeepEqual(got, saved) {
		t.Fatalf("an unknown length changed the times: %+v", got)
	}
}

func TestShiftAppliesTheChunkOffsetOnce(t *testing.T) {
	prep := Preprocessing{ChunkSeconds: 60}
	if got := prep.ChunkStart(3); got != 180 {
		t.Fatalf("chunk 3 starts at %v, want 180", got)
	}
	prep.OverlapSeconds = 5
	if got := prep.ChunkStart(3); got != 165 {
		t.Fatalf("overlapping chunk 3 starts at %v, want 165", got)
	}
	saved := []TranscriptionSegment{{Text: "hi", Start: 1, End: 2, Words: []TranscriptionWord{{Word: "hi", Start: 1, End: 2}}}}
	for range 2 {
		got := ShiftSegments(saved, 120, 3)[0]
		if got.Start != 121 || got.End != 122 || got.Words[0].Start != 121 || got.Words[0].End != 122 {
			t.Fatalf("shifted = %+v", got)
		}
	}
	if saved[0].Start != 1 || saved[0].Words[0].Start != 1 {
		t.Fatalf("saved result was modified: %+v", saved[0])
	}
}

// heard builds one chunk of a generated recording where word i is spoken from
// i*0.4 to i*0.4+0.3. Jitter shifts this request's idea of every time.
func heard(script []string, index int, start, length, overlap, jitter float64, timed bool) SpeechChunk {
	chunk := SpeechChunk{Index: index, Start: start, Duration: length, Overlap: overlap}
	var words []TranscriptionWord
	for i, word := range script {
		from, to := float64(i)*0.4, float64(i)*0.4+0.3
		if from >= start && to <= start+length {
			words = append(words, TranscriptionWord{Word: word, Start: from + jitter, End: to + jitter})
		}
	}
	chunk.Segments = passagesFromWords(words)
	texts := make([]string, 0, len(chunk.Segments))
	for i := range chunk.Segments {
		texts = append(texts, chunk.Segments[i].Text)
		if !timed {
			chunk.Segments[i].Words = nil
		}
	}
	chunk.Text = strings.Join(texts, " ")
	return chunk
}

func joined(chunks []SpeechChunk) (string, string, []TranscriptionSegment) {
	var texts, passages []string
	var segments []TranscriptionSegment
	for _, chunk := range chunks {
		if chunk.Text != "" {
			texts = append(texts, chunk.Text)
		}
		for _, segment := range chunk.Segments {
			passages = append(passages, segment.Text)
			segments = append(segments, segment)
		}
	}
	return strings.Join(texts, " "), strings.Join(passages, " "), segments
}

// A generated recording, cut with different overlaps and heard with different
// timing errors, must read back word for word with citations in order.
func TestOverlapKeepsEveryWordOnce(t *testing.T) {
	unique := make([]string, 400)
	for i := range unique {
		unique[i] = fmt.Sprintf("word%d", i)
	}
	random := rand.New(rand.NewSource(157))
	common := make([]string, 400)
	for i := range common {
		common[i] = []string{"the", "plan", "is", "no", "Guam", "ready"}[random.Intn(6)]
	}
	for name, script := range map[string][]string{"unique words": unique, "repeated words": common} {
		for _, overlap := range []float64{1, 3, 5, 10} {
			for _, jitter := range []float64{0, 0.12, -0.12} {
				t.Run(fmt.Sprintf("%s overlap=%v jitter=%v", name, overlap, jitter), func(t *testing.T) {
					var chunks []SpeechChunk
					for i := 0; float64(i)*(30-overlap) < 160; i++ {
						shift := jitter
						if i%2 == 0 {
							shift = 0
						}
						chunks = append(chunks, heard(script, i, float64(i)*(30-overlap), 30, overlap, shift, true))
					}
					text, passages, segments := joined(RemoveOverlap(chunks))
					want := strings.Join(script, " ")
					if text != want || passages != want {
						t.Fatalf("words changed\n text %q\n cited %q\n want %q", text, passages, want)
					}
					spoken := 0
					for i, segment := range segments {
						// Each citation must start at the words it shows.
						if at := float64(spoken) * 0.4; segment.Start < at-0.2 || segment.Start > at+0.2 {
							t.Fatalf("citation %d %q starts at %v, spoken at %v", i, segment.Text, segment.Start, at)
						}
						if segment.End < segment.Start || i > 0 && segment.Start < segments[i-1].Start {
							t.Fatalf("citation %d is out of order: %+v", i, segment)
						}
						if got := len(strings.Fields(segment.Text)); got != len(segment.Words) {
							t.Fatalf("citation %d has %d words but %d word times", i, got, len(segment.Words))
						}
						spoken += len(segment.Words)
					}
				})
			}
		}
	}
}

func TestOverlapWithoutWordTimes(t *testing.T) {
	script := make([]string, 200)
	for i := range script {
		script[i] = fmt.Sprintf("word%d", i)
	}
	chunks := []SpeechChunk{
		heard(script, 0, 0, 30, 5, 0, false), heard(script, 1, 25, 30, 5, 0.2, false), heard(script, 2, 50, 30, 5, 0, false),
	}
	text, passages, segments := joined(RemoveOverlap(chunks))
	if want := strings.Join(script, " "); text != want || passages != want {
		t.Fatalf("words changed\n text %q\n cited %q", text, passages)
	}
	for i, segment := range segments {
		if segment.End < segment.Start || i > 0 && segment.Start < segments[i-1].Start {
			t.Fatalf("citation %d is out of order: %+v", i, segment)
		}
	}
	// Text with no times at all still loses only the repeated words.
	for i := range chunks {
		chunks[i].Segments = nil
	}
	if text, _, _ := joined(RemoveOverlap(chunks)); text != strings.Join(script, " ") {
		t.Fatalf("untimed text = %q", text)
	}
}

func timedChunk(index int, start, overlap float64, words ...TranscriptionWord) SpeechChunk {
	chunk := SpeechChunk{Index: index, Start: start, Duration: 10, Overlap: overlap, Segments: passagesFromWords(words)}
	_, chunk.Text, _ = joined([]SpeechChunk{chunk})
	return chunk
}

func TestOverlapBoundaryCases(t *testing.T) {
	word := func(text string, start, end float64) TranscriptionWord {
		return TranscriptionWord{Word: text, Start: start, End: end}
	}
	for _, test := range []struct {
		name   string
		chunks []SpeechChunk
		want   string
	}{
		{"word cut off at each edge", []SpeechChunk{
			timedChunk(0, 0, 2, word("we", 7, 7.3), word("approved", 8, 8.5), word("the", 8.6, 8.9), word("bud", 9.6, 10)),
			timedChunk(1, 8, 2, word("proved", 8.1, 8.5), word("the", 8.6, 8.9), word("budget", 9.6, 10.2), word("today", 10.4, 10.8)),
		}, "we approved the budget today"},
		{"passage ends in a timed dash", []SpeechChunk{
			timedChunk(0, 0, 2, word("we", 7, 7.3), word("agreed", 8, 8.4), word("—", 8.4, 8.8), word("bud", 9.6, 10)),
			timedChunk(1, 8, 2, word("agreed", 8, 8.4), word("—", 8.4, 8.8), word("budget", 9.6, 10.2), word("today", 10.4, 10.8)),
		}, "we agreed — budget today"},
		{"spelled differently in the middle", []SpeechChunk{
			timedChunk(0, 0, 2, word("in", 7, 7.3), word("Hagatna", 9.05, 9.5)),
			timedChunk(1, 8, 2, word("Hagåtña", 8.95, 9.5), word("village", 10.1, 10.5)),
		}, "in Hagåtña village"},
		{"only the earlier chunk heard it", []SpeechChunk{
			timedChunk(0, 0, 2, word("yes", 7, 7.3), word("agreed", 9.5, 9.9)),
			timedChunk(1, 8, 2, word("next", 11, 11.3)),
		}, "yes agreed next"},
		{"only the later chunk heard it", []SpeechChunk{
			timedChunk(0, 0, 2, word("yes", 7, 7.3)),
			timedChunk(1, 8, 2, word("agreed", 8.2, 8.6), word("next", 11, 11.3)),
		}, "yes agreed next"},
		{"said twice on purpose", []SpeechChunk{
			timedChunk(0, 0, 2, word("no", 7, 7.3), word("no", 8.2, 8.5)),
			timedChunk(1, 8, 2, word("no", 8.2, 8.5), word("no", 10.2, 10.5)),
		}, "no no no"},
		{"last chunk holds only shared audio", []SpeechChunk{
			timedChunk(0, 0, 2, word("all", 7, 7.3), word("done", 8.5, 8.9)),
			timedChunk(1, 8, 2, word("done", 8.5, 8.9)),
		}, "all done"},
		{"omitted chunk in between", []SpeechChunk{
			timedChunk(0, 0, 2, word("same", 9, 9.4)), timedChunk(2, 16, 2, word("same", 16.5, 16.9)),
		}, "same same"},
		{"script without spaces", []SpeechChunk{
			timedChunk(0, 0, 2, word("今日は", 7, 7.9), word("会議", 8.2, 8.8)),
			timedChunk(1, 8, 2, word("会議", 8.2, 8.8), word("です。", 10.1, 10.6)),
		}, "今日は会議 です。"},
		{"heard differently inside one timed word", []SpeechChunk{
			timedChunk(0, 0, 2, word("今日は", 7, 7.9), word("会計", 8.2, 8.8)),
			timedChunk(1, 8, 2, word("会議", 8.2, 8.8), word("です。", 10.1, 10.6)),
		}, "今日は 会議 です。"},
		{"agreement ends inside a longer timed word", []SpeechChunk{
			timedChunk(0, 0, 2, word("今日", 7, 7.9), word("会", 8.1, 8.3), word("計は", 8.3, 8.9)),
			timedChunk(1, 8, 2, word("会", 8.1, 8.3), word("計画", 8.3, 8.9), word("です。", 10.1, 10.6)),
		}, "今日会 計画 です。"},
		{"agreement only inside one long timed word", []SpeechChunk{
			timedChunk(0, 0, 2, word("今日", 7, 7.9), word("大会計", 8.1, 8.8)),
			timedChunk(1, 8, 2, word("国会議", 8.1, 8.8), word("です。", 10.1, 10.6)),
		}, "今日大会計 です。"},
		{"one timed word beside estimated text", []SpeechChunk{
			{Index: 0, Duration: 10, Text: "今日会議", Segments: []TranscriptionSegment{{Text: "今日会議", Start: 8, End: 9.6}}},
			timedChunk(1, 8, 2, word("今", 8, 8.4), word("日会計", 8.4, 9.6), word("です。", 10.1, 10.6)),
		}, "今 日会計です。"},
	} {
		t.Run(test.name, func(t *testing.T) {
			text, passages, segments := joined(RemoveOverlap(test.chunks))
			if text != test.want || passages != test.want {
				t.Fatalf("text %q, cited %q, want %q", text, passages, test.want)
			}
			wordsMatchTheirPassage(t, segments)
		})
	}
}

// wordsMatchTheirPassage checks that a passage's timed words spell its text and
// stay within its times. A passage without word times has nothing to compare.
func wordsMatchTheirPassage(t *testing.T, segments []TranscriptionSegment) {
	t.Helper()
	for i, segment := range segments {
		if len(segment.Words) == 0 {
			continue
		}
		texts := make([]string, 0, len(segment.Words))
		for _, word := range segment.Words {
			texts = append(texts, word.Word)
			if word.Start < segment.Start || word.End > segment.End {
				t.Fatalf("passage %d covers %v-%v, but its word %+v does not fit", i, segment.Start, segment.End, word)
			}
		}
		if got := joinSpeech(texts); got != segment.Text {
			t.Fatalf("passage %d reads %q, but its timed words spell %q", i, segment.Text, got)
		}
	}
}

// Timed words of several characters, some of them misheard by one of the two
// chunks. No cut may leave half a word, and with no mistakes nothing is lost.
func TestOverlapNeverSplitsTimedWords(t *testing.T) {
	random := rand.New(rand.NewSource(157))
	characters := []rune("今日会議計画国大学生東京")
	pick := func(n int) string {
		word := make([]rune, n)
		for i := range word {
			word[i] = characters[random.Intn(len(characters))]
		}
		return string(word)
	}
	for round := range 400 {
		script := make([]string, 60)
		for i := range script {
			script[i] = pick(1 + random.Intn(3))
		}
		misheard := append([]string(nil), script...)
		if round%2 == 1 {
			for i := range misheard {
				if random.Intn(3) == 0 {
					misheard[i] = pick(1 + random.Intn(3))
				}
			}
		}
		text, passages, segments := joined(RemoveOverlap([]SpeechChunk{heard(script, 0, 0, 14, 4, 0, true), heard(misheard, 1, 10, 14, 4, 0.05, true)}))
		wordsMatchTheirPassage(t, segments)
		text, passages = strings.ReplaceAll(text, " ", ""), strings.ReplaceAll(passages, " ", "")
		if text != passages {
			t.Fatalf("round %d: text %q, cited %q", round, text, passages)
		}
		if want := strings.Join(script, ""); round%2 == 0 && text != want {
			t.Fatalf("round %d: text %q, want %q", round, text, want)
		}
	}
}

// When the provider's words do not spell the passage, a cut passage cannot say
// which word times still belong to it, so it keeps none.
func TestCutPassageDropsWordTimesItCannotPlace(t *testing.T) {
	stray := []TranscriptionWord{{Word: "something", Start: 0, End: 5}, {Word: "else", Start: 5, End: 10}}
	out := RemoveOverlap([]SpeechChunk{
		{Index: 0, Duration: 10, Text: "one two three four", Segments: []TranscriptionSegment{{Text: "one two three four", End: 10, Words: stray}}},
		{Index: 1, Start: 5, Duration: 10, Overlap: 5, Text: "three four five six", Segments: []TranscriptionSegment{{Text: "three four five six", Start: 5, End: 15, Words: stray}}},
	})
	if out[0].Text != "one two three four" || out[1].Text != "five six" || len(out[0].Segments[0].Words) != 2 || out[1].Segments[0].Words != nil {
		t.Fatalf("out = %+v", out)
	}
}

// Production chunks share no audio, so nothing may change even when the words
// on both sides of a boundary are the same.
func TestChunksWithoutOverlapAreUntouched(t *testing.T) {
	chunks := []SpeechChunk{
		{Index: 0, Duration: 60, Text: "Thank you.", Segments: []TranscriptionSegment{{Text: "Thank you.", Start: 58, End: 62}}},
		{Index: 1, Start: 60, Duration: 60, Text: "Thank you.", Segments: []TranscriptionSegment{{Text: "Thank you.", Start: 60, End: 61}}},
	}
	if got := RemoveOverlap(chunks); !reflect.DeepEqual(got, chunks) {
		t.Fatalf("got %+v", got)
	}
}
