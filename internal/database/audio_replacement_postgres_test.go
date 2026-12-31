package database

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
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
		err = db.CreateChatMessage(ctx, &models.TranscriptChatMessage{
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
		lease := claimAudioLeaseForTest(t, db, audioID, ownerPrefix+"/"+uuid.NewString())
		_, started, err := db.StartAudioTranscription(ctx, lease, audioID)
		must(err)
		if !started {
			t.Fatalf("expected StartAudioTranscription to succeed for %s", audioID)
		}
		return lease
	}

	// 1. Complete-to-partial rejection keeps transcript, formatted text, summary, segments, and chat intact.
	t.Run("complete_to_partial_rejected_and_prior_readable_during_retry", func(t *testing.T) {
		audioID := insertTestAudio(t, db, "pending")
		_, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET user_id=$2, audio_s3_key='recordings/complete.m4a', audio_s3_status='uploaded' WHERE id=$1`, audioID, userID)
		must(err)
		lease1 := claimAudioLeaseForTest(t, db, audioID, "v1/"+uuid.NewString())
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
			WordCount: 6, Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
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
			QualityWarning: "Omitted 1 section.",
			OmittedRanges:  json.RawMessage(`[{"start":30,"end":60,"reason":"low confidence"}]`),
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
		audioID := insertTestAudio(t, db, "pending")
		_, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET user_id=$2, audio_s3_key='recordings/partial.m4a', audio_s3_status='uploaded' WHERE id=$1`, audioID, userID)
		must(err)

		lease1 := claimAudioLeaseForTest(t, db, audioID, "p1/"+uuid.NewString())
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
			QualityWarning: "Omitted 1 section.",
			OmittedRanges:  json.RawMessage(`[{"start":10,"end":50,"reason":"silence"}]`),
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
			QualityWarning: "Omitted 1 section.",
			OmittedRanges:  json.RawMessage(`[{"start":60,"end":65,"reason":"low confidence"}]`),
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
			QualityWarning: "Some audio was skipped.",
			OmittedRanges:  json.RawMessage(`[]`),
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
			QualityWarning: "Omitted 1 section.",
			OmittedRanges:  json.RawMessage(`[{"start":20,"end":30,"reason":"silence"}]`),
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
		msgsAfterAccept, err := db.ListChatMessages(ctx, sessionID, 20)
		must(err)
		if len(msgsAfterAccept) != 0 {
			t.Fatalf("accepted replacement did not invalidate old chat session, still had %d msgs", len(msgsAfterAccept))
		}
		var fmtJobs int
		must(db.GetContext(ctx, &fmtJobs, `SELECT COUNT(*) FROM background_jobs WHERE resource_id=$1 AND job_type='audio_transcript_formatting' AND status='queued'`, audioID))
		if fmtJobs != 1 {
			t.Fatalf("expected 1 queued local formatting job after accepted replacement, got %d", fmtJobs)
		}
	})

	// 3. In-flight failure, cancellation, stale lease, and deletion preserve invariants.
	t.Run("failure_cancel_stale_lease_and_deletion", func(t *testing.T) {
		audioID := insertTestAudio(t, db, "pending")
		_, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET user_id=$2, audio_s3_key='recordings/race.m4a', audio_s3_status='uploaded' WHERE id=$1`, audioID, userID)
		must(err)
		lease1 := claimAudioLeaseForTest(t, db, audioID, "r1/"+uuid.NewString())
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
