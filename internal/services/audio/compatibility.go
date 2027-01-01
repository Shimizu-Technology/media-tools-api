package audio

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"slices"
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
// A field added here joins the comparison by itself, because sameFingerprint
// compares the whole JSON form instead of naming fields one by one.
type Fingerprint struct {
	Version        int           `json:"version"`
	Source         string        `json:"source"` // SHA-256 of the original recording.
	Endpoint       string        `json:"endpoint"`
	Model          string        `json:"model"`           // The model we asked for.
	AcceptedModels string        `json:"accepted_models"` // JSON list. See TranscriberOptions.AcceptedModels.
	Language       string        `json:"language"`
	Prompt         string        `json:"prompt"` // SHA-256, so operator prompt text is not copied into rows.
	Temperature    string        `json:"temperature"`
	ResponseFormat string        `json:"response_format"`
	Alignment      string        `json:"alignment"`
	Preprocessing  Preprocessing `json:"preprocessing"`
}

// Fingerprint describes a result this transcriber would produce from the given
// source and preparation. It reads the same settings the request is built
// from, but nothing in the code links the two lists. When the request gains a
// field, add it here too; TestFingerprintCoversEveryRequestField fails until
// that is done.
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
		AcceptedModels: encodeAcceptedModels(t.acceptedModels),
		Language:       language,
		Prompt:         fmt.Sprintf("%x", sha256.Sum256([]byte(t.prompt))),
		Temperature:    transcriptionTemperature,
		ResponseFormat: transcriptionResponseFormat,
		Alignment:      AlignmentProviderSegments,
		Preprocessing:  prep,
	}
}

// encodeAcceptedModels returns "" for an empty list, which leaves the
// fingerprint incomplete: nothing can show which model ran on that route.
func encodeAcceptedModels(names []string) string {
	if len(names) == 0 {
		return ""
	}
	encoded, _ := json.Marshal(names) // Marshaling strings cannot fail.
	return string(encoded)
}

// AcceptsModel reports whether an answer came from the intended model. The
// reported name is "" when the answer did not name one. Names must match
// exactly: a prefix would also accept a later version of the same alias.
func (f Fingerprint) AcceptsModel(reported string) bool {
	var names []string
	return json.Unmarshal([]byte(f.AcceptedModels), &names) == nil && slices.Contains(names, reported)
}

// Complete reports whether every part is known. Two unknowns look equal, but
// that does not make them the same thing.
func (f Fingerprint) Complete() bool {
	p := f.Preprocessing
	return f.Version == fingerprintVersion && f.Source != "" && f.Endpoint != "" && f.Model != "" &&
		f.AcceptedModels != "" && f.Language != "" && f.Prompt != "" && f.Temperature != "" && f.ResponseFormat != "" &&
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
	var saved struct {
		checkpoint
		Fingerprint json.RawMessage `json:"fingerprint"` // Raw, because sameFingerprint needs to see what is missing.
	}
	if dec.Decode(&saved) != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	if !want.Complete() || contentHash == "" || !sameFingerprint(saved.Fingerprint, want) ||
		saved.ContentHash != contentHash || saved.Result == nil || !want.AcceptsModel(saved.Result.Model) {
		return nil, false
	}
	return saved.Result, true
}

// sameFingerprint compares the saved JSON itself. Decoding into a struct first
// would turn a missing or null field into that type's zero value, and zero is a
// real setting for overlap_seconds.
func sameFingerprint(raw json.RawMessage, want Fingerprint) bool {
	encoded, err := json.Marshal(want)
	if err != nil {
		return false
	}
	var saved, expected any
	return json.Unmarshal(raw, &saved) == nil && json.Unmarshal(encoded, &expected) == nil &&
		reflect.DeepEqual(saved, expected)
}
