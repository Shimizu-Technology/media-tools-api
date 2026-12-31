package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/transcriptformat"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/worker"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type uploadWakeSpy struct {
	*worker.Pool
	wakes int
}

func (s *uploadWakeSpy) Wake() { s.wakes++ }

func TestTransactionalHandlersWakeWithoutPostCommitSubmit(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping handler wake regression test")
	}
	for _, tc := range []struct {
		name   string
		simple bool
	}{
		{name: "simple", simple: true},
		{name: "extended", simple: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := database.NewWithSimpleProtocol(databaseURL, tc.simple)
			if err != nil {
				t.Fatalf("connect test database (%s): %v", tc.name, err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
			if err := db.RunMigrations("../../migrations"); err != nil {
				t.Fatalf("run migrations (%s): %v", tc.name, err)
			}

			ctx := context.Background()
			tmpRoot := t.TempDir()
			t.Setenv("TMPDIR", tmpRoot)

			ownerID := uuid.NewString()
			if _, err := db.ExecContext(ctx, `INSERT INTO users(id, email, password_hash) VALUES($1, $2, 'unused')`, ownerID, ownerID+"@example.invalid"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := db.ExecContext(context.Background(), `DELETE FROM users WHERE id = $1`, ownerID); err != nil {
					t.Error(err)
				}
			})

			// The handler interface excludes Submit at compile time. Observe
			// Wake directly so removing the signal also fails this test.
			pool := &uploadWakeSpy{Pool: worker.NewPool(1, 1, nil, nil, nil)}
			t.Cleanup(pool.Stop)
			h := &Handler{
				DB:                  db,
				Worker:              pool,
				AudioTranscriber:    audio.NewTranscriber("synthetic-key"),
				TranscriptFormatter: transcriptformat.New("", ""),
			}

			gin.SetMode(gin.TestMode)
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set("user", &models.User{ID: ownerID})
			})
			router.POST("/audio/transcribe", h.TranscribeAudio)
			router.DELETE("/audio/transcriptions/:id", h.DeleteAudioTranscription)
			router.POST("/audio/transcriptions/:id/format", h.FormatAudioTranscript)

			// 1. Direct upload without S3 -> accepted, temp file exists, then DELETE removes it.
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			fw, err := mw.CreateFormFile("file", "memo.wav")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fw.Write([]byte("synthetic wav bytes")); err != nil {
				t.Fatal(err)
			}
			if err := mw.Close(); err != nil {
				t.Fatal(err)
			}

			req := httptest.NewRequest(http.MethodPost, "/audio/transcribe", &body)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("POST /audio/transcribe = %d %s", rec.Code, rec.Body.String())
			}

			if pool.wakes != 1 {
				t.Fatalf("accepted upload signalled workers %d times, want once", pool.wakes)
			}
			var created models.AudioTranscription
			if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := db.ExecContext(context.Background(), `DELETE FROM audio_transcriptions WHERE id = $1`, created.ID); err != nil {
					t.Error(err)
				}
				if _, err := db.ExecContext(context.Background(), `DELETE FROM background_jobs WHERE resource_id = $1`, created.ID); err != nil {
					t.Error(err)
				}
			})

			var tempPath string
			if err := db.GetContext(ctx, &tempPath, `
				SELECT payload->>'temp_file_path'
				FROM background_jobs
				WHERE job_type = 'audio_transcription' AND resource_id = $1::uuid`, created.ID); err != nil {
				t.Fatalf("query temp_file_path: %v", err)
			}
			if _, err := os.Stat(tempPath); err != nil {
				t.Fatalf("expected temp file %s to exist before delete: %v", tempPath, err)
			}

			delReq := httptest.NewRequest(http.MethodDelete, "/audio/transcriptions/"+created.ID, nil)
			delRec := httptest.NewRecorder()
			router.ServeHTTP(delRec, delReq)
			if delRec.Code != http.StatusOK {
				t.Fatalf("DELETE /audio/transcriptions/%s = %d %s", created.ID, delRec.Code, delRec.Body.String())
			}
			if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
				t.Fatalf("expected temp file %s to be cleaned after delete, stat err = %v", tempPath, err)
			}
		})
	}
}
