package audio

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
)

// fingerprintVersion covers the meaning of the fingerprint and of the saved
// result. Raise it when either changes: when a field is added, or when the
// adapter starts reading something from the provider that older saves lack.
const fingerprintVersion = 1

// AlignmentProviderSegments means the speech model itself timed the words, as
// Whisper does in verbose_json. A route that times words in a separate step
// needs its own name here, because its timestamps are not interchangeable.
const AlignmentProviderSegments = "provider-segments"

// Preprocessing describes how the source became the audio that was sent.
type Preprocessing struct {
	Codec          string `json:"codec"`
	Bitrate        string `json:"bitrate"`
	SampleRate     int    `json:"sample_rate"`
	Channels       int    `json:"channels"`
	ChunkSeconds   int    `json:"chunk_seconds"`
	OverlapSeconds int    `json:"overlap_seconds"` // Zero is a real setting: chunks share no audio.
}

// Fingerprint names everything that produced a speech result. Paid work is
// reused only when every field equals the current attempt's.
//
// Go Pattern: every field is a plain value, so two fingerprints compare with
// ==. A field added later joins the comparison without anyone remembering to
// extend an Equal method.
type Fingerprint struct {
	Version        int           `json:"version"`
	Source         string        `json:"source"` // SHA-256 of the original recording.
	Endpoint       string        `json:"endpoint"`
	Model          string        `json:"model"`
	Language       string        `json:"language"`
	Prompt         string        `json:"prompt"` // SHA-256, so operator prompt text is not copied into rows.
	Temperature    string        `json:"temperature"`
	ResponseFormat string        `json:"response_format"`
	Alignment      string        `json:"alignment"`
	Preprocessing  Preprocessing `json:"preprocessing"`
}

// Fingerprint describes a result this transcriber would produce from the given
// source and preparation. It reads the same fields and constants the request
// is built from, so the two cannot drift apart.
func (t *Transcriber) Fingerprint(sourceSHA256 string, prep Preprocessing) Fingerprint {
	if t == nil {
		return Fingerprint{} // Incomplete, so nothing is reused.
	}
	language := t.language
	if language == "" {
		// The request omits the field. Name that choice, because a blank
		// value here means "unknown" and would never match.
		language = "auto"
	}
	return Fingerprint{
		Version:        fingerprintVersion,
		Source:         sourceSHA256,
		Endpoint:       transcriptionEndpoint,
		Model:          t.model,
		Language:       language,
		Prompt:         fmt.Sprintf("%x", sha256.Sum256([]byte(t.prompt))),
		Temperature:    transcriptionTemperature,
		ResponseFormat: transcriptionResponseFormat,
		Alignment:      AlignmentProviderSegments,
		Preprocessing:  prep,
	}
}

// Complete reports whether every part is known. Two unknowns are equal to ==,
// but that does not make them the same thing.
func (f Fingerprint) Complete() bool {
	p := f.Preprocessing
	return f.Version == fingerprintVersion && f.Source != "" && f.Endpoint != "" && f.Model != "" &&
		f.Language != "" && f.Prompt != "" && f.Temperature != "" && f.ResponseFormat != "" &&
		f.Alignment != "" && p.Codec != "" && p.Bitrate != "" && p.SampleRate > 0 &&
		p.Channels > 0 && p.ChunkSeconds > 0 && p.OverlapSeconds >= 0
}

// CheckpointKey is the saved row's key for one chunk, or "" when the
// fingerprint is incomplete and the chunk must not use checkpoints.
//
// Putting the fingerprint in the key keeps worker versions apart in both
// directions. Older workers look rows up by the bare content hash, so they can
// neither hand us a result of unknown origin nor pick up one of ours.
func (f Fingerprint) CheckpointKey(contentHash string) string {
	if !f.Complete() || contentHash == "" {
		return ""
	}
	// Marshaling strings and ints cannot fail.
	encoded, _ := json.Marshal(f)
	return fmt.Sprintf("speech-v%d:%x:%s", f.Version, sha256.Sum256(encoded), contentHash)
}

// checkpoint is the JSON stored in audio_chunk_checkpoints.result. Result stays
// relative to its own chunk; offsets are applied after loading.
type checkpoint struct {
	Fingerprint Fingerprint          `json:"fingerprint"`
	ContentHash string               `json:"content_hash"`
	Result      *TranscriptionResult `json:"result"`
}

// EncodeCheckpoint records a chunk result with everything that produced it.
func EncodeCheckpoint(f Fingerprint, contentHash string, result *TranscriptionResult) ([]byte, error) {
	return json.Marshal(checkpoint{Fingerprint: f, ContentHash: contentHash, Result: result})
}

// DecodeCheckpoint returns a saved result only when it is provably compatible.
// Anything else returns false and the caller transcribes the chunk again. That
// includes unreadable rows: a redo costs one request, while a wrong reuse puts
// another model's words or timings into the transcript unnoticed.
func DecodeCheckpoint(raw []byte, want Fingerprint, contentHash string) (*TranscriptionResult, bool) {
	// An unfamiliar field was written by a version that knew about something
	// this one cannot compare.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var saved checkpoint
	if dec.Decode(&saved) != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	if !want.Complete() || contentHash == "" || saved.Fingerprint != want ||
		saved.ContentHash != contentHash || saved.Result == nil {
		return nil, false
	}
	// Some providers answer with the model that actually ran. If it is not the
	// one requested, the request no longer says what produced the words.
	if reported := saved.Result.Model; reported != "" && reported != want.Model {
		return nil, false
	}
	return saved.Result, true
}
