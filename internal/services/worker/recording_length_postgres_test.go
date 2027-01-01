package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
)

// ownedAudio adds a queued recording with an owner, so the attempt is charged
// and can be retried.
func ownedAudio(ctx context.Context, t *testing.T, db *database.DB, name string) (userID, audioID string) {
	t.Helper()
	userID, audioID = uuid.NewString(), uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,email,password_hash) VALUES($1,$2,'unused')`, userID, userID+"@example.invalid"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, step := range [][2]string{
			{`DELETE FROM background_jobs WHERE resource_id=$1`, audioID}, {`DELETE FROM audio_transcriptions WHERE id=$1`, audioID}, {`DELETE FROM users WHERE id=$1`, userID},
		} {
			// Its own deadline, so a cancelled test still cleans up.
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, err := db.ExecContext(cleanupCtx, step[0], step[1])
			cancel()
			if err != nil {
				t.Error(err)
			}
		}
	})
	if _, err := db.ExecContext(ctx, `INSERT INTO audio_transcriptions(id,filename,original_name,status,user_id) VALUES($1,$2,$2,'pending',$3)`, audioID, name, userID); err != nil {
		t.Fatal(err)
	}
	return userID, audioID
}

// runRecording sends the queued recording through the whole worker. The worker
// deletes its source file, so it gets a copy.
func runRecording(t *testing.T, db *database.DB, audioID, source string) *models.AudioTranscription {
	t.Helper()
	return runRecordingWith(t, db, audioID, source, audio.TranscriberOptions{}, nil)
}

func runRecordingWith(t *testing.T, db *database.DB, audioID, source string, opts audio.TranscriberOptions, guard *providerguard.Guard) *models.AudioTranscription {
	t.Helper()
	pool := speechPool(t, db, opts)
	pool.audioTranscriber.Guard = guard
	pool.audioTempRoot = t.TempDir()
	content, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), filepath.Base(source))
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(AudioPayload{AudioID: audioID, TempFilePath: path, OriginalName: filepath.Base(source)})
	var job models.BackgroundJob
	if err := db.GetContext(t.Context(), &job, `UPDATE background_jobs SET status='running',attempts=1,locked_by=$2,locked_at=NOW(),
		lease_expires_at=clock_timestamp()+interval '5 minutes',lease_token=gen_random_uuid(),payload=$3::jsonb
		WHERE resource_id=$1 AND job_type='audio_transcription' AND status='queued' RETURNING *`, audioID, pool.instanceID, string(payload)); err != nil {
		t.Fatal(err)
	}
	pool.runClaimedJob(0, &job)
	got, err := db.GetAudioTranscription(t.Context(), audioID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func generateAudio(ctx context.Context, t *testing.T, path, filter string, args ...string) {
	t.Helper()
	command := append([]string{"-v", "error", "-f", "lavfi", "-i", filter}, args...)
	if out, err := exec.CommandContext(ctx, "ffmpeg", append(command, path)...).CombinedOutput(); err != nil {
		t.Fatalf("generate recording: %v %s", err, out)
	}
}

// distinctWords returns n words that never repeat, so the repetition checks
// have nothing to object to.
func distinctWords(from, n int) string {
	words := make([]string, n)
	for i := range words {
		k := from + i
		words[i] = string([]rune{'a' + rune(k/676%26), 'a' + rune(k/26%26), 'a' + rune(k%26)}) + "o"
	}
	return strings.Join(words, " ")
}

// A raw .aac file has no length of its own, so ffprobe estimates one from the
// bitrate at the start. These recordings last 170 seconds and report less.
// Every citation has to survive, and a retry with the same words has to be
// accepted over a transcript that an earlier version stored in full.
func TestUnderstatedRecordingLengthKeepsEveryCitation(t *testing.T) {
	db := backfillDB(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg required")
	}
	const seconds = 170
	// A noisy opening makes the estimated bitrate too high for the rest.
	tone := `aevalsrc='sin(2*PI*330*t)*0.5+0.2*(random(0)-0.5)*lt(t,%d)':s=%d:d=170`
	for _, test := range []struct {
		name, filter string
		encode       []string
		reports      [2]float64 // The estimate has to fall in here to test anything.
		requests     int
	}{
		{"variable bitrate", fmt.Sprintf(tone, 20, 44100), []string{"-c:a", "aac", "-q:a", "1"}, [2]float64{121, 160}, 3},
		{"constant bitrate", fmt.Sprintf(tone, 40, 16000), []string{"-c:a", "aac", "-b:a", "64k"}, [2]float64{121, 160}, 3},
		{"too short to be split", "anoisesrc=r=16000:d=170:a=0.5:seed=1,volume='if(lt(t,20),1,0)':eval=frame", []string{"-c:a", "aac", "-b:a", "64k"}, [2]float64{1, 89}, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			source := filepath.Join(t.TempDir(), "synthetic.aac")
			generateAudio(ctx, t, source, test.filter, test.encode...)
			reported, err := probeMediaDuration(ctx, source)
			if err != nil || reported < test.reports[0] || reported > test.reports[1] {
				t.Fatalf("ffprobe reports %.1fs (%v), want %v: this fixture no longer understates its length", reported, err, test.reports)
			}

			// One passage every ten seconds. The last one starts at 160 and
			// ends wherever the provider says. The answer names no duration,
			// so the worker has only its own measurement to go by.
			lastEnd := 0.0
			fake := useFakeSpeech(t, func(call int, _ *http.Request, _ []byte) (int, string) {
				from, to := 0, seconds
				if test.requests > 1 {
					from = (call - 1) % test.requests * 60
					to = min(from+60, seconds)
				}
				var passages []map[string]any
				var texts []string
				for start := from; start < to; start += 10 {
					end := float64(start + 10)
					if start == 160 {
						end = lastEnd
					}
					text := distinctWords(start*2, 20)
					texts = append(texts, text)
					passages = append(passages, map[string]any{"text": text, "start": start - from, "end": end - float64(from)})
				}
				body, _ := json.Marshal(map[string]any{"text": strings.Join(texts, " "), "language": "english", "segments": passages})
				return 200, string(body)
			})
			citations := func(audioID string) []string {
				t.Helper()
				var times []string
				if err := db.SelectContext(ctx, &times, `SELECT start_ms||'-'||end_ms FROM media_segments WHERE item_id=$1 ORDER BY ordinal`, audioID); err != nil {
					t.Fatal(err)
				}
				return times
			}
			var want []string
			for start := 0; start < 160; start += 10 {
				want = append(want, fmt.Sprintf("%d-%d", start*1000, (start+10)*1000))
			}
			want = append(want, "160000-169000")

			userID, audioID := ownedAudio(ctx, t, db, "synthetic.aac")
			lastEnd = 169
			first := runRecording(t, db, audioID, source)
			if first.Status != "completed" || fake.calls() != test.requests {
				t.Fatalf("status=%q error=%q requests=%d, want %d", first.Status, first.ErrorMessage, fake.calls(), test.requests)
			}
			if got := citations(audioID); !slices.Equal(got, want) {
				t.Errorf("citations = %v\nwant %v", got, want)
			}

			// Store the times an earlier version kept, then retry.
			tx, err := db.BeginTxx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			// Segment writes are refused unless the transaction names their parent.
			for _, query := range []string{
				`SELECT set_config('app.segment_parent', 'audio:'||id::text, true) FROM audio_transcriptions WHERE id=$1 FOR UPDATE`,
				`UPDATE media_segments SET start_ms=(place-1)*10000, end_ms=LEAST(place*10000, 169000)
					FROM (SELECT id AS segment_id, row_number() OVER (ORDER BY ordinal) AS place FROM media_segments WHERE item_id=$1) earlier
					WHERE id=segment_id`,
			} {
				if _, err := tx.ExecContext(ctx, query, audioID); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if got := citations(audioID); !slices.Equal(got, want) {
				t.Fatalf("stored citations = %v, want %v", got, want)
			}
			retry := &models.AudioTranscription{ID: audioID, Status: "pending", ProcessingStage: "queued"}
			if _, prepared, err := db.PrepareAudioRetranscriptionForActor(ctx, retry, &userID, nil); err != nil || !prepared {
				t.Fatalf("prepare retry: prepared=%v err=%v", prepared, err)
			}
			// This time the last passage runs past the recording. Its real
			// length is the limit, give or take the encoder's padding.
			lastEnd = 179
			if got := runRecording(t, db, audioID, source); got.Status != "completed" || got.TranscriptText != first.TranscriptText || fake.calls() != 2*test.requests {
				t.Fatalf("retry: status=%q error=%q requests=%d", got.Status, got.ErrorMessage, fake.calls())
			}
			var end int64
			if err := db.GetContext(ctx, &end, `SELECT max(end_ms) FROM media_segments WHERE item_id=$1`, audioID); err != nil {
				t.Fatal(err)
			}
			if end < seconds*1000 || end > seconds*1000+300 {
				t.Errorf("last citation ends at %dms, want the recording's end at %d", end, seconds*1000)
			}
		})
	}
}

// One empty answer costs one more request, not the whole recording, and the
// account is charged for the recording once.
func TestOneEmptyAnswerDoesNotFailTheRecording(t *testing.T) {
	db := backfillDB(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	source := filepath.Join(t.TempDir(), "synthetic.mp3")
	generateAudio(ctx, t, source, "sine=frequency=330:sample_rate=16000:duration=150", "-b:a", "32k")
	sentences := []string{"We opened the meeting.", "", "We reviewed the budget.", "We agreed on dates."}
	fake := useFakeSpeech(t, func(call int, _ *http.Request, _ []byte) (int, string) {
		if call == 2 {
			return 200, `{}`
		}
		return 200, speechAnswer(sentences[call-1])
	})
	userID, audioID := ownedAudio(ctx, t, db, "synthetic.mp3")
	got := runRecording(t, db, audioID, source)
	if got.Status != "completed" || got.TranscriptText != "We opened the meeting.\n\nWe reviewed the budget.\n\nWe agreed on dates." || fake.calls() != 4 {
		t.Fatalf("status=%q text=%q error=%q requests=%d", got.Status, got.TranscriptText, got.ErrorMessage, fake.calls())
	}
	var charged []int64
	if err := db.SelectContext(ctx, &charged, `SELECT seconds FROM account_transcription_usage WHERE user_id=$1`, userID); err != nil {
		t.Fatal(err)
	}
	if len(charged) != 1 || charged[0] < 150 || charged[0] > 151 {
		t.Fatalf("charged %v seconds, want the 150-second recording once", charged)
	}
}

// A VBR mp3 with no Xing header reports a length from its first frames. A
// quiet opening makes that length far too long. When the file is sent as it
// is, nothing measures it, so the provider's duration must win over the
// header's or a citation can run past the end of the recording.
func TestOverstatedRecordingLengthDoesNotStretchCitations(t *testing.T) {
	db := backfillDB(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	source := filepath.Join(t.TempDir(), "synthetic.mp3")
	generateAudio(ctx, t, source, "anoisesrc=r=44100:d=25:a=0.5:seed=1,volume='if(lt(t,5),0,1)':eval=frame",
		"-c:a", "libmp3lame", "-q:a", "0", "-write_xing", "0")
	reported, err := probeMediaDuration(ctx, source)
	// Under the chunking threshold too, or the worker would transcode and
	// measure the file, and the unmeasured path would go untested.
	if err != nil || reported < 40 || reported >= whisperDurationChunkThresholdSeconds {
		t.Fatalf("ffprobe reports %.1fs (%v), want 40s to %ds: this fixture no longer tests an overstated length sent as it is", reported, err, whisperDurationChunkThresholdSeconds)
	}
	useFakeSpeech(t, func(int, *http.Request, []byte) (int, string) {
		return 200, `{"text":"We can begin.","duration":25.0,"segments":[{"text":"We can begin.","start":20,"end":40}]}`
	})
	_, audioID := ownedAudio(ctx, t, db, "synthetic.mp3")
	if got := runRecording(t, db, audioID, source); got.Status != "completed" {
		t.Fatalf("status = %q error = %q, want completed", got.Status, got.ErrorMessage)
	}
	var times string
	if err := db.GetContext(ctx, &times, `SELECT start_ms||'-'||end_ms FROM media_segments WHERE item_id=$1`, audioID); err != nil {
		t.Fatal(err)
	}
	if times != "20000-25000" {
		t.Fatalf("citation = %s, want it capped at the provider's 25s", times)
	}
}
