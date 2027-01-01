package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
)

// fakeSpeech stands in for the provider. It records the uploaded bytes of each
// request so a test can tell exactly which chunks were paid for again.
type fakeSpeech struct {
	mu      sync.Mutex
	uploads [][]byte
	answer  func(call int, r *http.Request, upload []byte) (int, string)
}

func useFakeSpeech(t *testing.T, answer func(int, *http.Request, []byte) (int, string)) *fakeSpeech {
	t.Helper()
	fake := &fakeSpeech{answer: answer}
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = checkpointTransport(func(r *http.Request) (*http.Response, error) {
		upload, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		fake.mu.Lock()
		fake.uploads = append(fake.uploads, upload)
		call, respond := len(fake.uploads), fake.answer
		fake.mu.Unlock()
		status, body := respond(call, r, upload)
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return fake
}

func (f *fakeSpeech) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.uploads)
}

func speechAnswer(text string) string {
	encoded, _ := json.Marshal(text)
	return fmt.Sprintf(`{"text":%s,"language":"english","duration":60,"segments":[{"text":%s,"start":2,"end":9}]}`, encoded, encoded)
}

func pendingAudio(t *testing.T, db *database.DB) string {
	t.Helper()
	id := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO audio_transcriptions(id,filename,original_name,status) VALUES($1,'synthetic.mp3','Synthetic.mp3','pending')`, id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, query := range []string{`DELETE FROM background_jobs WHERE resource_id=$1`, `DELETE FROM audio_transcriptions WHERE id=$1`} {
			if _, err := db.Exec(query, id); err != nil {
				t.Error(err)
			}
		}
	})
	return id
}

func chunkFiles(t *testing.T, contents ...string) []string {
	t.Helper()
	dir, paths := t.TempDir(), make([]string, len(contents))
	for i, content := range contents {
		paths[i] = filepath.Join(dir, fmt.Sprintf("part-%04d.mp3", i))
		if err := os.WriteFile(paths[i], []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return paths
}

func speechPool(t *testing.T, db *database.DB, opts audio.TranscriberOptions) *Pool {
	t.Helper()
	if opts.Model == "" {
		opts.Model = "fixture-speech"
	}
	if opts.AcceptedModels == nil {
		opts.AcceptedModels = []string{""} // The fixture models never change.
	}
	p := NewPool(1, 1, db, nil, nil)
	t.Cleanup(p.Stop)
	p.SetTranscriptionConcurrency(1, 1)
	p.SetAudioTranscriber(audio.NewTranscriberWithOptions("synthetic-key", opts))
	return p
}

// Each attempt is a new worker claiming the job after the last one's lease ran
// out. Only the identical configuration may resume.
func TestChunkIsRedoneWhenAnythingThatProducedItChanged(t *testing.T) {
	db := backfillDB(t)
	ctx := context.Background()
	id := pendingAudio(t, db)
	paths := chunkFiles(t, "the same chunk bytes every time")
	fake := useFakeSpeech(t, func(call int, _ *http.Request, _ []byte) (int, string) {
		return 200, speechAnswer(fmt.Sprintf("Answer number %d.", call))
	})
	attempt := func(opts audio.TranscriberOptions, change func(*audio.Fingerprint)) (string, chunkTimingStats) {
		t.Helper()
		p := speechPool(t, db, opts)
		fingerprint := fixtureFingerprint(p, 60)
		if change != nil {
			change(&fingerprint)
		}
		lease, err := claimFixtureAudio(ctx, db, id)
		if err != nil {
			t.Fatal(err)
		}
		results, stats, err := p.transcribeChunksWithLeaseAndTimings(ctx, lease, id, "s.mp3", paths, fingerprint, 60)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.ExpireBackgroundJobLeaseWithLease(ctx, lease); err != nil {
			t.Fatal(err)
		}
		return results[0].Text, stats
	}

	if text, _ := attempt(audio.TranscriberOptions{}, nil); text != "Answer number 1." {
		t.Fatalf("first attempt = %q", text)
	}
	for _, test := range []struct {
		name   string
		opts   audio.TranscriberOptions
		change func(*audio.Fingerprint)
	}{
		{name: "source", change: func(f *audio.Fingerprint) { f.Source = "another recording" }},
		{name: "model", opts: audio.TranscriberOptions{Model: "fixture-speech-2"}},
		{name: "accepted model names", opts: audio.TranscriberOptions{AcceptedModels: []string{"", "fixture-speech-2026-12-01"}}},
		{name: "alignment", change: func(f *audio.Fingerprint) { f.Alignment = "fixture-forced-alignment" }},
		{name: "bitrate", change: func(f *audio.Fingerprint) { f.Preprocessing.Bitrate = "96k" }},
		{name: "sample rate", change: func(f *audio.Fingerprint) { f.Preprocessing.SampleRate = 24000 }},
		{name: "chunk size", change: func(f *audio.Fingerprint) { f.Preprocessing.ChunkSeconds = 300 }},
		{name: "overlap", change: func(f *audio.Fingerprint) { f.Preprocessing.OverlapSeconds = 5 }},
		{name: "language", opts: audio.TranscriberOptions{Language: "auto"}},
		{name: "prompt", opts: audio.TranscriberOptions{Prompt: "Hagåtña"}},
		{name: "temperature", change: func(f *audio.Fingerprint) { f.Temperature = "0.2" }},
		{name: "response format", change: func(f *audio.Fingerprint) { f.ResponseFormat = "json" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := fake.calls()
			text, stats := attempt(test.opts, test.change)
			if fake.calls() != before+1 || stats.checkpointHits != 0 || stats.checkpointWrites != 1 || text != fmt.Sprintf("Answer number %d.", before+1) {
				t.Fatalf("incompatible result was reused: calls=%d text=%q stats=%+v", fake.calls()-before, text, stats)
			}
			// The redone chunk resumes under its own settings, and going back to
			// the original settings finds the original result.
			if again, stats := attempt(test.opts, test.change); again != text || stats.providerCalls != 0 {
				t.Fatalf("changed settings did not resume: text=%q stats=%+v", again, stats)
			}
			if original, stats := attempt(audio.TranscriberOptions{}, nil); original != "Answer number 1." || stats.checkpointHits != 1 {
				t.Fatalf("original settings lost their result: text=%q stats=%+v", original, stats)
			}
		})
	}

	t.Run("unknown source is neither reused nor saved", func(t *testing.T) {
		for range 2 {
			_, stats := attempt(audio.TranscriberOptions{}, func(f *audio.Fingerprint) { f.Source = "" })
			if stats.providerCalls != 1 || stats.checkpointHits != 0 || stats.checkpointWrites != 0 {
				t.Fatalf("stats = %+v", stats)
			}
		}
	})
}

// An answer that does not show the intended model ran is used once and never
// saved. An alias may repoint between attempts, and the key would not change.
func TestAnswerFromAnUnknownModelIsNotResumed(t *testing.T) {
	db := backfillDB(t)
	ctx := context.Background()
	for _, test := range []struct {
		name     string
		accepted []string
		reported string
		calls    int
	}{
		{"alias names an accepted version", []string{"fixture-speech-2026-12-01"}, "fixture-speech-2026-12-01", 1},
		{"alias names another version", []string{"fixture-speech-2026-12-01"}, "fixture-speech-2027-03-01", 2},
		{"alias does not say", []string{"fixture-speech-2026-12-01"}, "", 2},
		{"no accepted names", []string{}, "fixture-speech", 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			id := pendingAudio(t, db)
			paths := chunkFiles(t, "one chunk")
			fake := useFakeSpeech(t, func(int, *http.Request, []byte) (int, string) {
				return 200, fmt.Sprintf(`{"text":"We can begin.","duration":60,"model":%q}`, test.reported)
			})
			for range 2 {
				p := speechPool(t, db, audio.TranscriberOptions{AcceptedModels: test.accepted})
				lease, err := claimFixtureAudio(ctx, db, id)
				if err != nil {
					t.Fatal(err)
				}
				results, _, err := p.transcribeChunksWithLeaseAndTimings(ctx, lease, id, "s.mp3", paths, fixtureFingerprint(p, 60), 60)
				if err != nil || results[0].Text != "We can begin." {
					t.Fatalf("results=%+v err=%v", results, err)
				}
				if err := db.ExpireBackgroundJobLeaseWithLease(ctx, lease); err != nil {
					t.Fatal(err)
				}
			}
			var saved int
			if err := db.Get(&saved, `SELECT count(*) FROM audio_chunk_checkpoints WHERE audio_id=$1`, id); err != nil {
				t.Fatal(err)
			}
			if fake.calls() != test.calls || saved != 2-test.calls {
				t.Fatalf("calls=%d saved=%d, want %d calls and %d saved", fake.calls(), saved, test.calls, 2-test.calls)
			}
		})
	}
}

// A 200 that holds no transcription is asked for once more, then fails its
// chunk. Saving it would turn a provider hiccup into silence that every retry
// repeats.
func TestEmptyAnswerFailsTheChunkAndIsNotSaved(t *testing.T) {
	db := backfillDB(t)
	ctx := context.Background()
	id := pendingAudio(t, db)
	paths := chunkFiles(t, "chunk one", "chunk two")
	p := speechPool(t, db, audio.TranscriberOptions{})
	attempt := func() ([]chunkTranscription, chunkTimingStats, error) {
		t.Helper()
		lease, err := claimFixtureAudio(ctx, db, id)
		if err != nil {
			t.Fatal(err)
		}
		results, stats, err := p.transcribeChunksWithLeaseAndTimings(ctx, lease, id, "s.mp3", paths, fixtureFingerprint(p, 60), 110)
		if expireErr := db.ExpireBackgroundJobLeaseWithLease(ctx, lease); expireErr != nil {
			t.Fatal(expireErr)
		}
		return results, stats, err
	}
	fake := useFakeSpeech(t, nil)
	for i, body := range []string{`{}`, `{"status":"queued"}`} {
		fake.answer = func(_ int, _ *http.Request, upload []byte) (int, string) {
			if bytes.Contains(upload, []byte("chunk two")) {
				return 200, body
			}
			return 200, speechAnswer("We can begin.")
		}
		results, stats, err := attempt()
		if err == nil || results != nil || isRetryableError(err) || stats.checkpointWrites != 1-i || stats.checkpointHits != i || stats.providerCalls != 3-i {
			t.Fatalf("%s: results=%+v stats=%+v err=%v, want only chunk one saved and chunk two asked for twice", body, results, stats, err)
		}
	}
	// The provider did transcribe this one and heard nothing. It left out the
	// duration, so the gap runs to the end of the recording.
	fake.answer = func(int, *http.Request, []byte) (int, string) { return 200, `{"text":""}` }
	for wantCalls := 1; wantCalls >= 0; wantCalls-- {
		results, stats, err := attempt()
		if err != nil || stats.providerCalls != wantCalls {
			t.Fatalf("stats=%+v err=%v, want %d calls", stats, err, wantCalls)
		}
		if gap := results[1].Omitted; gap == nil || gap.Start != 60 || gap.End != 110 || gap.Kind != audio.SpeechSilence {
			t.Fatalf("gap = %+v, want silence from 60 to 110", gap)
		}
	}
}

// Workers before this change saved a bare result under the bare content hash.
// Nothing in that row says which model or settings produced it.
func TestOlderWorkerCheckpointIsRedoneAndLeftAlone(t *testing.T) {
	db := backfillDB(t)
	ctx := context.Background()
	id := pendingAudio(t, db)
	paths := chunkFiles(t, "chunk from before the upgrade")
	hash, err := fileSHA256(ctx, paths[0])
	if err != nil {
		t.Fatal(err)
	}
	fake := useFakeSpeech(t, func(int, *http.Request, []byte) (int, string) { return 200, speechAnswer("Words from today's worker.") })
	p := speechPool(t, db, audio.TranscriberOptions{})
	fingerprint := fixtureFingerprint(p, 60)
	key := fingerprint.CheckpointKey(hash)
	legacy := `{"text": "Words of unknown origin.", "duration": 60, "language": "english"}`

	save := func(key, body string) {
		t.Helper()
		lease, err := claimFixtureAudio(ctx, db, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.SaveAudioChunkCheckpointWithLease(ctx, lease, id, key, []byte(body)); err != nil {
			t.Fatal(err)
		}
		if err := db.ExpireBackgroundJobLeaseWithLease(ctx, lease); err != nil {
			t.Fatal(err)
		}
	}
	run := func(wantCalls, wantHits int) {
		t.Helper()
		before := fake.calls()
		lease, err := claimFixtureAudio(ctx, db, id)
		if err != nil {
			t.Fatal(err)
		}
		results, stats, err := p.transcribeChunksWithLeaseAndTimings(ctx, lease, id, "s.mp3", paths, fingerprint, 60)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.ExpireBackgroundJobLeaseWithLease(ctx, lease); err != nil {
			t.Fatal(err)
		}
		if results[0].Text != "Words from today's worker." || fake.calls()-before != wantCalls || stats.checkpointHits != wantHits {
			t.Fatalf("text=%q calls=%d stats=%+v", results[0].Text, fake.calls()-before, stats)
		}
	}

	save(hash, legacy)
	run(1, 0)
	run(0, 1)
	// An older worker after a rollback looks up the bare hash. It must still
	// find only its own row, never ours in a shape it would misread.
	var bare string
	if err := db.Get(&bare, `SELECT result->>'text' FROM audio_chunk_checkpoints WHERE audio_id=$1 AND content_hash=$2`, id, hash); err != nil {
		t.Fatal(err)
	}
	if bare != "Words of unknown origin." {
		t.Fatalf("older worker's row now reads %q", bare)
	}

	// A row under our own key that cannot be verified is redone and repaired.
	damaged, err := audio.EncodeCheckpoint(fingerprint, hash, &audio.TranscriptionResult{Text: "lost", Duration: 60})
	if err != nil {
		t.Fatal(err)
	}
	damaged = bytes.Replace(damaged, []byte(`"text":"lost"`), []byte(`"text":null`), 1)
	for _, body := range []string{legacy, `{}`, string(damaged), `{"fingerprint":{"version":99},"result":{"text":"From a newer worker."}}`} {
		save(key, body)
		run(1, 0)
		run(0, 1)
	}
}

// Worker A finishes two chunks and loses its lease during the third. Worker B
// pays only for the third, and A's late answer changes nothing.
func TestRestartBetweenChunksResumesOnlyFinishedWork(t *testing.T) {
	db := backfillDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	id := pendingAudio(t, db)
	paths := chunkFiles(t, "chunk one", "chunk two", "chunk three")
	a, b := speechPool(t, db, audio.TranscriberOptions{}), speechPool(t, db, audio.TranscriberOptions{})
	leaseA, err := claimFixtureAudio(ctx, db, id)
	if err != nil {
		t.Fatal(err)
	}
	var leaseB database.JobLease
	fake := useFakeSpeech(t, func(call int, _ *http.Request, _ []byte) (int, string) {
		if call == 3 {
			if err := db.ExpireBackgroundJobLeaseWithLease(ctx, leaseA); err != nil {
				t.Error(err)
			}
			var err error
			if leaseB, err = claimFixtureAudio(ctx, db, id); err != nil {
				t.Error(err)
			}
			return 200, speechAnswer("Late words from worker A.")
		}
		return 200, speechAnswer(fmt.Sprintf("Answer number %d.", call))
	})

	_, stats, err := a.transcribeChunksWithLeaseAndTimings(ctx, leaseA, id, "s.mp3", paths, fixtureFingerprint(a, 60), 180)
	if !isLeaseLostError(err) || stats.checkpointWrites != 2 {
		t.Fatalf("worker A: err=%v stats=%+v, want a lost lease after two saves", err, stats)
	}
	results, stats, err := b.transcribeChunksWithLeaseAndTimings(ctx, leaseB, id, "s.mp3", paths, fixtureFingerprint(b, 60), 180)
	if err != nil {
		t.Fatal(err)
	}
	if stats.providerCalls != 1 || stats.checkpointHits != 2 || stats.checkpointWrites != 1 {
		t.Fatalf("worker B stats = %+v, want two resumed chunks and one request", stats)
	}
	if last := fake.uploads[3]; !bytes.Contains(last, []byte("chunk three")) {
		t.Fatal("worker B paid for a chunk that was already finished")
	}
	text, segments := stitchChunks(results, 0)
	if text != "Answer number 1.\n\nAnswer number 2.\n\nAnswer number 4." {
		t.Fatalf("stitched text = %q", text)
	}
	// Resumed and new chunks share one timeline.
	for i, want := range []float64{2, 62, 122} {
		if segments[i].Start != want || segments[i].End != want+7 {
			t.Fatalf("segment %d = %+v, want start %v", i, segments[i], want)
		}
	}
}

// The saved row keeps what kind of gap each one is, and citations stay inside
// the recording even when the provider's last passage runs past it.
func TestSavedRecordingKeepsGapKindsAndBoundedCitations(t *testing.T) {
	db := backfillDB(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	id := pendingAudio(t, db)
	path := filepath.Join(t.TempDir(), "synthetic.wav")
	if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i",
		"sine=frequency=330:sample_rate=16000:duration=230", path).CombinedOutput(); err != nil {
		t.Fatalf("generate recording: %v %s", err, out)
	}
	uncertain := `{"text":"a b c","duration":60,"segments":[{"text":"a","compression_ratio":9},{"text":"b","compression_ratio":9},{"text":"c","compression_ratio":9}]}`
	answers := []string{
		`{"text":"We opened the meeting.","duration":60,"segments":[{"text":"We opened the meeting.","start":57,"end":71}]}`,
		`{"text":"","duration":60,"segments":[]}`,
		uncertain,
		`{"text":"We agreed on dates.","duration":60,"segments":[{"text":"We agreed on dates.","start":45,"end":71}]}`,
	}
	useFakeSpeech(t, func(call int, _ *http.Request, _ []byte) (int, string) { return 200, answers[call-1] })
	pool := speechPool(t, db, audio.TranscriberOptions{})
	pool.audioTempRoot = t.TempDir()
	payload, _ := json.Marshal(AudioPayload{AudioID: id, TempFilePath: path, OriginalName: "Synthetic.wav"})
	var job models.BackgroundJob
	if err := db.GetContext(ctx, &job, `UPDATE background_jobs SET status='running',attempts=1,locked_by=$2,locked_at=NOW(),
		lease_expires_at=clock_timestamp()+interval '5 minutes',lease_token=gen_random_uuid(),payload=$3::jsonb
		WHERE resource_id=$1 AND job_type='audio_transcription' AND status='queued' RETURNING *`, id, pool.instanceID, string(payload)); err != nil {
		t.Fatal(err)
	}
	pool.runClaimedJob(0, &job)

	got, err := db.GetAudioTranscription(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	ranges := models.ParseOmittedAudioRanges(got.OmittedRanges)
	if got.Status != "completed" || len(ranges) != 2 ||
		ranges[0].Kind != "silence" || ranges[0].Start != 60 || ranges[0].End != 120 ||
		ranges[1].Kind != "uncertain" || ranges[1].Start != 120 || ranges[1].End != 180 {
		t.Fatalf("status=%q error=%q saved gaps=%s", got.Status, got.ErrorMessage, got.OmittedRanges)
	}
	var times []string
	if err := db.SelectContext(ctx, &times, `SELECT start_ms||'-'||end_ms FROM media_segments WHERE item_id=$1 ORDER BY ordinal`, id); err != nil {
		t.Fatal(err)
	}
	// The last citation ends at the prepared MP3's measured length. Some
	// ffmpeg builds count encoder padding in it, so allow a little past 230s
	// but far less than the uncapped 251s or the chunk's 240s.
	if len(times) != 2 || times[0] != "57000-60000" {
		t.Fatalf("citations = %v, want each inside its chunk", times)
	}
	var lastEnd int64
	if _, err := fmt.Sscanf(times[1], "225000-%d", &lastEnd); err != nil {
		t.Fatalf("last citation = %s, want it to start at 225000: %v", times[1], err)
	}
	if lastEnd < 230000 || lastEnd > 230200 {
		t.Fatalf("citations = %v, want the last to end at the recording, about 230000", times)
	}
}

// The whole worker path, with real preparation of a generated recording: a
// failed attempt stays failed, a retry pays only for what is missing, and a
// change of model or source starts over.
func TestRetryOfAPreparedRecordingResumesCompatibleChunks(t *testing.T) {
	db := backfillDB(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	tone := func(frequency int) []byte {
		t.Helper()
		path := filepath.Join(t.TempDir(), "tone.mp3")
		if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i",
			fmt.Sprintf("sine=frequency=%d:sample_rate=16000:duration=150", frequency), "-b:a", "32k", path).CombinedOutput(); err != nil {
			t.Fatalf("generate recording: %v %s", err, out)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	first, second := tone(330), tone(550)
	sentences := []string{"We opened the meeting.", "We reviewed the budget.", "We agreed on dates."}

	for _, test := range []struct {
		name       string
		model      string
		source     []byte
		retryCalls int
	}{
		{"same everything", "fixture-speech", first, 1},
		{"another model", "fixture-speech-2", first, 3},
		{"another source", "fixture-speech", second, 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			user, id := uuid.NewString(), uuid.NewString()
			if _, err := db.Exec(`INSERT INTO users(id,email,password_hash) VALUES($1,$2,'unused')`, user, user+"@example.invalid"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT INTO audio_transcriptions(id,filename,original_name,status,user_id) VALUES($1,'synthetic.mp3','Synthetic.mp3','pending',$2)`, id, user); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				for _, step := range [][2]string{
					{`DELETE FROM background_jobs WHERE resource_id=$1`, id}, {`DELETE FROM audio_transcriptions WHERE id=$1`, id}, {`DELETE FROM users WHERE id=$1`, user},
				} {
					if _, err := db.Exec(step[0], step[1]); err != nil {
						t.Error(err)
					}
				}
			})

			fake := useFakeSpeech(t, func(call int, _ *http.Request, _ []byte) (int, string) {
				if call == 3 {
					return 400, `{"error":{"message":"fixture refusal"}}`
				}
				return 200, speechAnswer(sentences[call-1])
			})
			run := func(model string, source []byte) *models.AudioTranscription {
				t.Helper()
				pool := speechPool(t, db, audio.TranscriberOptions{Model: model})
				pool.audioTempRoot = t.TempDir()
				path := filepath.Join(t.TempDir(), "synthetic.mp3")
				if err := os.WriteFile(path, source, 0o600); err != nil {
					t.Fatal(err)
				}
				payload, _ := json.Marshal(AudioPayload{AudioID: id, TempFilePath: path, OriginalName: "Synthetic.mp3"})
				var job models.BackgroundJob
				if err := db.GetContext(ctx, &job, `UPDATE background_jobs SET status='running',attempts=1,locked_by=$2,locked_at=NOW(),
					lease_expires_at=clock_timestamp()+interval '5 minutes',lease_token=gen_random_uuid(),payload=$3::jsonb
					WHERE resource_id=$1 AND job_type='audio_transcription' AND status='queued' RETURNING *`, id, pool.instanceID, string(payload)); err != nil {
					t.Fatal(err)
				}
				pool.runClaimedJob(0, &job)
				got, err := db.GetAudioTranscription(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}

			if got := run("fixture-speech", first); got.Status != "failed" || got.TranscriptText != "" || fake.calls() != 3 {
				t.Fatalf("first attempt: status=%q text=%q calls=%d", got.Status, got.TranscriptText, fake.calls())
			}
			retry := &models.AudioTranscription{ID: id, Status: "pending", ProcessingStage: "queued"}
			if _, prepared, err := db.PrepareAudioRetranscriptionForActor(ctx, retry, &user, nil); err != nil || !prepared {
				t.Fatalf("prepare retry: prepared=%v err=%v", prepared, err)
			}
			fake.mu.Lock()
			fake.answer = func(call int, _ *http.Request, _ []byte) (int, string) {
				return 200, speechAnswer(sentences[call-4+3-test.retryCalls])
			}
			fake.mu.Unlock()
			got := run(test.model, test.source)
			if got.Status != "completed" || got.TranscriptText != strings.Join(sentences, "\n\n") || got.Language != "english" {
				t.Fatalf("retry: status=%q language=%q text=%q error=%q", got.Status, got.Language, got.TranscriptText, got.ErrorMessage)
			}
			if calls := fake.calls() - 3; calls != test.retryCalls {
				t.Fatalf("retry made %d requests, want %d", calls, test.retryCalls)
			}
			var starts []int64
			if err := db.SelectContext(ctx, &starts, `SELECT start_ms FROM media_segments WHERE item_id=$1 ORDER BY ordinal`, id); err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(starts) != "[2000 62000 122000]" {
				t.Fatalf("citations start at %v, want times in the whole recording", starts)
			}
		})
	}
}

// A recording sent in one request has no chunk to bound its citations, so they
// stop where the recording does.
func TestUnchunkedCitationsStayInsideTheRecording(t *testing.T) {
	db := backfillDB(t)
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	id := pendingAudio(t, db)
	path := filepath.Join(t.TempDir(), "synthetic.wav")
	writeSyntheticWAV(t, path) // One second.
	useFakeSpeech(t, func(int, *http.Request, []byte) (int, string) {
		return 200, `{"text":"We can begin.","duration":1,"segments":[{"text":"We can begin.","start":0.5,"end":11}]}`
	})
	pool := speechPool(t, db, audio.TranscriberOptions{})
	pool.audioTempRoot = t.TempDir()
	payload, _ := json.Marshal(AudioPayload{AudioID: id, TempFilePath: path, OriginalName: "Synthetic.wav"})
	var job models.BackgroundJob
	if err := db.GetContext(ctx, &job, `UPDATE background_jobs SET status='running',attempts=1,locked_by=$2,locked_at=NOW(),
		lease_expires_at=clock_timestamp()+interval '5 minutes',lease_token=gen_random_uuid(),payload=$3::jsonb
		WHERE resource_id=$1 AND job_type='audio_transcription' AND status='queued' RETURNING *`, id, pool.instanceID, string(payload)); err != nil {
		t.Fatal(err)
	}
	pool.runClaimedJob(0, &job)
	var times string
	if err := db.GetContext(ctx, &times, `SELECT start_ms||'-'||end_ms FROM media_segments WHERE item_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if times != "500-1000" {
		t.Fatalf("citation = %s, want it to end with the recording", times)
	}
}

// A file sent as it is has only its reported length, which can understate a
// VBR file badly. Without a provider duration neither length can be trusted,
// so citations are left as the provider gave them, as main did, instead of
// being collapsed onto a length that may be too short.
func TestUnchunkedCitationsWithoutProviderDurationAreNotCapped(t *testing.T) {
	db := backfillDB(t)
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	id := pendingAudio(t, db)
	path := filepath.Join(t.TempDir(), "synthetic.wav")
	writeSyntheticWAV(t, path) // One second.
	useFakeSpeech(t, func(int, *http.Request, []byte) (int, string) {
		return 200, `{"text":"We can begin.","segments":[{"text":"We can begin.","start":0.5,"end":11}]}`
	})
	pool := speechPool(t, db, audio.TranscriberOptions{})
	pool.audioTempRoot = t.TempDir()
	payload, _ := json.Marshal(AudioPayload{AudioID: id, TempFilePath: path, OriginalName: "Synthetic.wav"})
	var job models.BackgroundJob
	if err := db.GetContext(ctx, &job, `UPDATE background_jobs SET status='running',attempts=1,locked_by=$2,locked_at=NOW(),
		lease_expires_at=clock_timestamp()+interval '5 minutes',lease_token=gen_random_uuid(),payload=$3::jsonb
		WHERE resource_id=$1 AND job_type='audio_transcription' AND status='queued' RETURNING *`, id, pool.instanceID, string(payload)); err != nil {
		t.Fatal(err)
	}
	pool.runClaimedJob(0, &job)
	var times string
	if err := db.GetContext(ctx, &times, `SELECT start_ms||'-'||end_ms FROM media_segments WHERE item_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if times != "500-11000" {
		t.Fatalf("citation = %s, want it left as the provider gave it", times)
	}
}
