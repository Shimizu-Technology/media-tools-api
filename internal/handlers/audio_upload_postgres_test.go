package handlers

import (
	"bytes"
	"context"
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
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/storage"
)

const uploadFixtureSize = 1234

// uploadFixture is a real database with two actors and a fake S3.
type uploadFixture struct {
	db *database.DB
	// head answers every check of a stored file.
	head func() (*http.Response, error)
	// headRequest, when set, sees each of those checks.
	headRequest func(*http.Request)
	actor       string
}

func headStatus(status int) func() (*http.Response, error) {
	return func() (*http.Response, error) {
		return &http.Response{StatusCode: status, ContentLength: uploadFixtureSize, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
	}
}

func newUploadFixture(t *testing.T) (*uploadFixture, func(path string, body any, wantStatus int, out any), func() string) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	db, err := database.NewWithSimpleProtocol(databaseURL, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.RunMigrations(filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	f := &uploadFixture{db: db, head: headStatus(http.StatusOK)}
	newActor := func() string {
		keyID := uuid.NewString()
		if _, err := db.Exec(`INSERT INTO api_keys(id,key_hash,key_prefix,name) VALUES($1,$2,'test','Upload fixture')`, keyID, uuid.NewString()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			db.Exec(`DELETE FROM background_jobs WHERE resource_id IN (SELECT id FROM audio_transcriptions WHERE api_key_id=$1)`, keyID)
			db.Exec(`DELETE FROM audio_transcriptions WHERE api_key_id=$1`, keyID)
			db.Exec(`DELETE FROM api_keys WHERE id=$1`, keyID)
		})
		return keyID
	}
	f.actor = newActor()

	original := http.DefaultTransport
	http.DefaultTransport = pipelineTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodHead {
			return nil, fmt.Errorf("unexpected %s to storage", r.Method)
		}
		if f.headRequest != nil {
			f.headRequest(r)
		}
		return f.head()
	})
	t.Cleanup(func() { http.DefaultTransport = original })

	h := &Handler{
		DB:               db,
		AudioTranscriber: audio.NewTranscriberWithOptions("fake-key", audio.TranscriberOptions{Model: "fixture-speech"}),
		AudioStorage:     storage.NewS3("synthetic", "synthetic", "", "test-region", "test-bucket", "", 15),
	}
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("api_key", &models.APIKey{ID: f.actor}) })
	router.POST("/presign", h.PresignAudioUpload)
	router.POST("/complete", h.CompleteAudioUpload)
	router.POST("/retry/:id", h.RetryAudioTranscription)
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
	return f, post, newActor
}

type presignReply struct {
	UploadURL string `json:"upload_url"`
	ObjectKey string `json:"object_key"`
	ExpiresIn string `json:"expires_in"`
}

var uploadFixtureRequest = AudioUploadPresignRequest{Filename: "long.m4a", ContentType: "audio/mp4", SizeBytes: uploadFixtureSize}

func completionOf(objectKey string) AudioUploadCompleteRequest {
	return AudioUploadCompleteRequest{ObjectKey: objectKey, OriginalName: "long.m4a", SizeBytes: uploadFixtureSize}
}

// The web and iOS clients repeat a completion whose reply was lost. That is only
// safe while every repeat with the same object key returns the same item.
func TestDirectUploadReportsItsLinkLifetimeAndCompletesOnce(t *testing.T) {
	f, post, _ := newUploadFixture(t)
	var presign presignReply
	post("/presign", uploadFixtureRequest, http.StatusOK, &presign)
	link, err := url.Parse(presign.UploadURL)
	if err != nil {
		t.Fatal(err)
	}
	if presign.ExpiresIn != "360m" || link.Query().Get("X-Amz-Expires") != "21600" {
		t.Errorf("reported lifetime %q, signed for %ss; want 360m and 21600s", presign.ExpiresIn, link.Query().Get("X-Amz-Expires"))
	}

	completion := completionOf(presign.ObjectKey)
	var first, second models.AudioTranscription
	post("/complete", completion, http.StatusAccepted, &first)
	post("/complete", completion, http.StatusAccepted, &second)
	var items int
	if err := f.db.Get(&items, `SELECT count(*) FROM audio_transcriptions WHERE audio_s3_key=$1`, presign.ObjectKey); err != nil {
		t.Fatal(err)
	}
	if first.ID == "" || second.ID != first.ID || items != 1 {
		t.Errorf("repeat completion returned %q after %q with %d items; want one item", second.ID, first.ID, items)
	}
}

// Clients send the whole recording again after upload_not_found, so only S3's own
// "not found" may produce it. S3 answers 403 for a missing object when the
// credentials may not list the bucket, which is why a 403 proves nothing.
func TestOnlyAMissingFileIsReportedAsMissing(t *testing.T) {
	f, post, _ := newUploadFixture(t)
	var presign presignReply
	post("/presign", uploadFixtureRequest, http.StatusOK, &presign)
	timeout := func() (*http.Response, error) { return nil, context.DeadlineExceeded }

	for _, test := range []struct {
		name   string
		head   func() (*http.Response, error)
		status int
		code   string
	}{
		{"timeout", timeout, http.StatusBadGateway, "storage_error"},
		{"403", headStatus(http.StatusForbidden), http.StatusBadGateway, "storage_error"},
		{"503", headStatus(http.StatusServiceUnavailable), http.StatusBadGateway, "storage_error"},
		{"404", headStatus(http.StatusNotFound), http.StatusNotFound, "upload_not_found"},
	} {
		f.head = test.head
		var reply models.ErrorResponse
		post("/complete", completionOf(presign.ObjectKey), test.status, &reply)
		if reply.Error != test.code {
			t.Errorf("%s: error = %q, want %q", test.name, reply.Error, test.code)
		}
	}

	// None of those answers used up the upload.
	f.head = headStatus(http.StatusOK)
	var item models.AudioTranscription
	post("/complete", completionOf(presign.ObjectKey), http.StatusAccepted, &item)
}

func TestAnExpiredUploadStillReturnsTheItemItMade(t *testing.T) {
	f, post, newActor := newUploadFixture(t)
	var used, unused presignReply
	post("/presign", uploadFixtureRequest, http.StatusOK, &used)
	post("/presign", uploadFixtureRequest, http.StatusOK, &unused)
	var first, late models.AudioTranscription
	post("/complete", completionOf(used.ObjectKey), http.StatusAccepted, &first)
	if _, err := f.db.Exec(`UPDATE audio_upload_sessions SET expires_at = NOW() - INTERVAL '1 day' WHERE api_key_id=$1`, f.actor); err != nil {
		t.Fatal(err)
	}

	post("/complete", completionOf(used.ObjectKey), http.StatusAccepted, &late)
	if first.ID == "" || late.ID != first.ID {
		t.Errorf("late completion returned %q, want the first item %q", late.ID, first.ID)
	}

	var refused models.ErrorResponse
	post("/complete", completionOf(unused.ObjectKey), http.StatusForbidden, &refused)
	f.actor = newActor()
	post("/complete", completionOf(used.ObjectKey), http.StatusForbidden, &refused)
}

// The iPhone sends its copy again after storage_unavailable or not_found, and
// otherwise relies on the copy in storage.
func TestRetryOnlySaysARecordingIsGoneWhenItIs(t *testing.T) {
	f, post, _ := newUploadFixture(t)
	var presign presignReply
	post("/presign", uploadFixtureRequest, http.StatusOK, &presign)
	var item models.AudioTranscription
	post("/complete", completionOf(presign.ObjectKey), http.StatusAccepted, &item)
	if _, err := f.db.Exec(`UPDATE background_jobs SET status='failed' WHERE resource_id=$1`, item.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE audio_transcriptions SET status='failed' WHERE id=$1`, item.ID); err != nil {
		t.Fatal(err)
	}

	var reply models.ErrorResponse
	f.head = headStatus(http.StatusNotFound)
	post("/retry/"+item.ID, nil, http.StatusBadRequest, &reply)
	if reply.Error != "storage_unavailable" {
		t.Errorf("missing file: error = %q", reply.Error)
	}
	post("/retry/"+uuid.NewString(), nil, http.StatusNotFound, &reply)
	if reply.Error != "not_found" {
		t.Errorf("missing item: error = %q", reply.Error)
	}

	// Storage that cannot answer does not stop a retry. A client waits a minute for
	// its answer, so the check has to give up well before that.
	f.headRequest = func(r *http.Request) {
		if deadline, ok := r.Context().Deadline(); !ok || time.Until(deadline) > 10*time.Second {
			t.Errorf("the check may take until %v", deadline)
		}
	}
	f.head = headStatus(http.StatusServiceUnavailable)
	post("/retry/"+item.ID, nil, http.StatusAccepted, &item)
	if item.Status != "pending" {
		t.Errorf("retry: status = %q", item.Status)
	}

	away, err := database.NewWithSimpleProtocol(os.Getenv("TEST_DATABASE_URL"), true)
	if err != nil {
		t.Fatal(err)
	}
	away.Close()
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodPost, "/retry", nil)
	c.Params = gin.Params{{Key: "id", Value: item.ID}}
	c.Set("api_key", &models.APIKey{ID: f.actor})
	(&Handler{DB: away}).RetryAudioTranscription(c)
	if response.Code != http.StatusServiceUnavailable {
		t.Errorf("database away: %d %s, want 503", response.Code, response.Body)
	}
}
