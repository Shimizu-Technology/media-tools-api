package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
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

func TestModelSelectionAllowlistExemptAndRetiredRules(t *testing.T) {
	cutoff := time.Date(2027, 1, 13, 0, 0, 0, 0, time.UTC)
	text := summary.NewWithModels("synthetic-key", "fixture/qualified-summary", "fixture/qualified-chat", "")
	text.Policy.Now = func() time.Time { return cutoff }

	ownerKeyID := "owner-key-id"
	h := Handler{Summarizer: text, OwnerAPIKeyID: ownerKeyID}

	check := func(t *testing.T, model string, ownerKey bool, checkFn func(string) error) (int, string, bool) {
		t.Helper()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/summaries", nil)
		if ownerKey {
			c.Set("api_key", &models.APIKey{ID: ownerKeyID})
		} else {
			c.Set("api_key", &models.APIKey{ID: "regular-key-id"})
		}
		ok := h.allowTextProcessing(c, model, checkFn)
		return rec.Code, rec.Body.String(), ok
	}

	// Omission selects the server default. Config does not expand public overrides.
	if code, body, ok := check(t, "", false, h.Summarizer.CheckSummary); !ok {
		t.Errorf("omitted model refused: %d %s", code, body)
	}
	for _, m := range []string{"fixture/qualified-summary", " fixture/qualified-chat "} {
		if code, body, ok := check(t, m, false, h.Summarizer.CheckSummary); ok || code != http.StatusBadRequest || !strings.Contains(body, "invalid_model") {
			t.Fatalf("configured default became a public override: %q %d %s", m, code, body)
		}
	}
	// The replacement is a public choice and outlives the cutoff.
	if code, body, ok := check(t, "openai/gpt-6-luna", false, h.Summarizer.CheckChat); !ok {
		t.Errorf("replacement model refused: %d %s", code, body)
	}
	// Unlisted non-retired model is rejected with 400 invalid_model for regular users,
	// but allowed for the exact configured exempt owner key.
	if code, body, ok := check(t, "fixture/custom-exempt", false, h.Summarizer.CheckSummary); ok || code != http.StatusBadRequest || !strings.Contains(body, "invalid_model") {
		t.Errorf("regular user unlisted model: ok=%v code=%d body=%s", ok, code, body)
	}
	if code, body, ok := check(t, "fixture/custom-exempt", true, h.Summarizer.CheckSummary); !ok {
		t.Errorf("exempt owner unlisted model refused: %d %s", code, body)
	}
	// Retired explicit models are rejected with 400 model_unavailable for BOTH regular and exempt accounts.
	for _, owner := range []bool{false, true} {
		for _, retired := range []string{"openai/gpt-4o", "openai/gpt-4.1-mini", "gpt-4o-mini-2024-07-18"} {
			if code, body, ok := check(t, retired, owner, h.Summarizer.CheckChat); ok || code != http.StatusBadRequest || !strings.Contains(body, "model_unavailable") {
				t.Errorf("owner=%v retired %q: ok=%v code=%d body=%s", owner, retired, ok, code, body)
			}
		}
	}
}
