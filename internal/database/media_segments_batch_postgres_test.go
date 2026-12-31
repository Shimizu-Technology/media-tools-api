package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

func openPostgresProtocolDB(t *testing.T, simple bool) *DB {
	t.Helper()
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	mode := pgx.QueryExecModeCacheStatement
	if simple {
		mode = pgx.QueryExecModeSimpleProtocol
	}
	db, _ := openTracedPostgresDB(t, databaseURL, mode, 0)
	if err := db.RunMigrations(filepath.Join("..", "..", "migrations")); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	return db
}

func insertTestTranscriptWithJob(t *testing.T, db *DB) (string, JobLease) {
	t.Helper()
	ctx := context.Background()
	var id string
	ytID := uuid.NewString()[:11]
	if err := db.QueryRowContext(ctx, `
		INSERT INTO transcripts (youtube_url, youtube_id, status)
		VALUES ($1, $2, 'processing')
		RETURNING id`, "https://www.youtube.com/watch?v="+ytID, ytID).Scan(&id); err != nil {
		t.Fatalf("insert test transcript: %v", err)
	}
	var job models.BackgroundJob
	owner := "test-transcript-worker/" + uuid.NewString()
	if err := db.GetContext(ctx, &job, `
		INSERT INTO background_jobs (
			job_type, resource_id, payload, status, attempts,
			locked_by, locked_at, lease_expires_at, lease_token
		)
		VALUES (
			'transcript_extraction', $1, '{}'::jsonb, 'running', 1,
			$2, NOW(), clock_timestamp() + INTERVAL '5 minutes', gen_random_uuid()
		)
		RETURNING `+backgroundJobColumns, id, owner); err != nil {
		t.Fatalf("insert transcript background job: %v", err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), `DELETE FROM background_jobs WHERE resource_id = $1`, id); err != nil {
			t.Errorf("clean up segment fixture: %v", err)
		}
		if _, err := db.ExecContext(context.Background(), `DELETE FROM transcripts WHERE id = $1`, id); err != nil {
			t.Errorf("clean up segment fixture: %v", err)
		}
	})
	return id, JobLease{JobID: job.ID, Owner: owner, Token: *job.LeaseToken}
}

func TestMediaSegmentsBatchBlanksGapsCitationsBothProtocols(t *testing.T) {
	for _, tc := range segmentProtocols {
		t.Run(tc.name, func(t *testing.T) {
			db := openPostgresProtocolDB(t, tc.mode == pgx.QueryExecModeSimpleProtocol)
			ctx := context.Background()

			// 1. Audio with >2 batches (1,120 entries), blanks at edges and batch
			// boundaries, whitespace trimming, and timestamp gaps.
			audioID := insertTestAudio(t, db, "pending")
			lease := claimAudioLeaseForTest(t, db, audioID, "batch-audio-worker/"+uuid.NewString())
			if _, started, err := db.StartAudioTranscription(ctx, lease, audioID); err != nil || !started {
				t.Fatalf("start audio: started=%t err=%v", started, err)
			}

			const total = 1120
			blankIdx := map[int]bool{0: true, 2: true, 499: true, 500: true, 501: true, 1000: true, total - 1: true}
			segments := make([]models.MediaSegment, total)
			expectedNonBlank := 0
			for i := 0; i < total; i++ {
				// Leave an intentional 500ms gap between consecutive passages.
				start := int64(i * 3500)
				end := start + 3000
				if blankIdx[i] {
					segments[i] = models.MediaSegment{StartMS: &start, EndMS: &end, Text: "   \t\n  "}
					continue
				}
				expectedNonBlank++
				switch i {
				case 1:
					segments[i] = models.MediaSegment{StartMS: &start, EndMS: &end, Text: "  earlyalpha milestone citation opening  "}
				case total - 2:
					segments[i] = models.MediaSegment{StartMS: &start, EndMS: &end, Text: "  lateomega closing action decision  "}
				default:
					segments[i] = models.MediaSegment{StartMS: &start, EndMS: &end, Text: fmt.Sprintf("  passage %d with ordered playback timing  ", i)}
				}
			}

			audio := &models.AudioTranscription{
				ID:                 audioID,
				Duration:           float64(total) * 3.5,
				Language:           "en",
				TranscriptText:     "earlyalpha milestone citation opening ... lateomega closing action decision",
				WordCount:          expectedNonBlank * 5,
				Status:             "completed",
				ProcessingStage:    "completed",
				ProcessingProgress: 100,
				OmittedRanges:      json.RawMessage(`[]`),
				FormattingStatus:   "none",
			}

			updated, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, lease, audio, segments)
			if err != nil || !updated {
				t.Fatalf("complete audio: updated=%t err=%v", updated, err)
			}

			// Verify blanks were not mutated and non-blanks received IDs mapped by ordinal.
			seenIDs := make(map[string]int, expectedNonBlank)
			for i, seg := range segments {
				if blankIdx[i] {
					if seg.ID != "" || !seg.CreatedAt.IsZero() {
						t.Fatalf("blank segment %d was mutated: id=%q createdAt=%v", i, seg.ID, seg.CreatedAt)
					}
					continue
				}
				if seg.ID == "" || seg.CreatedAt.IsZero() {
					t.Fatalf("segment %d missing returned metadata: id=%q createdAt=%v", i, seg.ID, seg.CreatedAt)
				}
				if seg.Ordinal != i || seg.ItemType != "audio" || seg.ItemID != audioID {
					t.Fatalf("segment %d metadata mismatch: ordinal=%d type=%q itemID=%q", i, seg.Ordinal, seg.ItemType, seg.ItemID)
				}
				if strings.TrimSpace(seg.Text) != seg.Text {
					t.Fatalf("segment %d text not trimmed: %q", i, seg.Text)
				}
				if prev, dup := seenIDs[seg.ID]; dup {
					t.Fatalf("duplicate segment ID %q for ordinals %d and %d", seg.ID, prev, i)
				}
				seenIDs[seg.ID] = i
			}

			listed, err := db.ListMediaSegments(ctx, "audio", audioID)
			if err != nil {
				t.Fatalf("list audio segments: %v", err)
			}
			if len(listed) != expectedNonBlank {
				t.Fatalf("listed audio segments = %d, want %d", len(listed), expectedNonBlank)
			}
			for i, row := range listed {
				if i > 0 && row.Ordinal <= listed[i-1].Ordinal {
					t.Fatalf("segments out of order at %d: %d <= %d", i, row.Ordinal, listed[i-1].Ordinal)
				}
				src := segments[row.Ordinal]
				if row.ID != src.ID || row.Text != src.Text || *row.StartMS != *src.StartMS || *row.EndMS != *src.EndMS {
					t.Fatalf("ordinal %d mismatch between returned slice and DB row", row.Ordinal)
				}
			}

			// Verify early and late citations resolve via full-text search with exact IDs and timestamps.
			earlyHits, err := db.SearchMediaSegments(ctx, "audio", audioID, "earlyalpha", 6)
			if err != nil {
				t.Fatalf("search early audio citation: %v", err)
			}
			foundEarly := false
			for _, h := range earlyHits {
				if h.Ordinal == 1 && h.ID == segments[1].ID && *h.StartMS == 3500 && *h.EndMS == 6500 {
					foundEarly = true
				}
			}
			if !foundEarly {
				t.Fatalf("early audio citation (ordinal 1) not found in search hits: %+v", earlyHits)
			}

			lateHits, err := db.SearchMediaSegments(ctx, "audio", audioID, "lateomega", 6)
			if err != nil {
				t.Fatalf("search late audio citation: %v", err)
			}
			foundLate := false
			for _, h := range lateHits {
				if h.Ordinal == total-2 && h.ID == segments[total-2].ID && *h.StartMS == int64((total-2)*3500) {
					foundLate = true
				}
			}
			if !foundLate {
				t.Fatalf("late audio citation (ordinal %d) not found in search hits: %+v", total-2, lateHits)
			}

			// 2. PDF pages spanning >1 batch (620 entries, multiple chunks per page, blanks).
			const pdfTotal = 620
			pdfSegments := make([]models.MediaSegment, pdfTotal)
			for i := 0; i < pdfTotal; i++ {
				page := (i / 5) + 1
				if i == 10 || i == 500 {
					pdfSegments[i] = models.MediaSegment{PageNumber: &page, Text: "   "}
					continue
				}
				text := fmt.Sprintf("Page %d paragraph %d content.", page, i)
				if i == 0 {
					text = "pdfearlycover executive summary page one"
				}
				if i == pdfTotal-1 {
					text = "pdflateappendix final signature page"
				}
				pdfSegments[i] = models.MediaSegment{PageNumber: &page, Text: text}
			}
			pdfDoc := &models.PDFExtraction{
				Filename:     uuid.NewString() + ".pdf",
				OriginalName: "batch-test.pdf",
				PageCount:    (pdfTotal / 5) + 1,
				TextContent:  "pdfearlycover ... pdflateappendix",
				WordCount:    pdfTotal * 4,
				Status:       "completed",
			}
			if err := db.CreatePDFExtractionWithSegments(ctx, pdfDoc, pdfSegments); err != nil {
				t.Fatalf("create PDF with segments: %v", err)
			}
			t.Cleanup(func() {
				if _, err := db.ExecContext(context.Background(), `DELETE FROM pdf_extractions WHERE id = $1`, pdfDoc.ID); err != nil {
					t.Errorf("clean up segment fixture: %v", err)
				}
			})
			pdfListed, err := db.ListMediaSegments(ctx, "pdf", pdfDoc.ID)
			if err != nil {
				t.Fatalf("list PDF segments: %v", err)
			}
			if len(pdfListed) != pdfTotal-2 {
				t.Fatalf("listed PDF segments = %d, want %d", len(pdfListed), pdfTotal-2)
			}
			pdfLate, err := db.SearchMediaSegments(ctx, "pdf", pdfDoc.ID, "pdflateappendix", 6)
			if err != nil {
				t.Fatalf("search late PDF citation: %v", err)
			}
			wantLastPage := ((pdfTotal - 1) / 5) + 1
			foundPDFLate := false
			for _, h := range pdfLate {
				if h.Ordinal == pdfTotal-1 && h.ID == pdfSegments[pdfTotal-1].ID && h.PageNumber != nil && *h.PageNumber == wantLastPage && h.StartMS == nil && h.EndMS == nil {
					foundPDFLate = true
				}
			}
			if !foundPDFLate {
				t.Fatalf("late PDF citation (page %d) not found in %+v", wantLastPage, pdfLate)
			}

			// 3. Video transcript timestamps spanning >1 batch (610 entries).
			trID, trLease := insertTestTranscriptWithJob(t, db)
			const trTotal = 610
			trSegments := make([]models.MediaSegment, trTotal)
			for i := 0; i < trTotal; i++ {
				start := int64(i * 4000)
				end := start + 3800
				if i == 500 {
					trSegments[i] = models.MediaSegment{StartMS: &start, EndMS: &end, Text: ""}
					continue
				}
				text := fmt.Sprintf("Video caption %d at %dms", i, start)
				if i == trTotal-1 {
					text = "videolatechapter outro timestamp citation"
				}
				trSegments[i] = models.MediaSegment{StartMS: &start, EndMS: &end, Text: text}
			}
			tr := &models.Transcript{
				ID:             trID,
				Title:          "Batch Video Test",
				ChannelName:    "Test Channel",
				Duration:       trTotal * 4,
				Language:       "en",
				TranscriptText: "Video caption 0 ... videolatechapter outro timestamp citation",
				WordCount:      trTotal * 4,
				Status:         models.StatusCompleted,
			}
			if err := db.CompleteTranscriptWithSegmentsWithLease(ctx, trLease, tr, trSegments); err != nil {
				t.Fatalf("complete transcript with segments: %v", err)
			}
			trListed, err := db.ListMediaSegments(ctx, "transcript", trID)
			if err != nil {
				t.Fatalf("list transcript segments: %v", err)
			}
			if len(trListed) != trTotal-1 {
				t.Fatalf("listed transcript segments = %d, want %d", len(trListed), trTotal-1)
			}
			trLate, err := db.SearchMediaSegments(ctx, "transcript", trID, "videolatechapter", 6)
			if err != nil {
				t.Fatalf("search late video citation: %v", err)
			}
			foundVideoLate := false
			for _, h := range trLate {
				if h.Ordinal == trTotal-1 && h.ID == trSegments[trTotal-1].ID && *h.StartMS == int64((trTotal-1)*4000) && h.PageNumber == nil {
					foundVideoLate = true
				}
			}
			if !foundVideoLate {
				t.Fatalf("late video citation not found in %+v", trLate)
			}
		})
	}
}

func startSegmentReplacement(t *testing.T, ctx context.Context, db *DB) (string, JobLease, []models.MediaSegment, string) {
	t.Helper()

	// Publish a complete v1 audio item with 10 valid segments.
	audioID := insertTestAudio(t, db, "pending")
	leaseV1 := claimAudioLeaseForTest(t, db, audioID, "rollback-v1/"+uuid.NewString())
	if _, started, err := db.StartAudioTranscription(ctx, leaseV1, audioID); err != nil || !started {
		t.Fatalf("start v1: started=%t err=%v", started, err)
	}
	v1Segments, v1Text := generateSyntheticAudioSegments(10)
	v1Segments[9].Text += " oldcitation"
	v1Text += " oldcitation"
	v1Audio := completedSegmentAudio(audioID, v1Text, 10)
	if updated, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, leaseV1, v1Audio, v1Segments); err != nil || !updated {
		t.Fatalf("complete v1: updated=%t err=%v", updated, err)
	}
	v1Before, err := db.ListMediaSegments(ctx, "audio", audioID)
	if err != nil || len(v1Before) != 10 {
		t.Fatalf("list v1 segments = (%d, %v), want (10, nil)", len(v1Before), err)
	}

	// Moving audio back to 'pending' triggers automatic enqueue of a new audio_transcription job.
	if _, err := db.ExecContext(ctx, `
		UPDATE audio_transcriptions SET status = 'pending', processing_stage = 'queued' WHERE id = $1`, audioID); err != nil {
		t.Fatalf("reopen audio as pending for retry: %v", err)
	}
	retryOwner := "rollback-v2/" + uuid.NewString()
	leaseV2 := claimAudioLeaseForTest(t, db, audioID, retryOwner)
	if _, started, err := db.StartAudioTranscription(ctx, leaseV2, audioID); err != nil || !started {
		t.Fatalf("start retry v2: started=%t err=%v", started, err)
	}

	return audioID, leaseV2, v1Before, v1Text
}

func requirePriorCitation(t *testing.T, ctx context.Context, db *DB, id string, old []models.MediaSegment) {
	t.Helper()
	hits, err := db.SearchMediaSegments(ctx, "audio", id, "oldcitation", 2)
	// Search returns neighboring rows for context, ordered by ordinal.
	if err != nil || len(hits) != 2 || hits[1].ID != old[9].ID || hits[1].StartMS == nil || *hits[1].StartMS != 27000 {
		t.Fatalf("prior citation changed: hits=%v err=%v", hits, err)
	}
}

func requireSegmentConstraint(t *testing.T, err error, name string, segments []models.MediaSegment) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != name {
		t.Fatalf("wanted second batch check violation %s, got %v", name, err)
	}
	if segments[mediaSegmentBatchSize-1].ID == "" {
		t.Fatal("first batch never returned its IDs")
	}
}

func TestMediaSegmentsBatchRollbackPreservesPriorResult(t *testing.T) {
	for _, proto := range segmentProtocols {
		t.Run(proto.name, func(t *testing.T) {
			checkBatchRollbackPreservesPriorResult(t, openPostgresProtocolDB(t, proto.mode == pgx.QueryExecModeSimpleProtocol))
		})
	}
}

func checkBatchRollbackPreservesPriorResult(t *testing.T, db *DB) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	audioID, leaseV2, v1Before, v1Text := startSegmentReplacement(t, ctx, db)
	requirePriorCitation(t, ctx, db, audioID, v1Before)
	v2Segments, v2Text := generateSyntheticAudioSegments(650)
	badStart := int64(5000)
	badEnd := int64(1000) // Violates CHECK (end_ms >= start_ms) in batch 2 (ordinal 600).
	v2Segments[600].StartMS = &badStart
	v2Segments[600].EndMS = &badEnd

	v2Audio := completedSegmentAudio(audioID, v2Text, 650)
	updated, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, leaseV2, v2Audio, v2Segments)
	if err == nil || updated {
		t.Fatalf("expected second-batch constraint failure to fail and roll back, got updated=%t err=%v", updated, err)
	}

	requireSegmentConstraint(t, err, "media_segments_time_check", v2Segments)
	requirePriorCitation(t, ctx, db, audioID, v1Before)
	// Prior complete transcript text, source_revision, and exact v1 segment UUIDs must be intact.
	var savedText string
	var rev int64
	if err := db.QueryRowContext(ctx, `SELECT transcript_text, source_revision FROM audio_transcriptions WHERE id = $1`, audioID).Scan(&savedText, &rev); err != nil {
		t.Fatalf("query audio after rollback: %v", err)
	}
	if savedText != v1Text || rev != 1 {
		t.Fatalf("audio after rollback = (rev=%d, textLen=%d), want (rev=1, textLen=%d)", rev, len(savedText), len(v1Text))
	}
	v1After, err := db.ListMediaSegments(ctx, "audio", audioID)
	if err != nil {
		t.Fatalf("list segments after rollback: %v", err)
	}
	if len(v1After) != len(v1Before) {
		t.Fatalf("segment count after rollback = %d, want %d", len(v1After), len(v1Before))
	}
	for i := range v1Before {
		if v1After[i].ID != v1Before[i].ID || v1After[i].Ordinal != v1Before[i].Ordinal || v1After[i].Text != v1Before[i].Text {
			t.Fatalf("prior segment %d changed after failed batch rollback", i)
		}
	}
	var jobStatus string
	if err := db.GetContext(ctx, &jobStatus, `SELECT status FROM background_jobs WHERE id = $1`, leaseV2.JobID); err != nil {
		t.Fatalf("query retry job after rollback: %v", err)
	}
	if jobStatus != "running" {
		t.Fatalf("retry job status after rollback = %q, want running", jobStatus)
	}

	// Also verify PDF creation rolls back completely if batch 2 fails page_number check.
	pdfSegs := make([]models.MediaSegment, 620)
	for i := range pdfSegs {
		page := (i / 5) + 1
		if i == 550 {
			page = 0 // Violates CHECK (page_number IS NULL OR page_number > 0) in batch 2.
		}
		pdfSegs[i] = models.MediaSegment{PageNumber: &page, Text: fmt.Sprintf("PDF rollback segment %d", i)}
	}
	badPDF := &models.PDFExtraction{
		Filename:     uuid.NewString() + ".pdf",
		OriginalName: "rollback-test.pdf",
		PageCount:    124,
		TextContent:  "PDF rollback test",
		WordCount:    620,
		Status:       "completed",
	}
	err = db.CreatePDFExtractionWithSegments(ctx, badPDF, pdfSegs)
	requireSegmentConstraint(t, err, "media_segments_page_check", pdfSegs)
	var pdfCount int
	if err := db.GetContext(ctx, &pdfCount, `SELECT COUNT(*) FROM pdf_extractions WHERE filename = $1`, badPDF.Filename); err != nil {
		t.Fatalf("count rolled-back pdf: %v", err)
	}
	if pdfCount != 0 {
		t.Fatalf("rolled-back pdf count = %d, want 0", pdfCount)
	}
}

// Hold a real transaction between its two INSERTs. A second finalizer
// must wait on the claim, while an independent reader sees only v1.
func TestMediaSegmentsConcurrentReplacement(t *testing.T) {
	reader := openPostgresProtocolDB(t, false)
	writer, tracer := openTracedPostgresDB(t, os.Getenv("TEST_DATABASE_URL"), pgx.QueryExecModeCacheStatement, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	var workers sync.WaitGroup
	defer func() { cancel(); workers.Wait() }()
	id, lease, old, _ := startSegmentReplacement(t, ctx, reader)
	paused := make(chan int, 1)
	resume := make(chan struct{})
	inserts := 0
	tracer.beforeQuery = func(ctx context.Context, conn *pgx.Conn, sql string) {
		if !strings.HasPrefix(strings.TrimSpace(sql), "INSERT INTO media_segments") {
			return
		}
		inserts++
		if inserts == 2 {
			paused <- int(conn.PgConn().PID())
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
	}
	publish := func(db *DB, count int) <-chan error {
		done := make(chan error, 1)
		workers.Add(1)
		go func() {
			defer workers.Done()
			segs, text := generateSyntheticAudioSegments(count)
			audio := completedSegmentAudio(id, text, count)
			updated, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, lease, audio, segs)
			if updated != (err == nil) {
				err = fmt.Errorf("unexpected completion state updated=%t err=%v", updated, err)
			}
			done <- err
		}()
		return done
	}
	first := publish(writer, 650)
	var pid int
	select {
	case pid = <-paused:
	case err := <-first:
		t.Fatalf("writer finished before second batch: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	second := publish(reader, 710)
	waitForFixtureLock(t, ctx, reader, pid, second)
	during, err := reader.ListMediaSegments(ctx, "audio", id)
	if err != nil || len(during) != len(old) {
		t.Fatalf("partial replacement visible: %d rows, %v", len(during), err)
	}
	for i := range during {
		if during[i].ID != old[i].ID {
			t.Fatalf("uncommitted row %d visible", i)
		}
	}
	requirePriorCitation(t, ctx, reader, id, old)
	close(resume)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("duplicate writer: %v", err)
	}
	after, err := reader.ListMediaSegments(ctx, "audio", id)
	if err != nil || len(after) != 650 || after[649].Ordinal != 649 {
		t.Fatalf("replacement has %d rows: %v", len(after), err)
	}
	var rev int64
	if err := reader.GetContext(ctx, &rev, "SELECT source_revision FROM audio_transcriptions WHERE id=$1", id); err != nil || rev != 2 {
		t.Fatalf("revision=%d, err=%v", rev, err)
	}
	if err := reader.DeleteAudioTranscription(ctx, id); err != nil {
		t.Fatal(err)
	}
	if rows, err := reader.ListMediaSegments(ctx, "audio", id); err != nil || len(rows) != 0 {
		t.Fatalf("after deletion %d rows: %v", len(rows), err)
	}
}

func TestMediaSegmentsBatchLeaseFenceDuplicateAndDeletion(t *testing.T) {
	for _, proto := range segmentProtocols {
		t.Run(proto.name, func(t *testing.T) {
			checkBatchLeaseFenceDuplicateAndDeletion(t, openPostgresProtocolDB(t, proto.mode == pgx.QueryExecModeSimpleProtocol))
		})
	}
}

func checkBatchLeaseFenceDuplicateAndDeletion(t *testing.T, db *DB) {
	ctx := context.Background()

	audioID := insertTestAudio(t, db, "pending")
	lease1 := claimAudioLeaseForTest(t, db, audioID, "fence-worker-1/"+uuid.NewString())
	if _, started, err := db.StartAudioTranscription(ctx, lease1, audioID); err != nil || !started {
		t.Fatalf("start lease1: started=%t err=%v", started, err)
	}

	// Expire lease1 and reclaim with lease2.
	if err := db.ExpireBackgroundJobLeaseWithLease(ctx, lease1); err != nil {
		t.Fatalf("expire lease1: %v", err)
	}
	lease2 := claimAudioLeaseForTest(t, db, audioID, "fence-worker-2/"+uuid.NewString())

	// Stale lease1 tries to publish 600 segments -> rejected with ErrJobLeaseLost.
	staleSegs, staleText := generateSyntheticAudioSegments(600)
	staleAudio := completedSegmentAudio(audioID, staleText, 600)
	if updated, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, lease1, staleAudio, staleSegs); !errors.Is(err, ErrJobLeaseLost) || updated {
		t.Fatalf("stale lease1 publish = (%t, %v), want (false, ErrJobLeaseLost)", updated, err)
	}
	if existing, err := db.ListMediaSegments(ctx, "audio", audioID); err != nil || len(existing) != 0 {
		t.Fatalf("stale lease left segments behind: len=%d err=%v", len(existing), err)
	}

	// Active lease2 publishes 600 segments cleanly.
	liveSegs, liveText := generateSyntheticAudioSegments(600)
	liveAudio := completedSegmentAudio(audioID, liveText, 600)
	if updated, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, lease2, liveAudio, liveSegs); err != nil || !updated {
		t.Fatalf("active lease2 publish = (%t, %v), want (true, nil)", updated, err)
	}

	// Duplicate publication attempt with the now-closed lease2 is rejected.
	if updated, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, lease2, liveAudio, liveSegs); !errors.Is(err, ErrJobLeaseLost) || updated {
		t.Fatalf("duplicate publish = (%t, %v), want (false, ErrJobLeaseLost)", updated, err)
	}
	var rev int64
	if err := db.GetContext(ctx, &rev, `SELECT source_revision FROM audio_transcriptions WHERE id = $1`, audioID); err != nil {
		t.Fatalf("read source_revision: %v", err)
	}
	if rev != 1 {
		t.Fatalf("source_revision = %d, want 1", rev)
	}

	// Deleting the item removes all 600 segments and blocks late legacy backfill.
	if err := db.DeleteAudioTranscription(ctx, audioID); err != nil {
		t.Fatalf("delete audio transcription: %v", err)
	}
	if remaining, err := db.ListMediaSegments(ctx, "audio", audioID); err != nil || len(remaining) != 0 {
		t.Fatalf("segments after deletion = (%d, %v), want (0, nil)", len(remaining), err)
	}
	if err := db.EnsureLegacyMediaSegments(ctx, "audio", audioID, liveText, liveSegs[:5], nil); err == nil {
		t.Fatal("expected EnsureLegacyMediaSegments to fail after item deletion")
	}
}

func TestMediaSegmentsConcurrentLegacyBackfillNoCollision(t *testing.T) {
	db := openPostgresProtocolDB(t, false)
	ctx := context.Background()

	pdfDoc := &models.PDFExtraction{
		Filename:     uuid.NewString() + ".pdf",
		OriginalName: "concurrent-backfill.pdf",
		PageCount:    120,
		TextContent:  "legacy pdf text without initial segments",
		WordCount:    600,
		Status:       "completed",
	}
	if err := db.CreatePDFExtractionWithSegments(ctx, pdfDoc, nil); err != nil {
		t.Fatalf("create empty-segment pdf: %v", err)
	}
	t.Cleanup(func() {
		if _, err := db.ExecContext(context.Background(), `DELETE FROM pdf_extractions WHERE id = $1`, pdfDoc.ID); err != nil {
			t.Errorf("clean up segment fixture: %v", err)
		}
	})

	const count = 600
	makeSegs := func() []models.MediaSegment {
		segs := make([]models.MediaSegment, count)
		for i := range segs {
			segs[i] = models.MediaSegment{Text: fmt.Sprintf("Legacy chunk %d", i)}
		}
		return segs
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- db.EnsureLegacyMediaSegments(ctx, "pdf", pdfDoc.ID, pdfDoc.TextContent, makeSegs(), nil)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent EnsureLegacyMediaSegments failed: %v", err)
		}
	}
	listed, err := db.ListMediaSegments(ctx, "pdf", pdfDoc.ID)
	if err != nil || len(listed) != count {
		t.Fatalf("listed segments after concurrent backfill = (%d, %v), want (%d, nil)", len(listed), err, count)
	}
}

func TestMediaSegmentsBatchFinalizationUnderLatency(t *testing.T) {
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	openPostgresProtocolDB(t, true) // Migrate before introducing connection latency.
	const rtt = 20 * time.Millisecond

	for _, proto := range segmentProtocols {
		t.Run(proto.name, func(t *testing.T) {
			db, tracer := openTracedPostgresDB(t, databaseURL, proto.mode, rtt)
			ctx := context.Background()
			if err := db.PingContext(ctx); err != nil {
				t.Fatalf("warm ping: %v", err)
			}

			audioID := insertTestAudio(t, db, "pending")
			lease := claimAudioLeaseForTest(t, db, audioID, "latency-worker/"+uuid.NewString())
			if _, started, err := db.StartAudioTranscription(ctx, lease, audioID); err != nil || !started {
				t.Fatalf("start audio: started=%t err=%v", started, err)
			}

			const rows = 3000
			segments, fullText := generateSyntheticAudioSegments(rows)
			audio := completedSegmentAudio(audioID, fullText, rows)

			qBefore := tracer.queries.Load()
			turnsBefore := tracer.turns.Load()
			start := time.Now()
			updated, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, lease, audio, segments)
			elapsed := time.Since(start)
			qDelta := tracer.queries.Load() - qBefore
			if err != nil || !updated {
				t.Fatalf("complete 3000 rows (%s): updated=%t err=%v", proto.name, updated, err)
			}
			turns := tracer.turns.Load() - turnsBefore
			if turns == 0 || elapsed < time.Duration(turns)*rtt {
				t.Fatalf("latency injection missing: %d turns, %v elapsed", turns, elapsed)
			}
			if elapsed >= 15*time.Second {
				t.Fatalf("3000-row finalization under %v RTT took %v, want < 15s", rtt, elapsed)
			}
			if qDelta > 30 {
				t.Fatalf("3000-row finalization executed %d SQL queries, want <= 30", qDelta)
			}
			if segments[0].ID == "" || segments[rows-1].ID == "" {
				t.Fatalf("expected early and late segment IDs to be populated")
			}
			t.Logf("%s 3000-row finalization under %v RTT: %v (%d SQL queries, %d connection turns)", proto.name, rtt, elapsed, qDelta, turns)
		})
	}
}
