package database

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

func TestStopSeesJobCommittedWhileWaiting(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	owner := createPasswordTestUser(t, db)
	id := insertTestAudio(t, db, "pending")
	if _, err := db.ExecContext(ctx, "UPDATE audio_transcriptions SET user_id=$2 WHERE id=$1", id, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM background_jobs WHERE resource_id=$1", id); err != nil {
		t.Fatal(err)
	}
	// Reconstruct an in-flight admission. The active source is visible but
	// the new queue row isn't in Stop's initial statement snapshot.
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var pid int
	if err := tx.GetContext(ctx, &pid, "SELECT pg_backend_pid() FROM audio_transcriptions WHERE id=$1 FOR UPDATE", id); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO background_jobs(resource_id,job_type) VALUES($1,'audio_transcription')", id); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := db.CancelAudioTranscriptionForActor(ctx, id, &owner, nil, "stopped"); done <- err }()
	for {
		var blocked bool
		if err := db.GetContext(ctx, &blocked, "SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND $1::integer=ANY(pg_blocking_pids(pid)))", pid); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("stop did not wait: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.GetContext(ctx, &count, "SELECT count(*) FROM background_jobs WHERE resource_id=$1 AND status IN ('queued','running')", id); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("%d active jobs survived Stop", count)
	}
}

func TestSupersededFormatterCannotPublish(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	t.Setenv("AUTOMATIC_AUDIO_ENRICHMENT_ENABLED", "false")
	owner := createPasswordTestUser(t, db)
	id := insertTestAudio(t, db, "completed")
	cleanupLeaseFixture(t, db, "DELETE FROM background_jobs WHERE resource_id=$1", id)
	if _, err := db.ExecContext(ctx, "UPDATE audio_transcriptions SET user_id=$2,transcript_text='old',formatting_status='pending' WHERE id=$1", id, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO background_jobs(job_type,resource_id) VALUES('audio_transcript_formatting',$1) ON CONFLICT DO NOTHING", id); err != nil {
		t.Fatal(err)
	}
	claim := func(kind string) JobLease {
		t.Helper()
		l := JobLease{Owner: "same-worker"}
		if err := db.QueryRowContext(ctx, `UPDATE background_jobs SET status='running',locked_by=$3,lease_expires_at=NOW()+interval '1 minute' WHERE resource_id=$1 AND job_type=$2 AND status='queued' RETURNING id,lease_token`, id, kind, l.Owner).Scan(&l.JobID, &l.Token); err != nil {
			t.Fatal(err)
		}
		return l
	}
	old := claim("audio_transcript_formatting")
	if started, err := db.StartAudioTranscriptFormattingWithLease(ctx, old, id); err != nil || !started {
		t.Fatalf("start: %t, %v", started, err)
	}
	next := &models.AudioTranscription{ID: id, Status: "pending", ProcessingStage: "queued"}
	if _, ok, err := db.PrepareAudioRetranscriptionForActor(ctx, next, &owner, nil); err != nil || !ok {
		t.Fatalf("retry: %t, %v", ok, err)
	}
	current := claim("audio_transcription")
	next.Status = "completed"
	next.TranscriptText = "new"
	next.FormattingStatus = "pending"
	next.OmittedRanges = []byte("[]")
	if ok, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, current, next, nil); err != nil || !ok {
		t.Fatalf("publication: %t, %v", ok, err)
	}
	if err := db.CompleteAudioTranscriptFormattingWithLease(ctx, old, id, 0, "old", "old", "old"); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("old formatter returned %v, expected lease loss", err)
	}
	fresh := claim("audio_transcript_formatting")
	if err := db.CompleteAudioTranscriptFormattingWithLease(ctx, fresh, id, 2, "new", "new", "new"); err != nil {
		t.Fatal(err)
	}
}

func TestLegacyEvidenceCannotResurrectDeletedAudio(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	id := insertTestAudio(t, db, "completed")
	if err := db.DeleteAudioTranscription(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := db.EnsureLegacyMediaSegments(ctx, "audio", id, "deleted", []models.MediaSegment{{Text: "deleted"}}, nil); err == nil {
		t.Error("legacy write accepted after delete")
	}
	if segs, err := db.ListMediaSegments(ctx, "audio", id); err != nil || len(segs) > 0 {
		t.Fatalf("after delete: %d segments, %v", len(segs), err)
	}
}

func TestBatchCompletionClaimAfterReadAndConcurrentFinishes(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	b := models.Batch{Status: models.StatusPending, TotalCount: 2}
	if err := db.CreateBatch(ctx, &b); err != nil {
		t.Fatal(err)
	}
	cleanupLeaseFixture(t, db, "DELETE FROM batches WHERE id=$1", b.ID)
	cleanupLeaseFixture(t, db, "DELETE FROM transcripts WHERE batch_id=$1", b.ID)
	if _, err := db.ExecContext(ctx, `INSERT INTO transcripts(youtube_id,youtube_url,batch_id,status)
 SELECT left(gen_random_uuid()::text,11),'generated',$1,s FROM (VALUES ('completed'),('failed')) test(s)`, b.ID); err != nil {
		t.Fatal(err)
	}
	// A concurrent GET may have refreshed the batch before either worker.
	if err := db.UpdateBatchCounts(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		batch *models.Batch
		err   error
	}
	done := make(chan result, 2)
	for range 2 {
		go func() { batch, err := db.ClaimBatchCompletion(ctx, b.ID); done <- result{batch, err} }()
	}
	winners := 0
	for range 2 {
		got := <-done
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.batch != nil {
			winners++
			if got.batch.CompletedCount != 1 || got.batch.FailedCount != 1 {
				t.Fatalf("wrong batch counts: %+v", got.batch)
			}
		}
	}
	if winners != 1 {
		t.Fatalf("claimed batch.completed %d times", winners)
	}
}

func TestBackfillLeaseAndLegacyEvidenceAfterReclaim(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx := context.Background()
	id := insertTestAudio(t, db, "completed")
	if _, err := db.ExecContext(ctx, `UPDATE audio_transcriptions SET audio_s3_key='generated',audio_s3_status='uploaded',transcript_text='original' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	run, err := db.CreateBackfillRun(ctx, "waveforms", "")
	if err != nil {
		t.Fatal(err)
	}
	cleanupLeaseFixture(t, db, "DELETE FROM backfill_runs WHERE id=$1", run)
	cleanupLeaseFixture(t, db, "DELETE FROM background_jobs WHERE resource_id=$1", run)
	claim := func(kind, source string) JobLease {
		t.Helper()
		l := JobLease{Owner: "worker-a"}
		if err := db.QueryRowContext(ctx, `UPDATE background_jobs SET status='running',locked_by=$3,attempts=attempts+1,lease_expires_at=NOW()+interval '1 minute' WHERE resource_id=$1 AND job_type=$2 AND status='queued' RETURNING id,lease_token`, source, kind, l.Owner).Scan(&l.JobID, &l.Token); err != nil {
			t.Fatal(err)
		}
		return l
	}
	stale := BackfillDispatch{run, claim("admin_backfill", run)}
	if _, _, err := db.StartBackfillDispatch(ctx, stale); err != nil {
		t.Fatal(err)
	}
	live := BackfillDispatch{run, reclaimUsageJob(t, ctx, db, stale.Lease)}
	enqueue := func(d BackfillDispatch) (bool, error) {
		return db.QueueBackfillCandidate(ctx, "waveforms", "", BackfillCandidate{ID: id}, "", false, &d)
	}
	if ok, err := enqueue(stale); ok || !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("stale child: %t %v", ok, err)
	}
	if err := db.CompleteBackfillDispatch(ctx, stale); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("stale finish: %v", err)
	}
	if _, _, err := db.StartBackfillDispatch(ctx, stale); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("stale start: %v", err)
	}
	if ok, err := enqueue(live); !ok || err != nil {
		t.Fatalf("live child: %t %v", ok, err)
	}
	if err := db.CompleteBackfillDispatch(ctx, live); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO background_jobs(job_type,resource_id) VALUES('audio_summary',$1)`, id); err != nil {
		t.Fatal(err)
	}
	old := claim("audio_summary", id)
	next := reclaimUsageJob(t, ctx, db, old)
	write := func(lease *JobLease, source, content string) error {
		return db.EnsureLegacyMediaSegments(ctx, "audio", id, source, []models.MediaSegment{{Text: content}}, lease)
	}
	if err := write(&old, "original", "stale"); !errors.Is(err, ErrJobLeaseLost) {
		t.Fatalf("stale summary inserted evidence: %v", err)
	}
	if err := write(nil, "obsolete", "obsolete"); err == nil {
		t.Fatal("old text overwrote newer evidence")
	}
	if err := write(&next, "original", "winner"); err != nil {
		t.Fatal(err)
	}
	if err := write(nil, "original", "late"); err != nil {
		t.Fatal(err)
	}
	if segs, err := db.ListMediaSegments(ctx, "audio", id); err != nil || len(segs) != 1 || segs[0].Text != "winner" {
		t.Fatalf("unexpected evidence: %v %v", segs, err)
	}
}
