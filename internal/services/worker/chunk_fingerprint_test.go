package worker

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
)

// The worker has to pass its real source, chunk length and preparation on. A
// constant in place of any of them would reuse another recording's identity.
func TestChunkFingerprintDescribesThisAttempt(t *testing.T) {
	p := NewPool(1, 1, nil, nil, nil)
	defer p.Stop()
	p.SetAudioTranscriber(audio.NewTranscriber("synthetic-key"))
	dir := t.TempDir()
	source := func(name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	got := p.chunkFingerprint(t.Context(), "fixture", source("a.mp3", "recording a"), 300)
	want := p.audioTranscriber.Fingerprint(
		"ac5c40e4cfbf300514cbf13c66823476da608a84e72efeed158f877f761f0779", // SHA-256 of "recording a".
		audio.Preprocessing{Codec: "libmp3lame", Bitrate: "64k", SampleRate: 16000, Channels: 1, ChunkSeconds: 300},
	)
	if got != want || !got.Complete() {
		t.Fatalf("fingerprint = %+v\nwant %+v", got, want)
	}
	if copied := p.chunkFingerprint(t.Context(), "fixture", source("renamed.mp3", "recording a"), 300); copied != got {
		t.Error("the same recording under another name got another identity")
	}
	if other := p.chunkFingerprint(t.Context(), "fixture", source("b.mp3", "recording b"), 300); other == got {
		t.Error("another recording got the same identity")
	}
	if shorter := p.chunkFingerprint(t.Context(), "fixture", filepath.Join(dir, "a.mp3"), 60); shorter.Preprocessing.ChunkSeconds != 60 {
		t.Errorf("chunk length = %d, want 60", shorter.Preprocessing.ChunkSeconds)
	}
	if missing := p.chunkFingerprint(t.Context(), "fixture", filepath.Join(dir, "gone.mp3"), 60); missing.Complete() {
		t.Error("an unreadable source still produced a usable identity")
	}
}

// Chunk ends come from the audio we sent. The provider may shorten a gap, but
// it cannot move one past its chunk or past the recording.
func TestChunkTimesStayInsideTheChunk(t *testing.T) {
	for _, test := range []struct {
		name           string
		sourceDuration float64
		answer         string
		gapEnd         float64
		citation       [2]float64
	}{
		{"last chunk overruns the recording", 120, `{"text":"Done.","duration":60,"segments":[{"text":"Done.","start":57,"end":71}]}`, 0, [2]float64{117, 120}},
		{"short last chunk", 100, `{"text":"Done.","duration":60,"segments":[{"text":"Done.","start":35,"end":71}]}`, 0, [2]float64{95, 100}},
		{"unknown recording length", 0, `{"text":"Done.","duration":60,"segments":[{"text":"Done.","start":57,"end":71}]}`, 0, [2]float64{117, 120}},
		{"recording length that is too short", 30, `{"text":"Done.","duration":60,"segments":[{"text":"Done.","start":35,"end":71}]}`, 0, [2]float64{95, 120}},
		{"padding after the recording", 60, `{"text":"Done.","duration":0.1,"segments":[{"text":"Done.","start":0,"end":2}]}`, 0, [2]float64{60, 60}},
		{"silent padding after the recording", 59.9, `{"text":""}`, 60, [2]float64{}},
		{"silence without a duration", 110, `{"text":""}`, 110, [2]float64{}},
		{"silence of unknown length everywhere", 0, `{"text":""}`, 120, [2]float64{}},
		{"silence longer than the chunk", 0, `{"text":"","duration":3600}`, 120, [2]float64{}},
		{"silence in a short last chunk", 0, `{"text":"","duration":45}`, 105, [2]float64{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			useFakeSpeech(t, func(int, *http.Request, []byte) (int, string) { return 200, test.answer })
			p := NewPool(1, 1, nil, nil, nil)
			defer p.Stop()
			p.SetAudioTranscriber(audio.NewTranscriberWithOptions("synthetic-key", audio.TranscriberOptions{Model: "fixture-speech"}))
			results, err := p.transcribeChunks(context.Background(), "fixture", "s.mp3", chunkFiles(t, "one", "two"), 60, test.sourceDuration)
			if err != nil {
				t.Fatal(err)
			}
			// A wrong recording length must not cut the first chunk short either.
			if first := results[0]; test.sourceDuration == 30 && first.Segments[0].End != 60 {
				t.Fatalf("first chunk's citation = %+v, want it to end at 60", first.Segments[0])
			}
			last := results[1]
			if test.gapEnd > 0 {
				if last.Omitted == nil || last.Omitted.Start != 60 || last.Omitted.End != test.gapEnd || last.Omitted.Kind != audio.SpeechSilence {
					t.Fatalf("gap = %+v, want silence from 60 to %v", last.Omitted, test.gapEnd)
				}
				return
			}
			if len(last.Segments) != 1 || [2]float64{last.Segments[0].Start, last.Segments[0].End} != test.citation {
				t.Fatalf("citations = %+v, want %v", last.Segments, test.citation)
			}
		})
	}
}

func TestSourceHashingStopsWhenTheJobIsCancelled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "recording.mp3")
	if err := os.WriteFile(path, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := fileSHA256(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if _, err := fileSHA256(t.Context(), path); err != nil {
		t.Fatal(err)
	}
}
