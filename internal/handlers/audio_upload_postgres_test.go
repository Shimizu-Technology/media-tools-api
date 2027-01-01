package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/storage"
)

// The web and iOS clients repeat a completion whose reply was lost. That is only
// safe while every repeat with the same object key returns the same item.
func TestDirectUploadReportsItsLinkLifetimeAndCompletesOnce(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	db, err := database.NewWithSimpleProtocol(databaseURL, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.RunMigrations(filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	keyID := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO api_keys(id,key_hash,key_prefix,name) VALUES($1,$2,'test','Upload fixture')`, keyID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	defer db.Exec(`DELETE FROM api_keys WHERE id=$1`, keyID)

	const size = 1234
	original := http.DefaultTransport
	http.DefaultTransport = pipelineTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodHead {
			return nil, fmt.Errorf("unexpected %s to storage", r.Method)
		}
		return &http.Response{StatusCode: 200, ContentLength: size, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	defer func() { http.DefaultTransport = original }()

	h := &Handler{
		DB:               db,
		AudioTranscriber: audio.NewTranscriberWithOptions("fake-key", audio.TranscriberOptions{Model: "fixture-speech"}),
		AudioStorage:     storage.NewS3("synthetic", "synthetic", "", "test-region", "test-bucket", "", 15),
	}
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("api_key", &models.APIKey{ID: keyID}) })
	router.POST("/presign", h.PresignAudioUpload)
	router.POST("/complete", h.CompleteAudioUpload)
	post := func(path string, body any, wantStatus int, out any) {
		t.Helper()
		encoded, _ := json.Marshal(body)
		request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(encoded))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		if response.Code != wantStatus {
			t.Fatalf("%s = %d %s, want %d", path, response.Code, response.Body, wantStatus)
		}
		if err := json.Unmarshal(response.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}

	var presign struct {
		UploadURL string `json:"upload_url"`
		ObjectKey string `json:"object_key"`
		ExpiresIn string `json:"expires_in"`
	}
	post("/presign", AudioUploadPresignRequest{Filename: "long.m4a", ContentType: "audio/mp4", SizeBytes: size}, http.StatusOK, &presign)
	link, err := url.Parse(presign.UploadURL)
	if err != nil {
		t.Fatal(err)
	}
	if presign.ExpiresIn != "360m" || link.Query().Get("X-Amz-Expires") != "21600" {
		t.Errorf("reported lifetime %q, signed for %ss; want 360m and 21600s", presign.ExpiresIn, link.Query().Get("X-Amz-Expires"))
	}

	completion := AudioUploadCompleteRequest{ObjectKey: presign.ObjectKey, OriginalName: "long.m4a", SizeBytes: size}
	var first, second models.AudioTranscription
	post("/complete", completion, http.StatusAccepted, &first)
	defer db.Exec(`DELETE FROM background_jobs WHERE resource_id=$1`, first.ID)
	defer db.Exec(`DELETE FROM audio_transcriptions WHERE audio_s3_key=$1`, presign.ObjectKey)
	post("/complete", completion, http.StatusAccepted, &second)
	var items int
	if err := db.Get(&items, `SELECT count(*) FROM audio_transcriptions WHERE audio_s3_key=$1`, presign.ObjectKey); err != nil {
		t.Fatal(err)
	}
	if first.ID == "" || second.ID != first.ID || items != 1 {
		t.Errorf("repeat completion returned %q after %q with %d items; want one item", second.ID, first.ID, items)
	}
}
