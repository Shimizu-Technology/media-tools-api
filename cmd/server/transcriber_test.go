package main

import (
	"bytes"
	"log"
	"strings"
	"testing"

	"github.com/Shimizu-Technology/media-tools-api/internal/config"
)

// An operator who switches the model has to learn from the log that retries
// now start over. The default route resumes, so it must not warn.
func TestStartupWarnsOnceWhenChunksCannotResume(t *testing.T) {
	for _, test := range []struct {
		name, key, model string
		warnings         int
	}{
		{"default model", "synthetic-key", "", 0},
		{"whisper-1 by name", "synthetic-key", "whisper-1", 0},
		{"the replacement", "synthetic-key", "gpt-transcribe", 0},
		{"another model", "synthetic-key", "fixture-speech", 1},
		{"transcription disabled", "", "fixture-speech", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logged bytes.Buffer
			original := log.Writer()
			log.SetOutput(&logged)
			defer log.SetOutput(original)
			newAudioTranscriber(&config.Config{OpenAIAPIKey: test.key, OpenAITranscriptionModel: test.model})
			if got := strings.Count(logged.String(), "start over on a retry"); got != test.warnings {
				t.Fatalf("logged %d warnings, want %d:\n%s", got, test.warnings, logged.String())
			}
			if test.warnings > 0 && !strings.Contains(logged.String(), test.model) {
				t.Fatalf("the warning does not name the model:\n%s", logged.String())
			}
		})
	}
}
