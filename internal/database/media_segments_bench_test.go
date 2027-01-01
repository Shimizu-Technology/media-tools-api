package database

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	"github.com/Shimizu-Technology/media-tools-api/internal/models"
)

var segmentProtocols = []struct {
	name string
	mode pgx.QueryExecMode
}{
	{name: "simple", mode: pgx.QueryExecModeSimpleProtocol},
	{name: "cache_statement", mode: pgx.QueryExecModeCacheStatement},
}

func completedSegmentAudio(id, text string, n int) *models.AudioTranscription {
	return &models.AudioTranscription{ID: id, Duration: float64(n * 3), Language: "en", TranscriptText: text,
		WordCount: n * 10, Status: "completed", ProcessingStage: "completed", ProcessingProgress: 100,
		OmittedRanges: json.RawMessage(`[]`), FormattingStatus: "none"}
}

type queryCountTracer struct {
	queries     atomic.Int64
	turns       atomic.Int64
	beforeQuery func(context.Context, *pgx.Conn, string)
}

func (q *queryCountTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	q.queries.Add(1)
	if q.beforeQuery != nil {
		q.beforeQuery(ctx, conn, data.SQL)
	}
	return ctx
}

func (q *queryCountTracer) TraceQueryEnd(_ context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {}

// Wrap the connection pgx actually dials, including Unix sockets and
// fallback addresses. Rewriting the URL host can leave ?host= in control.
// Charge one round trip per change of direction, not per buffer in a batch.
type segmentLatencyConn struct {
	net.Conn
	rtt     time.Duration
	writing atomic.Bool
	turns   *atomic.Int64
}

func (c *segmentLatencyConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.writing.Store(false)
	}
	return n, err
}

func (c *segmentLatencyConn) Write(p []byte) (int, error) {
	if len(p) > 0 && !c.writing.Swap(true) {
		c.turns.Add(1)
		time.Sleep(c.rtt)
	}
	return c.Conn.Write(p)
}

func openTracedPostgresDB(t *testing.T, databaseURL string, mode pgx.QueryExecMode, rtt time.Duration) (*DB, *queryCountTracer) {
	t.Helper()
	cfg, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	tracer := &queryCountTracer{}
	cfg.DefaultQueryExecMode = mode
	cfg.Tracer = tracer
	dial := cfg.DialFunc
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &segmentLatencyConn{Conn: conn, rtt: rtt, turns: &tracer.turns}, nil
	}
	sqlDB := stdlib.OpenDB(*cfg)
	db := sqlx.NewDb(sqlDB, "pgx")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		sqlDB.Close()
		t.Fatalf("ping traced db: %v", err)
	}
	// On a fresh database the migration runner keeps one connection, and a race
	// test needs four more: gate, publisher, late writer and lock watcher.
	db.SetMaxOpenConns(6)
	db.SetMaxIdleConns(2)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close traced db: %v", err)
		}
	})
	return &DB{db}, tracer
}

func generateSyntheticAudioSegments(count int) ([]models.MediaSegment, string) {
	segments := make([]models.MediaSegment, count)
	var sb strings.Builder
	for i := 0; i < count; i++ {
		start := int64(i * 3000)
		end := start + 3000
		text := fmt.Sprintf("Synthetic passage number %d discussing ordered playback evidence and timestamps.", i)
		segments[i] = models.MediaSegment{
			StartMS: &start,
			EndMS:   &end,
			Text:    text,
		}
		if i > 0 {
			sb.WriteByte(' ')
		}
		sb.WriteString(text)
	}
	return segments, sb.String()
}

func claimAudioLeaseForTest(t *testing.T, db *DB, audioID, owner string) JobLease {
	t.Helper()
	return claimAudioLeaseForTestCtx(context.Background(), t, db, audioID, owner)
}

// claimAudioLeaseForTestCtx lets a suite keep its own deadline on fixture claims.
func claimAudioLeaseForTestCtx(ctx context.Context, t *testing.T, db *DB, audioID, owner string) JobLease {
	t.Helper()
	var job models.BackgroundJob
	if err := db.GetContext(ctx, &job, `
		UPDATE background_jobs
		SET status = 'running', attempts = attempts + 1, locked_by = $2,
			locked_at = NOW(), lease_expires_at = clock_timestamp() + INTERVAL '5 minutes',
			lease_token = gen_random_uuid()
		WHERE resource_id = $1 AND job_type = 'audio_transcription' AND status IN ('queued', 'running')
		RETURNING `+backgroundJobColumns, audioID, owner); err != nil {
		t.Fatalf("claim audio job lease: %v", err)
	}
	if job.LeaseToken == nil || *job.LeaseToken == "" {
		t.Fatal("expected lease_token on claimed job")
	}
	return JobLease{JobID: job.ID, Owner: owner, Token: *job.LeaseToken}
}

// TestMeasureMediaSegmentFinalization benchmarks the real Go audio finalization
// path (CompleteAudioTranscriptionWithSegmentsWithLease) across 100, 1,000, and
// 3,000 generated passages under local loopback and realistic RTT latency, in
// both simple and prepared-statement PostgreSQL protocols.
//
// Run with:
//
//	RUN_MEDIA_SEGMENT_BENCH=1 TEST_DATABASE_URL=... go test -v -run TestMeasureMediaSegmentFinalization ./internal/database
func TestMeasureMediaSegmentFinalization(t *testing.T) {
	if os.Getenv("RUN_MEDIA_SEGMENT_BENCH") != "1" {
		t.Skip("set RUN_MEDIA_SEGMENT_BENCH=1 to run finalization benchmark")
	}
	databaseURL := os.Getenv("TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}

	// Ensure migrations are applied once on a direct connection.
	migrator, err := NewWithSimpleProtocol(databaseURL, true)
	if err != nil {
		t.Fatalf("connect migrator: %v", err)
	}
	if err := migrator.RunMigrations(filepath.Join("..", "..", "migrations")); err != nil {
		migrator.Close()
		t.Fatalf("run migrations: %v", err)
	}
	migrator.Close()

	latencies := []time.Duration{0, 20 * time.Millisecond}
	sizes := []int{100, 1000, 3000}

	ctx := context.Background()
	for _, proto := range segmentProtocols {
		for _, rtt := range latencies {
			db, tracer := openTracedPostgresDB(t, databaseURL, proto.mode, rtt)
			// Warm pool connection before timing.
			if err := db.PingContext(ctx); err != nil {
				t.Fatalf("warm ping: %v", err)
			}

			for _, n := range sizes {
				// Skip slow 3000-row 20ms run in cache_statement if explicitly requested via BENCH_QUICK=1.
				if os.Getenv("BENCH_QUICK") == "1" && proto.name == "cache_statement" && rtt > 0 && n == 3000 {
					continue
				}
				audioID := insertTestAudio(t, db, "pending")
				lease := claimAudioLeaseForTest(t, db, audioID, "bench-worker/"+uuid.NewString())
				if _, started, err := db.StartAudioTranscription(ctx, lease, audioID); err != nil || !started {
					t.Fatalf("start audio transcription: started=%t err=%v", started, err)
				}
				segments, fullText := generateSyntheticAudioSegments(n)
				audio := completedSegmentAudio(audioID, fullText, n)

				qBefore := tracer.queries.Load()
				tBefore := tracer.turns.Load()
				start := time.Now()
				updated, err := db.CompleteAudioTranscriptionWithSegmentsWithLease(ctx, lease, audio, segments)
				elapsed := time.Since(start)
				qDelta := tracer.queries.Load() - qBefore
				tDelta := tracer.turns.Load() - tBefore
				if err != nil || !updated {
					t.Fatalf("complete (%s, rtt=%v, n=%d): updated=%t err=%v", proto.name, rtt, n, updated, err)
				}
				if tDelta == 0 {
					t.Fatal("no connection turns observed during measured transaction")
				}
				if segments[0].ID == "" || segments[n-1].ID == "" {
					t.Fatalf("expected first and last segment IDs to be populated")
				}
				t.Logf("BENCH protocol=%-15s rtt=%-5s rows=%-4d elapsed=%8.1fms sql_queries=%-4d connection_turns=%-4d",
					proto.name, rtt, n, float64(elapsed.Microseconds())/1000.0, qDelta, tDelta)
			}
		}
	}
}
