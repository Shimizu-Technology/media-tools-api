package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
	"github.com/gin-gonic/gin"
)

func TestModelRetirementAdmissionPrecedesDatabaseAndUsage(t *testing.T) {
	clock := func() time.Time { return time.Date(2027, 2, 25, 0, 0, 0, 0, time.UTC) }
	text := summary.New("synthetic-key", "openai/gpt-4.1-mini")
	text.Policy.Now = clock
	speech := audio.NewTranscriber("synthetic-key")
	speech.Policy.Now = clock
	h := Handler{Summarizer: text, AudioTranscriber: speech}
	engine := gin.New()
	engine.Use(h.UsageGuard())
	engine.POST("/api/v1/summaries", h.CreateSummary)
	engine.POST("/api/v1/audio/transcribe", h.TranscribeAudio)
	engine.POST("/api/v1/audio/uploads/presign", h.PresignAudioUpload)
	engine.POST("/api/v1/audio/transcriptions/:id/retry", h.RetryAudioTranscription)

	for _, tt := range []struct {
		path, body string
		status     int
	}{
		{"/api/v1/summaries", `{"transcript_id":"synthetic","model":"openai/gpt-4o"}`, http.StatusBadRequest},
		{"/api/v1/summaries", `{"transcript_id":"synthetic"}`, http.StatusUnprocessableEntity},
		{"/api/v1/audio/transcribe", "", http.StatusUnprocessableEntity},
		{"/api/v1/audio/uploads/presign", "{}", http.StatusUnprocessableEntity},
		{"/api/v1/audio/transcriptions/synthetic/retry", "", http.StatusUnprocessableEntity},
	} {
		request := httptest.NewRequest(http.MethodPost, tt.path, strings.NewReader(tt.body))
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, request)
		if response.Code != tt.status || !strings.Contains(response.Body.String(), "model_unavailable") {
			t.Errorf("%s: got %d %s, want %d with unavailable reason", tt.path, response.Code, response.Body, tt.status)
		}
	}
}
