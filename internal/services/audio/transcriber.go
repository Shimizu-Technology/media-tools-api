// Package audio provides transcription for uploaded media files via OpenAI's
// speech-to-text API (MTA-16).
//
// Go Pattern: We use the standard net/http package to make API calls.
// Unlike JavaScript's fetch, Go's http.Client gives us full control
// over timeouts, retries, and connection reuse.
//
// The transcription API accepts multipart form uploads for supported media
// files containing audio and returns transcribed text. Max file size is 25MB.
package audio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providercredits"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/transcript"
)

// WhisperAPIError is a structured error from the Whisper API.
// Used by the worker's retry logic to classify errors by status code
// instead of parsing error message strings.
type WhisperAPIError struct {
	StatusCode int
	RetryAfter time.Duration
	Body       string
}

func (e *WhisperAPIError) Error() string {
	if e.OutOfCredits() {
		// OpenAI's message links to the account's billing page. Keep it out of logs.
		return fmt.Sprintf("Whisper API returned status %d: out of credits", e.StatusCode)
	}
	return fmt.Sprintf("Whisper API returned status %d: %s", e.StatusCode, e.Body)
}

// OutOfCredits reports whether the account has nothing left to spend. OpenAI sends
// the same 429 for this as for a rate limit, but someone has to add credits to fix it.
func (e *WhisperAPIError) OutOfCredits() bool {
	return providercredits.Exhausted(e.TypeAndCode())
}

// TypeAndCode returns the provider's own names for the error, or "".
func (e *WhisperAPIError) TypeAndCode() (kind, code string) {
	var body struct {
		Error struct {
			Type string `json:"type"`
			Code any    `json:"code"` // A string, a number, or null, depending on the error.
		} `json:"error"`
	}
	if json.Unmarshal([]byte(e.Body), &body) != nil {
		return "", ""
	}
	code, _ = body.Error.Code.(string)
	return body.Error.Type, code
}

// TranscriptionSegment is returned by Whisper's verbose_json response.
// The quality fields are useful for catching classic Whisper hallucinations:
// repeated text, high compression ratios, or low-confidence/no-speech segments.
type TranscriptionSegment struct {
	Text             string  `json:"text"`
	Start            float64 `json:"start"`
	End              float64 `json:"end"`
	AvgLogprob       float64 `json:"avg_logprob"`
	CompressionRatio float64 `json:"compression_ratio"`
	NoSpeechProb     float64 `json:"no_speech_prob"`

	// The fields below are optional. The current route requests neither, so
	// they stay empty and the saved JSON keeps its shape.

	// Speaker is the provider's anonymous label. It only means something next
	// to labels from the same request, which SpeakerScope identifies.
	Speaker      string              `json:"speaker,omitempty"`
	SpeakerScope int                 `json:"speaker_scope,omitempty"`
	Words        []TranscriptionWord `json:"words,omitempty"`
}

// TranscriptionWord is one word the provider timed itself.
type TranscriptionWord struct {
	Word    string  `json:"word"`
	Start   float64 `json:"start"`
	End     float64 `json:"end"`
	Speaker string  `json:"speaker,omitempty"`
}

// TranscriptionResult holds the output from a speech API call, after
// NormalizeResult. Times are relative to the audio that was sent.
type TranscriptionResult struct {
	Text     string                 `json:"text"`
	Language string                 `json:"language"`
	Duration float64                `json:"duration"`
	Segments []TranscriptionSegment `json:"segments,omitempty"`
	// Model is set only when the provider names the model that ran.
	Model string `json:"model,omitempty"`
}

// whisperResponse is the JSON shape returned by the Whisper API
// when response_format is "verbose_json".
type whisperResponse struct {
	Text     *string                `json:"text"`
	Language string                 `json:"language"`
	Duration float64                `json:"duration"`
	Segments []TranscriptionSegment `json:"segments"`
	Words    []TranscriptionWord    `json:"words"`
	Model    string                 `json:"model"`
	// gpt-transcribe lists what it detected here instead of in Language.
	Languages []struct {
		Code string `json:"code"`
	} `json:"languages"`
}

// ErrOtherModel means an answer names a model we did not ask for. The setting or
// the account is wrong, so asking again does not help. The name it gave is left
// out, because it is the provider's text.
var ErrOtherModel = errors.New("the speech provider answered with another model than the one we asked for")

// ErrNoTranscription means the provider answered 200 without a transcription,
// for example {} or a job status.
var ErrNoTranscription = errors.New("the speech provider's answer held no transcription")

// transcribed reports whether the answer is a transcription at all. Silence is
// one: the provider says so with an empty text. Leaving text out says nothing.
//
// Go Pattern: Text is a pointer so that a missing field (nil) can be told
// apart from an empty string.
func (r whisperResponse) transcribed() bool {
	return r.Text != nil ||
		slices.ContainsFunc(r.Segments, func(s TranscriptionSegment) bool { return strings.TrimSpace(s.Text) != "" }) ||
		slices.ContainsFunc(r.Words, func(w TranscriptionWord) bool { return strings.TrimSpace(w.Word) != "" })
}

// TranscriberOptions controls OpenAI transcription behavior.
// Language defaults to English because this app's browser recordings are mostly
// English meetings, and Whisper auto-detection can hallucinate badly on long,
// quiet, or browser-container audio. Set Language to "auto" to opt back into
// model language detection.
type TranscriberOptions struct {
	Model    string
	Language string
	Prompt   string

	// AcceptedModels lists the model names an answer may report and still be
	// saved for resuming. Each must be the same model. "" stands for an answer
	// that names no model, so list it only when Model is itself a pinned
	// version. An alias that answers with a dated name lists that dated name.
	//
	// Without a list nothing resumes. The one exception is whisper-1: see
	// defaultAcceptedModels.
	AcceptedModels []string
}

// Transcriber handles media transcription via OpenAI's transcription API.
type Transcriber struct {
	Policy     modelpolicy.Policy
	Guard      *providerguard.Guard // Nil sends requests even when credits ran out.
	apiKey     string
	model      string
	language   string
	prompt     string
	httpClient *http.Client

	acceptedModels []string
}

// GPTTranscribe is OpenAI's replacement for whisper-1. It takes different
// request fields and returns plain text without any times. See pieces.go.
const GPTTranscribe = "gpt-transcribe"

const (
	defaultTranscriptionModel    = "whisper-1"
	defaultTranscriptionLanguage = "en"

	// Shared by the request and the checkpoint fingerprint, so changing what
	// we send also stops old results from being reused.
	transcriptionEndpoint       = "https://api.openai.com/v1/audio/transcriptions"
	transcriptionTemperature    = "0"
	transcriptionResponseFormat = "verbose_json"

	// What gpt-transcribe gets instead. We leave its temperature out of the
	// request, which the fingerprint records by name.
	gptTranscribeTemperature    = "default"
	gptTranscribeResponseFormat = "json"
)

// defaultAcceptedModels holds the single exception to the rule that an answer
// must show which model ran. OpenAI's whisper-1 answers do not name a model, so
// requiring it would end resuming on today's route. We accept that a silent
// swap behind that name would go unnoticed. Do not add other models here.
func defaultAcceptedModels(model string) []string {
	if model == "whisper-1" {
		return []string{"", "whisper-1"}
	}
	return nil
}

// NewTranscriber creates a new Transcriber with the given OpenAI API key.
func NewTranscriber(apiKey string) *Transcriber {
	return NewTranscriberWithOptions(apiKey, TranscriberOptions{})
}

// NewTranscriberWithOptions creates a new Transcriber with explicit options.
func NewTranscriberWithOptions(apiKey string, opts TranscriberOptions) *Transcriber {
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = defaultTranscriptionModel
	}

	language := strings.TrimSpace(opts.Language)
	if language == "" {
		language = defaultTranscriptionLanguage
	}
	if strings.EqualFold(language, "auto") || strings.EqualFold(language, "detect") {
		language = ""
	}

	prompt := strings.TrimSpace(opts.Prompt)

	acceptedModels := slices.Clone(opts.AcceptedModels)
	if len(acceptedModels) == 0 {
		acceptedModels = defaultAcceptedModels(model)
	}

	return &Transcriber{
		acceptedModels: acceptedModels,

		apiKey:   apiKey,
		model:    model,
		language: language,
		prompt:   prompt,
		httpClient: &http.Client{
			// Transcription can take a while for long recordings.
			Timeout: 5 * time.Minute,
		},
	}
}

// IsConfigured returns true if the OpenAI API key is set.
func (t *Transcriber) IsConfigured() bool {
	return t != nil && t.apiKey != ""
}

// ResumesChunks reports whether finished chunks are saved for a later attempt.
// A route without accepted model names saves none, because nothing can show
// which model answered.
func (t *Transcriber) ResumesChunks() bool {
	return t != nil && len(t.acceptedModels) > 0
}

// CheckPaused reports whether speech requests are paused because the account ran
// out of credits. Call it before preparing audio that could not be sent.
func (t *Transcriber) CheckPaused(ctx context.Context) error {
	return t.Guard.Check(ctx, providerguard.OpenAI)
}

func (t *Transcriber) CheckAvailability() error {
	if !t.IsConfigured() {
		return &modelpolicy.Unavailable{Operation: modelpolicy.Speech}
	}
	return t.Policy.Check(modelpolicy.Speech, t.model)
}

// Transcribe sends a media file containing audio to the transcription API and
// returns the transcription.
//
// Go Pattern: We build a multipart form body manually. In Go, multipart.Writer
// handles the boundary generation and MIME encoding — similar to FormData in JS.
func (t *Transcriber) Transcribe(ctx context.Context, audioData io.Reader, filename string) (*TranscriptionResult, error) {
	return t.TranscribeMeasured(ctx, audioData, filename, nil)
}

// TranscribeMeasured reports elapsed time only for calls admitted to the HTTP
// client. Local validation, quota refusals and worker backoff are not requests.
func (t *Transcriber) TranscribeMeasured(ctx context.Context, audioData io.Reader, filename string, observe func(time.Duration)) (*TranscriptionResult, error) {
	if err := t.CheckAvailability(); err != nil {
		return nil, err
	}
	// Ask before anything is charged, so a paused account costs the user nothing.
	permit, err := t.Guard.Acquire(ctx, providerguard.OpenAI)
	if err != nil {
		return nil, err
	}
	result, err := t.send(ctx, audioData, filename, observe)
	outcome := providerguard.Unproven
	var refused *WhisperAPIError
	switch {
	case err == nil:
		outcome = providerguard.Succeeded
	case errors.As(err, &refused) && refused.OutOfCredits():
		outcome = providerguard.OutOfCredits
	}
	permit.Done(ctx, outcome)
	return result, err
}

// send makes one request that the provider guard has admitted.
func (t *Transcriber) send(ctx context.Context, audioData io.Reader, filename string, observe func(time.Duration)) (*TranscriptionResult, error) {
	// Stream multipart data through a pipe instead of copying files up to 24MB
	// into a second in-memory buffer before the request can begin.
	bodyReader, bodyWriter := io.Pipe()
	writer := multipart.NewWriter(bodyWriter)
	contentType := writer.FormDataContentType()
	writeDone := make(chan error, 1)
	go func() {
		err := writeTranscriptionMultipart(writer, audioData, filename, t.model, t.language, t.prompt)
		if err != nil {
			_ = bodyWriter.CloseWithError(err)
		} else {
			_ = bodyWriter.Close()
		}
		writeDone <- err
	}()

	// Create the HTTP request
	req, err := http.NewRequestWithContext(ctx, "POST", transcriptionEndpoint, bodyReader)
	if err != nil {
		_ = bodyReader.Close()
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+t.apiKey)
	req.Header.Set("Content-Type", contentType)

	// The admission decision can change while queued work prepares its file.
	dispatchErr := modelpolicy.ReserveForDispatch(ctx, t.CheckAvailability)
	if dispatchErr != nil {
		_ = bodyReader.CloseWithError(dispatchErr)
		<-writeDone
		return nil, dispatchErr
	}
	if observe != nil {
		started := time.Now()
		defer func() { observe(time.Since(started)) }()
	}
	resp, err := t.httpClient.Do(req)
	if err != nil {
		// Unblock the multipart writer if the transport failed before consuming
		// the request stream (DNS, TLS, connection refusal, and similar errors).
		_ = bodyReader.CloseWithError(err)
		<-writeDone
		return nil, fmt.Errorf("Whisper API request failed: %w", err)
	}
	writeErr := <-writeDone
	defer resp.Body.Close()
	if writeErr != nil {
		return nil, writeErr
	}

	// Read response body
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	// Check for API errors
	if resp.StatusCode != http.StatusOK {
		return nil, &WhisperAPIError{StatusCode: resp.StatusCode, Body: string(respBody), RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
	}

	// Parse the response
	var whisperResp whisperResponse
	if err := json.Unmarshal(respBody, &whisperResp); err != nil {
		return nil, fmt.Errorf("failed to parse Whisper response: %w", err)
	}
	if !whisperResp.transcribed() {
		return nil, ErrNoTranscription
	}
	var text string
	if whisperResp.Text != nil {
		text = *whisperResp.Text
	}

	language := whisperResp.Language
	if language == "" && len(whisperResp.Languages) > 0 {
		language = whisperResp.Languages[0].Code
	}

	// whisper-1 stays as it was: such an answer is used, but not saved for a retry.
	if name := strings.TrimSpace(whisperResp.Model); t.model == GPTTranscribe && name != "" && name != t.model && !slices.Contains(t.acceptedModels, name) {
		return nil, ErrOtherModel
	}

	// Recordings and captionless videos both come through here, so they get
	// the same words and times from the same answer.
	return NormalizeResult(&TranscriptionResult{
		Text:     text,
		Language: language,
		Duration: whisperResp.Duration,
		Segments: whisperResp.Segments,
		Model:    whisperResp.Model,
	}, whisperResp.Words), nil
}

func writeTranscriptionMultipart(
	writer *multipart.Writer,
	audioData io.Reader,
	filename, model, language, prompt string,
) error {
	partHeader := make(textproto.MIMEHeader)
	partHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, escapeQuotes(filename)))
	partHeader.Set("Content-Type", whisperContentType(filename))
	part, err := writer.CreatePart(partHeader)
	if err != nil {
		return fmt.Errorf("failed to create form file: %w", err)
	}
	if _, err := io.Copy(part, audioData); err != nil {
		return fmt.Errorf("failed to copy audio data: %w", err)
	}
	if err := writer.WriteField("model", model); err != nil {
		return fmt.Errorf("failed to write model field: %w", err)
	}
	// The two models name these fields differently and refuse each other's.
	languageField, responseFormat := "language", transcriptionResponseFormat
	if model == GPTTranscribe {
		languageField, responseFormat = "languages[]", gptTranscribeResponseFormat
	}
	if language != "" {
		if err := writer.WriteField(languageField, language); err != nil {
			return fmt.Errorf("failed to write language field: %w", err)
		}
	}
	if prompt != "" {
		if err := writer.WriteField("prompt", prompt); err != nil {
			return fmt.Errorf("failed to write prompt field: %w", err)
		}
	}
	if model != GPTTranscribe {
		if err := writer.WriteField("temperature", transcriptionTemperature); err != nil {
			return fmt.Errorf("failed to write temperature field: %w", err)
		}
	}
	if err := writer.WriteField("response_format", responseFormat); err != nil {
		return fmt.Errorf("failed to write response_format field: %w", err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("failed to close multipart request: %w", err)
	}
	return nil
}

func whisperContentType(filename string) string {
	lower := strings.ToLower(filename)
	switch {
	case strings.HasSuffix(lower, ".mp3") || strings.HasSuffix(lower, ".mpga"):
		return "audio/mpeg"
	case strings.HasSuffix(lower, ".mpeg"):
		return "video/mpeg"
	case strings.HasSuffix(lower, ".aac"):
		return "audio/aac"
	case strings.HasSuffix(lower, ".m4a"):
		return "audio/mp4"
	case strings.HasSuffix(lower, ".mp4"):
		return "video/mp4"
	case strings.HasSuffix(lower, ".ogg") || strings.HasSuffix(lower, ".oga"):
		return "audio/ogg"
	case strings.HasSuffix(lower, ".wav"):
		return "audio/wav"
	case strings.HasSuffix(lower, ".flac"):
		return "audio/flac"
	case strings.HasSuffix(lower, ".webm"):
		return "audio/webm"
	default:
		return "application/octet-stream"
	}
}

func escapeQuotes(s string) string {
	return strings.NewReplacer("\\", "\\\\", "\"", "\\\"").Replace(s)
}

// CountWords counts the number of words in a text string.
func CountWords(text string) int {
	words := strings.Fields(text)
	return len(words)
}

// WhisperAdapter wraps Transcriber to implement the transcript.WhisperTranscriber interface.
// This enables Whisper as a fallback when YouTube subtitle extraction fails.
type WhisperAdapter struct {
	*Transcriber
}

// TranscribeForYouTube implements the transcript.WhisperTranscriber interface.
// It transcribes audio and returns a result compatible with the transcript package.
func (a *WhisperAdapter) TranscribeForYouTube(ctx context.Context, audioData io.Reader, filename string) (*transcript.WhisperResult, error) {
	transcribe, maxPassage := a.Transcriber.Transcribe, time.Duration(0)
	if a.TimesByPiece() {
		// Joining two pieces would let a citation start further before its words.
		transcribe, maxPassage = a.transcribeInPieces, MaxPieceSeconds*time.Second
	}
	result, err := transcribe(ctx, audioData, filename)
	if err != nil {
		return nil, err
	}
	return &transcript.WhisperResult{
		Text:     result.Text,
		Language: result.Language,
		Duration: result.Duration,
		Segments: transcriptionSegmentsToTranscriptSegments(result.Segments),

		MaxPassage: maxPassage,
	}, nil
}

func transcriptionSegmentsToTranscriptSegments(segments []TranscriptionSegment) []transcript.Segment {
	result := make([]transcript.Segment, 0, len(segments))
	for _, segment := range segments {
		text := strings.TrimSpace(segment.Text)
		if text == "" {
			continue
		}
		result = append(result, transcript.Segment{
			StartMS: int64(segment.Start * 1000),
			EndMS:   int64(segment.End * 1000),
			Text:    text,
		})
	}
	return result
}

// NewWhisperAdapter creates an adapter for use with the transcript package.
func NewWhisperAdapter(t *Transcriber) *WhisperAdapter {
	return &WhisperAdapter{Transcriber: t}
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil && when.After(now) {
		return when.Sub(now)
	}
	return 0
}
