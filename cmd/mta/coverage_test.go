package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Literal wire fixture from a compatibility client, independent of the API implementation.
const partialDisplaySentinelStart = "\u2060\u200C"
const partialDisplayTaggedLabel = partialDisplaySentinelStart + "[Partial transcript]\u200C\u2060"

type orderedStreamWriter struct {
	mu     *sync.Mutex
	label  string
	buf    *bytes.Buffer
	events *[]string
}

func (w *orderedStreamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	*w.events = append(*w.events, w.label)
	return w.buf.Write(p)
}

func TestTranscribeNewPartialWarnsStderrBeforeCleanStdoutAndJSONCoverage(t *testing.T) {
	source := filepath.Join(t.TempDir(), "meeting.m4a")
	if err := os.WriteFile(source, []byte("synthetic audio fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	decoratedTitle := partialDisplayTaggedLabel + " Weekly meeting.m4a"
	withTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/audio/transcribe":
			w.WriteHeader(http.StatusAccepted)
			io.WriteString(w, `{"id":"`+audioID+`","status":"pending"}`)
		case "/api/v1/audio/transcriptions/" + audioID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              audioID,
				"status":          "completed",
				"title":           decoratedTitle,
				"original_name":   "Weekly meeting.m4a",
				"transcript_text": "Spoken words only.",
				"word_count":      3,
				"quality_warning": "Omitted 2 low-confidence sections.",
				"omitted_ranges": []map[string]any{
					{"start": 12.5, "end": 45.0, "reason": "silence"},
					{"start": 80.0, "end": 110.0, "reason": "low confidence"},
				},
				"coverage": map[string]any{
					"status":     "partial",
					"is_partial": true,
					"warning":    "Omitted 2 low-confidence sections.",
					"missing_ranges": []map[string]any{
						{"start": 12.5, "end": 45.0, "reason": "silence"},
						{"start": 80.0, "end": 110.0, "reason": "low confidence"},
					},
					"missing_count": 2,
					"detail_path":   "/app/items/audio/" + audioID,
				},
			})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))

	// Text mode: stderr warning appears BEFORE raw stdout, raw stdout stays untouched, exit 0.
	var mu sync.Mutex
	var events []string
	var stdoutBuf, stderrBuf bytes.Buffer
	outW := &orderedStreamWriter{mu: &mu, label: "stdout", buf: &stdoutBuf, events: &events}
	errW := &orderedStreamWriter{mu: &mu, label: "stderr", buf: &stderrBuf, events: &events}
	if err := runTranscribe([]string{"--interval", "1ms", source}, outW, errW); err != nil {
		t.Fatalf("partial transcribe should succeed, got %v", err)
	}
	if stdoutBuf.String() != "Spoken words only.\n" {
		t.Fatalf("raw stdout mutated: %q", stdoutBuf.String())
	}
	stderr := stderrBuf.String()
	for _, want := range []string{
		"Warning: partial transcript for audio:" + audioID,
		"Omitted 2 low-confidence sections.",
		"0:12–0:45 (silence)",
		"1:20–1:50 (low confidence)",
		"mta items get audio:" + audioID,
	} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr missing %q:\n%s", want, stderr)
		}
	}
	firstStdout := -1
	lastStderr := -1
	for i, ev := range events {
		if ev == "stdout" && firstStdout == -1 {
			firstStdout = i
		}
		if ev == "stderr" {
			lastStderr = i
		}
	}
	if firstStdout == -1 || lastStderr == -1 || lastStderr > firstStdout {
		t.Fatalf("expected stderr warning before stdout, events=%v", events)
	}

	// JSON mode: structured coverage and canonical title, stderr still warns.
	stdoutBuf.Reset()
	stderrBuf.Reset()
	if err := runTranscribe([]string{"--interval", "1ms", "--output", "json", source}, &stdoutBuf, &stderrBuf); err != nil {
		t.Fatalf("partial transcribe json failed: %v", err)
	}
	var got transcriptionResult
	if err := json.Unmarshal(stdoutBuf.Bytes(), &got); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, stdoutBuf.String())
	}
	if got.Title != "Weekly meeting.m4a" {
		t.Fatalf("expected canonical title without markers, got %q", got.Title)
	}
	if strings.Contains(stdoutBuf.String(), partialDisplaySentinelStart) {
		t.Fatalf("invisible compatibility markers leaked into JSON: %s", stdoutBuf.String())
	}
	if got.TranscriptText != "Spoken words only." {
		t.Fatalf("transcript_text mutated: %q", got.TranscriptText)
	}
	if got.Coverage == nil || got.Coverage.Status != "partial" || !got.Coverage.IsPartial || got.Coverage.MissingCount != 2 || len(got.Coverage.MissingRanges) != 2 {
		t.Fatalf("unexpected coverage: %+v", got.Coverage)
	}
	if got.QualityWarning != "Omitted 2 low-confidence sections." || len(got.OmittedRanges) != 2 {
		t.Fatalf("missing top-level warning/ranges: %+v", got)
	}
	if !strings.Contains(stderrBuf.String(), "Warning: partial transcript") {
		t.Fatalf("expected stderr warning in json mode: %q", stderrBuf.String())
	}
}

func TestTranscribeResumePartialAndLegacyQualityWarningWithoutRanges(t *testing.T) {
	// Legacy server fixture: only quality_warning, no coverage object and no omitted_ranges.
	withTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"`+audioID+`","status":"completed","original_name":"Legacy.m4a","transcript_text":"Legacy partial words.","word_count":3,"quality_warning":"Some speech was unclear."}`)
	}))

	var stdout, stderr bytes.Buffer
	if err := runTranscribe([]string{"--resume", "audio:" + audioID, "--interval", "1ms"}, &stdout, &stderr); err != nil {
		t.Fatalf("resume failed: %v", err)
	}
	if stdout.String() != "Legacy partial words.\n" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "Some speech was unclear.") || !strings.Contains(stderr.String(), "exact missing time ranges are not available") {
		t.Fatalf("stderr missing legacy range note: %q", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if err := runTranscribe([]string{"--resume", "audio:" + audioID, "--interval", "1ms", "--output", "json"}, &stdout, &stderr); err != nil {
		t.Fatalf("resume json failed: %v", err)
	}
	var got transcriptionResult
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Coverage == nil || got.Coverage.Status != "partial" || !got.Coverage.IsPartial || got.Coverage.MissingCount != 0 || got.Coverage.MissingRanges == nil {
		t.Fatalf("unexpected derived legacy coverage: %+v", got.Coverage)
	}
	if !strings.Contains(stdout.String(), `"missing_ranges":[]`) {
		t.Fatalf("expected non-null empty missing_ranges array: %s", stdout.String())
	}
}

func TestTranscribeCompleteAudioEmitsStructuredCompleteCoverageWithoutWarning(t *testing.T) {
	withTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"`+audioID+`","status":"completed","original_name":"Clean.m4a","transcript_text":"Complete words.","word_count":2}`)
	}))

	var stdout, stderr bytes.Buffer
	if err := runTranscribe([]string{"--resume", "audio:" + audioID, "--output", "json"}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(stderr.String(), "Warning: partial transcript") {
		t.Fatalf("unexpected partial warning on complete transcript: %q", stderr.String())
	}
	var got transcriptionResult
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Coverage == nil || got.Coverage.Status != "complete" || got.Coverage.IsPartial || got.Coverage.MissingCount != 0 {
		t.Fatalf("unexpected complete coverage: %+v", got.Coverage)
	}
	if !strings.Contains(stdout.String(), `"missing_ranges":[]`) {
		t.Fatalf("expected empty missing_ranges array: %s", stdout.String())
	}
}

func TestTranscribeFailedRetryWithRetainedResultEmptyStdoutAndItemsGetAccess(t *testing.T) {
	withTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/audio/transcriptions/" + audioID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              audioID,
				"status":          "failed",
				"error_message":   "provider credits exhausted",
				"original_name":   "Retry failed.m4a",
				"transcript_text": "Earlier usable transcript.",
				"summary_text":    "Earlier summary.",
				"word_count":      3,
				"quality_warning": "Earlier partial result kept.",
				"omitted_ranges":  []map[string]any{{"start": 45, "end": 75, "reason": "silence"}},
			})
		case "/api/v1/audio/transcriptions/" + audioID + "/chat":
			io.WriteString(w, `{"messages":[]}`)
		case "/api/v1/library/items/audio/" + audioID + "/preferences":
			io.WriteString(w, `{"favorite":false,"archived":false,"tags":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	for _, args := range [][]string{
		{"--resume", "audio:" + audioID, "--interval", "1ms"},
		{"--resume", "audio:" + audioID, "--interval", "1ms", "--output", "json"},
	} {
		var stdout, stderr bytes.Buffer
		err := runTranscribe(args, &stdout, &stderr)
		if err == nil {
			t.Fatalf("args %v: expected nonzero error on failed retry", args)
		}
		if stdout.Len() != 0 {
			t.Fatalf("args %v: failed retry must leave stdout empty, got %q", args, stdout.String())
		}
		if n := strings.Count(stderr.String()+err.Error(), "mta items get audio:"+audioID); n != 1 {
			t.Fatalf("printed %d recovery instructions, want exactly one", n)
		}
		if !strings.Contains(stderr.String(), "mta items get audio:"+audioID) {
			t.Fatalf("args %v: stderr must explain items get retrieval, got %q", args, stderr.String())
		}
	}

	// Verify mta items get still retrieves the retained transcript and coverage after failed retry.
	md, _, err := runCLI(t, runItems, "get", "audio:"+audioID)
	if err != nil {
		t.Fatalf("items get after failed retry failed: %v", err)
	}
	for _, want := range []string{"# Retry failed.m4a", "Partial transcript warning:", "0:45–1:15 (silence)", "Earlier usable transcript."} {
		if !strings.Contains(md, want) {
			t.Fatalf("retained items get md missing %q:\n%s", want, md)
		}
	}
}

func TestTranscribeTimedOutRetryWithRetainedResultEmptyStdoutAndAccessDuringRetry(t *testing.T) {
	withTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/audio/transcriptions/" + audioID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                        audioID,
				"status":                    "processing",
				"original_name":             "Retrying memo.m4a",
				"transcript_text":           "Prior usable words.",
				"formatted_transcript_text": "Prior usable words.",
				"summary_text":              "Prior summary.",
				"word_count":                3,
				"quality_warning":           "Previous partial result retained during retry.",
				"omitted_ranges":            []map[string]any{{"start": 10, "end": 20}},
			})
		case "/api/v1/audio/transcriptions/" + audioID + "/chat":
			// During retry, chat may return 409 or retained messages; verify 409 does not break items get.
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"error":"not_ready"}`)
		case "/api/v1/library/items/audio/" + audioID + "/preferences":
			io.WriteString(w, `{"favorite":false,"archived":false,"tags":["retained"]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	// 1. Access via items get is preserved during retry.
	jsonOut, _, err := runCLI(t, runItems, "get", "audio:"+audioID, "--format", "json")
	if err != nil {
		t.Fatalf("items get during retry failed: %v", err)
	}
	var detail itemDetail
	if err := json.Unmarshal([]byte(jsonOut), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Transcript != "Prior usable words." || detail.Coverage == nil || !detail.Coverage.IsPartial {
		t.Fatalf("unexpected retained detail during retry: %+v", detail)
	}

	// 2. Timed-out resume exits nonzero with empty stdout and explains items get retrieval on stderr.
	for _, args := range [][]string{
		{"--resume", "audio:" + audioID, "--timeout", "250ms", "--interval", "1s"},
		{"--resume", "audio:" + audioID, "--timeout", "250ms", "--interval", "1s", "--output", "json"},
	} {
		var stdout, stderr bytes.Buffer
		err := runTranscribe(args, &stdout, &stderr)
		if err == nil {
			t.Fatalf("args %v: expected timeout error", args)
		}
		if stdout.Len() != 0 {
			t.Fatalf("args %v: timed-out retry must leave stdout empty, got %q", args, stdout.String())
		}
		if n := strings.Count(stderr.String()+err.Error(), "mta items get audio:"+audioID); n != 1 {
			t.Fatalf("printed %d recovery instructions, want exactly one", n)
		}
		if !strings.Contains(stderr.String(), "mta items get audio:"+audioID) {
			t.Fatalf("args %v: stderr must explain items get retrieval, got %q", args, stderr.String())
		}
		if !strings.Contains(err.Error(), "mta transcribe --resume audio:"+audioID) {
			t.Fatalf("args %v: timeout error = %v", args, err)
		}
	}
}

func TestTranscribeTimedOutWithoutRetainedResultDoesNotClaimRetained(t *testing.T) {
	withTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"`+audioID+`","status":"processing","original_name":"Fresh.m4a"}`)
	}))
	var stdout, stderr bytes.Buffer
	err := runTranscribe([]string{"--resume", "audio:" + audioID, "--timeout", "250ms", "--interval", "1s"}, &stdout, &stderr)
	if err == nil || stdout.Len() != 0 {
		t.Fatalf("err=%v stdout=%q", err, stdout.String())
	}
	if strings.Contains(stderr.String()+err.Error(), "mta items get") {
		t.Fatalf("fresh processing job must not claim retained result: stderr=%q err=%v", stderr.String(), err)
	}
}

func TestItemsListSearchCollectionAndGetUseCanonicalTitlesAndCoverage(t *testing.T) {
	decorated := partialDisplayTaggedLabel + " Design review.m4a"
	withTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/library/items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{
						"id":              audioID,
						"item_type":       "audio",
						"title":           decorated,
						"canonical_title": "Design review.m4a",
						"status":          "completed",
						"word_count":      12,
						"quality_warning": "Omitted 1 silent gap.",
						"omitted_ranges":  []map[string]any{{"start": 5, "end": 15, "reason": "silence"}},
						"coverage": map[string]any{
							"status":         "partial",
							"is_partial":     true,
							"warning":        "Omitted 1 silent gap.",
							"missing_ranges": []map[string]any{{"start": 5, "end": 15, "reason": "silence"}},
							"missing_count":  1,
							"detail_path":    "/app/items/audio/" + audioID,
						},
						"tags":       []string{},
						"created_at": "2026-12-31T10:00:00Z",
					},
				},
				"page":        1,
				"total_pages": 1,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/collections":
			io.WriteString(w, `[{"id":"`+colID+`","name":"Brain Dump"}]`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/collections/"+colID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   colID,
				"name": "Brain Dump",
				"items": []map[string]any{
					{
						"id":              "row-1",
						"item_type":       "audio",
						"item_id":         audioID,
						"item_title":      decorated,
						"canonical_title": "Design review.m4a",
						"item_status":     "completed",
						"quality_warning": "Omitted 1 silent gap.",
						"omitted_ranges":  []map[string]any{{"start": 5, "end": 15, "reason": "silence"}},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	// items list JSON: clean canonical title, no invisible markers, structured coverage.
	listJSON, _, err := runCLI(t, runItems, "list", "--output", "json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(listJSON, partialDisplaySentinelStart) {
		t.Fatalf("invisible markers leaked into items list JSON: %s", listJSON)
	}
	var summaries []itemSummary
	if err := json.Unmarshal([]byte(listJSON), &summaries); err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].Title != "Design review.m4a" || summaries[0].Coverage == nil || !summaries[0].Coverage.IsPartial || summaries[0].Coverage.MissingCount != 1 {
		t.Fatalf("unexpected list summary: %+v", summaries)
	}

	// items list text: visible [partial] indicator, no invisible markers.
	listText, _, err := runCLI(t, runItems, "list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listText, "[partial] Design review.m4a") || strings.Contains(listText, partialDisplaySentinelStart) {
		t.Fatalf("unexpected list text: %q", listText)
	}

	// collection JSON and text: canonical title + coverage.
	colJSON, _, err := runCLI(t, runCollection, "Brain Dump", "--output", "json")
	if err != nil {
		t.Fatal(err)
	}
	var colView collectionDetailView
	if err := json.Unmarshal([]byte(colJSON), &colView); err != nil {
		t.Fatal(err)
	}
	if len(colView.Items) != 1 || colView.Items[0].Title != "Design review.m4a" || colView.Items[0].Coverage == nil || !colView.Items[0].Coverage.IsPartial {
		t.Fatalf("unexpected collection view: %+v", colView)
	}
	colText, _, err := runCLI(t, runCollection, "Brain Dump")
	if err != nil || !strings.Contains(colText, "[partial] Design review.m4a") {
		t.Fatalf("unexpected collection text: %q, %v", colText, err)
	}
}

func TestItemsRenameAndSyncLifecycleStablePathRepairAndDeliberateTitle(t *testing.T) {
	var (
		mu             sync.Mutex
		canonicalName  = "Design review"
		qualityWarning = "Omitted 1 silent section."
		omittedRanges  = []map[string]any{{"start": 12, "end": 45, "reason": "silence"}}
		transcriptText = "Original spoken words survive."
		lastRenameBody map[string]string
	)

	withTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		isPartial := qualityWarning != "" || len(omittedRanges) > 0
		displayTitle := canonicalName
		cov := map[string]any{
			"status":         "complete",
			"is_partial":     false,
			"missing_ranges": []any{},
			"missing_count":  0,
			"detail_path":    "/app/items/audio/" + audioID,
		}
		if isPartial {
			displayTitle = partialDisplayTaggedLabel + " " + canonicalName
			cov = map[string]any{
				"status":         "partial",
				"is_partial":     true,
				"warning":        qualityWarning,
				"missing_ranges": omittedRanges,
				"missing_count":  len(omittedRanges),
				"detail_path":    "/app/items/audio/" + audioID,
			}
		}

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/library/items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"id":              audioID,
					"item_type":       "audio",
					"title":           displayTitle,
					"canonical_title": canonicalName,
					"status":          "completed",
					"word_count":      4,
					"quality_warning": qualityWarning,
					"omitted_ranges":  omittedRanges,
					"coverage":        cov,
					"tags":            []string{"j4"},
					"created_at":      "2026-12-31T10:00:00Z",
				}},
				"page":        1,
				"total_pages": 1,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/audio/transcriptions/"+audioID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              audioID,
				"title":           displayTitle,
				"original_name":   canonicalName,
				"transcript_text": transcriptText,
				"summary_text":    "Review summary.",
				"word_count":      4,
				"status":          "completed",
				"quality_warning": qualityWarning,
				"omitted_ranges":  omittedRanges,
				"coverage":        cov,
				"created_at":      "2026-12-31T10:00:00Z",
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/audio/transcriptions/"+audioID:
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			lastRenameBody = body
			if cn, ok := body["canonical_name"]; ok && strings.TrimSpace(cn) != "" {
				canonicalName = strings.TrimSpace(cn)
			} else if n, ok := body["name"]; ok {
				canonicalName = strings.TrimSpace(n)
			}
			io.WriteString(w, `{}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/audio/transcriptions/"+audioID+"/chat":
			io.WriteString(w, `{"messages":[]}`)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/preferences"):
			io.WriteString(w, `{"favorite":false,"archived":false,"tags":["j4"]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	dir := t.TempDir()

	// Step 1: Sync partial recording -> new path uses canonical title (not decorated display title).
	out1, _, err := runCLI(t, runSync, "--dir", dir, "--all", "--output", "json")
	if err != nil {
		t.Fatal(err)
	}
	var res1 syncResult
	if err := json.Unmarshal([]byte(out1), &res1); err != nil {
		t.Fatal(err)
	}
	if res1.Created != 1 || len(res1.Entries) != 1 {
		t.Fatalf("res1 = %+v", res1)
	}
	expectedPath := filepath.Join(dir, "design-review-audio-"+audioID+".md")
	if res1.Entries[0].Path != expectedPath {
		t.Fatalf("new sync path = %q, want canonical %q", res1.Entries[0].Path, expectedPath)
	}
	if res1.Entries[0].Coverage == nil || !res1.Entries[0].Coverage.IsPartial {
		t.Fatalf("sync entry missing partial coverage: %+v", res1.Entries[0])
	}
	note1, _ := os.ReadFile(expectedPath)
	text1 := string(note1)
	for _, want := range []string{
		`title: "Design review"`,
		"coverage: partial",
		"missing_ranges_count: 1",
		"# Design review",
		"> **Partial transcript warning:** Omitted 1 silent section.",
		"> **Missing ranges:** 0:12–0:45 (silence)",
		"Original spoken words survive.",
	} {
		if !strings.Contains(text1, want) {
			t.Fatalf("step 1 note missing %q:\n%s", want, text1)
		}
	}
	if strings.Index(text1, "Partial transcript warning:") > strings.Index(text1, "## Summary") {
		t.Fatalf("warning should appear before Summary:\n%s", text1)
	}

	// Step 2: Deliberate rename containing "[Partial transcript]" sends canonical_name and keeps file path stable.
	if _, _, err := runCLI(t, runItems, "rename", "audio:"+audioID, "[Partial transcript] Design review"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotCanonical := lastRenameBody["canonical_name"]
	gotName := lastRenameBody["name"]
	mu.Unlock()
	if gotCanonical != "[Partial transcript] Design review" || gotName != "[Partial transcript] Design review" {
		t.Fatalf("rename payload must send both name and canonical_name, got %v", lastRenameBody)
	}

	out2, _, err := runCLI(t, runSync, "--dir", dir, "--all", "--output", "json")
	if err != nil {
		t.Fatal(err)
	}
	var res2 syncResult
	if err := json.Unmarshal([]byte(out2), &res2); err != nil {
		t.Fatal(err)
	}
	if res2.Updated != 1 || res2.Entries[0].Path != expectedPath {
		t.Fatalf("rename sync must update same path, got %+v", res2)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.md"))
	if len(files) != 1 || files[0] != expectedPath {
		t.Fatalf("sync must never rename or duplicate existing files: %v", files)
	}
	note2, _ := os.ReadFile(expectedPath)
	if !strings.Contains(string(note2), `title: "[Partial transcript] Design review"`) || !strings.Contains(string(note2), "> **Partial transcript warning:**") {
		t.Fatalf("step 2 note lost deliberate title or warning:\n%s", note2)
	}

	// Step 3: Repair removes stale partial warning while keeping deliberate title, stable path, and words.
	mu.Lock()
	qualityWarning = ""
	omittedRanges = nil
	mu.Unlock()

	out3, _, err := runCLI(t, runSync, "--dir", dir, "--all", "--output", "json")
	if err != nil {
		t.Fatal(err)
	}
	var res3 syncResult
	if err := json.Unmarshal([]byte(out3), &res3); err != nil {
		t.Fatal(err)
	}
	if res3.Updated != 1 || res3.Entries[0].Path != expectedPath {
		t.Fatalf("repair sync must update same path, got %+v", res3)
	}
	if res3.Entries[0].Coverage == nil || res3.Entries[0].Coverage.Status != "complete" || res3.Entries[0].Coverage.IsPartial {
		t.Fatalf("repaired sync entry coverage = %+v", res3.Entries[0].Coverage)
	}
	note3, _ := os.ReadFile(expectedPath)
	text3 := string(note3)
	if strings.Contains(text3, "Partial transcript warning:") || strings.Contains(text3, "missing_ranges_count:") {
		t.Fatalf("stale partial warning survived repair:\n%s", text3)
	}
	for _, want := range []string{
		`title: "[Partial transcript] Design review"`,
		"coverage: complete",
		"# [Partial transcript] Design review",
		"Original spoken words survive.",
	} {
		if !strings.Contains(text3, want) {
			t.Fatalf("repaired note missing %q:\n%s", want, text3)
		}
	}

	// Step 4: An existing file created by an older binary with a warning prefix in its filename is never renamed.
	legacyDir := t.TempDir()
	legacyPath := filepath.Join(legacyDir, "partial-transcript-design-review-audio-"+audioID+".md")
	legacyContent := "---\nmedia_tools_id: \"audio:" + audioID + "\"\ntitle: \"Old\"\n---\n\n# Old\n"
	if err := os.WriteFile(legacyPath, []byte(legacyContent), 0o644); err != nil {
		t.Fatal(err)
	}
	out4, _, err := runCLI(t, runSync, "--dir", legacyDir, "--all", "--output", "json")
	if err != nil {
		t.Fatal(err)
	}
	var res4 syncResult
	if err := json.Unmarshal([]byte(out4), &res4); err != nil {
		t.Fatal(err)
	}
	if res4.Updated != 1 || res4.Entries[0].Path != legacyPath {
		t.Fatalf("legacy file must be updated in place, got %+v", res4)
	}
	legacyFiles, _ := filepath.Glob(filepath.Join(legacyDir, "*.md"))
	if len(legacyFiles) != 1 || legacyFiles[0] != legacyPath {
		t.Fatalf("legacy filename was renamed or duplicated: %v", legacyFiles)
	}
}

func TestSyncLegacyQualityWarningWithoutRangesAndMultilineWarning(t *testing.T) {
	withTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/library/items":
			io.WriteString(w, `{"data":[{"id":"`+audioID+`","item_type":"audio","title":"Legacy memo","status":"completed","quality_warning":"Line one\nLine two","tags":[],"created_at":"2026-12-31T10:00:00Z"}],"page":1,"total_pages":1}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/audio/transcriptions/"+audioID:
			io.WriteString(w, `{"id":"`+audioID+`","original_name":"Legacy memo","transcript_text":"Raw words.","status":"completed","quality_warning":"Line one\nLine two","created_at":"2026-12-31T10:00:00Z"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/audio/transcriptions/"+audioID+"/chat":
			io.WriteString(w, `{"messages":[]}`)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/preferences"):
			io.WriteString(w, `{"favorite":false,"archived":false,"tags":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	dir := t.TempDir()
	if _, _, err := runCLI(t, runSync, "--dir", dir, "--all"); err != nil {
		t.Fatal(err)
	}
	notePath := filepath.Join(dir, "legacy-memo-audio-"+audioID+".md")
	data, err := os.ReadFile(notePath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{
		"coverage: partial",
		"missing_ranges_count: 0",
		"> **Partial transcript warning:** Line one\n> Line two",
		"> **Missing ranges:** Exact missing time ranges are not available for this recording.",
		"Raw words.",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("legacy sync note missing %q:\n%s", want, text)
		}
	}
}

func TestSyncLeavesNoteIntactIfRetryStartsAfterListing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "Original.md")
	before := "---\nmedia_tools_id: \"audio:" + audioID + "\"\n---\n\nOriginal transcript and gap warning.\n"
	if err := os.WriteFile(path, []byte(before), 0600); err != nil {
		t.Fatal(err)
	}
	withTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/library/items":
			io.WriteString(w, `{"data":[{"id":"`+audioID+`","item_type":"audio","status":"completed","title":"Original"}]}`)
		case "/api/v1/audio/transcriptions/" + audioID:
			io.WriteString(w, `{"id":"`+audioID+`","status":"processing","original_name":"Original"}`)
		default:
			io.WriteString(w, `{}`)
		}
	}))
	out, _, err := runCLI(t, runSync, "--all", "--dir", dir)
	if data, readErr := os.ReadFile(path); readErr != nil || string(data) != before {
		t.Fatalf("sync overwrote previous note during retry: %q, %v", data, readErr)
	}
	if err == nil || !strings.Contains(out, "failed") {
		t.Fatalf("sync omitted retry conflict %q, %v", out, err)
	}
}

func TestResumePartialStatusAloneWarns(t *testing.T) {
	withTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"id":"`+audioID+`","status":"completed","transcript_text":"Some words.","coverage":{"status":"partial"}}`)
	}))
	var stdout, stderr bytes.Buffer
	err := runTranscribe([]string{"--resume", "audio:" + audioID}, &stdout, &stderr)
	if err != nil || stdout.String() != "Some words.\n" || !strings.Contains(stderr.String(), "Warning: partial transcript") {
		t.Fatalf("missing partial warning: stdout=%q stderr=%q err=%v", stdout.String(), stderr.String(), err)
	}
}

func TestLegacyAudioListingsCannotProveCompleteness(t *testing.T) {
	withTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/library/items":
			io.WriteString(w, `{"data":[{"item_type":"audio","id":"`+audioID+`","title":"Memo","status":"completed"}],"page":1,"total_pages":1}`)
		case "/api/v1/collections":
			io.WriteString(w, `[{"id":"`+colID+`","name":"Notes"}]`)
		case "/api/v1/collections/" + colID:
			io.WriteString(w, `{"id":"`+colID+`","name":"Notes","items":[{"item_type":"audio","item_id":"`+audioID+`","item_title":"Memo","item_status":"completed"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	for _, args := range [][]string{{"list"}, {"search", "Memo"}, {"collection", "Notes"}} {
		t.Run(args[0], func(t *testing.T) {
			run := runItems
			collection := args[0] == "collection"
			if collection {
				run, args = runCollection, args[1:]
			}
			out, _, err := runCLI(t, run, append(args, "--output", "json")...)
			if err != nil {
				t.Fatal(err)
			}
			var rows []collectionMemberItem
			if collection {
				var view collectionDetailView
				if err := json.Unmarshal([]byte(out), &view); err != nil {
					t.Fatal(err)
				}
				rows = view.Items
			} else if err := json.Unmarshal([]byte(out), &rows); err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].Coverage == nil || rows[0].Coverage.Status != "unknown" || rows[0].Coverage.IsPartial {
				t.Fatalf("legacy row misclassified: %s", out)
			}
			out, _, err = runCLI(t, run, args...)
			if err != nil || !strings.Contains(out, "[coverage unknown] Memo") {
				t.Fatalf("text %q, err %v", out, err)
			}
		})
	}
}

func TestCompletedAudioUnknownCoverageWarnsWithoutChangingWords(t *testing.T) {
	withTestAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"id":"`+audioID+`","status":"completed","transcript_text":"Some words.","coverage":{"status":"unknown"}}`)
	}))
	out, warn, err := runCLI(t, runTranscribe, "--resume", "audio:"+audioID)
	if err != nil || out != "Some words.\n" || !strings.Contains(warn, "coverage unknown") || !strings.Contains(warn, "mta items get audio:"+audioID) {
		t.Fatalf("out %q warn %q err %v", out, warn, err)
	}
}
