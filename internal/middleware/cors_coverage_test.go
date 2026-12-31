package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestBrowserCanReadTranscriptCoverage(t *testing.T) {
	const origin = "https://example.test"
	r := gin.New()
	r.Use(CORS([]string{origin}))
	r.GET("/export", func(c *gin.Context) {
		c.Header("X-Media-Tools-Transcript-Coverage", "partial")
		c.String(http.StatusOK, "Original speech")
	})
	req := httptest.NewRequest("GET", "/export", nil)
	req.Header.Set("Origin", origin)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	for _, header := range strings.Split(rec.Header().Get("Access-Control-Expose-Headers"), ",") {
		if strings.EqualFold(strings.TrimSpace(header), "X-Media-Tools-Transcript-Coverage") {
			return
		}
	}
	t.Fatal("browser cannot read the transcript coverage header")
}
