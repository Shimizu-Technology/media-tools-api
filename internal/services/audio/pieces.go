package audio

import (
	"bufio"
	"cmp"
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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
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

	// A step louder than -55 dBFS counts as sound. That is above digital silence
	// and a quiet microphone, and well below distant speech. When in doubt we
	// prefer sound, because then a blank answer is reported and not hidden.
	soundLevel = 32768.0 * 32768.0 / 316228

	pieceParagraphSeconds = 60.0 // About one paragraph per old 60-second chunk.

	// The video path has no worker semaphore, so it needs a limit of its own.
	// An hour of video is about 360 pieces.
	videoPieceConcurrency = 6
	videoPieceAttempts    = 3
	pieceFFmpegTimeout    = 30 * time.Minute
)

// Piece is part of a recording. Start and End are seconds in the whole
// recording. Path exists only between Cutter.Cut and Discard, unless Source is
// empty: then it is an ordinary file that needs no cutting.
type Piece struct {
	Path       string
	Source     string
	Start, End float64
	Sound      Sound

	// Set by SplitAtPauses for RecoverBlanks: the mean energy, and the quietest
	// moments 5 to 7 seconds before the end and after the start.
	level, tailStart, headEnd float64
}

// Sound says whether we heard anything in a piece ourselves. The model gives no
// confidence values, so this is our only check on a blank or invented answer.
type Sound int8

const (
	SoundNotMeasured Sound = iota // Chunks for whisper-1, which has its own checks.
	SoundSilent                   // Silent from start to end.
	SoundHeard
)

// Problem explains why an answer for this piece cannot be trusted, or returns "".
func (p Piece) Problem(result *TranscriptionResult) string {
	switch blank := isBlank(result); {
	case p.Sound == SoundHeard && blank:
		return "no words came back, but this part is not silent"
	case p.Sound == SoundSilent && !blank:
		return "words came back for a silent part"
	}
	return ""
}

// LatestEnd limits the citations of a piece. Words that RecoverBlanks found can
// reach into the next piece.
func (p Piece) LatestEnd() float64 {
	if p.Sound == SoundNotMeasured {
		return p.End
	}
	return p.End + maxContextSeconds
}

func isBlank(result *TranscriptionResult) bool {
	return result == nil || strings.TrimSpace(result.Text) == "" && len(result.Segments) == 0
}

// TimesByPiece reports whether this model returns no times, so recordings have
// to be cut with SplitAtPauses first.
func (t *Transcriber) TimesByPiece() bool {
	return t != nil && t.model == GPTTranscribe
}

// SplitAtPauses plans pieces of 5 to 15 seconds, next to the original file. A
// Cutter writes them. A recording of 15 seconds or less stays whole.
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
	pieces := splitAt(path, quietCuts(levels), float64(len(levels))*levelSeconds)
	for i := range pieces {
		from, to := int(math.Round(pieces[i].Start/levelSeconds)), int(math.Round(pieces[i].End/levelSeconds))
		pieces[i].Sound = SoundSilent
		if slices.Max(levels[from:to]) > soundLevel {
			pieces[i].Sound = SoundHeard
		}
		for _, level := range levels[from:to] {
			pieces[i].level += level / float64(to-from)
		}
		// A piece that is too short to cut is used whole.
		const shortest, longest, half = int(minContextSeconds / levelSeconds), int(maxContextSeconds / levelSeconds), quietWindowLevels / 2
		pieces[i].tailStart, pieces[i].headEnd = pieces[i].Start, pieces[i].End
		if first, last := max(from+half, to-longest), to-shortest; first <= last {
			pieces[i].tailStart = float64(quietest(levels, first, last)) * levelSeconds
		}
		if first, last := from+shortest, min(to-half, from+longest); first <= last {
			pieces[i].headEnd = float64(quietest(levels, first, last)) * levelSeconds
		}
	}
	return pieces, nil
}

func splitAt(path string, cuts []float64, duration float64) []Piece {
	if len(cuts) == 0 {
		return []Piece{{Path: path, End: duration}}
	}
	base := strings.TrimSuffix(path, filepath.Ext(path)) + ".piece-"
	pieces := make([]Piece, len(cuts)+1)
	for i := range pieces {
		pieces[i] = Piece{Path: fmt.Sprintf("%s%05d.wav", base, i), Source: path, End: duration}
		if i > 0 {
			pieces[i].Start = cuts[i-1]
			pieces[i-1].End = cuts[i-1]
		}
	}
	return pieces
}

// Cutter writes pieces to disk one at a time, in order, while ffmpeg waits.
// Three hours as WAV would take 330 MB at once. This way only the pieces in use
// exist. The pieces are WAV, because an MP3 packet needs the packets before it:
// cutting between packets lost about 0.1 seconds of every piece.
type Cutter struct {
	cancel context.CancelFunc
	cmd    *exec.Cmd
	pcm    io.Reader
}

// NewCutter starts at the first piece. It returns nil for pieces that are files
// already. A nil Cutter does nothing.
func NewCutter(ctx context.Context, pieces []Piece) (*Cutter, error) {
	if len(pieces) == 0 || pieces[0].Source == "" {
		return nil, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	// An MP3 decoder fades in over about 0.1 seconds after a seek. So start one
	// second early, and skip that.
	from := max(0, pieces[0].Start-1)
	cmd, pcm, err := decode(ctx, pieces[0].Source, from)
	if err != nil {
		cancel()
		return nil, err
	}
	c := &Cutter{cancel: cancel, cmd: cmd, pcm: pcm}
	skip := 2 * levelSamples * int64(math.Round((pieces[0].Start-from)/levelSeconds))
	if _, err := io.CopyN(io.Discard, pcm, skip); err != nil {
		c.Close()
		return nil, fmt.Errorf("the recording ended before %.2f seconds: %w", pieces[0].Start, err)
	}
	return c, nil
}

// Cut writes the next piece. Discard it after use.
func (c *Cutter) Cut(piece Piece) error {
	if c == nil {
		return nil
	}
	const header, step = 44, 2 * levelSamples
	wav := make([]byte, header+step*int(math.Round((piece.End-piece.Start)/levelSeconds)))
	n, err := io.ReadFull(c.pcm, wav[header:])
	// The last step of a recording is usually not full. Anything shorter means
	// that ffmpeg stopped early, and the rest would be lost without a word.
	if err != nil && (err != io.ErrUnexpectedEOF || len(wav)-header-n >= step) {
		return fmt.Errorf("the recording ended before the piece at %.2f seconds did: %w", piece.Start, err)
	}
	wav = wav[:header+n]
	copy(wav, "RIFF\x00\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00") // PCM, one channel.
	binary.LittleEndian.PutUint32(wav[4:], uint32(header-8+n))
	binary.LittleEndian.PutUint32(wav[24:], 16000)
	binary.LittleEndian.PutUint32(wav[28:], 32000) // Bytes per second.
	binary.LittleEndian.PutUint16(wav[32:], 2)     // Bytes per sample.
	binary.LittleEndian.PutUint16(wav[34:], 16)    // Bits per sample.
	copy(wav[36:], "data")
	binary.LittleEndian.PutUint32(wav[40:], uint32(n))
	return os.WriteFile(piece.Path, wav, 0o600)
}

// Close stops ffmpeg.
func (c *Cutter) Close() {
	if c != nil {
		c.cancel()
		_ = c.cmd.Wait() // It reports the kill. Cut has checked that all sound arrived.
	}
}

// Discard deletes a piece that Cut wrote.
func (p Piece) Discard() {
	if p.Source != "" {
		_ = os.Remove(p.Path) // The job's own directory is deleted in the end.
	}
}

// decode starts ffmpeg and returns the sound from start on, as 16-bit samples,
// 16,000 a second.
func decode(ctx context.Context, path string, start float64) (*exec.Cmd, io.Reader, error) {
	args := []string{"-nostdin", "-v", "error"}
	if start > 0 { // Even seeking to zero changes the first samples.
		args = append(args, "-ss", fmt.Sprintf("%.2f", start))
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", append(args, "-i", path,
		"-map", "0:a:0", "-ac", "1", "-ar", "16000", "-f", "s16le", "pipe:1")...)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start ffmpeg: %w", err)
	}
	return cmd, pipe, nil
}

// loudness decodes the recording and returns the energy of each 50 ms step.
// Only the levels stay in memory, about 600 KB for an hour.
func loudness(ctx context.Context, path string) ([]float64, error) {
	cmd, pipe, err := decode(ctx, path, 0)
	if err != nil {
		return nil, err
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
		// The last piece needs the minimum length as well. OpenAI refuses
		// clips that are almost empty.
		start = quietest(levels, start+shortest, min(start+longest, len(levels)-shortest))
		cuts = append(cuts, float64(start)*levelSeconds)
	}
	return cuts
}

// quietest returns the middle of the quietest 0.3 seconds from first to last.
func quietest(levels []float64, first, last int) int {
	best, lowest := 0, math.Inf(1)
	for middle := first; middle <= last; middle++ {
		sum := 0.0
		for _, level := range levels[middle-quietWindowLevels/2 : middle+quietWindowLevels/2] {
			sum += level
		}
		if sum <= lowest { // On a tie the last one wins, which makes longer pieces.
			best, lowest = middle, sum
		}
	}
	return best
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

// Gap is a part of the recording without words we can trust.
type Gap struct {
	Start, End float64
	Reason     string
}

// TranscribePieces sends each piece with send, then the wider requests of
// RecoverBlanks, and joins the answers on the recording's own timeline. One
// failed request fails the whole recording, because a transcript with a hole in
// it would look complete. Words from a piece with a Problem are left out and
// returned as a gap.
func TranscribePieces(ctx context.Context, pieces []Piece, concurrency int, send func(context.Context, Piece) (*TranscriptionResult, error)) (*TranscriptionResult, []Gap, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cutter, err := NewCutter(ctx, pieces)
	if err != nil {
		return nil, nil, err
	}
	defer cutter.Close()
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
		if err := cutter.Cut(piece); err != nil {
			cancel(err)
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			defer piece.Discard()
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
		return nil, nil, err
	}
	answers := slices.Clone(results)
	for i := range answers {
		if pieces[i].Sound == SoundSilent {
			answers[i] = nil
		}
	}
	RecoverBlanks(ctx, pieces, answers, concurrency, send, func(i int, result *TranscriptionResult, err error) bool {
		if err != nil {
			cancel(err)
			return false
		}
		results[i] = result
		return true
	})
	if err := context.Cause(ctx); err != nil {
		return nil, nil, err
	}

	var gaps []Gap
	joined := &TranscriptionResult{}
	languages := map[string]int{}
	for i, result := range results {
		if problem := pieces[i].Problem(result); problem != "" {
			gaps = append(gaps, Gap{Start: pieces[i].Start, End: pieces[i].End, Reason: problem})
			result = &TranscriptionResult{Model: result.Model}
		}
		joined.Segments = append(joined.Segments, CapSegments(ShiftSegments(result.Segments, pieces[i].Start, i+1), pieces[i].LatestEnd())...)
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
	return joined, gaps, nil
}

// unclearAudio stands in a video's transcript where words may be missing. Videos
// have no field for gaps, so without it the transcript would look complete.
const unclearAudio = "[unclear audio]"

// showGaps puts a note in the transcript for each gap, in order of time.
func showGaps(result *TranscriptionResult, gaps []Gap) {
	var notes []TranscriptionSegment
	for _, gap := range gaps {
		if last := len(notes) - 1; last >= 0 && notes[last].End == gap.Start {
			notes[last].End = gap.End
			continue
		}
		notes = append(notes, TranscriptionSegment{Text: unclearAudio, Start: gap.Start, End: gap.End})
	}
	result.Segments = append(result.Segments, notes...)
	slices.SortStableFunc(result.Segments, func(a, b TranscriptionSegment) int { return cmp.Compare(a.Start, b.Start) })
	result.Text = JoinPieces(result.Segments)
}

// transcribeInPieces is the captionless video path. Recordings go through the
// worker instead, which saves each finished piece.
func (t *Transcriber) transcribeInPieces(ctx context.Context, audioData io.Reader, _ string) (*TranscriptionResult, error) {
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
	result, gaps, err := TranscribePieces(providerguard.WithJob(ctx), pieces, videoPieceConcurrency, t.sendPiece)
	if err != nil {
		return nil, err
	}
	// A silent video without words has no gaps and gets an empty transcript, as
	// with whisper-1. Words that we left out always show, because "silent" is our
	// own measurement and can be wrong for very quiet speech.
	showGaps(result, gaps)
	return result, nil
}

// sendPiece repeats a request that failed for a passing reason. Without this,
// one dropped connection would pay for hundreds of pieces again.
func (t *Transcriber) sendPiece(ctx context.Context, piece Piece) (*TranscriptionResult, error) {
	for attempt := 1; ; attempt++ {
		file, err := os.Open(piece.Path)
		if err != nil {
			return nil, err
		}
		// The name tells OpenAI the format.
		result, err := t.Transcribe(ctx, file, "audio"+filepath.Ext(piece.Path))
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
		// This includes having no credits. Soon after a top-up OpenAI still refuses
		// an occasional request for that. At any other time the refusal pauses the
		// account, and the guard stops the next attempt before it is sent.
		return apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode >= 500
	}
	var netErr net.Error
	return errors.Is(err, ErrNoTranscription) || errors.As(err, &netErr)
}
