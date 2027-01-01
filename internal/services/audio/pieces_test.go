package audio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard/guardtest"
)

// speechLevels is steady sound at the given level with quiet stretches in it.
func speechLevels(seconds, level float64, quiet float64, pauses ...[2]float64) []float64 {
	levels := make([]float64, int(math.Round(seconds/levelSeconds)))
	for i := range levels {
		// A little variation, so a cut is never an accident of equal values.
		levels[i] = level * (1 + 0.2*math.Sin(float64(i)))
		for _, pause := range pauses {
			if at := float64(i) * levelSeconds; at >= pause[0] && at < pause[1] {
				levels[i] = quiet
			}
		}
	}
	return levels
}

func TestCutsFallInPausesAndKeepEveryPieceInRange(t *testing.T) {
	pauses := [][2]float64{{9, 9.5}, {20, 20.4}, {33, 33.6}}
	// The second case has noise louder than the first case's speech, where a
	// fixed silence threshold finds nothing.
	for name, levels := range map[string][]float64{
		"clean": speechLevels(45, 1000, 0, pauses...),
		"noisy": speechLevels(45, 90000, 20000, pauses...),
	} {
		cuts := quietCuts(levels)
		if len(cuts) != 3 {
			t.Fatalf("%s: cuts = %v, want one in each pause", name, cuts)
		}
		for i, cut := range cuts {
			if cut < pauses[i][0] || cut > pauses[i][1] {
				t.Errorf("%s: cut %d at %.2fs is outside the pause %v", name, i, cut, pauses[i])
			}
		}
	}

	// Sound without any pause, silence, and lengths around both limits.
	for _, seconds := range []float64{0.2, 5, 15, 15.05, 19.9, 20.05, 61, 3600} {
		for _, levels := range [][]float64{speechLevels(seconds, 1000, 0), make([]float64, int(math.Round(seconds/levelSeconds)))} {
			cuts := quietCuts(levels)
			if seconds <= MaxPieceSeconds && len(cuts) != 0 {
				t.Errorf("%.2fs was cut at %v", seconds, cuts)
			}
			previous := 0.0
			for _, cut := range append(cuts, seconds) {
				length := cut - previous
				if length > MaxPieceSeconds+1e-6 || len(cuts) > 0 && length < minPieceSeconds-1e-6 {
					t.Errorf("%.2fs has a piece of %.2fs from %.2fs", seconds, length, previous)
				}
				previous = cut
			}
		}
	}
}

// toneRecording writes an MP3 like the worker prepares: a tone with pauses.
func toneRecording(t *testing.T, seconds int, pauses string) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg required")
	}
	path := filepath.Join(t.TempDir(), "recording.mp3")
	filter := fmt.Sprintf("sine=frequency=330:sample_rate=16000:duration=%d,volume=0:enable='%s'", seconds, pauses)
	if out, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-f", "lavfi", "-i", filter,
		"-ac", "1", "-ar", "16000", "-c:a", "libmp3lame", "-b:a", "64k", path).CombinedOutput(); err != nil {
		t.Fatalf("generate recording: %v %s", err, out)
	}
	return path
}

func execFFmpeg(t *testing.T, args ...string) ([]byte, error) {
	return exec.CommandContext(t.Context(), "ffmpeg", append([]string{"-v", "error"}, args...)...).CombinedOutput()
}

// splitToFiles writes every piece at once, which the server never does.
func splitToFiles(t *testing.T, path string) []Piece {
	t.Helper()
	pieces, err := SplitAtPauses(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	cutter, err := NewCutter(t.Context(), pieces)
	if err != nil {
		t.Fatal(err)
	}
	defer cutter.Close()
	for _, piece := range pieces {
		if err := cutter.Cut(piece); err != nil {
			t.Fatal(err)
		}
	}
	return pieces
}

func TestSplitRecordingLosesNoAudioAndKeepsItsTimes(t *testing.T) {
	path := toneRecording(t, 39, "between(t,11,12)+between(t,24,25)")
	pieces := splitToFiles(t, path)
	if len(pieces) != 3 {
		t.Fatalf("pieces = %+v, want 3", pieces)
	}
	total := 0.0
	for i, piece := range pieces {
		levels, err := loudness(t.Context(), piece.Path)
		if err != nil {
			t.Fatal(err)
		}
		total += float64(len(levels)) * levelSeconds
		if i == 0 {
			continue
		}
		if piece.Start != pieces[i-1].End {
			t.Errorf("piece %d starts at %.2f, but the one before ends at %.2f", i, piece.Start, pieces[i-1].End)
		}
		// The tone returns at 12 and 25 seconds. Hearing it at that time shows
		// that the piece's start is right in the real file, not just on paper.
		sound := slices.IndexFunc(levels, func(level float64) bool { return level > 10000 })
		if heard, want := piece.Start+float64(sound)*levelSeconds, []float64{0, 12, 25}[i]; math.Abs(heard-want) > 0.2 {
			t.Errorf("piece %d: tone heard at %.2fs, want %.0fs", i, heard, want)
		}
	}
	if math.Abs(total-39) > 0.5 || math.Abs(pieces[2].End-39) > 0.2 {
		t.Errorf("pieces hold %.2fs and end at %.2fs, want 39s", total, pieces[2].End)
	}

	short := toneRecording(t, 6, "0")
	if pieces, err := SplitAtPauses(t.Context(), short); err != nil || len(pieces) != 1 || pieces[0].Path != short {
		t.Errorf("a short recording was not left whole: %+v %v", pieces, err)
	}
	if _, err := SplitAtPauses(t.Context(), filepath.Join(t.TempDir(), "missing.mp3")); err == nil {
		t.Error("an unreadable recording was accepted")
	}
}

// Sound without a pause forces the cuts into the middle of speech. Each sample
// has to be in exactly one piece, or words at the cuts are damaged.
func TestForcedCutsKeepEverySample(t *testing.T) {
	path := toneRecording(t, 40, "0")
	pcm := func(path string) []byte {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), "ffmpeg", "-v", "error", "-i", path, "-f", "s16le", "pipe:1").Output()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	pieces := splitToFiles(t, path)
	if len(pieces) != 3 {
		t.Fatalf("pieces = %+v, want 3", pieces)
	}
	var joined []byte
	for _, piece := range pieces {
		joined = append(joined, pcm(piece.Path)...)
	}
	if want := pcm(path); !bytes.Equal(joined, want) {
		t.Fatalf("the pieces hold %d bytes of sound, the recording %d, or the sound differs", len(joined), len(want))
	}

	// Audio cut from the middle is the same too, from its first sample on.
	for _, start := range []float64{0.05, 14.7, 22.05, 29.4} {
		span := Piece{Path: filepath.Join(t.TempDir(), "span.wav"), Source: path, Start: start, End: start + 5}
		if err := cutSpan(t.Context(), span); err != nil {
			t.Fatal(err)
		}
		from := int(math.Round(start*16000)) * 2
		if !bytes.Equal(pcm(span.Path), joined[from:from+5*32000]) {
			t.Errorf("the sound from %.2f seconds on is not the recording's", start)
		}
	}
}

// The video is silent from 13 to 39 seconds and has sound around that.
func TestVideoShowsWhereWordsMayBeMissing(t *testing.T) {
	path := toneRecording(t, 52, "between(t,13,39)")
	video := func(answer func(call int) string) (string, int) {
		t.Helper()
		calls := 0
		transcriber := replacementTranscriber(func(call int, _ map[string][]string) (int, string) {
			calls = call
			return 200, fmt.Sprintf(`{"text":%q}`, answer(call))
		})
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		result, err := NewWhisperAdapter(transcriber).TranscribeForYouTube(t.Context(), file, "audio.mp3")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, segment := range result.Segments {
			got = append(got, fmt.Sprintf("%d-%d %s", segment.StartMS/1000, segment.EndMS/1000, segment.Text))
		}
		return strings.Join(got, "|"), calls
	}
	pieces, err := SplitAtPauses(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	var sounds []Sound
	for _, piece := range pieces {
		sounds = append(sounds, piece.Sound)
	}
	if fmt.Sprint(sounds) != fmt.Sprint([]Sound{SoundHeard, SoundSilent, SoundSilent, SoundHeard}) {
		t.Fatalf("pieces = %+v", pieces)
	}

	// Invented words for the two silent pieces never become a citation.
	if got, _ := video(func(int) string { return "Words." }); strings.Count(got, "Words.") != 2 || strings.Count(got, unclearAudio) != 1 {
		t.Errorf("invented words: %s", got)
	}
	// Without any words the transcript still shows the parts that have sound.
	// No piece is asked about again, because there is no speech next to it.
	if got, calls := video(func(int) string { return "" }); got != "0-15 "+unclearAudio+"|38-52 "+unclearAudio || calls != 4 {
		t.Errorf("no words: %q after %d requests, want 4", got, calls)
	}
	// A silent video stays empty, as with whisper-1. But if words came back, we
	// may have missed very quiet speech, so leaving them out must show.
	path = toneRecording(t, 20, "1")
	for answer, want := range map[string]string{"": "", "Thank you for watching.": "0-20 " + unclearAudio} {
		if got, _ := video(func(int) string { return answer }); got != want {
			t.Errorf("silent video that answers %q: %q, want %q", answer, got, want)
		}
	}
}

// Three hours of pieces at once would fill a small server's disk.
func TestOnlyPiecesInUseAreOnDisk(t *testing.T) {
	pieces, err := SplitAtPauses(t.Context(), toneRecording(t, 150, "0"))
	if err != nil {
		t.Fatal(err)
	}
	onDisk := func() int {
		files, _ := filepath.Glob(filepath.Join(filepath.Dir(pieces[0].Source), "*.piece-*"))
		return len(files)
	}
	var mu sync.Mutex
	most := 0
	if _, _, err := TranscribePieces(t.Context(), pieces, 2, func(_ context.Context, piece Piece) (*TranscriptionResult, error) {
		if levels, err := loudness(t.Context(), piece.Path); err != nil || math.Abs(float64(len(levels))*levelSeconds-(piece.End-piece.Start)) > 1e-6 {
			t.Errorf("piece at %.2f: %d levels, %v", piece.Start, len(levels), err)
		}
		mu.Lock()
		defer mu.Unlock()
		most = max(most, onDisk())
		return &TranscriptionResult{Text: "Words."}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(pieces) < 10 || most > 2 || onDisk() != 0 {
		t.Errorf("%d pieces: %d files at once and %d in the end, want at most 2 and 0", len(pieces), most, onDisk())
	}

	// A recording that stops early fails. Its last words must not just vanish.
	pieces[len(pieces)-1].End += 5
	if _, _, err := TranscribePieces(t.Context(), pieces, 2, func(context.Context, Piece) (*TranscriptionResult, error) {
		return &TranscriptionResult{Text: "Words."}, nil
	}); err == nil {
		t.Error("a piece without all of its sound was accepted")
	}
}

func TestBlankAnswerIsReported(t *testing.T) {
	pieces := []Piece{{Path: "a", End: 6, Sound: SoundHeard}, {Path: "b", Start: 6, End: 12, Sound: SoundHeard}, {Path: "c", Start: 12, End: 18, Sound: SoundSilent}}
	got, gaps, err := TranscribePieces(t.Context(), pieces, 1, func(_ context.Context, piece Piece) (*TranscriptionResult, error) {
		if piece.Path == "a" {
			return &TranscriptionResult{Text: "Found."}, nil
		}
		return &TranscriptionResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "Found." || len(gaps) != 1 || gaps[0].Start != 6 || gaps[0].End != 12 {
		t.Fatalf("text %q, gaps %+v", got.Text, gaps)
	}
	showGaps(got, gaps)
	if got.Text != "Found. "+unclearAudio {
		t.Fatalf("video text = %q", got.Text)
	}
}

func replacementTranscriber(answer func(call int, form map[string][]string) (int, string)) *Transcriber {
	transcriber := NewTranscriberWithOptions("synthetic-key", TranscriberOptions{
		Model: GPTTranscribe, Prompt: "Hagåtña", AcceptedModels: []string{"", GPTTranscribe},
	})
	var mu sync.Mutex
	calls := 0
	transcriber.httpClient = &http.Client{Transport: fakeTranscriptionTransport(func(r *http.Request) (*http.Response, error) {
		_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			return nil, err
		}
		form, err := multipart.NewReader(r.Body, params["boundary"]).ReadForm(1 << 20)
		if err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		calls++
		status, body := answer(calls, form.Value)
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	return transcriber
}

// The expected request and answer follow OpenAI's reference for
// POST /v1/audio/transcriptions, read on January 1, 2027.
func TestReplacementModelRequestAnswerAndFingerprint(t *testing.T) {
	transcriber := replacementTranscriber(func(_ int, form map[string][]string) (int, string) {
		want := map[string][]string{
			"model": {"gpt-transcribe"}, "languages[]": {"en"}, "prompt": {"Hagåtña"}, "response_format": {"json"},
		}
		if fmt.Sprint(form) != fmt.Sprint(want) {
			t.Errorf("sent %v, want %v", form, want)
		}
		return 200, `{"text":"Meet in Hagåtña.","languages":[{"code":"en"}],"usage":{"type":"tokens","input_tokens":14}}`
	})
	got, err := transcriber.Transcribe(t.Context(), strings.NewReader("synthetic"), "a.mp3")
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "Meet in Hagåtña." || got.Language != "en" || got.Model != "" || len(got.Segments) != 0 {
		t.Fatalf("result = %+v", got)
	}

	prep := Preprocessing{Codec: "libmp3lame", Bitrate: "64k", SampleRate: 16000, Channels: 1, ChunkSeconds: 60}
	replacement := transcriber.Fingerprint("source", prep)
	if replacement.ResponseFormat != "json" || replacement.Temperature != "default" ||
		replacement.Alignment != AlignmentPauseCuts || !replacement.Complete() || !replacement.AcceptsModel(got.Model) {
		t.Fatalf("fingerprint = %+v", replacement)
	}
	whisper := NewTranscriber("synthetic-key").Fingerprint("source", prep)
	saved, err := EncodeCheckpoint(whisper, "chunk", &TranscriptionResult{Text: "old words"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := DecodeCheckpoint(saved, replacement, "chunk"); ok || whisper.CheckpointKey("chunk") == replacement.CheckpointKey("chunk") {
		t.Fatal("whisper-1 work was reused for the replacement")
	}
	// A new hash here means that deploying this code makes every recording in
	// progress pay for its finished chunks again.
	const wantKey = "speech-v1:7b22852e86e5b2ae87f9dee35708595ce819592e54f67c9250b83b28f379e9f1:chunk"
	if got := whisper.CheckpointKey("chunk"); got != wantKey {
		t.Fatalf("whisper-1 checkpoint key = %s, want %s", got, wantKey)
	}
}

// Only gpt-transcribe refuses such an answer. whisper-1 works as before.
func TestAnswerFromAnotherModelIsRefused(t *testing.T) {
	for _, model := range []string{GPTTranscribe, "whisper-1"} {
		calls := 0
		transcriber := NewTranscriberWithOptions("synthetic-key", TranscriberOptions{Model: model})
		transcriber.Policy = modelpolicy.Policy{Now: func() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) }}
		transcriber.httpClient = &http.Client{Transport: fakeTranscriptionTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			_, _ = io.Copy(io.Discard, r.Body)
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"text":"Words.","model":"sk-secret"}`))}, nil
		})}
		_, err := transcriber.Transcribe(t.Context(), strings.NewReader("synthetic"), "a.wav")
		if model == "whisper-1" {
			if err != nil {
				t.Errorf("whisper-1: %v", err)
			}
			continue
		}
		if !errors.Is(err, ErrOtherModel) || passing(err) || strings.Contains(err.Error(), "sk-secret") || calls != 1 {
			t.Errorf("%d requests, err = %v", calls, err)
		}
	}
}

func TestReplacementModelOutlivesTheWhisperCutoff(t *testing.T) {
	policy := modelpolicy.Policy{Now: func() time.Time { return time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC) }}
	if err := policy.Check(modelpolicy.Speech, GPTTranscribe); err != nil {
		t.Fatal(err)
	}
}

func TestCaptionlessVideoGetsTimesFromItsPieces(t *testing.T) {
	path := toneRecording(t, 39, "between(t,11,12)+between(t,24,25)")
	video := func(answer func(int) (int, string)) ([]string, string, int, error) {
		t.Helper()
		calls := 0
		transcriber := replacementTranscriber(func(call int, _ map[string][]string) (int, string) {
			calls = call
			return answer(call)
		})
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		result, err := NewWhisperAdapter(transcriber).TranscribeForYouTube(t.Context(), file, "audio.mp3")
		if err != nil {
			return nil, "", calls, err
		}
		if math.Abs(result.Duration-39) > 0.2 {
			t.Errorf("duration = %.2f", result.Duration)
		}
		var spans []string
		for _, segment := range result.Segments {
			spans = append(spans, fmt.Sprintf("%d-%d", segment.StartMS/1000, segment.EndMS/1000))
		}
		return spans, result.Language, calls, nil
	}

	spans, language, calls, err := video(func(call int) (int, string) {
		if call == 2 {
			return 503, `{"error":{"message":"fixture outage"}}`
		}
		return 200, `{"text":"Words.","languages":[{"code":"en"}]}`
	})
	if err != nil || fmt.Sprint(spans) != "[0-11 11-24 24-39]" || language != "en" || calls != 4 {
		t.Fatalf("spans=%v language=%q calls=%d err=%v", spans, language, calls, err)
	}

	// A refusal ends the video at once and is reported as itself, not as the
	// cancellation it causes in the other requests.
	var refused *WhisperAPIError
	if _, _, _, err := video(func(int) (int, string) {
		return 429, `{"error":{"type":"insufficient_quota","code":"credit_balance_exhausted"}}`
	}); !errors.As(err, &refused) || !refused.OutOfCredits() {
		t.Fatalf("err = %v, want the provider's refusal", err)
	}
}

// A video is one job for the provider guard, although it sends many pieces.
func TestVideoPiecesFollowTheCreditPause(t *testing.T) {
	path := toneRecording(t, 39, "between(t,11,12)+between(t,24,25)")
	const noCredits = `{"error":{"type":"insufficient_quota","code":"credit_balance_exhausted"}}`
	store := guardtest.NewStore()
	video := func(answer func(int) (int, string)) (int, error) {
		t.Helper()
		var calls atomic.Int64
		transcriber := replacementTranscriber(func(call int, _ map[string][]string) (int, string) {
			calls.Add(1)
			return answer(call)
		})
		transcriber.Guard = providerguard.New(store, map[providerguard.Provider]string{providerguard.OpenAI: "synthetic-key"})
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		_, err = NewWhisperAdapter(transcriber).TranscribeForYouTube(t.Context(), file, "audio.mp3")
		return int(calls.Load()), err
	}
	refuse := func(int) (int, string) { return 429, noCredits }
	if calls, err := video(refuse); err == nil || calls < 1 || calls > 3 {
		t.Fatalf("calls=%d err=%v, want each piece refused at most once", calls, err)
	}
	if calls, err := video(refuse); !providerguard.IsPaused(err) || calls != 0 {
		t.Fatalf("calls=%d err=%v, want nothing sent while paused", calls, err)
	}

	// Credits are back. The first piece tests the account while the others wait,
	// and the one stray refusal that follows is asked again.
	store.Advance(6 * time.Minute)
	if calls, err := video(func(call int) (int, string) {
		switch call {
		case 1:
			time.Sleep(500 * time.Millisecond)
		case 2:
			return 429, noCredits
		}
		return 200, `{"text":"Words."}`
	}); err != nil || calls != 4 {
		t.Fatalf("calls=%d err=%v, want the first retry to finish the video", calls, err)
	}
}

func TestJoinedPiecesStayInOrderAndSkipSilence(t *testing.T) {
	var pieces []Piece
	for i := range 10 {
		pieces = append(pieces, Piece{Path: fmt.Sprint(i), Start: float64(i * 15), End: float64(i*15 + 15)})
	}
	got, _, err := TranscribePieces(t.Context(), pieces, 4, func(_ context.Context, piece Piece) (*TranscriptionResult, error) {
		time.Sleep(time.Duration(150-piece.Start) * 50 * time.Microsecond) // Later pieces answer first.
		if piece.Path == "3" {
			return &TranscriptionResult{}, nil
		}
		return &TranscriptionResult{Text: "w" + piece.Path, Language: "en"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "w0 w1 w2\n\nw4 w5 w6 w7\n\nw8 w9"; got.Text != want || len(got.Segments) != 9 || got.Duration != 150 {
		encoded, _ := json.Marshal(got)
		t.Fatalf("got %s, want text %q", encoded, want)
	}
}
