package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

func TestBusyProcessingControlIsRetryable(t *testing.T) {
	db := reviewHandlerDB(t)
	h := &Handler{DB: db}
	setup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	owner := uuid.NewString()
	if _, err := db.ExecContext(setup, "INSERT INTO users(id,email,password_hash) VALUES ($1,$2,'unused')", owner, owner+"@example.invalid"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := db.ExecContext(cleanup, "DELETE FROM users WHERE id=$1", owner); err != nil {
			t.Error(err)
		}
	})
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("user", &models.User{ID: owner}) })
	router.DELETE("/audio/:id", h.DeleteAudioTranscription)
	router.POST("/audio/:id/cancel", h.CancelAudioTranscription)
	router.DELETE("/transcripts/:id", h.DeleteTranscript)
	for _, tc := range []struct{ name, method, table string }{
		{"delete audio", "DELETE", "audio_transcriptions"},
		{"stop audio", "POST", "audio_transcriptions"},
		{"delete transcript", "DELETE", "transcripts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			id := uuid.NewString()
			path := "/audio/" + id
			insert := "INSERT INTO audio_transcriptions(id,filename,original_name,status,user_id) VALUES ($1,'test.wav','test.wav','pending',$2)"
			if tc.table == "transcripts" {
				path = "/transcripts/" + id
				insert = "INSERT INTO transcripts(id,youtube_url,youtube_id,status,user_id) VALUES ($1,'https://example.invalid/video',left(gen_random_uuid()::text,11),'pending',$2)"
			} else if tc.method == "POST" {
				path += "/cancel"
			}
			request := func() *httptest.ResponseRecorder {
				out := httptest.NewRecorder()
				router.ServeHTTP(out, httptest.NewRequestWithContext(ctx, tc.method, path, nil))
				return out
			}
			if out := request(); out.Code != http.StatusNotFound {
				t.Fatalf("absent resource: %d", out.Code)
			}
			if _, err := db.ExecContext(ctx, insert, id, owner); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				for _, q := range []string{"DELETE FROM background_jobs WHERE resource_id=$1", "DELETE FROM " + tc.table + " WHERE id=$1"} {
					if _, err := db.ExecContext(cleanup, q, id); err != nil {
						t.Error(err)
					}
				}
			})
			// Simulate a checkpoint holding just the job lock, not the parent.
			tx, err := db.BeginTxx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var jobID string
			if err := tx.GetContext(ctx, &jobID, "SELECT id FROM background_jobs WHERE resource_id=$1 AND status='queued' FOR UPDATE", id); err != nil {
				t.Fatal(err)
			}
			out := request()
			if out.Code != http.StatusServiceUnavailable || out.Header().Get("Retry-After") == "" {
				t.Errorf("busy resource: %d %s, want 503 with Retry-After", out.Code, out.Body.String())
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			var state string
			if err := db.GetContext(ctx, &state, "SELECT status FROM background_jobs WHERE id=$1", jobID); err != nil || state != "queued" {
				t.Fatalf("job after contention: %s %v", state, err)
			}
			if out := request(); out.Code != http.StatusOK {
				t.Fatalf("retry: %d %s", out.Code, out.Body.String())
			}
			if err := db.GetContext(ctx, &state, "SELECT status FROM background_jobs WHERE id=$1", jobID); err != nil || state != "failed" {
				t.Fatalf("job after retry: %s %v", state, err)
			}
		})
	}
}
