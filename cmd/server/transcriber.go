package main

import (
	"log"
	"strings"

	"github.com/Shimizu-Technology/media-tools-api/internal/config"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
)

// newAudioTranscriber builds the transcriber from the environment and logs what
// that configuration means for recordings.
func newAudioTranscriber(cfg *config.Config) *audio.Transcriber {
	options := audio.TranscriberOptions{
		Model:    cfg.OpenAITranscriptionModel,
		Language: cfg.OpenAITranscriptionLanguage,
		Prompt:   cfg.OpenAITranscriptionPrompt,
	}
	if strings.TrimSpace(options.Model) == audio.GPTTranscribe {
		// Its answers name no model, and OpenAI publishes one version of it,
		// under this exact name. If a dated version appears, pin that instead.
		options.AcceptedModels = []string{"", audio.GPTTranscribe}
	}
	transcriber := audio.NewTranscriberWithOptions(cfg.OpenAIAPIKey, options)
	if !transcriber.IsConfigured() {
		return transcriber
	}
	modelHint := strings.TrimSpace(cfg.OpenAITranscriptionModel)
	if modelHint == "" {
		modelHint = "whisper-1"
	}
	languageHint := strings.TrimSpace(cfg.OpenAITranscriptionLanguage)
	switch {
	case languageHint == "":
		languageHint = "en"
	case strings.EqualFold(languageHint, "auto") || strings.EqualFold(languageHint, "detect"):
		languageHint = "auto-detect"
	}
	log.Printf("✅ Audio transcription enabled (model=%s, language=%s)", modelHint, languageHint)
	if !transcriber.ResumesChunks() {
		log.Printf("⚠️  Interrupted recordings start over on a retry: model %s has no accepted model names, so finished chunks are not saved (see docs/SPEECH_CHECKPOINTS.md)", modelHint)
	}
	return transcriber
}
