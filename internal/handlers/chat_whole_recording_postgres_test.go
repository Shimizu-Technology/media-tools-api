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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
)

// Chat used to see only the first passages of an item (#209). These questions
// go through the real handlers and database, and the fake provider keeps the
// evidence it was sent. All text is generated.
func TestChatSeesTheWholeRecording(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL required")
	}
	gin.SetMode(gin.TestMode)
	db, err := database.NewWithSimpleProtocol(databaseURL, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.RunMigrations(filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	t.Cleanup(cancel)
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	keyID := uuid.NewString()
	_, err = db.ExecContext(ctx, `INSERT INTO api_keys(id,key_hash,key_prefix,name) VALUES($1,$2,'test','Whole recording fixture')`, keyID, uuid.NewString())
	must(t, err)
	t.Cleanup(func() {
		for _, query := range []string{
			`DELETE FROM transcript_chat_sessions WHERE api_key_id=$1`, `DELETE FROM collections WHERE api_key_id=$1`,
			`DELETE FROM background_jobs WHERE resource_id IN (SELECT id FROM audio_transcriptions WHERE api_key_id=$1)`,
			`DELETE FROM audio_transcriptions WHERE api_key_id=$1`, `DELETE FROM pdf_extractions WHERE api_key_id=$1`, `DELETE FROM api_keys WHERE id=$1`,
		} {
			if _, err := db.ExecContext(context.Background(), query, keyID); err != nil {
				t.Errorf("clean up: %v", err)
			}
		}
	})

	// The provider cites the passage that contains cite, or else the first.
	type passage struct{ id, attributes, text string }
	var sent []passage
	var evidenceBytes int
	var toldPartial bool
	cite := ""
	pattern := regexp.MustCompile(`(?s)<SEGMENT id="([^"]+)"([^>]*)>\n(.*?)\n</SEGMENT>`)
	startMS := regexp.MustCompile(` start_ms="(\d+)"`)
	original := http.DefaultTransport
	http.DefaultTransport = pipelineTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() != "openrouter.ai" {
			return nil, fmt.Errorf("unexpected outbound host %s", r.URL.Hostname())
		}
		var request struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			return nil, err
		}
		sent, evidenceBytes = nil, len(request.Messages[1].Content)
		toldPartial = strings.Contains(request.Messages[0].Content, "These are selected passages, not the whole source")
		citation := ""
		for _, match := range pattern.FindAllStringSubmatch(request.Messages[1].Content, -1) {
			sent = append(sent, passage{match[1], match[2], match[3]})
			if citation == "" || (cite != "" && strings.Contains(match[3], cite)) {
				citation = match[1]
			}
		}
		answer, _ := json.Marshal(fmt.Sprintf(`{"answer":"Generated answer","citations":[%q]}`, citation))
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(
			fmt.Sprintf(`{"model":"fake/model","choices":[{"message":{"content":%s},"finish_reason":"stop"}]}`, answer)))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })

	h := &Handler{DB: db, Summarizer: summary.New("fake-key", "fake/model")}
	router := gin.New()
	router.Use(func(c *gin.Context) { c.Set("api_key", &models.APIKey{ID: keyID}) })
	router.POST("/audio/:id", h.PostAudioChat)
	router.POST("/pdf/:id", h.PostPDFChat)
	router.POST("/collection/:id", h.PostCollectionChat)
	// ask also checks that the model is told when passages were left out. Only
	// questions about more than the budget leave any out.
	ask := func(t *testing.T, path, question, citing string) models.Citation {
		t.Helper()
		cite = citing
		body, _ := json.Marshal(map[string]string{"message": question})
		recorder := httptest.NewRecorder()
		started := time.Now()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body))))
		var reply models.ChatResponse
		var citations []models.Citation
		if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &reply) != nil || len(reply.Messages) != 2 ||
			json.Unmarshal(reply.Messages[1].Citations, &citations) != nil || len(citations) != 1 {
			t.Fatalf("%q: %d %s", question, recorder.Code, recorder.Body.String())
		}
		t.Logf("%q: %d passages, %d bytes, %s", question, len(sent), evidenceBytes, time.Since(started).Round(time.Millisecond))
		if evidenceBytes > 240_100 {
			t.Errorf("%q sent %d bytes of evidence", question, evidenceBytes)
		}
		if leftOut := evidenceBytes > 200_000; toldPartial != leftOut {
			t.Errorf("%q: told the passages are partial = %v, want %v", question, toldPartial, leftOut)
		}
		return citations[0]
	}
	saw := func(text string) bool {
		return slices.ContainsFunc(sent, func(p passage) bool { return strings.Contains(p.text, text) })
	}

	// filler makes n passages that share no important word with a question.
	filler := func(n, length int) []string {
		texts := make([]string, n)
		for i := range texts {
			texts[i] = fmt.Sprintf("Remark %d: ", i)
			for len(texts[i]) < length {
				texts[i] += "blue sky "
			}
		}
		return texts
	}
	recording := func(t *testing.T, title string, texts []string) string {
		t.Helper()
		var id string
		whole := strings.Join(texts, " ")
		must(t, db.QueryRowContext(ctx, `INSERT INTO audio_transcriptions(filename,original_name,status,transcript_text,api_key_id)
			VALUES($1,$2,'completed',$3,$4) RETURNING id`, uuid.NewString(), title, whole, keyID).Scan(&id))
		segments := make([]models.MediaSegment, len(texts))
		for i, text := range texts {
			start, end := int64(i)*3_000, int64(i)*3_000+2_900
			segments[i] = models.MediaSegment{StartMS: &start, EndMS: &end, Text: text}
		}
		must(t, db.EnsureLegacyMediaSegments(ctx, "audio", id, whole, segments, nil))
		return id
	}
	collect := func(t *testing.T, ids ...string) string {
		t.Helper()
		var id string
		must(t, db.QueryRowContext(ctx, `INSERT INTO collections(name,api_key_id) VALUES('Store',$1) RETURNING id`, keyID).Scan(&id))
		for position, item := range ids {
			_, err := db.ExecContext(ctx, `INSERT INTO collection_items(collection_id,item_type,item_id,position) VALUES($1,'audio',$2,$3)`, id, item, position)
			must(t, err)
		}
		return "/collection/" + id
	}

	t.Run("answer in the last of 128 passages", func(t *testing.T) {
		texts := filler(128, 117)
		texts[127] = "Tomas closes the store at nine."
		citation := ask(t, "/audio/"+recording(t, "Shift.m4a", texts), "Who closes the store?", "Tomas")
		if len(sent) != 128 || sent[127].text != texts[127] {
			t.Errorf("sent %d of 128 passages", len(sent))
		}
		if citation.StartMS == nil || *citation.StartMS != 127*3_000 {
			t.Errorf("citation = %+v, want the last passage", citation)
		}
	})

	t.Run("the collection question from the issue", func(t *testing.T) {
		texts := filler(20, 60)
		texts[9], texts[10] = "Nina owns the opening.", "Carlos will order the new shelves."
		path := collect(t, recording(t, "Other.m4a", filler(20, 60)), recording(t, "Opening.m4a", texts))
		ask(t, path, "Who owns the opening, and who orders the shelves?", "")
		if !saw("Nina owns") || !saw("Carlos will order") || len(sent) != 40 {
			t.Errorf("answer is not in the %d passages sent", len(sent))
		}
	})

	// 2,900 short passages are more than twice the budget. These three fall
	// between the passages an even sample takes.
	large := filler(2_900, 40)
	large[2_107], large[2_108], large[2_109] = "Carlos will order one new shelf.", "The Santos family covers the cost.", "It arrives in June."

	t.Run("large recording", func(t *testing.T) {
		path := "/audio/" + recording(t, "Long.m4a", large)

		// Nothing matches, so this is an even sample. It must miss the answer,
		// or the next question would not show that search found it.
		ask(t, path, "Which zebra plays the xylophone?", "")
		if saw("Carlos") || saw("Santos") {
			t.Fatal("the fixture's answer is in the sample; move it")
		}
		tenths := map[int]int{}
		previous := -1
		for _, p := range sent {
			start, err := strconv.Atoi(startMS.FindStringSubmatch(p.attributes)[1])
			must(t, err)
			if start <= previous {
				t.Fatalf("passage at %d follows %d", start, previous)
			}
			previous = start
			tenths[start/3_000/290]++
		}
		for tenth := range 10 {
			if tenths[tenth] < 80 {
				t.Errorf("sample has %d passages from tenth %d of the recording", tenths[tenth], tenth+1)
			}
		}

		// "orders" and "shelves" are "order" and "shelf" in the recording.
		citation := ask(t, path, "Who orders the shelves?", "Carlos")
		if !saw("Carlos will order") || !saw("Santos family") || !saw("arrives in June") {
			t.Error("search missed the answer or its surroundings")
		}
		if citation.StartMS == nil || *citation.StartMS != 2_107*3_000 {
			t.Errorf("citation = %+v, want the passage that answers", citation)
		}

		// The follow-up shares no word with the passage that answers it.
		ask(t, path, "and who pays for it?", "")
		if !saw("Santos family") {
			t.Error("the follow-up lost the subject of the question before it")
		}
	})

	t.Run("collection of long and short recordings", func(t *testing.T) {
		ids := []string{recording(t, "Long.m4a", large)}
		for i := range 49 {
			texts := filler(6, 40)
			texts[5] = fmt.Sprintf("Short note %d ends here.", i)
			ids = append(ids, recording(t, fmt.Sprintf("Note %d.m4a", i), texts))
		}
		ask(t, collect(t, ids...), "Who orders the shelves?", "")
		if !saw("Carlos will order") {
			t.Error("the long recording's answer is missing")
		}
		for i := range 49 {
			if !saw(fmt.Sprintf("Short note %d ends here.", i)) {
				t.Errorf("short recording %d was crowded out", i)
			}
		}
		// The short ones need about 50,000 bytes. The long one gets the rest.
		if evidenceBytes < 230_000 {
			t.Errorf("only %d bytes were used", evidenceBytes)
		}
	})

	t.Run("collection of 50 long recordings", func(t *testing.T) {
		ids := []string{}
		for i := range 50 {
			texts := filler(80, 60)
			texts[61] = fmt.Sprintf("Worker %d will order a shelf.", i)
			ids = append(ids, recording(t, fmt.Sprintf("Meeting %d.m4a", i), texts))
		}
		ask(t, collect(t, ids...), "Who orders the shelves?", "")
		for i := range 50 {
			if !saw(fmt.Sprintf("Worker %d will order", i)) {
				t.Errorf("recording %d is missing", i)
			}
		}
	})

	t.Run("PDF pages", func(t *testing.T) {
		segments := make([]models.MediaSegment, 300)
		for i, text := range filler(300, 1_200) {
			page := i + 1
			segments[i] = models.MediaSegment{PageNumber: &page, Text: text}
		}
		segments[249].Text = "Carlos will order one new shelf."
		pdf := &models.PDFExtraction{Filename: uuid.NewString(), OriginalName: "Plan.pdf", PageCount: 300, TextContent: "Plan", WordCount: 1, Status: "completed", APIKeyID: &keyID}
		must(t, db.CreatePDFExtractionWithSegments(ctx, pdf, segments))
		citation := ask(t, "/pdf/"+pdf.ID, "Who orders the shelves?", "Carlos")
		if citation.PageNumber == nil || *citation.PageNumber != 250 {
			t.Errorf("citation = %+v, want page 250", citation)
		}
	})

	// A collection answer that quietly lacks one recording looks complete.
	t.Run("database error for one item of a collection", func(t *testing.T) {
		owner := uuid.NewString()
		_, err := db.ExecContext(ctx, `INSERT INTO users(id,email,password_hash) VALUES($1,$2,'unused')`, owner, owner+"@example.invalid")
		must(t, err)
		must(t, db.EnsureUsagePolicy(ctx, owner, 300, 10, "", ""))
		large, small := recording(t, "Long.m4a", large), recording(t, "Short.m4a", filler(5, 40))
		path := collect(t, small, large)
		// The handler skips an item with no words, with or without an error elsewhere.
		_, err = db.ExecContext(ctx, `WITH blank AS (INSERT INTO pdf_extractions(filename,original_name,page_count,text_content,word_count,status,api_key_id)
			VALUES($1,'Blank.pdf',1,' ',0,'completed',$2) RETURNING id)
			INSERT INTO collection_items(collection_id,item_type,item_id,position) SELECT $3::uuid,'pdf',id,2 FROM blank`, uuid.NewString(), keyID, strings.TrimPrefix(path, "/collection/"))
		must(t, err)
		for _, table := range []string{"audio_transcriptions", "pdf_extractions", "collections"} {
			_, err := db.ExecContext(ctx, `UPDATE `+table+` SET user_id=$1 WHERE api_key_id=$2`, owner, keyID)
			must(t, err)
		}
		t.Cleanup(func() {
			for _, query := range []string{
				`DELETE FROM transcript_chat_sessions WHERE user_id=$1`, `DELETE FROM collections WHERE user_id=$1`,
				`DELETE FROM background_jobs WHERE resource_id IN (SELECT id FROM audio_transcriptions WHERE user_id=$1)`,
				`DELETE FROM audio_transcriptions WHERE user_id=$1`, `DELETE FROM pdf_extractions WHERE user_id=$1`, `DELETE FROM users WHERE id=$1`,
			} {
				if _, err := db.ExecContext(context.Background(), query, owner); err != nil {
					t.Errorf("clean up: %v", err)
				}
			}
		})

		config, err := pgx.ParseConfig(databaseURL)
		must(t, err)
		failing := &failingQuery{}
		config.Tracer = failing
		broken := &database.DB{DB: sqlx.NewDb(stdlib.OpenDB(*config), "pgx")}
		t.Cleanup(func() { _ = broken.Close() })
		signedIn := gin.New()
		signedIn.Use(func(c *gin.Context) { c.Set("user", &models.User{ID: owner}) })
		signedIn.POST("/collection/:id", (&Handler{DB: broken, Summarizer: h.Summarizer}).PostCollectionChat)
		post := func() (int, string) {
			recorder := httptest.NewRecorder()
			signedIn.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"message":"Who orders the shelves?"}`)))
			return recorder.Code, recorder.Body.String()
		}
		used := func() (charged, saved int) {
			must(t, db.GetContext(ctx, &charged, `SELECT COALESCE(SUM(ai_requests),0) FROM account_monthly_usage WHERE user_id=$1`, owner))
			must(t, db.GetContext(ctx, &saved, `SELECT count(*) FROM transcript_chat_messages m JOIN transcript_chat_sessions s ON s.id=m.session_id WHERE s.user_id=$1`, owner))
			return charged, saved
		}
		for step, query := range map[string]string{"loading": "ORDER BY ordinal ASC", "matching": "WITH wanted AS"} {
			failing.query, failing.itemID, failing.hit, sent = query, large, false, nil
			code, body := post()
			if charged, saved := used(); !failing.hit || code != http.StatusInternalServerError || !strings.Contains(body, `"database_error"`) ||
				sent != nil || charged != 0 || saved != 0 {
				t.Errorf("%s failed (hit %v): %d %s; provider got %d passages, %d charged, %d messages saved", step, failing.hit, code, body, len(sent), charged, saved)
			}
		}
		failing.query = ""
		if code, body := post(); code != http.StatusOK || !saw("Carlos will order") {
			t.Errorf("without the error: %d %s", code, body)
		}
		if charged, saved := used(); charged != 1 || saved != 2 {
			t.Errorf("without the error: %d charged, %d messages saved", charged, saved)
		}
	})
}

// failingQuery makes PostgreSQL calls fail for one query about one item.
type failingQuery struct {
	query, itemID string
	hit           bool
}

func (f *failingQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if f.query == "" || !strings.Contains(data.SQL, f.query) || !slices.Contains(data.Args, any(f.itemID)) {
		return ctx
	}
	f.hit = true
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	return ctx
}

func (f *failingQuery) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
