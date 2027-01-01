package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
)

// Item and collection chat run through the real handlers and database. The
// fake provider publishes a replacement while it is "thinking", which is when
// a real answer spends nearly all of its time (#151).
func TestChatRefusesAnswerWhenTranscriptIsReplacedMidAnswer(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL required")
	}
	t.Setenv("AUTOMATIC_AUDIO_ENRICHMENT_ENABLED", "false")
	gin.SetMode(gin.TestMode)
	db, err := database.NewWithSimpleProtocol(databaseURL, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.RunMigrations(filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	keyID := uuid.NewString()
	_, err = db.ExecContext(ctx, `INSERT INTO api_keys(id,key_hash,key_prefix,name) VALUES($1,$2,'test','Chat fence fixture')`, keyID, uuid.NewString())
	must(err)

	// publish runs one transcription attempt from claim to commit.
	publish := func(audioID, words string) error {
		lease := database.JobLease{Owner: "speech/" + uuid.NewString()}
		if err := db.QueryRowContext(ctx, `UPDATE background_jobs
			SET status='running', attempts=1, locked_by=$2, lease_expires_at=clock_timestamp()+INTERVAL '1 minute'
			WHERE resource_id=$1 AND job_type='audio_transcription' AND status='queued' RETURNING id,lease_token`,
			audioID, lease.Owner).Scan(&lease.JobID, &lease.Token); err != nil {
			return err
		}
		start, end := int64(0), int64(20_000)
		ok, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, lease, &models.AudioTranscription{
			ID: audioID, Duration: 20, TranscriptText: words, WordCount: len(strings.Fields(words)), Status: "completed",
			ProcessingStage: "completed", ProcessingProgress: 100, OmittedRanges: json.RawMessage(`[]`), FormattingStatus: "none",
		}, []models.MediaSegment{{StartMS: &start, EndMS: &end, Text: words}})
		if err == nil && !ok {
			err = fmt.Errorf("transcript was not published")
		}
		return err
	}
	replace := func(audioID, words string) error {
		_, ok, err := db.PrepareAudioRetranscriptionForActor(ctx,
			&models.AudioTranscription{ID: audioID, Status: "pending", ProcessingStage: "queued"}, nil, &keyID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("retry was not accepted")
		}
		return publish(audioID, words)
	}

	var duringAnswer func() error
	var prompts []string
	segmentID := regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)
	original := http.DefaultTransport
	http.DefaultTransport = pipelineTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() != "openrouter.ai" {
			return nil, fmt.Errorf("unexpected outbound host %s", r.URL.Hostname())
		}
		body, _ := io.ReadAll(r.Body)
		prompts = append(prompts, string(body))
		answer, _ := json.Marshal(fmt.Sprintf(`{"answer":"Answer %d","citations":[%q]}`, len(prompts), segmentID.FindString(string(body))))
		if duringAnswer != nil {
			hook := duringAnswer
			duringAnswer = nil
			if err := hook(); err != nil {
				t.Errorf("replace during answer: %v", err)
			}
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(
			fmt.Sprintf(`{"model":"fake/model","choices":[{"message":{"content":%s},"finish_reason":"stop"}]}`, answer)))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })

	h := &Handler{DB: db, Summarizer: summary.New("fake-key", "fake/model")}
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("api_key", &models.APIKey{ID: keyID}) })
	router.GET("/audio/transcriptions/:id/chat", h.GetAudioChat)
	router.POST("/audio/transcriptions/:id/chat", h.PostAudioChat)
	router.GET("/collections/:id/chat", h.GetCollectionChat)
	router.POST("/collections/:id/chat", h.PostCollectionChat)
	call := func(method, path, message string) (int, models.ChatResponse, models.ErrorResponse, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"message": message})
		request := httptest.NewRequest(method, path, strings.NewReader(string(body)))
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		var ok models.ChatResponse
		var failure models.ErrorResponse
		_ = json.Unmarshal(recorder.Body.Bytes(), &ok)
		_ = json.Unmarshal(recorder.Body.Bytes(), &failure)
		return recorder.Code, ok, failure, recorder.Body.String()
	}

	for _, kind := range []string{"item", "collection"} {
		t.Run(kind, func(t *testing.T) {
			var audioID string
			must(db.QueryRowContext(ctx, `INSERT INTO audio_transcriptions(filename,original_name,status,api_key_id)
				VALUES($1,'Launch call.m4a','pending',$2) RETURNING id`, uuid.NewString(), keyID).Scan(&audioID))
			t.Cleanup(func() {
				cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
				defer done()
				for _, query := range []string{
					`DELETE FROM background_jobs WHERE resource_id=$1`,
					`DELETE FROM audio_transcriptions WHERE id=$1`,
				} {
					if _, err := db.ExecContext(cleanup, query, audioID); err != nil {
						t.Errorf("clean up chat fixture: %v", err)
					}
				}
			})
			must(publish(audioID, "We ship on Monday. Ana owns the launch."))
			path := "/audio/transcriptions/" + audioID + "/chat"
			if kind == "collection" {
				var collectionID string
				must(db.QueryRowContext(ctx, `INSERT INTO collections(name,api_key_id) VALUES('Launch',$1) RETURNING id`, keyID).Scan(&collectionID))
				_, err := db.ExecContext(ctx, `INSERT INTO collection_items(collection_id,item_type,item_id) VALUES($1,'audio',$2)`, collectionID, audioID)
				must(err)
				path = "/collections/" + collectionID + "/chat"
			}

			prompts = nil
			if code, _, _, body := call(http.MethodPost, path, "When do we ship, take one?"); code != http.StatusOK {
				t.Fatalf("first answer: %d %s", code, body)
			}
			// A client that predates the field must see the same shape as before.
			if _, _, _, body := call(http.MethodGet, path, ""); strings.Contains(body, "superseded_messages") {
				t.Fatalf("empty field was sent: %s", body)
			}

			duringAnswer = func() error { return replace(audioID, "We ship on Friday. Ana owns the launch.") }
			code, _, failure, body := call(http.MethodPost, path, "When do we ship, take two?")
			if code != http.StatusConflict || failure.Error != "source_changed" || !strings.Contains(failure.Message, "Ask again") {
				t.Fatalf("late answer: %d %s", code, body)
			}
			_, saved, _, body := call(http.MethodGet, path, "")
			if len(saved.Messages) != 0 || len(saved.SupersededMessages) != 2 || strings.Contains(body, "take two") {
				t.Fatalf("conversation after replacement: %s", body)
			}

			if code, _, _, body := call(http.MethodPost, path, "When do we ship, take three?"); code != http.StatusOK {
				t.Fatalf("asking again: %d %s", code, body)
			}
			last := prompts[len(prompts)-1]
			if !strings.Contains(last, "We ship on Friday") || strings.Contains(last, "Monday") ||
				strings.Contains(last, "take one") || strings.Contains(last, "Answer 1") {
				t.Fatalf("new question was sent with replaced context: %s", last)
			}
			_, saved, _, body = call(http.MethodGet, path, "")
			if len(saved.Messages) != 2 || len(saved.SupersededMessages) != 2 {
				t.Fatalf("conversation after asking again: %s", body)
			}

			// A replacement that lands before the provider is called refuses
			// the question without paying for an answer.
			sent := len(prompts)
			sources := database.ChatSources{audioID: 1}
			guarded := h.guardChatSources(ctx, sources)
			_, err := h.Summarizer.ChatEvidence(guarded, "recording", []summary.EvidenceSegment{{ID: "one", Text: "We ship on Monday."}},
				[]summary.ChatMessage{{Role: "user", Content: "When?"}}, "")
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			if !writeChatSourceChanged(c, kind, err) || len(prompts) != sent {
				t.Fatalf("replaced source reached the provider: %v, %d calls", err, len(prompts)-sent)
			}
		})
	}
	// Chat sessions and collections belong to the key.
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		for _, query := range []string{
			`DELETE FROM transcript_chat_sessions WHERE api_key_id=$1`, `DELETE FROM collections WHERE api_key_id=$1`, `DELETE FROM api_keys WHERE id=$1`,
		} {
			if _, err := db.ExecContext(cleanup, query, keyID); err != nil {
				t.Errorf("clean up chat key: %v", err)
			}
		}
	})
}
