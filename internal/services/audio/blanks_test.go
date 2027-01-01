package audio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard/guardtest"
)

// talk is a fake speaker who says one word a second: "w0" in second 0, and so on.
func talk(start, end float64) string {
	var words []string
	for second := 0; float64(second)+0.5 < end; second++ {
		if float64(second)+0.5 >= start {
			words = append(words, fmt.Sprintf("w%d", second))
		}
	}
	return strings.Join(words, " ")
}

// listener answers with the words of each span, but hears nothing in the blank
// pieces when they are sent alone.
type listener struct {
	mu    sync.Mutex
	blank map[int]bool
	wide  func(Piece) string // Answers a wider request. Default: the truth.
	spans []Piece            // The wider requests.
	calls int
}

func (l *listener) transcribe(t *testing.T, pieces []Piece) (*TranscriptionResult, []Gap) {
	t.Helper()
	result, gaps, err := TranscribePieces(t.Context(), pieces, 2, func(_ context.Context, piece Piece) (*TranscriptionResult, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.calls++
		i := slices.IndexFunc(pieces, func(p Piece) bool { return p.Path == piece.Path })
		if i < 0 {
			levels, err := loudness(t.Context(), piece.Path)
			if err != nil || math.Abs(float64(len(levels))*levelSeconds-(piece.End-piece.Start)) > 1e-6 {
				t.Errorf("span %.2f-%.2f holds %d levels, %v", piece.Start, piece.End, len(levels), err)
			}
			l.spans = append(l.spans, piece)
			if l.wide != nil {
				return &TranscriptionResult{Text: l.wide(piece)}, nil
			}
		} else if l.blank[i] {
			return &TranscriptionResult{}, nil
		}
		return &TranscriptionResult{Text: talk(piece.Start, piece.End)}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return result, gaps
}

// split cuts a tone with a pause every 13 seconds into pieces of 13 seconds.
func split(t *testing.T, seconds int) []Piece {
	t.Helper()
	pieces, err := SplitAtPauses(t.Context(), toneRecording(t, seconds, "lt(mod(t,13),0.8)"))
	if err != nil || len(pieces) != seconds/13 {
		t.Fatalf("%d pieces, %v", len(pieces), err)
	}
	return pieces
}

func TestBlankPiecesGetTheirWordsBack(t *testing.T) {
	pieces := split(t, 78)
	for name, test := range map[string]struct {
		blank map[int]bool
		asks  int
	}{
		"words on both sides": {map[int]bool{2: true}, 1},
		"first and last":      {map[int]bool{0: true, 5: true}, 2},
		"two in a row":        {map[int]bool{2: true, 3: true}, 2},
		"every other one":     {map[int]bool{1: true, 3: true}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			l := &listener{blank: test.blank}
			got, gaps := l.transcribe(t, pieces)
			if want := talk(0, 78); strings.Join(strings.Fields(got.Text), " ") != want || len(gaps) != 0 {
				t.Errorf("text %q, gaps %v; want each word once", got.Text, gaps)
			}
			if len(l.spans) != test.asks || l.calls != len(pieces)+test.asks {
				t.Errorf("%d requests, %d of them wider, want %d", l.calls, len(l.spans), test.asks)
			}
			for i, segment := range got.Segments {
				// Every word was spoken inside its own citation.
				for _, word := range strings.Fields(segment.Text) {
					var second float64
					fmt.Sscanf(word, "w%f", &second)
					if second+0.5 < segment.Start || second+0.5 > segment.End {
						t.Errorf("%s is outside its citation %.2f-%.2f", word, segment.Start, segment.End)
					}
				}
				if !test.blank[i] {
					if segment.Start != pieces[i].Start || segment.End != pieces[i].End {
						t.Errorf("piece %d has the times %.2f-%.2f of another", i, segment.Start, segment.End)
					}
				} else if !slices.ContainsFunc(l.spans, func(s Piece) bool {
					return math.Abs(s.Start-segment.Start) < 1e-6 && math.Abs(s.End-segment.End) < 1e-6
				}) {
					t.Errorf("recovered words have the times %.2f-%.2f, want those of the span that was sent", segment.Start, segment.End)
				}
			}
			for _, span := range l.spans {
				if length := span.End - span.Start; length > MaxPieceSeconds+2*maxContextSeconds {
					t.Errorf("a span of %.2f seconds", length)
				}
			}
		})
	}
}

func TestUnclearWiderAnswersKeepTheGap(t *testing.T) {
	pieces := split(t, 39)
	before, after := talk(pieces[0].Start, pieces[0].End), talk(pieces[2].Start, pieces[2].End)
	for name, wide := range map[string]string{
		"blank":                           "",
		"loses the words before":          "lost words " + after,
		"loses the words after":           before + " lost words",
		"changes a word next to the gap":  strings.TrimSuffix(before, "w12") + "twelve lost words " + after,
		"only the neighbours' words":      before + " ... " + after,
		"repeats the words before":        before + " lost words " + before + " " + after,
		"repeats the words after":         before + " lost words " + after + " " + after,
		"gives the neighbours in reverse": after + " lost words " + before,
	} {
		t.Run(name, func(t *testing.T) {
			l := &listener{blank: map[int]bool{1: true}, wide: func(Piece) string { return wide }}
			got, gaps := l.transcribe(t, pieces)
			if strings.Join(strings.Fields(got.Text), " ") != before+" "+after || len(l.spans) != 1 {
				t.Errorf("text %q after %d wider requests, want only the neighbours' own words", got.Text, len(l.spans))
			}
			if len(gaps) != 1 || gaps[0].Start != pieces[1].Start || gaps[0].End != pieces[1].End {
				t.Errorf("gaps = %+v, want the blank piece", gaps)
			}
		})
	}
}

func TestTextBetweenKeepsPunctuationWithItsWords(t *testing.T) {
	before, after := []string{"to", "hagåtña", "today"}, []string{"it's", "on", "monday"}
	for answer, want := range map[string]string{
		"We go to Hagåtña today. Bring $500, please. It’s on Monday.": "Bring $500, please.",
		"to HAGÅTÑA, today? “Yes,” they said – it's on Monday":        "“Yes,” they said",
		"to Hagåtña today it's on Monday":                             "",
		"to Hagåtña today. -5 degrees. It's on Monday.":               "-5 degrees.",
		"to Hagåtña today, .5 miles - it's on Monday":                 ".5 miles",
		"to Hagåtña today-5 people. It's on Monday.":                  "5 people.",
		"to Hagåtña today - 5 people. It's on Monday.":                "5 people.",
		`to Hagåtña today. "-5 degrees," she said. It's on Monday.`:   `"-5 degrees," she said.`,
		"to Hagåtña today. -٥ درجات. It's on Monday.":                 "-٥ درجات.",
		"to Hagåtña today。Yes. It's on Monday.":                       "Yes.",
	} {
		if got := textBetween(&TranscriptionResult{Text: answer}, before, after); got != want {
			t.Errorf("%q gave %q, want %q", answer, got, want)
		}
	}
}

// The answer may write one "yeah yeah yeah" as "yes", and then the other one looks
// like the only place where the neighbour begins.
func TestANeighbourThatRepeatsItselfIsNotUsed(t *testing.T) {
	pieces := split(t, 39)
	before, after := "one two three four", "Yeah, yeah, yeah. I agree. Yeah, yeah, yeah."
	answers := []*TranscriptionResult{{Text: before}, {}, {Text: after}}
	span, left, right := widen(pieces, answers, 1)
	if !slices.Equal(left, []string{"two", "three", "four"}) || right != nil || span.End != pieces[1].End || span.Start >= pieces[1].Start {
		t.Errorf("span %.2f-%.2f looks for %q and %q, want only the left side", span.Start, span.End, left, right)
	}
	quiet := slices.Clone(pieces)
	quiet[0].level, quiet[1].level, quiet[2].level = 0.001, 0.0001, 0.02
	if _, left, right = widen(quiet, answers, 1); left != nil || right != nil {
		t.Errorf("looks for %q and %q, want the unused neighbour to count for the quiet check", left, right)
	}
	answers[0].Text = after
	if _, left, right = widen(pieces, answers, 1); left != nil || right != nil {
		t.Errorf("looks for %q and %q, want no request", left, right)
	}
}

func TestTheFirstPieceKeepsItsOpeningPunctuation(t *testing.T) {
	for answer, want := range map[string]string{
		"-5 degrees. It's on Monday.":             "-5 degrees.",
		`"-5 degrees," she said. It's on Monday.`: `"-5 degrees," she said.`,
		" - 5 people, maybe. It's on Monday.":     "5 people, maybe.",
	} {
		if got := textBetween(&TranscriptionResult{Text: answer}, nil, []string{"it's", "on", "monday"}); got != want {
			t.Errorf("%q gave %q, want %q", answer, got, want)
		}
	}
}

// A wider request costs money, so it needs a reason.
func TestBlankPiecesWithoutSpeechNearbyAreNotAskedAbout(t *testing.T) {
	change := func(edit func([]Piece)) []Piece {
		pieces := slices.Clone(split(t, 65))
		edit(pieces)
		return pieces
	}
	quiet, err := SplitAtPauses(t.Context(), func() string {
		// Seconds 13 to 26 are audible, but 30 dB quieter than the rest.
		path := filepath.Join(t.TempDir(), "quiet.mp3")
		loud := toneRecording(t, 39, "lt(mod(t,13),0.8)")
		if out, err := execFFmpeg(t, "-i", loud, "-af", "volume=0.03:enable='between(t,13,26)'", "-b:a", "64k", path); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		return path
	}())
	if err != nil || len(quiet) != 3 || quiet[1].Sound != SoundHeard {
		t.Fatalf("pieces = %+v, %v", quiet, err)
	}
	all := map[int]bool{0: true, 1: true, 2: true, 3: true, 4: true}
	for name, test := range map[string]struct {
		pieces []Piece
		blank  map[int]bool
		asks   int
	}{
		"nothing but blanks":      {split(t, 65), all, 0},
		"only the edge of a run":  {split(t, 65), map[int]bool{1: true, 2: true, 3: true, 4: true}, 1},
		"a quiet stretch":         {quiet, map[int]bool{1: true}, 0},
		"silence":                 {change(func(p []Piece) { p[2].Sound = SoundSilent }), map[int]bool{2: true}, 0},
		"whisper-1, not measured": {change(func(p []Piece) { p[2].Sound = SoundNotMeasured }), map[int]bool{2: true}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			l := &listener{blank: test.blank}
			if l.transcribe(t, test.pieces); len(l.spans) != test.asks || l.calls != len(test.pieces)+test.asks {
				t.Errorf("%d requests, %d of them wider, want %d", l.calls, len(l.spans), test.asks)
			}
		})
	}
}

// A request that was sent is paid for, so its words are kept when another fails.
func TestAFailedWiderRequestLetsTheOthersFinish(t *testing.T) {
	pieces := split(t, 91)
	answers := make([]*TranscriptionResult, len(pieces))
	for i, piece := range pieces {
		answers[i] = &TranscriptionResult{}
		if i%2 == 0 {
			answers[i].Text = talk(piece.Start, piece.End)
		}
	}
	failed, sent, most := make(chan struct{}), make(chan struct{}), 0
	var mu sync.Mutex
	var got []string
	RecoverBlanks(t.Context(), pieces, answers, 2, func(_ context.Context, span Piece) (*TranscriptionResult, error) {
		files, _ := filepath.Glob(filepath.Join(filepath.Dir(span.Source), "*.wide.wav"))
		mu.Lock()
		most = max(most, len(files))
		mu.Unlock()
		if span.Sound = SoundNotMeasured; strings.Contains(span.Path, "00001") {
			<-sent
			return nil, errors.New("synthetic failure")
		}
		close(sent) // Panics if a third request starts.
		<-failed
		return &TranscriptionResult{Text: talk(span.Start, span.End)}, nil
	}, func(i int, result *TranscriptionResult, err error) bool {
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			got = append(got, fmt.Sprint(i, " failed"))
			time.AfterFunc(50*time.Millisecond, func() { close(failed) })
			return false
		}
		got = append(got, fmt.Sprint(i, " ", result.Text))
		return true
	})
	if want := []string{"1 failed", "3 " + talk(pieces[3].Start, pieces[3].End)}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(pieces[0].Source), "*.wide.wav"))
	if most > 3 || len(left) != 0 {
		t.Errorf("%d spans on disk at once and %d in the end, want at most 3 and 0", most, len(left))
	}
}

// The video route uses its own requests, but the same rules and the same guard.
func TestVideoRecoversBlankPieces(t *testing.T) {
	path := toneRecording(t, 39, "lt(mod(t,13),0.8)")
	pieces := splitToFiles(t, path)
	sounds := make([][]byte, len(pieces))
	for i, piece := range pieces {
		data, err := os.ReadFile(piece.Path)
		if err != nil {
			t.Fatal(err)
		}
		sounds[i] = data
	}
	store := guardtest.NewStore()
	video := func(wideStatus int, wideAnswer string) (string, int, error) {
		t.Helper()
		var mu sync.Mutex
		calls := 0
		transcriber := NewTranscriberWithOptions("synthetic-key", TranscriberOptions{Model: GPTTranscribe})
		transcriber.Guard = providerguard.New(store, map[providerguard.Provider]string{providerguard.OpenAI: "synthetic-key"})
		transcriber.httpClient = &http.Client{Transport: fakeTranscriptionTransport(func(r *http.Request) (*http.Response, error) {
			upload, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			mu.Lock()
			defer mu.Unlock()
			calls++
			status, answer := wideStatus, wideAnswer
			if i := slices.IndexFunc(sounds, func(sound []byte) bool { return bytes.Contains(upload, sound) }); i >= 0 {
				status, answer = 200, fmt.Sprintf(`{"text":%q}`, []string{talk(pieces[0].Start, pieces[0].End), "", talk(pieces[2].Start, pieces[2].End)}[i])
			}
			return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(answer))}, nil
		})}
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		result, err := NewWhisperAdapter(transcriber).TranscribeForYouTube(t.Context(), file, "audio.mp3")
		if err != nil {
			return "", calls, err
		}
		return strings.Join(strings.Fields(result.Text), " "), calls, nil
	}
	if got, calls, err := video(200, fmt.Sprintf(`{"text":%q}`, talk(6, 33))); err != nil || got != talk(0, 39) || calls != 4 {
		t.Errorf("text %q after %d requests, %v", got, calls, err)
	}
	if got, calls, err := video(200, `{"text":"Something else."}`); err != nil || calls != 4 ||
		got != talk(pieces[0].Start, pieces[0].End)+" "+unclearAudio+" "+talk(pieces[2].Start, pieces[2].End) {
		t.Errorf("unclear: text %q after %d requests, %v", got, calls, err)
	}
	// The guard learns from the wider request as from any other.
	if _, _, err := video(429, `{"error":{"type":"insufficient_quota","code":"credit_balance_exhausted"}}`); err == nil {
		t.Error("the refusal was lost")
	}
	if _, calls, err := video(200, ""); !providerguard.IsPaused(err) || calls != 0 {
		t.Errorf("%d requests while paused, %v", calls, err)
	}
}
