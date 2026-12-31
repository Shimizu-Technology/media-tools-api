package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/worker"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func TestLocalAudioRetryLifecyclePostgres(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping local audio retry PostgreSQL regression test")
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
			otherID := uuid.NewString()
			for _, u := range []string{ownerID, otherID} {
				if _, err := db.ExecContext(ctx, `INSERT INTO users(id, email, password_hash) VALUES($1, $2, 'unused')`, u, u+"@example.invalid"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if _, err := db.ExecContext(context.Background(), `DELETE FROM users WHERE id = $1`, u); err != nil {
						t.Error(err)
					}
				})
			}

			// Pool with db=nil has no enqueueBackgroundJob; only Wake is safe.
			pool := worker.NewPool(1, 1, nil, nil, nil)
			t.Cleanup(pool.Stop)
			h := &Handler{
				DB:               db,
				Worker:           pool,
				AudioTranscriber: audio.NewTranscriber("synthetic-key"),
				AudioStorage:     nil, // S3 disabled
			}

			gin.SetMode(gin.TestMode)
			newRouterForUser := func(userID string) *gin.Engine {
				r := gin.New()
				r.Use(func(c *gin.Context) {
					c.Set("user", &models.User{ID: userID})
				})
				r.Use(h.UsageGuard())
				r.POST("/api/v1/audio/transcribe", h.TranscribeAudio)
				r.POST("/api/v1/audio/transcriptions/:id/cancel", h.CancelAudioTranscription)
				r.POST("/api/v1/audio/transcriptions/:id/retry", h.RetryAudioTranscription)
				r.DELETE("/api/v1/audio/transcriptions/:id", h.DeleteAudioTranscription)
				return r
			}

			ownerRouter := newRouterForUser(ownerID)
			otherRouter := newRouterForUser(otherID)

			uploadLocal := func(t *testing.T, name string) (models.AudioTranscription, string) {
				t.Helper()
				var body bytes.Buffer
				mw := multipart.NewWriter(&body)
				fw, err := mw.CreateFormFile("file", name)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := fw.Write([]byte("synthetic wav bytes")); err != nil {
					t.Fatal(err)
				}
				if err := mw.Close(); err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, "/api/v1/audio/transcribe", &body)
				req.Header.Set("Content-Type", mw.FormDataContentType())
				rec := httptest.NewRecorder()
				ownerRouter.ServeHTTP(rec, req)
				if rec.Code != http.StatusAccepted {
					t.Fatalf("POST /api/v1/audio/transcribe = %d %s", rec.Code, rec.Body.String())
				}
				var created models.AudioTranscription
				if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if _, err := db.ExecContext(context.Background(), `DELETE FROM background_jobs WHERE resource_id = $1`, created.ID); err != nil {
						t.Error(err)
					}
					if _, err := db.ExecContext(context.Background(), `DELETE FROM audio_transcriptions WHERE id = $1`, created.ID); err != nil {
						t.Error(err)
					}
				})
				var tempPath string
				if err := db.GetContext(ctx, &tempPath, `
					SELECT payload->>'temp_file_path'
					FROM background_jobs
					WHERE job_type = 'audio_transcription' AND resource_id = $1::uuid AND status = 'queued'`, created.ID); err != nil {
					t.Fatalf("query initial temp_file_path: %v", err)
				}
				t.Cleanup(func() { _ = os.Remove(tempPath) })
				return created, tempPath
			}

			// 1. Direct upload (202) -> Stop -> wrong actor retry rejected -> owner explicit retry -> durable job/path -> earlier results preserved -> Delete cleans up.
			created, tempPath := uploadLocal(t, "local-retry.wav")
			if _, err := os.Stat(tempPath); err != nil {
				t.Fatalf("expected temp file %s after upload: %v", tempPath, err)
			}

			// Seed prior results under a real live claim, then Stop must
			// preserve both those results and the accepted local source.
			tx, err := db.BeginTxx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var token string
			if err := tx.GetContext(ctx, &token, `UPDATE background_jobs SET status='running', lease_token=gen_random_uuid(),
				attempts=1, locked_by='local-fixture', lease_expires_at=NOW()+INTERVAL '1 minute'
				WHERE job_type='audio_transcription' AND resource_id=$1 AND status='queued'
				RETURNING lease_token`, created.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `SELECT set_config('app.job_lease_token',$1,true)`, token); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE audio_transcriptions
				SET transcript_text = 'Earlier usable transcript',
				    summary_text = 'Earlier usable summary'
				WHERE id = $1::uuid`, created.ID); err != nil {
				t.Fatal(err)
			}

			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}

			// Stop retains accepted local source.
			stopRec := httptest.NewRecorder()
			ownerRouter.ServeHTTP(stopRec, httptest.NewRequest(http.MethodPost, "/api/v1/audio/transcriptions/"+created.ID+"/cancel", nil))
			if stopRec.Code != http.StatusOK {
				t.Fatalf("POST cancel = %d %s", stopRec.Code, stopRec.Body.String())
			}
			if _, err := os.Stat(tempPath); err != nil {
				t.Fatalf("Stop removed local source %s: %v", tempPath, err)
			}

			// Wrong actor cannot retry.
			wrongRec := httptest.NewRecorder()
			otherRouter.ServeHTTP(wrongRec, httptest.NewRequest(http.MethodPost, "/api/v1/audio/transcriptions/"+created.ID+"/retry", nil))
			if wrongRec.Code != http.StatusNotFound {
				t.Fatalf("wrong actor retry = %d %s, want 404", wrongRec.Code, wrongRec.Body.String())
			}
			var activeCount int
			if err := db.GetContext(ctx, &activeCount, `
				SELECT COUNT(*) FROM background_jobs
				WHERE resource_id = $1::uuid AND status IN ('queued', 'running')`, created.ID); err != nil {
				t.Fatal(err)
			}
			if activeCount != 0 {
				t.Fatalf("wrong actor created %d active jobs", activeCount)
			}

			// Owner explicit retry (sending an untrusted client path in the body must be ignored).
			retryReq := httptest.NewRequest(
				http.MethodPost,
				"/api/v1/audio/transcriptions/"+created.ID+"/retry",
				strings.NewReader(`{"temp_file_path":"/etc/passwd"}`),
			)
			retryReq.Header.Set("Content-Type", "application/json")
			retryRec := httptest.NewRecorder()
			ownerRouter.ServeHTTP(retryRec, retryReq)
			if retryRec.Code != http.StatusAccepted {
				t.Fatalf("owner explicit local retry = %d %s, want 202", retryRec.Code, retryRec.Body.String())
			}
			if strings.Contains(retryRec.Body.String(), tempPath) {
				t.Fatalf("retry response must not expose internal temp_file_path: %s", retryRec.Body.String())
			}

			// Verify durable queued job carries the exact trusted server-generated temp_file_path.
			var retryPayload struct {
				AudioID      string `db:"audio_id"`
				TempFilePath string `db:"temp_file_path"`
				AudioS3Key   string `db:"audio_s3_key"`
				OriginalName string `db:"original_name"`
			}
			if err := db.GetContext(ctx, &retryPayload, `
				SELECT COALESCE(payload->>'audio_id', '') AS audio_id,
				       COALESCE(payload->>'temp_file_path', '') AS temp_file_path,
				       COALESCE(payload->>'audio_s3_key', '') AS audio_s3_key,
				       COALESCE(payload->>'original_name', '') AS original_name
				FROM background_jobs
				WHERE job_type = 'audio_transcription'
				  AND resource_id = $1::uuid
				  AND status = 'queued'`, created.ID); err != nil {
				t.Fatalf("query retry background_jobs payload: %v", err)
			}
			if retryPayload.AudioID != created.ID || retryPayload.TempFilePath != tempPath || retryPayload.AudioS3Key != "" || retryPayload.OriginalName != created.OriginalName {
				t.Fatalf("unexpected durable retry payload: %+v", retryPayload)
			}

			// Earlier usable results must survive explicit retry.
			var kept struct {
				TranscriptText string `db:"transcript_text"`
				SummaryText    string `db:"summary_text"`
			}
			if err := db.GetContext(ctx, &kept, `
				SELECT transcript_text, summary_text
				FROM audio_transcriptions
				WHERE id = $1::uuid`, created.ID); err != nil {
				t.Fatal(err)
			}
			if kept.TranscriptText != "Earlier usable transcript" || kept.SummaryText != "Earlier usable summary" {
				t.Fatalf("earlier results were not preserved: %+v", kept)
			}

			// Duplicate retry while pending must be rejected with 409.
			dupRec := httptest.NewRecorder()
			ownerRouter.ServeHTTP(dupRec, httptest.NewRequest(http.MethodPost, "/api/v1/audio/transcriptions/"+created.ID+"/retry", nil))
			if dupRec.Code != http.StatusConflict {
				t.Fatalf("duplicate retry while pending = %d %s, want 409", dupRec.Code, dupRec.Body.String())
			}

			// Delete overrides queued retry and cleans up the trusted local temp file.
			delRec := httptest.NewRecorder()
			ownerRouter.ServeHTTP(delRec, httptest.NewRequest(http.MethodDelete, "/api/v1/audio/transcriptions/"+created.ID, nil))
			if delRec.Code != http.StatusOK {
				t.Fatalf("DELETE = %d %s, want 200", delRec.Code, delRec.Body.String())
			}
			if _, err := os.Stat(tempPath); !os.IsNotExist(err) {
				t.Fatalf("expected temp file %s removed on delete, stat err = %v", tempPath, err)
			}
			afterDelRec := httptest.NewRecorder()
			ownerRouter.ServeHTTP(afterDelRec, httptest.NewRequest(http.MethodPost, "/api/v1/audio/transcriptions/"+created.ID+"/retry", nil))
			if afterDelRec.Code != http.StatusNotFound {
				t.Fatalf("retry after delete = %d %s, want 404", afterDelRec.Code, afterDelRec.Body.String())
			}

			// 2. Missing local source file -> 400 storage_unavailable, no job queued.
			missingItem, missingPath := uploadLocal(t, "missing-local.wav")
			stopMissing := httptest.NewRecorder()
			ownerRouter.ServeHTTP(stopMissing, httptest.NewRequest(http.MethodPost, "/api/v1/audio/transcriptions/"+missingItem.ID+"/cancel", nil))
			if stopMissing.Code != http.StatusOK {
				t.Fatalf("cancel missing fixture = %d %s", stopMissing.Code, stopMissing.Body.String())
			}
			if err := os.Remove(missingPath); err != nil {
				t.Fatal(err)
			}
			missingRetry := httptest.NewRecorder()
			ownerRouter.ServeHTTP(missingRetry, httptest.NewRequest(http.MethodPost, "/api/v1/audio/transcriptions/"+missingItem.ID+"/retry", nil))
			if missingRetry.Code != http.StatusBadRequest || !strings.Contains(missingRetry.Body.String(), "storage_unavailable") {
				t.Fatalf("missing source retry = %d %s, want 400 storage_unavailable", missingRetry.Code, missingRetry.Body.String())
			}
			if err := db.GetContext(ctx, &activeCount, `
				SELECT COUNT(*) FROM background_jobs
				WHERE resource_id = $1::uuid AND status IN ('queued', 'running')`, missingItem.ID); err != nil {
				t.Fatal(err)
			}
			if activeCount != 0 {
				t.Fatalf("missing source retry created %d active jobs", activeCount)
			}

			// 3. Untrusted symlink replacing local source -> 400 storage_unavailable, no job queued.
			symlinkItem, symlinkPath := uploadLocal(t, "symlink-local.wav")
			stopSym := httptest.NewRecorder()
			ownerRouter.ServeHTTP(stopSym, httptest.NewRequest(http.MethodPost, "/api/v1/audio/transcriptions/"+symlinkItem.ID+"/cancel", nil))
			if stopSym.Code != http.StatusOK {
				t.Fatalf("cancel symlink fixture = %d %s", stopSym.Code, stopSym.Body.String())
			}
			outside := filepath.Join(t.TempDir(), "outside.wav")
			if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(symlinkPath); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, symlinkPath); err != nil {
				t.Fatal(err)
			}
			symRetry := httptest.NewRecorder()
			ownerRouter.ServeHTTP(symRetry, httptest.NewRequest(http.MethodPost, "/api/v1/audio/transcriptions/"+symlinkItem.ID+"/retry", nil))
			if symRetry.Code != http.StatusBadRequest || !strings.Contains(symRetry.Body.String(), "storage_unavailable") {
				t.Fatalf("symlink retry = %d %s, want 400 storage_unavailable", symRetry.Code, symRetry.Body.String())
			}

			// 4. S3-keyed recording with S3 disabled still fails with 400 storage_unavailable.
			s3Item := &models.AudioTranscription{
				Filename:      uuid.NewString() + ".wav",
				OriginalName:  "S3Backed.wav",
				Status:        "failed",
				AudioS3Key:    "audio/test-key.wav",
				AudioS3Status: "uploaded",
				ContentType:   models.ContentGeneral,
				UserID:        &ownerID,
			}
			if err := db.CreateAudioTranscription(ctx, s3Item); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := db.ExecContext(context.Background(), `DELETE FROM background_jobs WHERE resource_id = $1`, s3Item.ID); err != nil {
					t.Error(err)
				}
				if _, err := db.ExecContext(context.Background(), `DELETE FROM audio_transcriptions WHERE id = $1`, s3Item.ID); err != nil {
					t.Error(err)
				}
			})
			s3Retry := httptest.NewRecorder()
			ownerRouter.ServeHTTP(s3Retry, httptest.NewRequest(http.MethodPost, "/api/v1/audio/transcriptions/"+s3Item.ID+"/retry", nil))
			if s3Retry.Code != http.StatusBadRequest || !strings.Contains(s3Retry.Body.String(), "storage_unavailable") {
				t.Fatalf("S3-keyed retry with S3 disabled = %d %s, want 400 storage_unavailable", s3Retry.Code, s3Retry.Body.String())
			}

			// 5. Monthly transcription quota policy still blocks local retry when exhausted.
			quotaItem, _ := uploadLocal(t, "quota-local.wav")
			stopQuota := httptest.NewRecorder()
			ownerRouter.ServeHTTP(stopQuota, httptest.NewRequest(http.MethodPost, "/api/v1/audio/transcriptions/"+quotaItem.ID+"/cancel", nil))
			if stopQuota.Code != http.StatusOK {
				t.Fatalf("cancel quota fixture = %d %s", stopQuota.Code, stopQuota.Body.String())
			}
			month := time.Now().UTC().Format("2006-01") + "-01"
			if _, err := db.ExecContext(ctx, `
				INSERT INTO account_usage_policies (user_id, transcription_limit_seconds, ai_request_limit, exempt)
				VALUES ($1::uuid, 60, 10, false)
				ON CONFLICT (user_id) DO UPDATE
				SET transcription_limit_seconds = 60, exempt = false`, ownerID); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `
				INSERT INTO account_monthly_usage (user_id, month, transcription_seconds, ai_requests)
				VALUES ($1::uuid, $2::date, 60, 0)
				ON CONFLICT (user_id, month) DO UPDATE
				SET transcription_seconds = 60`, ownerID, month); err != nil {
				t.Fatal(err)
			}
			quotaRetry := httptest.NewRecorder()
			ownerRouter.ServeHTTP(quotaRetry, httptest.NewRequest(http.MethodPost, "/api/v1/audio/transcriptions/"+quotaItem.ID+"/retry", nil))
			if quotaRetry.Code != http.StatusPaymentRequired || !strings.Contains(quotaRetry.Body.String(), "monthly_transcription_cap") {
				t.Fatalf("exhausted quota local retry = %d %s, want 402 monthly_transcription_cap", quotaRetry.Code, quotaRetry.Body.String())
			}
		})
	}
}
