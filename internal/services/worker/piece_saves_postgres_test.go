package worker

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
)

// distantDB connects to the test database through a proxy that adds delay to
// every round trip, and counts them in trips.
func distantDB(t testing.TB, delay time.Duration) (db *database.DB, trips *atomic.Int64) {
	t.Helper()
	target, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	config, err := pgconn.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	network, address := pgconn.NetworkAddress(config.Host, config.Port)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	trips = &atomic.Int64{}
	relay := func(client net.Conn) {
		defer client.Close()
		server, err := net.Dial(network, address)
		if err != nil {
			return
		}
		defer server.Close()
		// What the client sends after an answer starts a new round trip.
		var answered atomic.Bool
		answered.Store(true)
		go func() {
			defer client.Close()
			buffer := make([]byte, 32<<10)
			for {
				n, err := server.Read(buffer)
				if n > 0 {
					answered.Store(true)
					if _, err := client.Write(buffer[:n]); err != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}()
		buffer := make([]byte, 32<<10)
		for {
			n, err := client.Read(buffer)
			if n > 0 {
				if answered.Swap(false) {
					trips.Add(1)
					time.Sleep(delay)
				}
				if _, err := server.Write(buffer[:n]); err != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			go relay(client)
		}
	}()
	t.Cleanup(func() { listener.Close() })

	query := target.Query()
	query.Del("host")
	query.Del("port")
	query.Set("sslmode", "disable")
	target.Host, target.RawQuery = listener.Addr().String(), query.Encode()
	db, err = database.NewWithSimpleProtocol(target.String(), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, trips
}

// transcribeFixture runs one attempt on numbered chunks the way a claimed job
// does, with the lease check and the credit guard before every request.
func transcribeFixture(ctx context.Context, p *Pool, db *database.DB, lease database.JobLease, id string, paths []string) ([]chunkTranscription, chunkTimingStats, error) {
	p.audioTranscriber.Guard = providerguard.New(db.ProviderCreditStore(), map[providerguard.Provider]string{providerguard.OpenAI: "synthetic-key"})
	ctx = p.dispatchContext(ctx, Job{QueueID: lease.JobID, leaseOwner: lease.Owner, leaseToken: lease.Token})
	return p.transcribeChunksWithLeaseAndTimings(ctx, lease, id, "s.mp3", paths, fixtureFingerprint(p, 60), float64(60*len(paths)))
}

func numberedChunks(t *testing.T, n int) []string {
	contents := make([]string, n)
	for i := range contents {
		contents[i] = fmt.Sprintf("chunk %d.", i)
	}
	return chunkFiles(t, contents...)
}

func savedChunks(t *testing.T, db *database.DB, id string) (n int) {
	t.Helper()
	if err := db.Get(&n, `SELECT count(*) FROM audio_chunk_checkpoints WHERE audio_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	return n
}

// Saving a piece used to take about 16 round trips, most of them with the job
// locked, so more parallel requests did not finish a recording sooner.
func TestSavingPiecesTakesFewRoundTrips(t *testing.T) {
	direct := backfillDB(t)
	forgetProviders(t, direct)
	id := pendingAudio(t, direct)
	db, trips := distantDB(t, 2*time.Millisecond)
	// Keep the connections, so that opening them is not counted for each piece.
	db.SetMaxIdleConns(10)
	lease, err := claimFixtureAudio(t.Context(), direct, id)
	if err != nil {
		t.Fatal(err)
	}
	useFakeSpeech(t, func(int, *http.Request, []byte) (int, string) {
		time.Sleep(20 * time.Millisecond)
		return 200, speechAnswer("We can begin.")
	})
	p := speechPool(t, db, audio.TranscriberOptions{})
	p.SetTranscriptionConcurrency(6, 6)

	// Progress may only move forward while the recording runs.
	watched := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(watched)
		for last, done := 0, false; ; time.Sleep(3 * time.Millisecond) {
			select {
			case <-finished:
				done = true // One more look, after the last save.
			default:
			}
			var now int
			if err := direct.Get(&now, `SELECT processing_progress FROM audio_transcriptions WHERE id=$1`, id); err != nil || now < last {
				t.Errorf("progress went from %d to %d (%v)", last, now, err)
				return
			}
			last = now
			if done {
				if last != 90 {
					t.Errorf("progress ended at %d, want 90", last)
				}
				return
			}
		}
	}()
	const pieces = 60
	before := trips.Load()
	_, stats, err := transcribeFixture(t.Context(), p, db, lease, id, numberedChunks(t, pieces))
	used := trips.Load() - before
	close(finished)
	<-watched
	if err != nil || stats.checkpointWrites != pieces || savedChunks(t, direct, id) != pieces {
		t.Fatalf("stats=%+v err=%v", stats, err)
	}
	// Two before each request (the credit guard and the lease), at most one to
	// save it, and room for opening connections and preparing statements.
	if limit := int64(5 * pieces); used > limit {
		t.Fatalf("%d pieces took %d round trips, want at most %d", pieces, used, limit)
	}
	t.Logf("%d pieces took %d round trips", pieces, used)
}

// holdJob locks the job's row from outside, so finished results have to wait.
func holdJob(t *testing.T, db *database.DB, lease database.JobLease) *sqlx.Tx {
	t.Helper()
	tx, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback() })
	if _, err := tx.Exec(`SELECT 1 FROM background_jobs WHERE id=$1 FOR UPDATE`, lease.JobID); err != nil {
		t.Fatal(err)
	}
	return tx
}

// waitForSaves returns once n saves are waiting for the job's lock.
func waitForSaves(ctx context.Context, t *testing.T, db *database.DB, n int) {
	t.Helper()
	for ctx.Err() == nil {
		var waiting int
		if err := db.Get(&waiting, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`); err != nil {
			t.Error(err)
			return
		}
		if waiting >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Errorf("%d saves never waited for the job", n)
}

// Four results are paid for and wait to be saved when the fifth request ends the
// attempt. All four must be kept, and the retry pays only for the fifth.
func TestResultsWaitingToBeSavedSurviveAFailure(t *testing.T) {
	db := backfillDB(t)
	for _, test := range []struct {
		name, body string
		status     int
		expected   func(error) bool
	}{
		{"sibling fails", `{"error":{"message":"fixture error"}}`, 400, func(err error) bool {
			var refused *audio.WhisperAPIError
			return errors.As(err, &refused) && refused.StatusCode == 400 && !isRetryableError(err)
		}},
		{"credits run out", noCreditsBody, http.StatusTooManyRequests, isOutOfCredits},
	} {
		t.Run(test.name, func(t *testing.T) {
			forgetProviders(t, db)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			id := pendingAudio(t, db)
			paths := numberedChunks(t, 5)
			lease, err := claimFixtureAudio(ctx, db, id)
			if err != nil {
				t.Fatal(err)
			}
			held, failing := holdJob(t, db, lease), make(chan struct{})
			useFakeSpeech(t, func(_ int, _ *http.Request, upload []byte) (int, string) {
				if bytes.Contains(upload, []byte("chunk 4.")) {
					waitForSaves(ctx, t, db, 4)
					close(failing)
					return test.status, test.body
				}
				return 200, speechAnswer("We can begin.")
			})
			p := speechPool(t, db, audio.TranscriberOptions{})
			p.SetTranscriptionConcurrency(5, 5)
			go func() {
				select {
				case <-failing:
				case <-ctx.Done():
				}
				time.Sleep(200 * time.Millisecond) // The failure ends the attempt.
				held.Rollback()
			}()
			_, stats, err := transcribeFixture(ctx, p, db, lease, id, paths)
			if !test.expected(err) || stats.checkpointWrites != 4 || savedChunks(t, db, id) != 4 {
				t.Fatalf("stats=%+v saved=%d err=%v, want four results kept", stats, savedChunks(t, db, id), err)
			}

			if _, err := db.Exec(`DELETE FROM provider_credit_state`); err != nil {
				t.Fatal(err)
			}
			if err := db.ExpireBackgroundJobLeaseWithLease(ctx, lease); err != nil {
				t.Fatal(err)
			}
			if lease, err = claimFixtureAudio(ctx, db, id); err != nil {
				t.Fatal(err)
			}
			fake := useFakeSpeech(t, func(int, *http.Request, []byte) (int, string) { return 200, speechAnswer("We can begin.") })
			results, stats, err := transcribeFixture(ctx, p, db, lease, id, paths)
			if err != nil || len(results) != 5 || stats.checkpointHits != 4 || stats.providerCalls != 1 || fake.calls() != 1 {
				t.Fatalf("retry: stats=%+v err=%v, want one request", stats, err)
			}
		})
	}
}

// Another worker takes the job over while results wait to be saved.
func TestResultsWaitingToBeSavedStopAtATakeover(t *testing.T) {
	db := backfillDB(t)
	forgetProviders(t, db)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	id := pendingAudio(t, db)
	lease, err := claimFixtureAudio(ctx, db, id)
	if err != nil {
		t.Fatal(err)
	}
	// Chunks 0 and 1 are saved normally. Then the job is locked.
	var held *sqlx.Tx
	var hold sync.Once
	locked := make(chan struct{})
	fake := useFakeSpeech(t, func(_ int, _ *http.Request, upload []byte) (int, string) {
		if !bytes.Contains(upload, []byte("chunk 0.")) && !bytes.Contains(upload, []byte("chunk 1.")) {
			hold.Do(func() {
				for savedChunks(t, db, id) < 2 && ctx.Err() == nil {
					time.Sleep(time.Millisecond)
				}
				held = holdJob(t, db, lease)
				close(locked)
			})
			<-locked
		}
		return 200, speechAnswer("We can begin.")
	})
	p := speechPool(t, db, audio.TranscriberOptions{})
	p.SetTranscriptionConcurrency(3, 3)
	go func() {
		<-locked
		waitForSaves(ctx, t, db, 3)
		if _, err := held.Exec(`UPDATE background_jobs SET attempts=attempts+1, locked_by='another worker' WHERE id=$1`, lease.JobID); err != nil {
			t.Error(err)
		}
		if err := held.Commit(); err != nil {
			t.Error(err)
		}
	}()
	_, stats, err := transcribeFixture(ctx, p, db, lease, id, numberedChunks(t, 12))
	if !isLeaseLostError(err) || stats.checkpointWrites != 2 || savedChunks(t, db, id) != 2 {
		t.Fatalf("stats=%+v saved=%d err=%v, want a lost lease and only the first two results", stats, savedChunks(t, db, id), err)
	}
	if fake.calls() > 5 {
		t.Errorf("sent %d requests, want none after the takeover", fake.calls())
	}
}

// BenchmarkPiecesPerMinute measures a distant database at full scale, for
// example before and after a change. ROUND_TRIP changes the delay of 90ms.
//
//	go test ./internal/services/worker -run '^$' -bench PiecesPerMinute -benchtime 1x
func BenchmarkPiecesPerMinute(b *testing.B) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		b.Skip("TEST_DATABASE_URL required")
	}
	const pieces, answerTime = 48, 2 * time.Second
	delay, err := time.ParseDuration(cmp.Or(os.Getenv("ROUND_TRIP"), "90ms"))
	if err != nil {
		b.Fatal(err)
	}
	original := http.DefaultTransport
	b.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = checkpointTransport(func(r *http.Request) (*http.Response, error) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return nil, err
		}
		time.Sleep(answerTime)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(speechAnswer("We can begin.")))}, nil
	})
	for _, parallel := range []int{3, 6} {
		b.Run(fmt.Sprintf("%d-at-a-time", parallel), func(b *testing.B) {
			for b.Loop() {
				benchmarkPieces(b, pieces, parallel, delay)
			}
		})
	}
}

func benchmarkPieces(b *testing.B, pieces, parallel int, delay time.Duration) {
	db, trips := distantDB(b, delay)
	ctx := b.Context()
	id := "00000000-0000-4000-8000-000000000217"
	clean := func() {
		for _, query := range []string{`DELETE FROM background_jobs WHERE resource_id=$1`, `DELETE FROM audio_transcriptions WHERE id=$1`} {
			if _, err := db.Exec(query, id); err != nil {
				b.Error(err)
			}
		}
	}
	clean()
	defer clean()
	if _, err := db.Exec(`INSERT INTO audio_transcriptions(id,filename,original_name,status) VALUES($1,'synthetic.mp3','Synthetic.mp3','pending')`, id); err != nil {
		b.Fatal(err)
	}
	lease, err := claimFixtureAudio(ctx, db, id)
	if err != nil {
		b.Fatal(err)
	}
	dir, paths := b.TempDir(), make([]string, pieces)
	for i := range paths {
		paths[i] = fmt.Sprintf("%s/%d.mp3", dir, i)
		if err := os.WriteFile(paths[i], []byte(paths[i]), 0o600); err != nil {
			b.Fatal(err)
		}
	}
	p := NewPool(1, 1, db, nil, nil)
	defer p.Stop()
	p.SetTranscriptionConcurrency(parallel, parallel)
	p.SetAudioTranscriber(audio.NewTranscriberWithOptions("synthetic-key", audio.TranscriberOptions{Model: "fixture-speech", AcceptedModels: []string{""}}))

	// The heartbeat needs the same row lock as the saves.
	stop, slowest := make(chan struct{}), make(chan time.Duration)
	go func() {
		var longest time.Duration
		for {
			select {
			case <-stop:
				slowest <- longest
				return
			case <-time.After(time.Second):
				started := time.Now()
				if err := db.HeartbeatBackgroundJobWithLease(ctx, lease, time.Minute); err != nil {
					b.Error(err)
				}
				longest = max(longest, time.Since(started))
			}
		}
	}()
	before, started := trips.Load(), time.Now()
	_, stats, err := transcribeFixture(ctx, p, db, lease, id, paths)
	elapsed := time.Since(started)
	used := trips.Load() - before
	close(stop)
	if err != nil || stats.checkpointWrites != pieces {
		b.Fatalf("stats=%+v err=%v", stats, err)
	}
	b.ReportMetric(float64(pieces)/elapsed.Minutes(), "pieces/min")
	b.ReportMetric(float64(used)/float64(pieces), "trips/piece")
	b.ReportMetric(float64((<-slowest).Milliseconds()), "slowest-renewal-ms")
}
