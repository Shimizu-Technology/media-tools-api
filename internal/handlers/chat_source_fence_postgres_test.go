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
	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard/guardtest"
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
	// Each test takes its own t and deadline, so a failure stops and names the
	// right one, and a slow test does not use up the time of the next.
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	deadline := func(t *testing.T) context.Context {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		t.Cleanup(cancel)
		return ctx
	}
	keyID := uuid.NewString()
	_, err = db.ExecContext(deadline(t), `INSERT INTO api_keys(id,key_hash,key_prefix,name) VALUES($1,$2,'test','Chat fence fixture')`, keyID, uuid.NewString())
	must(t, err)

	// publish runs one transcription attempt from claim to commit.
	publish := func(ctx context.Context, audioID, words string) error {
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
	replace := func(ctx context.Context, audioID, words string) error {
		_, ok, err := db.PrepareAudioRetranscriptionForActor(ctx,
			&models.AudioTranscription{ID: audioID, Status: "pending", ProcessingStage: "queued"}, nil, &keyID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("retry was not accepted")
		}
		return publish(ctx, audioID, words)
	}

	var duringAnswer, duringFallback func() error
	var prompts, hosts []string
	openRouterDown, creditsGone := false, false
	segmentID := regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)
	original := http.DefaultTransport
	http.DefaultTransport = pipelineTransport(func(r *http.Request) (*http.Response, error) {
		host := r.URL.Hostname()
		if host != "openrouter.ai" && host != "api.openai.com" {
			return nil, fmt.Errorf("unexpected outbound host %s", host)
		}
		hosts = append(hosts, host)
		body, _ := io.ReadAll(r.Body)
		prompts = append(prompts, string(body))
		answer, _ := json.Marshal(fmt.Sprintf(`{"answer":"Answer %d","citations":[%q]}`, len(prompts), segmentID.FindString(string(body))))
		if host == "api.openai.com" && duringFallback != nil {
			duringAnswer, duringFallback = duringFallback, nil
		}
		if duringAnswer != nil {
			hook := duringAnswer
			duringAnswer = nil
			if err := hook(); err != nil {
				t.Errorf("replace during answer: %v", err)
			}
		}
		if creditsGone {
			status, refusal := http.StatusPaymentRequired, `{"error":{"code":402,"message":"Add credits at https://openrouter.ai/settings/credits"}}`
			if host == "api.openai.com" {
				status, refusal = http.StatusTooManyRequests, `{"error":{"message":"Add credits at https://platform.openai.com/settings/organization/billing/.","type":"insufficient_quota","code":"credit_balance_exhausted"}}`
			}
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(refusal))}, nil
		}
		if openRouterDown && host == "openrouter.ai" {
			return &http.Response{StatusCode: 503, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"message":"overloaded"}}`))}, nil
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(
			fmt.Sprintf(`{"model":"fake/model","choices":[{"message":{"content":%s},"finish_reason":"stop"}]}`, answer)))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })

	h := &Handler{DB: db, Summarizer: summary.New("fake-key", "fake/model")}
	// Requests come from the key, which has no account to charge, unless a
	// test signs someone in.
	signedIn := ""
	var beforeDispatch func(context.Context) error
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if beforeDispatch != nil {
			// An outer guard runs just before the handler's own one.
			c.Request = c.Request.WithContext(modelpolicy.WithDispatchGuard(c.Request.Context(), beforeDispatch))
		}
		if signedIn != "" {
			c.Set("user", &models.User{ID: signedIn})
			return
		}
		c.Set("api_key", &models.APIKey{ID: keyID})
	})
	router.GET("/audio/transcriptions/:id/chat", h.GetAudioChat)
	router.POST("/audio/transcriptions/:id/chat", h.PostAudioChat)
	router.DELETE("/audio/transcriptions/:id", h.DeleteAudioTranscription)
	router.POST("/transcripts/:id/chat", h.PostTranscriptChat)
	router.GET("/pdf/extractions/:id/chat", h.GetPDFChat)
	router.POST("/pdf/extractions/:id/chat", h.PostPDFChat)
	router.DELETE("/pdf/extractions/:id", h.DeletePDFExtraction)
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

	recording := func(t *testing.T) string {
		t.Helper()
		ctx := deadline(t)
		var audioID string
		must(t, db.QueryRowContext(ctx, `INSERT INTO audio_transcriptions(filename,original_name,status,api_key_id)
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
		must(t, publish(ctx, audioID, "We ship on Monday. Ana owns the launch."))
		return audioID
	}
	collect := func(t *testing.T, audioIDs ...string) string {
		t.Helper()
		ctx := deadline(t)
		var collectionID string
		must(t, db.QueryRowContext(ctx, `INSERT INTO collections(name,api_key_id) VALUES('Launch',$1) RETURNING id`, keyID).Scan(&collectionID))
		for _, audioID := range audioIDs {
			_, err := db.ExecContext(ctx, `INSERT INTO collection_items(collection_id,item_type,item_id) VALUES($1,'audio',$2)`, collectionID, audioID)
			must(t, err)
		}
		return collectionID
	}

	for _, kind := range []string{"item", "collection"} {
		t.Run(kind, func(t *testing.T) {
			ctx := deadline(t)
			audioID := recording(t)
			path := "/audio/transcriptions/" + audioID + "/chat"
			if kind == "collection" {
				path = "/collections/" + collect(t, audioID) + "/chat"
			}

			prompts = nil
			if code, _, _, body := call(http.MethodPost, path, "When do we ship, take one?"); code != http.StatusOK {
				t.Fatalf("first answer: %d %s", code, body)
			}
			// A client that predates the field must see the same shape as before.
			if _, _, _, body := call(http.MethodGet, path, ""); strings.Contains(body, "superseded_messages") {
				t.Fatalf("empty field was sent: %s", body)
			}

			duringAnswer = func() error { return replace(ctx, audioID, "We ship on Friday. Ana owns the launch.") }
			code, _, failure, body := call(http.MethodPost, path, "When do we ship, take two?")
			if code != http.StatusConflict || failure.Error != "source_changed" || !strings.Contains(failure.Message, "Ask again") ||
				strings.Contains(failure.Message, "changed or deleted") != (kind == "collection") {
				t.Fatalf("late answer: %d %s", code, body)
			}
			_, saved, _, body := call(http.MethodGet, path, "")
			// The earlier turn is kept and set aside, and the refused one is
			// not saved.
			if len(saved.Messages) != 0 || len(saved.SupersededMessages) != 2 ||
				saved.SupersededMessages[0].Content != "When do we ship, take one?" || strings.Contains(body, "take two") {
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
			_, err := h.Summarizer.ChatEvidence(guarded, "recording", []summary.EvidenceSegment{{ID: "one", Text: "We ship on Monday."}}, false,
				[]summary.ChatMessage{{Role: "user", Content: "When?"}}, "")
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			if !writeChatSourceChanged(c, kind, err) || len(prompts) != sent {
				t.Fatalf("replaced source reached the provider: %v, %d calls", err, len(prompts)-sent)
			}
		})
	}
	// askAcross locks the chat table, so a question stops after it has read
	// the recording's title or the collection's contents and before it loads
	// the conversation. That gap is where a replacement used to go unnoticed.
	askAcross := func(t *testing.T, path, message string, inTheGap func()) (int, models.ErrorResponse, string) {
		t.Helper()
		ctx := deadline(t)
		gate, err := db.BeginTxx(ctx, nil)
		must(t, err)
		defer gate.Rollback()
		var pid int
		must(t, gate.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid))
		_, err = gate.ExecContext(ctx, `LOCK TABLE transcript_chat_sessions IN ACCESS EXCLUSIVE MODE`)
		must(t, err)
		type reply struct {
			code    int
			failure models.ErrorResponse
			body    string
		}
		done := make(chan reply, 1)
		go func() {
			request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(fmt.Sprintf(`{"message":%q}`, message)))
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			got := reply{code: recorder.Code, body: recorder.Body.String()}
			_ = json.Unmarshal(recorder.Body.Bytes(), &got.failure)
			done <- got
		}()
		for waiting := false; !waiting; {
			must(t, db.GetContext(ctx, &waiting, `SELECT EXISTS(SELECT FROM pg_stat_activity
				WHERE datname=current_database() AND $1::integer=ANY(pg_blocking_pids(pid)))`, pid))
			select {
			case got := <-done:
				t.Fatalf("question finished before the gap: %d %s", got.code, got.body)
			case <-time.After(5 * time.Millisecond):
			}
		}
		inTheGap()
		must(t, gate.Rollback())
		got := <-done
		return got.code, got.failure, got.body
	}
	refused := func(t *testing.T, path string, code int, failure models.ErrorResponse, body string) {
		t.Helper()
		if code != http.StatusConflict || failure.Error != "source_changed" {
			t.Errorf("answer built on replaced words: %d %s", code, body)
		}
		if _, saved, _, body := call(http.MethodGet, path, ""); len(saved.Messages)+len(saved.SupersededMessages) != 0 {
			t.Errorf("refused answer was saved: %s", body)
		}
	}

	t.Run("replaced between reading the title and the conversation", func(t *testing.T) {
		ctx := deadline(t)
		for _, kind := range []string{"item", "collection"} {
			audioID := recording(t)
			_, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET original_name='Monday launch' WHERE id=$1`, audioID)
			must(t, err)
			path := "/audio/transcriptions/" + audioID + "/chat"
			if kind == "collection" {
				path = "/collections/" + collect(t, audioID) + "/chat"
			}
			prompts = nil
			code, failure, body := askAcross(t, path, "When do we ship?", func() {
				must(t, replace(ctx, audioID, "We ship on Friday. Ana owns the launch."))
			})
			refused(t, path, code, failure, body)
			if len(prompts) != 0 {
				t.Errorf("%s: provider was asked with the replaced title: %s", kind, prompts[0])
			}
		}
	})

	t.Run("left the collection in the gap and was replaced mid-answer", func(t *testing.T) {
		ctx := deadline(t)
		leaving, staying := recording(t), recording(t)
		_, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET original_name='Board call.m4a' WHERE id=$1`, leaving)
		must(t, err)
		collectionID := collect(t, leaving, staying)
		path := "/collections/" + collectionID + "/chat"
		prompts = nil
		duringAnswer = func() error { return replace(ctx, leaving, "We ship on Friday. Ana owns the launch.") }
		code, failure, body := askAcross(t, path, "When do we ship?", func() {
			_, err := db.ExecContext(ctx, `DELETE FROM collection_items WHERE collection_id=$1 AND item_id=$2`, collectionID, leaving)
			must(t, err)
		})
		if len(prompts) != 1 || !strings.Contains(prompts[0], "Board call.m4a") {
			t.Fatalf("the question did not use the recording that left: %v", prompts)
		}
		refused(t, path, code, failure, body)
	})

	t.Run("deleted after it was replaced", func(t *testing.T) {
		ctx := deadline(t)
		doomed, other := recording(t), recording(t)
		path := "/collections/" + collect(t, doomed, other) + "/chat"
		if code, _, _, body := call(http.MethodPost, path, "When do we ship, take one?"); code != http.StatusOK {
			t.Fatalf("first answer: %d %s", code, body)
		}
		first := fmt.Sprintf("Answer %d", len(prompts))
		must(t, replace(ctx, doomed, "We ship on Friday. Ana owns the launch."))
		must(t, db.DeleteAudioTranscriptionForActor(ctx, doomed, nil, &keyID))
		if _, saved, _, body := call(http.MethodGet, path, ""); len(saved.Messages) != 0 || len(saved.SupersededMessages) != 2 {
			t.Fatalf("conversation after deletion: %s", body)
		}
		code, _, _, body := call(http.MethodPost, path, "Who owns the launch?")
		last := prompts[len(prompts)-1]
		if code != http.StatusOK || strings.Contains(last, "take one") || strings.Contains(last, first) {
			t.Fatalf("replaced answer was sent to the model again: %d %s\n%s", code, body, last)
		}
	})

	// An instance from before this release keeps answering during a deploy. Its
	// answers have no record, and the next question must not build on them.
	t.Run("collection answer saved by an old instance", func(t *testing.T) {
		ctx := deadline(t)
		kept, other := recording(t), recording(t)
		collectionID := collect(t, kept, other)
		path := "/collections/" + collectionID + "/chat"
		if code, _, _, body := call(http.MethodPost, path, "Who owns the launch?"); code != http.StatusOK {
			t.Fatalf("first answer: %d %s", code, body)
		}
		recorded := fmt.Sprintf("Answer %d", len(prompts))
		for role, content := range map[string]string{"user": "Old instance question", "assistant": "Old instance answer"} {
			_, err := db.ExecContext(ctx, `INSERT INTO transcript_chat_messages(session_id,role,content,citations)
				SELECT id,$2,$3,'[]' FROM transcript_chat_sessions WHERE item_type='collection' AND item_id=$1`, collectionID, role, content)
			must(t, err)
		}
		_, saved, _, body := call(http.MethodGet, path, "")
		if len(saved.Messages) != 2 || len(saved.SupersededMessages) != 2 ||
			strings.Count(body, `"source_untracked":true`) != 2 || strings.Contains(body, "answer_id") || strings.Contains(body, "source_revision") {
			t.Fatalf("conversation with an old instance's answer: %s", body)
		}
		code, _, _, body := call(http.MethodPost, path, "When do we ship?")
		last := prompts[len(prompts)-1]
		if code != http.StatusOK || strings.Contains(last, "Old instance") || !strings.Contains(last, recorded) {
			t.Fatalf("history sent to the model: %d %s\n%s", code, body, last)
		}
	})

	// Deleting is one request and the answer is another (#191).
	t.Run("item deleted mid-answer", func(t *testing.T) {
		ctx := deadline(t)
		pdf := &models.PDFExtraction{Filename: uuid.NewString(), OriginalName: "Plan.pdf", PageCount: 1,
			TextContent: "Ana owns the launch.", WordCount: 4, Status: "completed", APIKeyID: &keyID}
		page := 1
		must(t, db.CreatePDFExtractionWithSegments(ctx, pdf, []models.MediaSegment{{PageNumber: &page, Text: pdf.TextContent}}))
		for _, item := range []struct {
			kind, id, path string
			code           int
			reason         string
		}{
			{"audio", recording(t), "/audio/transcriptions/", http.StatusConflict, "source_changed"},
			{"pdf", pdf.ID, "/pdf/extractions/", http.StatusNotFound, "not_found"},
		} {
			path := item.path + item.id
			if code, _, _, body := call(http.MethodPost, path+"/chat", "Who owns the launch?"); code != http.StatusOK {
				t.Fatalf("%s first answer: %d %s", item.kind, code, body)
			}
			duringAnswer = func() error {
				if code, _, _, body := call(http.MethodDelete, path, ""); code != http.StatusOK {
					return fmt.Errorf("delete %s: %d %s", item.kind, code, body)
				}
				return nil
			}
			code, _, failure, body := call(http.MethodPost, path+"/chat", "Who owns it now?")
			if code != item.code || failure.Error != item.reason {
				t.Errorf("%s late answer: %d %s", item.kind, code, body)
			}
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				if code, _, _, body := call(method, path+"/chat", "Who owns it?"); code != http.StatusNotFound {
					t.Errorf("%s %s after the delete: %d %s", item.kind, method, code, body)
				}
			}
			var left int
			must(t, db.GetContext(ctx, &left, `SELECT count(*) FROM transcript_chat_sessions WHERE item_type=$1 AND item_id=$2`, item.kind, item.id))
			if left != 0 {
				t.Errorf("%s keeps %d conversations", item.kind, left)
			}
		}
	})

	t.Run("collection of PDFs only", func(t *testing.T) {
		ctx := deadline(t)
		pdf := &models.PDFExtraction{Filename: uuid.NewString(), OriginalName: "Plan.pdf", PageCount: 1,
			TextContent: "Ana owns the launch.", WordCount: 4, Status: "completed", APIKeyID: &keyID}
		page := 1
		must(t, db.CreatePDFExtractionWithSegments(ctx, pdf, []models.MediaSegment{{PageNumber: &page, Text: pdf.TextContent}}))
		t.Cleanup(func() {
			if _, err := db.ExecContext(context.Background(), `DELETE FROM pdf_extractions WHERE id=$1`, pdf.ID); err != nil {
				t.Errorf("clean up PDF: %v", err)
			}
		})
		collectionID := collect(t)
		_, err := db.ExecContext(ctx, `INSERT INTO collection_items(collection_id,item_type,item_id) VALUES($1,'pdf',$2)`, collectionID, pdf.ID)
		must(t, err)
		path := "/collections/" + collectionID + "/chat"
		for _, method := range []string{http.MethodPost, http.MethodGet} {
			code, got, _, body := call(method, path, "Who owns the launch?")
			if code != http.StatusOK || len(got.Messages) != 2 || string(got.Messages[0].Citations) != "[]" ||
				strings.Contains(body, "answer_id") || strings.Contains(body, "source_revision") {
				t.Errorf("%s exposes the source record: %d %s", method, code, body)
			}
		}
	})

	// With OpenRouter down, the same question goes to OpenAI directly.
	t.Run("direct OpenAI fallback", func(t *testing.T) {
		ctx := deadline(t)
		h.Summarizer = summary.New("fake-key", "fake/model").WithOpenAIFallback("fake-key", "fake-fallback")
		openRouterDown = true
		t.Cleanup(func() { openRouterDown = false })
		ask := func(audioID string) (string, int, models.ErrorResponse, string) {
			path := "/audio/transcriptions/" + audioID + "/chat"
			hosts = nil
			code, _, failure, body := call(http.MethodPost, path, "When do we ship?")
			return path, code, failure, body
		}

		if _, code, _, body := ask(recording(t)); code != http.StatusOK || strings.Join(hosts, ",") != "openrouter.ai,api.openai.com" {
			t.Fatalf("fallback did not answer: %d %s via %v", code, body, hosts)
		}

		// Replaced while OpenRouter was failing: OpenAI is never asked.
		first := recording(t)
		duringAnswer = func() error { return replace(ctx, first, "We ship on Friday. Ana owns the launch.") }
		path, code, failure, body := ask(first)
		refused(t, path, code, failure, body)
		if strings.Join(hosts, ",") != "openrouter.ai" {
			t.Errorf("replaced words were sent to the fallback: %v", hosts)
		}

		// Replaced while OpenAI was answering: the answer is not saved.
		second := recording(t)
		duringFallback = func() error { return replace(ctx, second, "We ship on Friday. Ana owns the launch.") }
		path, code, failure, body = ask(second)
		refused(t, path, code, failure, body)
		if strings.Join(hosts, ",") != "openrouter.ai,api.openai.com" {
			t.Errorf("fallback was not reached: %v", hosts)
		}
	})

	// ownedChat signs in a new account that owns one recording.
	ownedChat := func(t *testing.T, kind string) (owner, audioID, path string) {
		t.Helper()
		ctx := deadline(t)
		owner = uuid.NewString()
		_, err := db.ExecContext(ctx, `INSERT INTO users(id,email,password_hash) VALUES($1,$2,'unused')`, owner, owner+"@example.invalid")
		must(t, err)
		t.Cleanup(func() {
			signedIn, beforeDispatch, duringAnswer, duringFallback, openRouterDown, creditsGone = "", nil, nil, nil, false, false
			cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
			defer done()
			for _, query := range []string{
				`DELETE FROM transcript_chat_sessions WHERE user_id=$1`, `DELETE FROM collections WHERE user_id=$1`, `DELETE FROM users WHERE id=$1`,
			} {
				if _, err := db.ExecContext(cleanup, query, owner); err != nil {
					t.Errorf("clean up chat account: %v", err)
				}
			}
		})
		must(t, db.EnsureUsagePolicy(ctx, owner, 300, 10, "", ""))

		audioID = recording(t)
		_, err = db.ExecContext(ctx, `UPDATE audio_transcriptions SET user_id=$2 WHERE id=$1`, audioID, owner)
		must(t, err)
		path = "/audio/transcriptions/" + audioID + "/chat"
		if kind == "collection" {
			collectionID := collect(t, audioID)
			_, err = db.ExecContext(ctx, `UPDATE collections SET user_id=$2 WHERE id=$1`, collectionID, owner)
			must(t, err)
			path = "/collections/" + collectionID + "/chat"
		}
		signedIn = owner
		return owner, audioID, path
	}

	// A refused question costs one AI request if a provider was asked, however
	// many providers that took, and nothing if none was.
	t.Run("account usage of a refused question", func(t *testing.T) {
		ctx := deadline(t)
		change := func(audioID string) error { return replace(ctx, audioID, "We ship on Friday. Ana owns the launch.") }
		// Every provider request is checked twice, before the charge and after
		// it. atCheck replaces the transcript just ahead of the given one.
		atCheck := func(n int) func(string) {
			return func(audioID string) {
				checks := 0
				beforeDispatch = func(context.Context) error {
					if checks++; checks == n {
						return change(audioID)
					}
					return nil
				}
			}
		}
		for _, tc := range []struct {
			name    string
			arrange func(audioID string)
			hosts   string
			charged int
		}{
			{"replaced before the charge", atCheck(1), "", 0},
			{"replaced after the charge and before the request", atCheck(2), "", 0},
			{"replaced mid-answer", func(audioID string) {
				duringAnswer = func() error { return change(audioID) }
			}, "openrouter.ai", 1},
			{"replaced during the OpenAI fallback", func(audioID string) {
				openRouterDown = true
				duringFallback = func() error { return change(audioID) }
			}, "openrouter.ai,api.openai.com", 1},
		} {
			for _, kind := range []string{"item", "collection"} {
				t.Run(tc.name+", "+kind, func(t *testing.T) {
					ctx := deadline(t)
					owner, audioID, path := ownedChat(t, kind)
					h.Summarizer = summary.New("fake-key", "fake/model").WithOpenAIFallback("fake-key", "fake-fallback")
					hosts = nil
					tc.arrange(audioID)

					code, _, failure, body := call(http.MethodPost, path, "When do we ship?")
					refused(t, path, code, failure, body)
					if got := strings.Join(hosts, ","); got != tc.hosts {
						t.Errorf("providers asked = %q, want %q", got, tc.hosts)
					}
					var charged int
					must(t, db.GetContext(ctx, &charged, `SELECT COALESCE(SUM(ai_requests),0) FROM account_monthly_usage WHERE user_id=$1`, owner))
					if charged != tc.charged {
						t.Errorf("ai_requests = %d, want %d", charged, tc.charged)
					}
				})
			}
		}
	})

	// A PDF or video has no transcript revision to compare, so its own guard
	// has to notice that it is gone (#191). The charge follows the same rule.
	t.Run("account usage of a question about a deleted item", func(t *testing.T) {
		atCheck := func(n int) func(func() error) {
			return func(remove func() error) {
				checks := 0
				beforeDispatch = func(context.Context) error {
					if checks++; checks == n {
						return remove()
					}
					return nil
				}
			}
		}
		for _, tc := range []struct {
			name    string
			arrange func(remove func() error)
			hosts   string
			charged int
		}{
			{"before the charge", atCheck(1), "", 0},
			{"after the charge and before the request", atCheck(2), "", 0},
			{"while OpenRouter was failing", func(remove func() error) {
				openRouterDown, duringAnswer = true, remove
			}, "openrouter.ai", 1},
			{"while OpenRouter was out of credits", func(remove func() error) {
				creditsGone, duringAnswer = true, remove
			}, "openrouter.ai", 1},
			{"mid-answer", func(remove func() error) { duringAnswer = remove }, "openrouter.ai", 1},
		} {
			for _, kind := range []string{"pdf", "transcript"} {
				t.Run(tc.name+", "+kind, func(t *testing.T) {
					ctx := deadline(t)
					owner := uuid.NewString()
					_, err := db.ExecContext(ctx, `INSERT INTO users(id,email,password_hash) VALUES($1,$2,'unused')`, owner, owner+"@example.invalid")
					must(t, err)
					var id, path string
					remove := func() error { return db.DeletePDFExtractionForActor(ctx, id, &owner, nil) }
					if kind == "pdf" {
						page := 1
						pdf := &models.PDFExtraction{Filename: uuid.NewString(), OriginalName: "Plan.pdf", PageCount: 1,
							TextContent: "Ana owns the launch.", WordCount: 4, Status: "completed", UserID: &owner}
						must(t, db.CreatePDFExtractionWithSegments(ctx, pdf, []models.MediaSegment{{PageNumber: &page, Text: pdf.TextContent}}))
						id, path = pdf.ID, "/pdf/extractions/"
					} else {
						// The handler fills in the passages from this text.
						must(t, db.QueryRowContext(ctx, `INSERT INTO transcripts(youtube_url,youtube_id,title,transcript_text,status,user_id)
							VALUES('https://example.invalid',$1,'Plan','Ana owns the launch.','completed',$2) RETURNING id`, uuid.NewString()[:11], owner).Scan(&id))
						path = "/transcripts/"
						remove = func() error { return db.DeleteTranscriptForActor(ctx, id, &owner, nil) }
					}
					t.Cleanup(func() {
						signedIn, beforeDispatch, duringAnswer, openRouterDown, creditsGone = "", nil, nil, false, false
						cleanup, done := context.WithTimeout(context.Background(), 5*time.Second)
						defer done()
						for _, query := range []string{
							`DELETE FROM pdf_extractions WHERE user_id=$1`, `DELETE FROM transcripts WHERE user_id=$1`,
							`DELETE FROM transcript_chat_sessions WHERE user_id=$1`, `DELETE FROM users WHERE id=$1`,
						} {
							if _, err := db.ExecContext(cleanup, query, owner); err != nil {
								t.Errorf("clean up chat account: %v", err)
							}
						}
					})
					must(t, db.EnsureUsagePolicy(ctx, owner, 300, 10, "", ""))
					signedIn = owner
					h.Summarizer = summary.New("fake-key", "fake/model").WithOpenAIFallback("fake-key", "fake-fallback")
					hosts = nil
					tc.arrange(remove)

					code, _, failure, body := call(http.MethodPost, path+id+"/chat", "Who owns the launch?")
					if code != http.StatusNotFound || failure.Error != "not_found" || !strings.Contains(failure.Message, "was deleted") {
						t.Errorf("question about a deleted item: %d %s", code, body)
					}
					if got := strings.Join(hosts, ","); got != tc.hosts {
						t.Errorf("providers asked = %q, want %q", got, tc.hosts)
					}
					var charged, chats int
					must(t, db.GetContext(ctx, &charged, `SELECT COALESCE(SUM(ai_requests),0) FROM account_monthly_usage WHERE user_id=$1`, owner))
					must(t, db.GetContext(ctx, &chats, `SELECT count(*) FROM transcript_chat_sessions WHERE user_id=$1`, owner))
					if charged != tc.charged || chats != 0 {
						t.Errorf("ai_requests = %d, want %d; %d conversations left", charged, tc.charged, chats)
					}
				})
			}
		}
	})

	// Both accounts are empty (#155). Like any other provider failure, this
	// costs the one request already charged when OpenRouter was asked. The
	// cases above show that a refusal before dispatch costs nothing.
	t.Run("out of credits", func(t *testing.T) {
		for _, kind := range []string{"item", "collection"} {
			t.Run(kind, func(t *testing.T) {
				ctx := deadline(t)
				owner, _, path := ownedChat(t, kind)
				h.Summarizer = summary.New("fake-key", "fake/model").WithOpenAIFallback("fake-key", "fake-fallback")
				hosts, creditsGone = nil, true

				code, _, failure, body := call(http.MethodPost, path, "When do we ship?")
				if code != http.StatusServiceUnavailable || failure.Code != code || failure.Error != "provider_out_of_credits" ||
					!strings.Contains(failure.Message, "run out of AI credits") {
					t.Errorf("refusal = %d %s", code, body)
				}
				for _, private := range []string{"http", "billing", "openai", "openrouter", "insufficient_quota"} {
					if strings.Contains(strings.ToLower(body), private) {
						t.Errorf("response leaks %q: %s", private, body)
					}
				}
				if got := strings.Join(hosts, ","); got != "openrouter.ai,api.openai.com" {
					t.Errorf("providers asked = %q, want each once", got)
				}
				var charged int
				must(t, db.GetContext(ctx, &charged, `SELECT COALESCE(SUM(ai_requests),0) FROM account_monthly_usage WHERE user_id=$1`, owner))
				if charged != 1 {
					t.Errorf("ai_requests = %d, want 1", charged)
				}
				if _, saved, _, body := call(http.MethodGet, path, ""); len(saved.Messages) != 0 {
					t.Errorf("the unanswered question was saved: %s", body)
				}

				// Once credits are added, the same question works straight away.
				creditsGone = false
				if code, _, _, body := call(http.MethodPost, path, "When do we ship?"); code != http.StatusOK {
					t.Errorf("asking again: %d %s", code, body)
				}
			})
		}
	})

	// A paused provider is not asked, so a question costs nothing when both are
	// paused and one request when the other one answers.
	t.Run("paused", func(t *testing.T) {
		for _, kind := range []string{"item", "collection"} {
			for _, paused := range []string{"openrouter", "openai", "both"} {
				t.Run(paused+", "+kind, func(t *testing.T) {
					ctx := deadline(t)
					owner, _, path := ownedChat(t, kind)
					guard := providerguard.New(guardtest.NewStore(), map[providerguard.Provider]string{
						providerguard.OpenRouter: "fake-key", providerguard.OpenAI: "fake-key",
					})
					h.Summarizer = summary.New("fake-key", "fake/model").WithOpenAIFallback("fake-key", "fake-fallback")
					h.Summarizer.Guard = guard
					keyChecks := http.DefaultTransport
					http.DefaultTransport = pipelineTransport(func(r *http.Request) (*http.Response, error) {
						if r.URL.Path == "/api/v1/key" {
							return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"data":{}}`))}, nil
						}
						return keyChecks.RoundTrip(r)
					})
					defer func() { guard.Wait(); http.DefaultTransport = keyChecks }()
					for _, provider := range []providerguard.Provider{providerguard.OpenRouter, providerguard.OpenAI} {
						if paused != "both" && paused != string(provider) {
							continue
						}
						permit, err := guard.Acquire(ctx, provider)
						must(t, err)
						permit.Done(ctx, providerguard.OutOfCredits)
					}

					hosts = nil
					code, _, failure, body := call(http.MethodPost, path, "When do we ship?")
					wantCode, wantHosts, wantCharged := http.StatusOK, "openrouter.ai", 1
					switch paused {
					case "openrouter":
						wantHosts = "api.openai.com"
					case "both":
						wantCode, wantHosts, wantCharged = http.StatusServiceUnavailable, "", 0
						if failure.Error != "provider_out_of_credits" || !strings.Contains(failure.Message, "run out of AI credits") {
							t.Errorf("refusal = %s", body)
						}
					}
					if got := strings.Join(hosts, ","); code != wantCode || got != wantHosts {
						t.Errorf("%d from %q, want %d from %q: %s", code, got, wantCode, wantHosts, body)
					}
					var charged int
					must(t, db.GetContext(ctx, &charged, `SELECT COALESCE(SUM(ai_requests),0) FROM account_monthly_usage WHERE user_id=$1`, owner))
					if charged != wantCharged {
						t.Errorf("ai_requests = %d, want %d", charged, wantCharged)
					}
				})
			}
		}
	})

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
