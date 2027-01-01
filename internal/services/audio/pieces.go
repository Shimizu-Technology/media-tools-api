package audio

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
)

// gpt-transcribe returns words without times, and playback, citations and retry
// checks all need times. So we cut the recording into short pieces at its
// quietest moments and send each one alone. The words that come back were
// spoken inside that piece, so its start and end are true bounds for them. We
// never guess where inside the piece a word falls.
const (
	// MaxPieceSeconds bounds how far a citation can start before its words.
	// Shorter pieces would time words better but give the model less context.
	MaxPieceSeconds = 15
	minPieceSeconds = 5

	levelSeconds      = 0.05 // Loudness is measured in steps of this length.
	levelSamples      = 800  // The same step in samples at 16 kHz.
	quietWindowLevels = 6    // 0.3s, longer than the gaps inside a word.

	pieceParagraphSeconds = 60.0 // About one paragraph per old 60-second chunk.

	// The video path has no worker semaphore, so it needs a limit of its own.
	// An hour of video is about 360 pieces.
	videoPieceConcurrency = 6
	videoPieceAttempts    = 3
	pieceFFmpegTimeout    = 30 * time.Minute
)

// Piece is part of a recording in a file of its own. Start and End are seconds
// in the whole recording.
type Piece struct {
	Path       string
	Start, End float64
}

// TimesByPiece reports whether this model returns no times, so recordings have
// to be cut with SplitAtPauses first.
func (t *Transcriber) TimesByPiece() bool {
	return t != nil && t.model == GPTTranscribe
}

// SplitAtPauses cuts an MP3 into pieces of 5 to 15 seconds, next to the original
// file. A recording of 15 seconds or less stays whole.
func SplitAtPauses(ctx context.Context, path string) ([]Piece, error) {
	ctx, cancel := context.WithTimeout(ctx, pieceFFmpegTimeout)
	defer cancel()
	levels, err := loudness(ctx, path)
	if err != nil {
		return nil, err
	}
	if len(levels) == 0 {
		return nil, errors.New("the recording has no audio to split")
	}
	return SplitAt(ctx, path, quietCuts(levels), float64(len(levels))*levelSeconds)
}

// SplitAt cuts an MP3 at the given times without encoding it again. MP3 packets
// are about 36 ms long here, so a cut can land that much late.
func SplitAt(ctx context.Context, path string, cuts []float64, duration float64) ([]Piece, error) {
	if len(cuts) == 0 {
		return []Piece{{Path: path, End: duration}}, nil
	}
	times := make([]string, len(cuts))
	for i, cut := range cuts {
		times[i] = fmt.Sprintf("%.3f", cut)
	}
	base := strings.TrimSuffix(path, filepath.Ext(path)) + ".piece-"
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error", "-y",
		"-i", path, "-map", "0:a:0", "-c", "copy", "-f", "segment", "-segment_format", "mp3",
		"-segment_times", strings.Join(times, ","), "-reset_timestamps", "1", base+"%05d.mp3")
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("ffmpeg could not split the recording: %w (%s)", err, out)
	}
	pieces := make([]Piece, len(cuts)+1)
	for i := range pieces {
		pieces[i] = Piece{Path: fmt.Sprintf("%s%05d.mp3", base, i), End: duration}
		if i > 0 {
			pieces[i].Start = cuts[i-1]
			pieces[i-1].End = cuts[i-1]
		}
		// A missing piece would shift or drop speech without anyone noticing.
		if _, err := os.Stat(pieces[i].Path); err != nil {
			return nil, fmt.Errorf("ffmpeg did not write piece %d of %d: %w", i+1, len(pieces), err)
		}
	}
	return pieces, nil
}

// loudness decodes the recording and returns the energy of each 50 ms step.
// Only the levels stay in memory, about 600 KB for an hour.
func loudness(ctx context.Context, path string) ([]float64, error) {
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-i", path,
		"-map", "0:a:0", "-ac", "1", "-ar", "16000", "-f", "s16le", "pipe:1")
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}
	var levels []float64
	reader := bufio.NewReader(pipe)
	buffer := make([]byte, 2*levelSamples)
	var readErr error
	for readErr == nil {
		var n int
		n, readErr = io.ReadFull(reader, buffer)
		sum := 0.0
		for i := 0; i+1 < n; i += 2 {
			sample := float64(int16(binary.LittleEndian.Uint16(buffer[i:])))
			sum += sample * sample
		}
		if n > 1 {
			levels = append(levels, sum/float64(n/2))
		}
	}
	// Wait closes the pipe, so it has to come after the last read.
	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("ffmpeg could not read the recording: %w", err)
	}
	if readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		return nil, readErr
	}
	return levels, nil
}

// quietCuts picks the middle of the quietest 0.3 seconds within each allowed
// range. Comparing moments with each other, not with a fixed threshold, also
// finds the pauses in a recording with steady background noise.
func quietCuts(levels []float64) []float64 {
	const shortest, longest = int(minPieceSeconds / levelSeconds), int(MaxPieceSeconds / levelSeconds)
	var cuts []float64
	for start := 0; len(levels)-start > longest; {
		best, quietest := 0, math.Inf(1)
		// The last piece needs the minimum length as well. OpenAI refuses
		// clips that are almost empty.
		for middle := start + shortest; middle <= min(start+longest, len(levels)-shortest); middle++ {
			sum := 0.0
			for _, level := range levels[middle-quietWindowLevels/2 : middle+quietWindowLevels/2] {
				sum += level
			}
			if sum <= quietest { // On a tie the longer piece wins.
				best, quietest = middle, sum
			}
		}
		cuts = append(cuts, float64(best)*levelSeconds)
		start = best
	}
	return cuts
}

// SpanWholePiece gives text that came back without times the times of the piece
// it was spoken in. It returns a copy, so a saved result stays as it came.
func SpanWholePiece(result *TranscriptionResult, seconds float64) *TranscriptionResult {
	if result == nil || len(result.Segments) > 0 || strings.TrimSpace(result.Text) == "" {
		return result
	}
	out := *result
	out.Segments = []TranscriptionSegment{{Text: strings.TrimSpace(result.Text), End: seconds}}
	return &out
}

// JoinPieces writes passages as text, with a new paragraph about every minute.
func JoinPieces(segments []TranscriptionSegment) string {
	var paragraphs, parts []string
	started := 0.0
	for _, segment := range segments {
		if len(parts) > 0 && segment.Start-started >= pieceParagraphSeconds {
			paragraphs, parts = append(paragraphs, joinSpeech(parts)), nil
		}
		if len(parts) == 0 {
			started = segment.Start
		}
		parts = append(parts, strings.TrimSpace(segment.Text))
	}
	return strings.TrimSpace(strings.Join(append(paragraphs, joinSpeech(parts)), "\n\n"))
}

// TranscribePieces sends each piece with send and joins the answers on the
// recording's own timeline. One failed piece fails the whole recording, because
// a transcript with a hole in it would look complete.
func TranscribePieces(ctx context.Context, pieces []Piece, concurrency int, send func(context.Context, Piece) (*TranscriptionResult, error)) (*TranscriptionResult, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	results := make([]*TranscriptionResult, len(pieces))
	slots := make(chan struct{}, max(1, concurrency))
	var wg sync.WaitGroup
	for i, piece := range pieces {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			result, err := send(ctx, piece)
			if err != nil {
				cancel(err) // Only the first cause is kept, so siblings cannot hide it.
				return
			}
			results[i] = SpanWholePiece(result, piece.End-piece.Start)
		}()
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}

	joined := &TranscriptionResult{}
	languages := map[string]int{}
	for i, result := range results {
		joined.Segments = append(joined.Segments, CapSegments(ShiftSegments(result.Segments, pieces[i].Start, i+1), pieces[i].End)...)
		joined.Duration = pieces[i].End
		if joined.Model == "" {
			joined.Model = result.Model
		}
		if result.Language == "" {
			continue
		}
		languages[result.Language]++
		if languages[result.Language] > languages[joined.Language] {
			joined.Language = result.Language
		}
	}
	joined.Text = JoinPieces(joined.Segments)
	return joined, nil
}

// transcribeInPieces is the captionless video path. Recordings go through the
// worker instead, which saves each finished piece.
func (t *Transcriber) transcribeInPieces(ctx context.Context, audioData io.Reader, filename string) (*TranscriptionResult, error) {
	if err := t.CheckAvailability(); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "mta-pieces-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "audio.mp3")
	file, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	_, copyErr := io.Copy(file, audioData)
	if err := errors.Join(copyErr, file.Close()); err != nil {
		return nil, fmt.Errorf("copy the video's audio: %w", err)
	}
	pieces, err := SplitAtPauses(ctx, path)
	if err != nil {
		return nil, err
	}
	return TranscribePieces(ctx, pieces, videoPieceConcurrency, func(ctx context.Context, piece Piece) (*TranscriptionResult, error) {
		return t.sendPiece(ctx, piece, filename)
	})
}

// sendPiece repeats a request that failed for a passing reason. Without this,
// one dropped connection would pay for hundreds of pieces again.
func (t *Transcriber) sendPiece(ctx context.Context, piece Piece, filename string) (*TranscriptionResult, error) {
	for attempt := 1; ; attempt++ {
		file, err := os.Open(piece.Path)
		if err != nil {
			return nil, err
		}
		result, err := t.Transcribe(ctx, file, filename)
		file.Close()
		if err == nil || attempt == videoPieceAttempts || !passing(err) {
			return result, err
		}
		wait := time.Duration(attempt) * time.Second
		var apiErr *WhisperAPIError
		if errors.As(err, &apiErr) {
			wait = max(wait, apiErr.RetryAfter)
		}
		log.Printf("🔄 Retrying a piece of a video's audio in %v: %v", wait, err)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
}

// passing reports whether the same request may work a moment later.
func passing(err error) bool {
	if modelpolicy.Refused(err) {
		return false
	}
	var apiErr *WhisperAPIError
	if errors.As(err, &apiErr) {
		return !apiErr.OutOfCredits() && (apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode >= 500)
	}
	var netErr net.Error
	return errors.Is(err, ErrNoTranscription) || errors.As(err, &netErr)
}
