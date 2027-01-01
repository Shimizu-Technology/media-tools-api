package database

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/google/uuid"
)

func TestStaleSummaryWritesAfterReclaim(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	stale := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrSummaryLeaseLost) {
			t.Fatalf("expected stopped stale claim, got %v", err)
		}
	}
	for _, kind := range []string{"audio_summary", "summary_generation"} {
		var id string
		if kind == "audio_summary" {
			id = insertTestAudio(t, db, "completed")
			_, err := db.Exec(`UPDATE audio_transcriptions SET summary_status='pending',transcript_text='synthetic' WHERE id=$1`, id)
			must(err)
		} else {
			v := &models.Transcript{YouTubeID: uuid.NewString()[:11], Status: models.StatusCompleted, TranscriptText: "Synthetic meeting."}
			must(db.CreateTranscript(ctx, v))
			defer db.Exec("DELETE FROM transcripts WHERE id=$1", v.ID)
			id = uuid.NewString()
			must(db.CreateSummary(ctx, &models.Summary{ID: id, TranscriptID: v.ID, Status: models.StatusPending, KeyPoints: []byte("[]"), Length: "medium", Style: "bullet"}, []byte("{}"), ""))
		}
		defer db.Exec("DELETE FROM background_jobs WHERE resource_id=$1", id)
		_, err := db.EnsureBackgroundJob(ctx, kind, id, []byte("{}"))
		must(err)
		old := SummaryLease{Owner: "pool/first"}
		must(db.Get(&old.JobID, `UPDATE background_jobs SET status='running',attempts=1,locked_by=$2,
  lease_expires_at=NOW()+interval '1 minute' WHERE resource_id=$1 AND job_type=$3 AND status='queued' RETURNING id`, id, old.Owner, kind))
		start := db.StartSummary
		if kind == "audio_summary" {
			start = db.StartAudioSummary
		}
		must(start(ctx, old, id))
		// Simulate the first response still in flight while a different claim
		// in the same process takes ownership of the expired job.
		must(db.ExpireBackgroundJobLease(ctx, old.JobID, old.Owner))
		stale(start(ctx, old, id))
		if err := db.HeartbeatBackgroundJob(ctx, old.JobID, old.Owner, time.Minute); err == nil {
			t.Fatal("expired lease revived")
		}
		next := SummaryLease{JobID: old.JobID, Owner: "pool/next"}
		_, err = db.Exec(`UPDATE background_jobs SET locked_by=$2,attempts=2,lease_expires_at=NOW()+interval '1 minute' WHERE id=$1`, next.JobID, next.Owner)
		must(err)
		must(start(ctx, next, id))
		if err := db.FailBackgroundJob(ctx, old.JobID, old.Owner, "late refusal"); err == nil {
			t.Fatal("stale failure accepted")
		}
		if err := db.RequeueBackgroundJob(ctx, old.JobID, old.Owner, "late retry", time.Second, false); err == nil {
			t.Fatal("stale retry accepted")
		}
		if kind == "audio_summary" {
			audio, err := db.GetAudioTranscription(ctx, id)
			must(err)
			audio.SummaryStatus = "completed"
			audio.SummaryText = "current"
			stale(db.UpdateAudioSummary(ctx, audio, old))
			must(db.UpdateAudioSummary(ctx, audio, next))
			audio.SummaryText = "late"
			stale(db.UpdateAudioSummary(ctx, audio, old))
			stale(db.SkipAudioSummary(ctx, old, id, "late"))
			stale(db.SaveGeneratedAudioTitle(ctx, old, id, 0, audio.OriginalName, "late"))
			saved, err := db.GetAudioTranscription(ctx, id)
			must(err)
			if saved.SummaryText != "current" || saved.SummaryStatus != "completed" || saved.OriginalName != audio.OriginalName {
				t.Fatal("late result overwrote audio summary")
			}
		} else {
			s, err := db.GetSummary(ctx, id)
			must(err)
			s.Status = models.StatusCompleted
			s.SummaryText = "current"
			stale(db.UpdateSummary(ctx, s, old))
			must(db.UpdateSummary(ctx, s, next))
			s.SummaryText = "late"
			stale(db.UpdateSummary(ctx, s, old))
			saved, err := db.GetSummary(ctx, id)
			must(err)
			if saved.SummaryText != "current" || saved.Status != models.StatusCompleted {
				t.Fatal("late result overwrote summary")
			}
		}
		must(db.CompleteBackgroundJob(ctx, next.JobID, next.Owner))
		stale(start(ctx, old, id))
	}
}
