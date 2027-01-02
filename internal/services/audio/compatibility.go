package audio

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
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

// AlignmentPauseCuts means the model returned no times, so each passage has the
// times of the piece we cut for it. Rename it when the cutting rules in
// pieces.go change, or a retry could reuse results from the old ones.
const AlignmentPauseCuts = "pause-cuts-v1"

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
// A field added here joins the comparison by itself, because DecodeCheckpoint
// compares the whole value instead of naming fields one by one.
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
	temperature, responseFormat, alignment := transcriptionTemperature, transcriptionResponseFormat, AlignmentProviderSegments
	if t.TimesByPiece() {
		temperature, responseFormat, alignment = gptTranscribeTemperature, gptTranscribeResponseFormat, AlignmentPauseCuts
	}
	return Fingerprint{
		Version:        fingerprintVersion,
		Source:         sourceSHA256,
		Endpoint:       transcriptionEndpoint,
		Model:          t.model,
		AcceptedModels: encodeAcceptedModels(t.acceptedModels),
		Language:       language,
		Prompt:         fmt.Sprintf("%x", sha256.Sum256([]byte(t.prompt))),
		Temperature:    temperature,
		ResponseFormat: responseFormat,
		Alignment:      alignment,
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
	prefix := f.CheckpointPrefix()
	if prefix == "" || contentHash == "" {
		return ""
	}
	return prefix + contentHash
}

// CheckpointPrefix starts the key of every chunk saved with this fingerprint.
// It is "" when the fingerprint is incomplete.
func (f Fingerprint) CheckpointPrefix() string {
	if !f.Complete() {
		return ""
	}
	// Marshaling strings and ints cannot fail.
	encoded, _ := json.Marshal(f)
	return fmt.Sprintf("speech-v%d:%x:", f.Version, sha256.Sum256(encoded))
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
	var saved checkpoint
	if json.Unmarshal(raw, &saved) != nil || !readsBackUnchanged(raw, saved) {
		return nil, false
	}
	if !want.Complete() || contentHash == "" || saved.Fingerprint != want ||
		saved.ContentHash != contentHash || saved.Result == nil || !want.AcceptsModel(saved.Result.Model) {
		return nil, false
	}
	return saved.Result, true
}

// readsBackUnchanged reports whether writing the decoded row again gives the
// JSON that was read. Decoding fills a missing or null field with that type's
// zero value, and zero means something here: no overlap, silence, or the start
// of the chunk. A row we wrote has every field and no unfamiliar ones, so any
// difference means it was damaged or came from another version.
func readsBackUnchanged(raw []byte, decoded checkpoint) bool {
	encoded, err := json.Marshal(decoded)
	if err != nil {
		return false
	}
	var before, after any
	return json.Unmarshal(raw, &before) == nil && json.Unmarshal(encoded, &after) == nil &&
		reflect.DeepEqual(before, after)
}
