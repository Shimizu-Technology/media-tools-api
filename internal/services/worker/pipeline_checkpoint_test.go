package worker

import (
	"context"
	"fmt"
	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/google/uuid"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type checkpointTransport func(*http.Request) (*http.Response, error)

func (f checkpointTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestCompletedChunkResumesWithoutProviderCall(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL required")
	}
	db, err := database.NewWithSimpleProtocol(url, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id := uuid.NewString()
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `INSERT INTO audio_transcriptions(id,filename,original_name,status) VALUES($1,'chunk.mp3','chunk.mp3','pending')`, id); err != nil {
		t.Fatal(err)
	}
	defer db.ExecContext(ctx, `DELETE FROM audio_transcriptions WHERE id=$1`, id)
	defer func() {
		if _, err := db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id=$1`, id); err != nil {
			t.Error(err)
		}
	}()
	calls := 0
	original := http.DefaultTransport
	http.DefaultTransport = checkpointTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		io.Copy(io.Discard, r.Body)
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"text":"Please call tomorrow morning.","duration":60,"language":"en"}`))}, nil
	})
	defer func() { http.DefaultTransport = original }()
	path := filepath.Join(t.TempDir(), "chunk.mp3")
	if err := os.WriteFile(path, []byte("fake provider fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		p := NewPool(1, 1, db, nil, nil)
		p.SetAudioTranscriber(audio.NewTranscriberWithOptions("fake-key", audio.TranscriberOptions{Model: "fixture-speech", AcceptedModels: []string{""}}))
		lease, err := claimFixtureAudio(ctx, db, id)
		if err != nil {
			t.Fatal(err)
		}
		results, stats, err := p.transcribeChunksWithLeaseAndTimings(ctx, lease, id, "private.mp3", []string{path}, fixtureFingerprint(p, 60), 60)
		if !stats.checkpointObserved || stats.checkpointHits != attempt || stats.checkpointWrites != 1-attempt || stats.providerCalls != 1-attempt {
			t.Fatalf("attempt %d: unexpected checkpoint stats %+v, error %v", attempt, stats, err)
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := db.ExpireBackgroundJobLeaseWithLease(ctx, lease); err != nil {
			t.Fatal(err)
		}
		if len(results) != 1 || results[0].Text == "" {
			t.Fatal(fmt.Sprint(results))
		}
	}
	if calls != 1 {
		t.Fatalf("provider calls=%d, want 1 across restart", calls)
	}
}

func TestPanickingJobAtomicallyFailsItsItem(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL required")
	}
	db, err := database.NewWithSimpleProtocol(url, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	id := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO transcripts(id,youtube_url,youtube_id,status) VALUES($1,'https://example.test/video','panic-fixture','pending')`, id); err != nil {
		t.Fatal(err)
	}
	defer db.ExecContext(ctx, `DELETE FROM transcripts WHERE id=$1`, id)
	defer db.ExecContext(ctx, `DELETE FROM background_jobs WHERE resource_id=$1`, id)
	p := NewPool(1, 1, db, nil, nil)
	var job models.BackgroundJob
	if err := db.GetContext(ctx, &job, `UPDATE background_jobs SET status='running',locked_by=$2,lease_expires_at=NOW()+INTERVAL '1 minute',attempts=1 WHERE resource_id=$1 RETURNING *`, id, p.instanceID); err != nil {
		t.Fatal(err)
	}
	p.runClaimedJob(0, &job)
	p.Stop()
	var itemStatus, jobStatus string
	if err := db.QueryRowContext(ctx, `SELECT t.status,j.status FROM transcripts t JOIN background_jobs j ON j.resource_id=t.id WHERE t.id=$1`, id).Scan(&itemStatus, &jobStatus); err != nil {
		t.Fatal(err)
	}
	if itemStatus != "failed" || jobStatus != "failed" {
		t.Fatalf("item=%s job=%s", itemStatus, jobStatus)
	}
}

// Exercise a new database-issued token for each attempt on the fixture.
func claimFixtureAudio(ctx context.Context, db *database.DB, id string) (database.JobLease, error) {
	var lease database.JobLease
	err := db.QueryRowContext(ctx, `UPDATE background_jobs SET status='running',
 attempts=attempts+1, locked_by='fixture',lease_expires_at=clock_timestamp()+interval '1 minute'
 WHERE resource_id=$1 AND job_type='audio_transcription' AND (status='queued' OR lease_expires_at<=clock_timestamp())
 RETURNING id,locked_by,lease_token`, id).Scan(&lease.JobID, &lease.Owner, &lease.Token)
	return lease, err
}

// Chunk tests start after preparation, so they name a source instead of hashing
// one. Everything else comes from the pool's own transcriber and settings.
func fixtureFingerprint(p *Pool, chunkSeconds int) audio.Fingerprint {
	return p.audioTranscriber.Fingerprint("fixture-source", audio.Preprocessing{
		Codec: whisperPreparedCodec, Bitrate: whisperPreparedBitrate,
		SampleRate: whisperPreparedSampleRate, Channels: whisperPreparedChannels,
		ChunkSeconds: chunkSeconds, OverlapSeconds: whisperChunkOverlapSeconds,
	})
}

// Chunk tests name equal chunks and a length, as the whisper-1 route does.
func (p *Pool) transcribeChunksWithLeaseAndTimings(
	ctx context.Context,
	lease database.JobLease,
	audioID, originalName string,
	paths []string,
	fingerprint audio.Fingerprint,
	audioDuration float64,
) ([]chunkTranscription, chunkTimingStats, error) {
	return p.transcribePieces(ctx, lease, audioID, originalName, evenChunks(paths, fingerprint.Preprocessing, audioDuration), fingerprint)
}

// Provider-only tests use a pool without database persistence.
func (p *Pool) transcribeChunks(
	ctx context.Context,
	audioID, originalName string,
	paths []string,
	chunkSeconds int,
	sourceDuration float64,
) ([]chunkTranscription, error) {
	results, _, err := p.transcribeChunksWithLeaseAndTimings(ctx, database.JobLease{}, audioID, originalName, paths, fixtureFingerprint(p, chunkSeconds), sourceDuration)
	return results, err
}

func (p *Pool) transcribeChunksWithTimings(
	ctx context.Context,
	audioID, originalName string,
	paths []string,
	chunkSeconds int,
	sourceDuration float64,
) ([]chunkTranscription, chunkTimingStats, error) {
	return p.transcribeChunksWithLeaseAndTimings(ctx, database.JobLease{}, audioID, originalName, paths, fixtureFingerprint(p, chunkSeconds), sourceDuration)
}

// Simulate two responses crossing in flight. One chunk fails, cancelling
// further sends, just as the other provider response becomes available.
func TestSiblingFailureKeepsSuccessfulCheckpoint(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL required")
	}
	db, err := database.NewWithSimpleProtocol(url, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.RunMigrations("../../../migrations"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO audio_transcriptions(id,filename,original_name,status) VALUES($1,'synthetic.mp3','test.mp3','pending')`, id); err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, q := range []string{"DELETE FROM background_jobs WHERE resource_id=$1", "DELETE FROM audio_transcriptions WHERE id=$1"} {
			if _, err := db.ExecContext(ctx, q, id); err != nil {
				t.Error(err)
			}
		}
	}()
	lease, err := claimFixtureAudio(ctx, db, id)
	if err != nil {
		t.Fatal(err)
	}
	p := NewPool(1, 1, db, nil, nil)
	defer p.Stop()
	p.SetTranscriptionConcurrency(2, 2)
	p.SetAudioTranscriber(audio.NewTranscriberWithOptions("fixture", audio.TranscriberOptions{Model: "fixture-speech", AcceptedModels: []string{""}}))
	paths := []string{filepath.Join(t.TempDir(), "first.mp3"), filepath.Join(t.TempDir(), "next.mp3")}
	for _, path := range paths {
		if err := os.WriteFile(path, []byte(filepath.Base(path)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var calls atomic.Int32
	original := http.DefaultTransport
	defer func() { http.DefaultTransport = original }()
	http.DefaultTransport = checkpointTransport(func(r *http.Request) (*http.Response, error) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return nil, err
		}
		if calls.Add(1) == 1 {
			<-r.Context().Done()
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"text":"Keep these words.","duration":60,"language":"en"}`))}, nil
		}
		return &http.Response{StatusCode: 400, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"message":"fixture error"}}`))}, nil
	})
	_, stats, err := p.transcribeChunksWithLeaseAndTimings(ctx, lease, id, "test.mp3", paths, fixtureFingerprint(p, 60), 120)
	if err == nil || ctx.Err() != nil || stats.checkpointWrites != 1 || calls.Load() != 2 {
		t.Fatalf("calls=%d stats=%+v err=%v job=%v", calls.Load(), stats, err, ctx.Err())
	}
}
