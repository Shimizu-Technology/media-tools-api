package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

func TestAudioReplacementCoverageGuardsPostgres(t *testing.T) {
	for _, proto := range segmentProtocols {
		t.Run(proto.name, func(t *testing.T) {
			db := openPostgresProtocolDB(t, proto.mode == pgx.QueryExecModeSimpleProtocol)
			runAudioReplacementCoverageSuite(t, db)
		})
	}
}

func runAudioReplacementCoverageSuite(t *testing.T, db *DB) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	var userID string
	must(db.QueryRowContext(ctx, `
		INSERT INTO users (email, password_hash)
		VALUES (gen_random_uuid()::text || '@replace150.test', 'unused')
		RETURNING id`).Scan(&userID))
	cleanupLeaseFixture(t, db, `DELETE FROM users WHERE id = $1`, userID)
	cleanupLeaseFixture(t, db, `DELETE FROM transcript_chat_sessions WHERE user_id = $1`, userID)

	seedDerivedState := func(audioID, summaryText, chatQuestion string) (string, []models.MediaSegment) {
		t.Helper()
		segs, err := db.ListMediaSegments(ctx, "audio", audioID)
		must(err)
		if len(segs) == 0 {
			t.Fatal("expected seeded segments before attaching derivatives")
		}
		evidenceJSON := `{"summary_citations":[{"segment_id":"` + segs[0].ID + `","item_type":"audio","item_id":"` + audioID + `"}]}`
		_, err = db.ExecContext(ctx, `
			UPDATE audio_transcriptions
			SET formatted_transcript_text = 'Formatted: ' || transcript_text,
				formatting_status = 'completed',
				summary_text = $2,
				key_points = '["Point A"]'::jsonb,
				action_items = '["Action A"]'::jsonb,
				decisions = '["Decision A"]'::jsonb,
				summary_model = 'test-model',
				summary_status = 'completed',
				summary_evidence = $3::jsonb
			WHERE id = $1`, audioID, summaryText, evidenceJSON)
		must(err)

		session, err := db.GetOrCreateChatSession(ctx, "audio", audioID, &userID, nil)
		must(err)
		err = insertChatMessage(ctx, db, &models.TranscriptChatMessage{
			SessionID: session.ID,
			Role:      "user",
			Content:   chatQuestion,
		})
		must(err)
		return session.ID, segs
	}

	startRetry := func(audioID, ownerPrefix string) JobLease {
		t.Helper()
		retryReq := &models.AudioTranscription{
			ID: audioID, Status: "pending", ProcessingStage: "queued", ProcessingProgress: 0,
		}
		_, prepared, err := db.PrepareAudioRetranscriptionForActor(ctx, retryReq, &userID, nil)
		must(err)
		if !prepared {
			t.Fatalf("expected PrepareAudioRetranscriptionForActor to succeed for %s", audioID)
		}
		lease := claimAudioLeaseForTestCtx(ctx, t, db, audioID, ownerPrefix+"/"+uuid.NewString())
		_, started, err := db.StartAudioTranscription(ctx, lease, audioID)
		must(err)
		if !started {
			t.Fatalf("expected StartAudioTranscription to succeed for %s", audioID)
		}
		return lease
	}

	// 1. Complete-to-partial rejection keeps transcript, formatted text, summary, segments, and chat intact.
	t.Run("complete_to_partial_rejected_and_prior_readable_during_retry", func(t *testing.T) {
		audioID := insertTestAudioCtx(ctx, t, db, "pending")
		_, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET user_id=$2, audio_s3_key='recordings/complete.m4a', audio_s3_status='uploaded' WHERE id=$1`, audioID, userID)
		must(err)
		lease1 := claimAudioLeaseForTestCtx(ctx, t, db, audioID, "v1/"+uuid.NewString())
		_, started, err := db.StartAudioTranscription(ctx, lease1, audioID)
		must(err)
		if !started {
			t.Fatal("start v1")
		}
		s0, e0 := int64(0), int64(30000)
		s1, e1 := int64(30000), int64(60000)
		v1Audio := &models.AudioTranscription{
			ID: audioID, Duration: 60, Language: "en",
			TranscriptText: "Complete first half. Complete second half.",
			WordCount:      6, Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
			OmittedRanges: json.RawMessage(`[]`), FormattingStatus: "none",
		}
		out1, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, lease1, v1Audio, []models.MediaSegment{
			{StartMS: &s0, EndMS: &e0, Text: "Complete first half."},
			{StartMS: &s1, EndMS: &e1, Text: "Complete second half."},
		})
		must(err)
		if !out1.Published || out1.Rejected || out1.Audio == nil || out1.Audio.SourceRevision != 1 {
			t.Fatalf("initial complete publish failed: %+v", out1)
		}

		sessionID, v1Segs := seedDerivedState(audioID, "Original complete summary.", "What was decided?")

		// Start retry and verify prior transcript, summary, segments, and chat remain readable in-flight.
		lease2 := startRetry(audioID, "v2-partial")
		must(db.SaveAudioChunkCheckpointWithLease(ctx, lease2, audioID, "chunk-bad", []byte(`{"text":"partial"}`)))

		inFlight, err := db.GetAudioTranscriptionForActor(ctx, audioID, &userID, nil)
		must(err)
		if inFlight.Status != "processing" || inFlight.TranscriptText != v1Audio.TranscriptText ||
			inFlight.SummaryText != "Original complete summary." || inFlight.SourceRevision != 1 {
			t.Fatalf("in-flight retry lost prior readable state: %+v", inFlight)
		}
		inFlightSegs, err := db.ListMediaSegments(ctx, "audio", audioID)
		must(err)
		if len(inFlightSegs) != 2 || inFlightSegs[0].ID != v1Segs[0].ID || inFlightSegs[1].ID != v1Segs[1].ID {
			t.Fatalf("in-flight segments changed: %+v", inFlightSegs)
		}
		inFlightMsgs, err := db.ListChatMessages(ctx, sessionID, 20)
		must(err)
		if len(inFlightMsgs) != 1 || inFlightMsgs[0].Content != "What was decided?" {
			t.Fatalf("in-flight chat lost: %+v", inFlightMsgs)
		}

		// Candidate regresses from complete to partial -> must be rejected.
		partialCand := &models.AudioTranscription{
			ID: audioID, Duration: 60, Language: "en",
			TranscriptText: "Complete first half.", WordCount: 3,
			Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
			QualityWarning:   "Omitted 1 section.",
			OmittedRanges:    json.RawMessage(`[{"start":30,"end":60,"reason":"low confidence"}]`),
			FormattingStatus: "none",
		}
		out2, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, lease2, partialCand, []models.MediaSegment{
			{StartMS: &s0, EndMS: &e0, Text: "Complete first half."},
		})
		must(err)
		if out2.Published || !out2.Rejected || !strings.Contains(out2.RejectionReason, "0:30–1:00") {
			t.Fatalf("expected complete-to-partial rejection with range, got %+v", out2)
		}

		after, err := db.GetAudioTranscriptionForActor(ctx, audioID, &userID, nil)
		must(err)
		if after.Status != "failed" || after.ErrorMessage != out2.RejectionReason ||
			after.TranscriptText != v1Audio.TranscriptText ||
			after.FormattedTranscript != "Formatted: "+v1Audio.TranscriptText ||
			after.SummaryText != "Original complete summary." ||
			after.SummaryStatus != "completed" ||
			after.SourceRevision != 1 ||
			after.QualityWarning != "" {
			t.Fatalf("rejected replacement mutated prior state: %+v", after)
		}
		afterSegs, err := db.ListMediaSegments(ctx, "audio", audioID)
		must(err)
		if len(afterSegs) != 2 || afterSegs[0].ID != v1Segs[0].ID || afterSegs[1].ID != v1Segs[1].ID {
			t.Fatalf("rejected replacement mutated prior segment UUIDs: %+v", afterSegs)
		}
		afterMsgs, err := db.ListChatMessages(ctx, sessionID, 20)
		must(err)
		if len(afterMsgs) != 1 {
			t.Fatalf("rejected replacement deleted prior chat: %+v", afterMsgs)
		}
		var checkpoints int
		must(db.GetContext(ctx, &checkpoints, `SELECT COUNT(*) FROM audio_chunk_checkpoints WHERE audio_id=$1`, audioID))
		if checkpoints != 0 {
			t.Fatalf("expected rejected attempt checkpoints to be cleared, got %d", checkpoints)
		}
	})

	// 2. First partial publishes; shifted gaps & uncertain coverage rejected; strict subset & full repair accepted + invalidate derivatives.
	t.Run("first_partial_shifted_gaps_uncertain_and_accepted_invalidation", func(t *testing.T) {
		audioID := insertTestAudioCtx(ctx, t, db, "pending")
		_, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET user_id=$2, audio_s3_key='recordings/partial.m4a', audio_s3_status='uploaded' WHERE id=$1`, audioID, userID)
		must(err)

		lease1 := claimAudioLeaseForTestCtx(ctx, t, db, audioID, "p1/"+uuid.NewString())
		_, started, err := db.StartAudioTranscription(ctx, lease1, audioID)
		must(err)
		if !started {
			t.Fatal("start p1")
		}
		s0, e0 := int64(0), int64(10000)
		s2, e2 := int64(50000), int64(90000)
		firstPartial := &models.AudioTranscription{
			ID: audioID, Duration: 90, Language: "en",
			TranscriptText: "Opening words. Closing words.", WordCount: 4,
			Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
			QualityWarning:   "Omitted 1 section.",
			OmittedRanges:    json.RawMessage(`[{"start":10,"end":50,"reason":"silence"}]`),
			FormattingStatus: "none",
		}
		out1, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, lease1, firstPartial, []models.MediaSegment{
			{StartMS: &s0, EndMS: &e0, Text: "Opening words."},
			{StartMS: &s2, EndMS: &e2, Text: "Closing words."},
		})
		must(err)
		if !out1.Published || out1.Rejected || out1.Audio == nil || !out1.Audio.EffectiveCoverage().IsPartial {
			t.Fatalf("expected first partial result to publish, got %+v", out1)
		}

		sessionID, v1Segs := seedDerivedState(audioID, "Partial summary.", "Any blockers?")

		// 2a. Shifted gap: repairs [10,50] (40s) but loses [60,65] (5s) -> REJECTED!
		leaseShift := startRetry(audioID, "p2-shift")
		shiftedCand := &models.AudioTranscription{
			ID: audioID, Duration: 90, Language: "en",
			TranscriptText: "Opening words. Middle words. Most closing words.", WordCount: 7,
			Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
			QualityWarning:   "Omitted 1 section.",
			OmittedRanges:    json.RawMessage(`[{"start":60,"end":65,"reason":"low confidence"}]`),
			FormattingStatus: "none",
		}
		outShift, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, leaseShift, shiftedCand, nil)
		must(err)
		if outShift.Published || !outShift.Rejected || !strings.Contains(outShift.RejectionReason, "1:00–1:05") {
			t.Fatalf("expected shifted gap rejection, got %+v", outShift)
		}

		// 2b. Uncertain coverage (warning only, no ranges) -> REJECTED!
		leaseUncertain := startRetry(audioID, "p3-uncertain")
		uncertainCand := &models.AudioTranscription{
			ID: audioID, Duration: 90, Language: "en",
			TranscriptText: "Uncertain words.", WordCount: 2,
			Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
			QualityWarning:   "Some audio was skipped.",
			OmittedRanges:    json.RawMessage(`[]`),
			FormattingStatus: "none",
		}
		outUncertain, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, leaseUncertain, uncertainCand, nil)
		must(err)
		if outUncertain.Published || !outUncertain.Rejected || !strings.Contains(outUncertain.RejectionReason, "uncertain coverage") {
			t.Fatalf("expected uncertain coverage rejection, got %+v", outUncertain)
		}

		// Prior state still completely intact after both rejections.
		retained, err := db.GetAudioTranscriptionForActor(ctx, audioID, &userID, nil)
		must(err)
		if retained.TranscriptText != firstPartial.TranscriptText || retained.SummaryText != "Partial summary." || retained.SourceRevision != 1 {
			t.Fatalf("prior state altered after rejections: %+v", retained)
		}
		retainedSegs, err := db.ListMediaSegments(ctx, "audio", audioID)
		must(err)
		if len(retainedSegs) != 2 || retainedSegs[0].ID != v1Segs[0].ID {
			t.Fatalf("prior segments altered after rejections: %+v", retainedSegs)
		}

		// 2c. Accepted narrower partial ([20,30] ⊆ [10,50]) -> PUBLISHED and invalidates stale derivatives!
		leaseBetter := startRetry(audioID, "p4-better")
		sMid, eMid := int64(10000), int64(20000)
		betterCand := &models.AudioTranscription{
			ID: audioID, Duration: 90, Language: "en",
			TranscriptText: "Opening words. Recovered early middle. Closing words.", WordCount: 7,
			Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
			QualityWarning:   "Omitted 1 section.",
			OmittedRanges:    json.RawMessage(`[{"start":20,"end":30,"reason":"silence"}]`),
			FormattingStatus: "pending",
		}
		outBetter, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, leaseBetter, betterCand, []models.MediaSegment{
			{StartMS: &s0, EndMS: &e0, Text: "Opening words."},
			{StartMS: &sMid, EndMS: &eMid, Text: "Recovered early middle."},
			{StartMS: &s2, EndMS: &e2, Text: "Closing words."},
		})
		must(err)
		if !outBetter.Published || outBetter.Rejected || outBetter.Audio == nil {
			t.Fatalf("expected narrower partial replacement to publish, got %+v", outBetter)
		}
		if outBetter.Audio.SourceRevision != 2 ||
			outBetter.Audio.SummaryText != "" ||
			outBetter.Audio.SummaryStatus != "none" ||
			outBetter.Audio.FormattedTranscript != "" ||
			outBetter.Audio.FormattingStatus != "pending" ||
			!outBetter.Audio.EffectiveCoverage().IsPartial {
			t.Fatalf("accepted replacement did not invalidate stale derivatives: %+v", outBetter.Audio)
		}
		newSegs, err := db.ListMediaSegments(ctx, "audio", audioID)
		must(err)
		if len(newSegs) != 3 || newSegs[0].ID == v1Segs[0].ID {
			t.Fatalf("accepted replacement did not replace segments cleanly: %+v", newSegs)
		}
		conversation, err := db.LoadChatConversation(ctx, &models.TranscriptChatSession{ID: sessionID, ItemType: "audio", ItemID: audioID}, 20, nil)
		must(err)
		if len(conversation.Current) != 0 || len(conversation.Superseded) != 1 {
			t.Fatalf("accepted replacement left %d current and %d superseded messages, want 0 and 1",
				len(conversation.Current), len(conversation.Superseded))
		}
		var fmtJobs int
		must(db.GetContext(ctx, &fmtJobs, `SELECT COUNT(*) FROM background_jobs WHERE resource_id=$1 AND job_type='audio_transcript_formatting' AND status='queued'`, audioID))
		if fmtJobs != 1 {
			t.Fatalf("expected 1 queued local formatting job after accepted replacement, got %d", fmtJobs)
		}
	})

	// 3a. A rejected retry stays failed for the CLI and API but keeps the
	// earlier words usable, and publication never holds the audio row while
	// it waits for a derivative writer's job lock.
	t.Run("rejected_retry_keeps_transcript_usable_and_releases_derivative_writers", func(t *testing.T) {
		// A first attempt with no earlier transcript is never a rejection.
		firstID := insertTestAudioCtx(ctx, t, db, "pending")
		firstLease := claimAudioLeaseForTestCtx(ctx, t, db, firstID, "first/"+uuid.NewString())
		_, started, err := db.StartAudioTranscription(ctx, firstLease, firstID)
		must(err)
		if !started {
			t.Fatal("start first attempt")
		}
		firstOut, err := db.RejectAudioReplacementWithLease(ctx, firstLease, firstID, models.EmptyReplacementReason)
		must(err)
		if firstOut.Rejected || firstOut.Published {
			t.Fatalf("first attempt without earlier words must fall back to ordinary failure: %+v", firstOut)
		}

		audioID := insertTestAudioCtx(ctx, t, db, "pending")
		_, err = db.ExecContext(ctx, `UPDATE audio_transcriptions SET user_id=$2, audio_s3_key='recordings/usable.m4a', audio_s3_status='uploaded' WHERE id=$1`, audioID, userID)
		must(err)
		lease1 := claimAudioLeaseForTestCtx(ctx, t, db, audioID, "u1/"+uuid.NewString())
		_, started, err = db.StartAudioTranscription(ctx, lease1, audioID)
		must(err)
		if !started {
			t.Fatal("start u1")
		}
		s0, e0 := int64(0), int64(20000)
		v1 := &models.AudioTranscription{
			ID: audioID, Duration: 20, Language: "en",
			TranscriptText: "Earlier usable transcript words.", WordCount: 4,
			Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
			OmittedRanges: json.RawMessage(`[]`), FormattingStatus: "none",
		}
		out1, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, lease1, v1, []models.MediaSegment{
			{StartMS: &s0, EndMS: &e0, Text: v1.TranscriptText},
		})
		must(err)
		if !out1.Published {
			t.Fatal("initial publish failed")
		}

		leaseEmpty := startRetry(audioID, "u2-empty")
		rejected, err := db.RejectAudioReplacementWithLease(ctx, leaseEmpty, audioID, models.EmptyReplacementReason)
		must(err)
		if !rejected.Rejected || rejected.Audio == nil || rejected.Audio.Status != "failed" ||
			rejected.Audio.TranscriptText != v1.TranscriptText || rejected.Audio.ErrorMessage != models.EmptyReplacementReason {
			t.Fatalf("empty retry was not rejected with the earlier words kept: %+v", rejected)
		}
		kept, err := db.GetAudioTranscriptionForActor(ctx, audioID, &userID, nil)
		must(err)
		if !kept.HasUsableTranscript() {
			t.Fatalf("kept transcript must stay usable after a rejected retry: status=%q", kept.Status)
		}
		var jobStatus string
		must(db.GetContext(ctx, &jobStatus, `SELECT status FROM background_jobs WHERE id=$1`, leaseEmpty.JobID))
		if jobStatus != "failed" {
			t.Fatalf("rejected attempt claim status = %q, want failed", jobStatus)
		}

		collection := &models.Collection{Name: "Kept transcript " + uuid.NewString()[:8], UserID: &userID}
		must(db.CreateCollection(ctx, collection))
		cleanupLeaseFixture(t, db, `DELETE FROM collections WHERE id = $1`, collection.ID)
		_, err = db.AddCollectionItems(ctx, collection.ID, []models.CollectionItemInput{{ItemType: "audio", ItemID: audioID}})
		must(err)
		contents, err := db.GetCollectionItemContents(ctx, collection.ID, &userID, nil)
		must(err)
		if len(contents) != 1 || contents[0].ItemID != audioID || contents[0].Text != v1.TranscriptText {
			t.Fatalf("collection evidence dropped the kept transcript: %+v", contents)
		}
		listed, err := db.GetCollectionItems(ctx, collection.ID, &userID, nil)
		must(err)
		if len(listed) != 1 || listed[0].ItemStatus != "failed" || listed[0].Coverage == nil || listed[0].Coverage.Status != "complete" {
			t.Fatalf("collection row must report the kept transcript's coverage: %+v", listed)
		}

		// A queued title job is held by its writer, which will then wait for
		// the audio row. Publication must release that row between its
		// revocation retries so the writer can finish and the replacement
		// still commits.
		leaseV2 := startRetry(audioID, "u3-accept")
		var titleJobID string
		must(db.QueryRowContext(ctx, `INSERT INTO background_jobs(job_type,resource_id,payload) VALUES ('audio_summary',$1,'{"title_source":"fixture"}') RETURNING id`, audioID).Scan(&titleJobID))
		writer, err := db.BeginTxx(ctx, nil)
		must(err)
		defer func() {
			if err := writer.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
				t.Errorf("roll back title writer: %v", err)
			}
		}()
		_, err = writer.ExecContext(ctx, `SELECT id FROM background_jobs WHERE id=$1 FOR UPDATE`, titleJobID)
		must(err)

		v2 := *v1
		v2.TranscriptText = "Replacement transcript with every earlier word."
		v2.WordCount = 6
		// Wait until publication has met the locked title job and released
		// its savepoint once, so the writer's request below runs while
		// publication is retrying, not before it starts.
		contended := make(chan struct{})
		var contendedOnce sync.Once
		testHookAfterRevokeContention = func() { contendedOnce.Do(func() { close(contended) }) }
		defer func() { testHookAfterRevokeContention = nil }()
		done := make(chan error, 1)
		var published AudioCompletionOutcome
		go func() {
			var err error
			published, err = db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, leaseV2, &v2, []models.MediaSegment{
				{StartMS: &s0, EndMS: &e0, Text: v2.TranscriptText},
			})
			done <- err
		}()
		select {
		case <-contended:
		case err := <-done:
			t.Fatalf("publication finished before the title writer released its job: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		writerCtx, writerCancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		defer writerCancel()
		if _, err := writer.ExecContext(writerCtx, `SELECT id FROM audio_transcriptions WHERE id=$1 FOR UPDATE`, audioID); err != nil {
			t.Fatalf("title writer could not reach the audio row while publication retried: %v", err)
		}
		must(writer.Commit())
		if err := <-done; err != nil {
			t.Fatalf("publication failed after the title writer finished: %v", err)
		}
		if !published.Published || published.Audio == nil || published.Audio.TranscriptText != v2.TranscriptText {
			t.Fatalf("replacement did not publish: %+v", published)
		}
		var titleStatus string
		must(db.GetContext(ctx, &titleStatus, `SELECT status FROM background_jobs WHERE id=$1`, titleJobID))
		if titleStatus != "failed" {
			t.Fatalf("stale title job status = %q, want retired", titleStatus)
		}
	})

	// 3b. A layout waiting when a retry starts cannot finish once the attempt
	// fails, stops or is rejected, so each path settles it.
	t.Run("failed_stopped_and_rejected_retries_settle_waiting_layout", func(t *testing.T) {
		audioID := insertTestAudioCtx(ctx, t, db, "pending")
		_, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET user_id=$2, audio_s3_key='recordings/layout.m4a', audio_s3_status='uploaded' WHERE id=$1`, audioID, userID)
		must(err)
		lease1 := claimAudioLeaseForTestCtx(ctx, t, db, audioID, "l1/"+uuid.NewString())
		_, started, err := db.StartAudioTranscription(ctx, lease1, audioID)
		must(err)
		if !started {
			t.Fatal("start l1")
		}
		s0, e0 := int64(0), int64(10000)
		v1 := &models.AudioTranscription{
			ID: audioID, Duration: 10, Language: "en",
			TranscriptText: "Words waiting for paragraph layout.", WordCount: 5,
			Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
			OmittedRanges: json.RawMessage(`[]`), FormattingStatus: "none",
		}
		out, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, lease1, v1, []models.MediaSegment{
			{StartMS: &s0, EndMS: &e0, Text: v1.TranscriptText},
		})
		must(err)
		if !out.Published {
			t.Fatal("initial publish failed")
		}
		layoutAfter := func(step, status, formatted, want string, settle func(JobLease)) {
			t.Helper()
			_, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET formatting_status=$2, formatted_transcript_text=$3 WHERE id=$1`, audioID, status, formatted)
			must(err)
			settle(startRetry(audioID, step))
			var got string
			must(db.GetContext(ctx, &got, `SELECT formatting_status FROM audio_transcriptions WHERE id=$1`, audioID))
			if got != want {
				t.Fatalf("%s: formatting_status = %q, want %q", step, got, want)
			}
		}
		layoutAfter("l2-rejected", "pending", "", "none", func(lease JobLease) {
			rejected, err := db.RejectAudioReplacementWithLease(ctx, lease, audioID, models.EmptyReplacementReason)
			must(err)
			if !rejected.Rejected {
				t.Fatal("expected rejection")
			}
		})
		layoutAfter("l3-failed", "processing", "Words waiting\n\nfor paragraph layout.", "completed", func(lease JobLease) {
			res, err := db.FailBackgroundJobWithLeaseSnapshot(ctx, lease, "Provider timed out.")
			must(err)
			if !res.Changed {
				t.Fatal("expected failure to apply")
			}
		})
		layoutAfter("l4-stopped", "pending", "", "none", func(JobLease) {
			_, err := db.CancelAudioTranscriptionForActor(ctx, audioID, &userID, nil, "Processing was stopped by the user.")
			must(err)
		})
		layoutAfter("l5-save-failed", "processing", "", "none", func(lease JobLease) {
			changed, err := db.FailAudioTranscriptionAfterProcessingErrorWithLease(ctx, lease, audioID, "Could not save the transcript.")
			must(err)
			if !changed {
				t.Fatal("expected save failure to apply")
			}
		})
		// A settled layout is left alone.
		layoutAfter("l6-skipped", "skipped", "", "skipped", func(lease JobLease) {
			_, err := db.RejectAudioReplacementWithLease(ctx, lease, audioID, models.EmptyReplacementReason)
			must(err)
		})
	})

	// 3c. A lease that runs out while publication waits on a derivative job
	// trips the database fence on the transcript write. That must surface as
	// ErrJobLeaseLost, so the worker stands down instead of reporting a save
	// failure, and the earlier transcript stays.
	t.Run("lease_expiring_during_publication_reports_lease_lost", func(t *testing.T) {
		audioID := insertTestAudioCtx(ctx, t, db, "pending")
		_, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET user_id=$2, audio_s3_key='recordings/expiry.m4a', audio_s3_status='uploaded' WHERE id=$1`, audioID, userID)
		must(err)
		lease1 := claimAudioLeaseForTestCtx(ctx, t, db, audioID, "x1/"+uuid.NewString())
		_, started, err := db.StartAudioTranscription(ctx, lease1, audioID)
		must(err)
		if !started {
			t.Fatal("start x1")
		}
		s0, e0 := int64(0), int64(10000)
		v1 := &models.AudioTranscription{
			ID: audioID, Duration: 10, Language: "en",
			TranscriptText: "Earlier words that must survive a lost lease.", WordCount: 8,
			Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
			OmittedRanges: json.RawMessage(`[]`), FormattingStatus: "none",
		}
		out, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, lease1, v1, []models.MediaSegment{
			{StartMS: &s0, EndMS: &e0, Text: v1.TranscriptText},
		})
		must(err)
		if !out.Published {
			t.Fatal("initial publish failed")
		}

		leaseV2 := startRetry(audioID, "x2-expire")
		var titleJobID string
		must(db.QueryRowContext(ctx, `INSERT INTO background_jobs(job_type,resource_id,payload) VALUES ('audio_summary',$1,'{"title_source":"fixture"}') RETURNING id`, audioID).Scan(&titleJobID))
		writer, err := db.BeginTxx(ctx, nil)
		must(err)
		defer func() {
			if err := writer.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
				t.Errorf("roll back title writer: %v", err)
			}
		}()
		_, err = writer.ExecContext(ctx, `SELECT id FROM background_jobs WHERE id=$1 FOR UPDATE`, titleJobID)
		must(err)
		// The lease is still valid when publication locks it, then runs out
		// while revocation retries against the held title job.
		_, err = db.ExecContext(ctx, `UPDATE background_jobs SET lease_expires_at = clock_timestamp() + INTERVAL '300 milliseconds' WHERE id=$1`, leaseV2.JobID)
		must(err)

		contended := make(chan struct{})
		var contendedOnce sync.Once
		testHookAfterRevokeContention = func() { contendedOnce.Do(func() { close(contended) }) }
		defer func() { testHookAfterRevokeContention = nil }()
		done := make(chan error, 1)
		v2 := *v1
		v2.TranscriptText = "Replacement words written after the lease ran out."
		v2.WordCount = 8
		go func() {
			_, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, leaseV2, &v2, []models.MediaSegment{
				{StartMS: &s0, EndMS: &e0, Text: v2.TranscriptText},
			})
			done <- err
		}()
		select {
		case <-contended:
		case err := <-done:
			t.Fatalf("publication finished before meeting the held title job: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		// Hold the title job until the lease has expired, then let
		// revocation finish so the transcript write meets the fence.
		time.Sleep(600 * time.Millisecond)
		must(writer.Commit())
		err = <-done
		if !errors.Is(err, ErrJobLeaseLost) {
			t.Fatalf("publication after lease expiry returned %v, want ErrJobLeaseLost", err)
		}
		got, err := db.GetAudioTranscription(ctx, audioID)
		must(err)
		if got.TranscriptText != v1.TranscriptText {
			t.Fatalf("expired lease replaced the earlier transcript: %q", got.TranscriptText)
		}
	})

	// 3. In-flight failure, cancellation, stale lease, and deletion preserve invariants.
	t.Run("failure_cancel_stale_lease_and_deletion", func(t *testing.T) {
		audioID := insertTestAudioCtx(ctx, t, db, "pending")
		_, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET user_id=$2, audio_s3_key='recordings/race.m4a', audio_s3_status='uploaded' WHERE id=$1`, audioID, userID)
		must(err)
		lease1 := claimAudioLeaseForTestCtx(ctx, t, db, audioID, "r1/"+uuid.NewString())
		_, started, err := db.StartAudioTranscription(ctx, lease1, audioID)
		must(err)
		if !started {
			t.Fatal("start r1")
		}
		s0, e0 := int64(0), int64(15000)
		v1 := &models.AudioTranscription{
			ID: audioID, Duration: 15, Language: "en",
			TranscriptText: "Stable baseline transcript.", WordCount: 3,
			Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
			OmittedRanges: json.RawMessage(`[]`), FormattingStatus: "none",
		}
		out1, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, lease1, v1, []models.MediaSegment{
			{StartMS: &s0, EndMS: &e0, Text: "Stable baseline transcript."},
		})
		must(err)
		if !out1.Published {
			t.Fatal("initial publish failed")
		}
		seedDerivedState(audioID, "Baseline summary.", "Keep this chat?")

		// 3a. Failure during retry explains why prior version remains.
		leaseFail := startRetry(audioID, "r2-fail")
		failRes, err := db.FailBackgroundJobWithLeaseSnapshot(ctx, leaseFail, "Provider timed out.")
		must(err)
		if !failRes.Changed || failRes.Audio == nil ||
			!strings.Contains(failRes.Audio.ErrorMessage, "Your earlier transcript was kept.") ||
			failRes.Audio.TranscriptText != v1.TranscriptText ||
			failRes.Audio.SummaryText != "Baseline summary." {
			t.Fatalf("failed retry did not preserve prior state with explanation: %+v", failRes.Audio)
		}

		// 3b. Cancellation during retry keeps prior version and fences stale worker.
		leaseCancel := startRetry(audioID, "r3-cancel")
		cancelled, err := db.CancelAudioTranscriptionForActor(ctx, audioID, &userID, nil, "Processing was stopped by the user.")
		must(err)
		if cancelled.Status != "failed" ||
			!strings.Contains(cancelled.ErrorMessage, "Your earlier transcript was kept.") ||
			cancelled.TranscriptText != v1.TranscriptText ||
			cancelled.SummaryText != "Baseline summary." {
			t.Fatalf("cancelled retry did not preserve prior state with explanation: %+v", cancelled)
		}
		if staleOut, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, leaseCancel, v1, nil); !errors.Is(err, ErrJobLeaseLost) || staleOut.Published || staleOut.Rejected {
			t.Fatalf("cancelled worker should hit ErrJobLeaseLost, got (%+v, %v)", staleOut, err)
		}

		// 3c. Deletion during retry fences in-flight completion.
		leaseDel := startRetry(audioID, "r4-delete")
		must(db.DeleteAudioTranscriptionForActor(ctx, audioID, &userID, nil))
		if delOut, err := db.CompleteAudioTranscriptionWithSegmentsWithLeaseOutcome(ctx, leaseDel, v1, nil); !errors.Is(err, ErrJobLeaseLost) || delOut.Published || delOut.Rejected {
			t.Fatalf("deleted item completion should hit ErrJobLeaseLost, got (%+v, %v)", delOut, err)
		}
	})
}
