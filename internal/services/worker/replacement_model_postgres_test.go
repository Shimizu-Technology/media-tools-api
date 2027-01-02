package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/diagnostics"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard/guardtest"
)

// A recording that whisper-1 had half finished is retried after the switch, and
// again after switching back. Each model uses only its own saved work, and the
// citations cover the whole recording.
func TestSwitchingModelsMidRecordingNeverMixesTheirWork(t *testing.T) {
	db := backfillDB(t)
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	// 129 seconds of tone with a pause every 13 seconds makes 10 pieces. The
	// whisper-1 route sends the same file as 3 chunks.
	source := filepath.Join(t.TempDir(), "meeting.mp3")
	generateAudio(ctx, t, source, "sine=frequency=330:sample_rate=16000:duration=129,volume=0:enable='lt(mod(t,13),0.8)'", "-b:a", "64k")
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	user, id := ownedAudio(ctx, t, db, "meeting.mp3")

	fake := useFakeSpeech(t, nil)
	scratch, mostPieces := t.TempDir(), 0
	attempt := func(model string, answer func(call int) (int, string)) (*models.AudioTranscription, int) {
		t.Helper()
		before := fake.calls()
		fake.mu.Lock()
		fake.answer = func(call int, _ *http.Request, upload []byte) (int, string) {
			if model == audio.GPTTranscribe == strings.Contains(string(upload), "verbose_json") {
				t.Errorf("%s got the other model's request", model)
			}
			pieces, _ := filepath.Glob(filepath.Join(scratch, "*", "*.piece-*"))
			mostPieces = max(mostPieces, len(pieces))
			return answer(call - before)
		}
		fake.mu.Unlock()
		pool := speechPool(t, db, audio.TranscriberOptions{Model: model})
		pool.audioTempRoot = scratch
		path := filepath.Join(t.TempDir(), "meeting.mp3")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(AudioPayload{AudioID: id, TempFilePath: path, OriginalName: "meeting.mp3"})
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
		return got, fake.calls() - before
	}
	retry := func() { retryRecording(t, db, user, id) }
	refuseAfter := func(finished int, answer func(int) string) func(int) (int, string) {
		return func(call int) (int, string) {
			if call > finished {
				return 400, `{"error":{"message":"fixture refusal"}}`
			}
			return 200, answer(call)
		}
	}
	whisper := func(call int) string { return speechAnswer(fmt.Sprintf("Old words %d.", call)) }
	replacement := func(call int) string {
		return fmt.Sprintf(`{"text":"%s","languages":[{"code":"en"}],"usage":{"type":"duration","seconds":13}}`, distinctWords(call*40, 20))
	}

	if got, calls := attempt("whisper-1", refuseAfter(2, whisper)); got.Status != "failed" || calls != 3 {
		t.Fatalf("whisper-1: status=%q calls=%d", got.Status, calls)
	}
	retry()
	if got, calls := attempt(audio.GPTTranscribe, refuseAfter(4, replacement)); got.Status != "failed" || calls != 5 {
		t.Fatalf("first replacement attempt: status=%q calls=%d, want none of whisper-1's chunks reused", got.Status, calls)
	}
	// Switching back resumes whisper-1's own two chunks. It fails again here so
	// that the recording is still open for the last step.
	retry()
	if got, calls := attempt("whisper-1", refuseAfter(0, whisper)); got.Status != "failed" || calls != 1 {
		t.Fatalf("rollback: status=%q calls=%d, want only the unfinished chunk sent", got.Status, calls)
	}
	retry()
	got, calls := attempt(audio.GPTTranscribe, func(call int) (int, string) { return 200, replacement(call + 4) })
	if got.Status != "completed" || got.Language != "en" || strings.Contains(got.TranscriptText, "Old words") || got.WordCount != 200 {
		t.Fatalf("replacement: status=%q language=%q words=%d error=%q", got.Status, got.Language, got.WordCount, got.ErrorMessage)
	}
	if calls != 6 {
		t.Fatalf("the replacement sent %d pieces, want the 6 that were not finished", calls)
	}
	// One piece is being sent and the next one is ready. The others are not on
	// disk, because all of them at once would fill it for a long recording.
	if mostPieces < 1 || mostPieces > 2 {
		t.Errorf("%d pieces were on disk at once, want 1 or 2", mostPieces)
	}
	if got.EffectiveCoverage().IsPartial {
		t.Fatalf("a complete recording was marked partial: %s", got.OmittedRanges)
	}

	var spans []struct {
		Start int64 `db:"start_ms"`
		End   int64 `db:"end_ms"`
	}
	if err := db.SelectContext(ctx, &spans, `SELECT start_ms,end_ms FROM media_segments WHERE item_id=$1 ORDER BY ordinal`, id); err != nil {
		t.Fatal(err)
	}
	if len(spans) != 10 || spans[0].Start != 0 || spans[9].End < 128_800 || spans[9].End > 129_200 {
		t.Fatalf("citations = %+v", spans)
	}
	for i, span := range spans {
		if span.End-span.Start > audio.MaxPieceSeconds*1000 || i > 0 && span.Start != spans[i-1].End {
			t.Errorf("citation %d is %+v after %+v", i, span, spans[max(i-1, 0)])
		}
	}
}

func TestShortRecordingGetsTimesFromTheReplacement(t *testing.T) {
	db := backfillDB(t)
	source := filepath.Join(t.TempDir(), "memo.mp3")
	generateAudio(t.Context(), t, source, "sine=frequency=330:sample_rate=16000:duration=8", "-b:a", "64k")
	_, id := ownedAudio(t.Context(), t, db, "memo.mp3")
	useFakeSpeech(t, func(int, *http.Request, []byte) (int, string) {
		return 200, `{"text":"Call the office tomorrow.","languages":[]}`
	})
	got := runRecordingWith(t, db, id, source, audio.TranscriberOptions{Model: audio.GPTTranscribe}, nil)
	var start, end int64
	if err := db.QueryRowContext(t.Context(), `SELECT start_ms,end_ms FROM media_segments WHERE item_id=$1`, id).Scan(&start, &end); err != nil {
		t.Fatal(err)
	}
	if got.Status != "completed" || got.TranscriptText != "Call the office tomorrow." || start != 0 || end < 7_900 || end > 8_200 {
		t.Fatalf("status=%q text=%q citation=%d-%d", got.Status, got.TranscriptText, start, end)
	}
}

// The recording has sound, then silence from 13 to 26 seconds, then sound.
func TestReplacementNeverHidesMissingOrInventedWords(t *testing.T) {
	db := backfillDB(t)
	source := filepath.Join(t.TempDir(), "memo.mp3")
	generateAudio(t.Context(), t, source, "sine=frequency=330:sample_rate=16000:duration=39,volume=0:enable='between(t,12,27)'", "-b:a", "64k")
	_, id := ownedAudio(t.Context(), t, db, "memo.mp3")
	// One request at a time keeps the pieces in order: sound, silence, sound.
	// The first piece has no words next to it, so it is asked about once.
	answers := []string{"", "Thank you for watching.", distinctWords(0, 20)}
	fake := useFakeSpeech(t, func(call int, _ *http.Request, _ []byte) (int, string) {
		return 200, fmt.Sprintf(`{"text":%q}`, answers[min(call, len(answers))-1])
	})
	got := runRecordingWith(t, db, id, source, audio.TranscriberOptions{Model: audio.GPTTranscribe}, nil)
	if got.Status != "completed" || got.TranscriptText != distinctWords(0, 20) || fake.calls() != 3 {
		t.Fatalf("status=%q text=%q calls=%d error=%q", got.Status, got.TranscriptText, fake.calls(), got.ErrorMessage)
	}
	var gaps []omittedAudioRange
	if err := json.Unmarshal(got.OmittedRanges, &gaps); err != nil {
		t.Fatal(err)
	}
	if len(gaps) != 2 || gaps[0].Kind != audio.SpeechUncertain || gaps[1].Kind != audio.SpeechUncertain || gaps[0].End-gaps[0].Start > audio.MaxPieceSeconds {
		t.Fatalf("gaps = %s, want the blank piece and the invented one", got.OmittedRanges)
	}
}

// retryRecording is what the retry button does.
func retryRecording(t *testing.T, db *database.DB, userID, audioID string) {
	t.Helper()
	item := &models.AudioTranscription{ID: audioID, Status: "pending", ProcessingStage: "queued"}
	if _, prepared, err := db.PrepareAudioRetranscriptionForActor(t.Context(), item, &userID, nil); err != nil || !prepared {
		t.Fatalf("prepare retry: prepared=%v err=%v", prepared, err)
	}
}

func TestRetryAsksAgainAboutABlankPiece(t *testing.T) {
	db := backfillDB(t)
	source := filepath.Join(t.TempDir(), "memo.mp3")
	generateAudio(t.Context(), t, source, "sine=frequency=330:sample_rate=16000:duration=8", "-b:a", "64k")
	user, id := ownedAudio(t.Context(), t, db, "memo.mp3")
	fake := useFakeSpeech(t, func(call int, _ *http.Request, _ []byte) (int, string) {
		if call == 1 {
			return 200, `{"text":""}`
		}
		return 200, `{"text":"Call the office tomorrow."}`
	})
	opts := audio.TranscriberOptions{Model: audio.GPTTranscribe}
	// "failed" also means that the job is not queued again by itself.
	if got := runRecordingWith(t, db, id, source, opts, nil); got.Status != "failed" || fake.calls() != 1 {
		t.Fatalf("blank: status=%q after %d requests, want 1 and a stop", got.Status, fake.calls())
	}
	retryRecording(t, db, user, id)
	if got := runRecordingWith(t, db, id, source, opts, nil); got.TranscriptText != "Call the office tomorrow." || fake.calls() != 2 {
		t.Fatalf("retry: status=%q text=%q after %d requests", got.Status, got.TranscriptText, fake.calls())
	}
}

// Every piece is fine by itself, but together they only repeat one sentence. The
// saved pieces would make the same transcript again, so a retry must not use them.
func TestRetryAfterAFailedQualityCheckStartsOver(t *testing.T) {
	db := backfillDB(t)
	source := filepath.Join(t.TempDir(), "meeting.mp3")
	generateAudio(t.Context(), t, source, "sine=frequency=330:sample_rate=16000:duration=129,volume=0:enable='lt(mod(t,13),0.8)'", "-b:a", "64k")
	user, id := ownedAudio(t.Context(), t, db, "meeting.mp3")
	fake := useFakeSpeech(t, func(call int, _ *http.Request, _ []byte) (int, string) {
		if call <= 10 {
			return 200, `{"text":"The garden meeting moved to Friday and Priya will bring the plans."}`
		}
		return 200, fmt.Sprintf(`{"text":%q}`, distinctWords(call*40, 20))
	})
	opts := audio.TranscriberOptions{Model: audio.GPTTranscribe}
	if got := runRecordingWith(t, db, id, source, opts, nil); got.Status != "failed" || !strings.Contains(got.ErrorMessage, "quality check") || fake.calls() != 10 {
		t.Fatalf("repetitive: status=%q error=%q after %d requests", got.Status, got.ErrorMessage, fake.calls())
	}
	retryRecording(t, db, user, id)
	if got := runRecordingWith(t, db, id, source, opts, nil); got.Status != "completed" || got.WordCount != 200 || fake.calls() != 20 {
		t.Fatalf("retry: status=%q words=%d error=%q after %d requests", got.Status, got.WordCount, got.ErrorMessage, fake.calls())
	}
}

// The 2nd, 4th and 6th of seven pieces come back blank. The wider request gives
// the words of the 2nd and nothing for the 4th, and then the credit runs out. The
// next attempt must have the words of the 2nd without paying for them again, and
// must ask about the other two again.
func TestRecoveredWordsSurviveARestart(t *testing.T) {
	db := backfillDB(t)
	source := filepath.Join(t.TempDir(), "meeting.mp3")
	generateAudio(t.Context(), t, source, "sine=frequency=330:sample_rate=16000:duration=91,volume=0:enable='lt(mod(t,13),0.8)'", "-b:a", "64k")
	user, id := ownedAudio(t.Context(), t, db, "meeting.mp3")
	text := func(words string) (int, string) { return 200, fmt.Sprintf(`{"text":%q}`, words) }
	// A wider answer has the end of one neighbour and the start of the next.
	wide := func(piece int, lost string) (int, string) {
		return text(distinctWords(piece*40-24, 4) + " " + lost + " " + distinctWords(piece*40+40, 4))
	}
	fake := useFakeSpeech(t, nil)
	opts := audio.TranscriberOptions{Model: audio.GPTTranscribe}
	guard := providerguard.New(guardtest.NewStore(), map[providerguard.Provider]string{providerguard.OpenAI: "synthetic-key"})
	attempt := func(guard *providerguard.Guard, answers ...func() (int, string)) *models.AudioTranscription {
		t.Helper()
		before := fake.calls()
		fake.mu.Lock()
		fake.answer = func(call int, _ *http.Request, _ []byte) (int, string) {
			if call -= before; call <= len(answers) {
				return answers[call-1]()
			}
			return 400, `{"error":{"message":"unexpected request"}}`
		}
		fake.mu.Unlock()
		got := runRecordingWith(t, db, id, source, opts, guard)
		if calls := fake.calls() - before; calls != len(answers) {
			t.Fatalf("%d requests, want %d (status %q, %q)", calls, len(answers), got.Status, got.ErrorMessage)
		}
		return got
	}
	piece := func(i int) func() (int, string) { // Pieces count from 0 here.
		return func() (int, string) { return text(distinctWords(i*40, 20)) }
	}
	blank := func() (int, string) { return text("") }
	back := func(piece int, lost string) func() (int, string) {
		return func() (int, string) { return wide(piece, lost) }
	}
	noCredit := func() (int, string) {
		return 429, `{"error":{"type":"insufficient_quota","code":"credit_balance_exhausted"}}`
	}

	got := attempt(guard, piece(0), blank, piece(2), blank, piece(4), blank, piece(6), back(1, "We lost this."), blank, noCredit)
	if got.Status != "failed" {
		t.Fatalf("out of credit: status=%q", got.Status)
	}
	// The guard saw that answer, so it lets nothing out now.
	retryRecording(t, db, user, id)
	if got = attempt(guard); got.Status != "failed" {
		t.Fatalf("paused: status=%q", got.Status)
	}
	retryRecording(t, db, user, id)
	got = attempt(nil, blank, blank, back(3, "And this."), blank)
	want := distinctWords(0, 20) + " We lost this. " + distinctWords(80, 20) + " And this. " + distinctWords(160, 20) + " " + distinctWords(240, 20)
	if words := strings.Join(strings.Fields(got.TranscriptText), " "); got.Status != "completed" || words != want {
		t.Fatalf("status=%q text=%q", got.Status, words)
	}
	var gaps []omittedAudioRange
	if err := json.Unmarshal(got.OmittedRanges, &gaps); err != nil || len(gaps) != 1 || gaps[0].Kind != audio.SpeechUncertain || gaps[0].Start < 64 || gaps[0].End > 79 {
		t.Fatalf("gaps = %s, want the 6th piece", got.OmittedRanges)
	}
	var spans []struct {
		Start int64 `db:"start_ms"`
		End   int64 `db:"end_ms"`
	}
	if err := db.SelectContext(t.Context(), &spans, `SELECT start_ms,end_ms FROM media_segments WHERE item_id=$1 ORDER BY ordinal`, id); err != nil || len(spans) != 6 {
		t.Fatalf("citations = %+v, %v", spans, err)
	}
	// The recovered words may be anywhere in the 5 to 7 seconds on either side.
	for _, i := range []int{1, 3} {
		early, late := spans[i-1].End-spans[i].Start, spans[i].End-spans[i+1].Start
		if early < 4900 || early > 7100 || late < 4900 || late > 7100 {
			t.Errorf("citation %d is %+v between %+v and %+v", i, spans[i], spans[i-1], spans[i+1])
		}
	}
}

func TestAnotherModelFailsTheRecordingInPlainWords(t *testing.T) {
	db := backfillDB(t)
	source := filepath.Join(t.TempDir(), "memo.mp3")
	generateAudio(t.Context(), t, source, "sine=frequency=330:sample_rate=16000:duration=8", "-b:a", "64k")
	_, id := ownedAudio(t.Context(), t, db, "memo.mp3")
	fake := useFakeSpeech(t, func(int, *http.Request, []byte) (int, string) {
		return 200, `{"text":"Call the office tomorrow.","model":"sk-secret"}`
	})
	got := runRecordingWith(t, db, id, source, audio.TranscriberOptions{Model: audio.GPTTranscribe}, nil)
	if got.Status != "failed" || got.ErrorMessage != otherModelMessage || got.TranscriptText != "" || fake.calls() != 1 {
		t.Fatalf("status=%q message=%q text=%q after %d requests", got.Status, got.ErrorMessage, got.TranscriptText, fake.calls())
	}

	// Another piece's passing error must not restart the job.
	err := chunkFailure([]chunkTranscription{{Err: &audio.WhisperAPIError{StatusCode: 503}}, {Err: fmt.Errorf("piece 2: %w", audio.ErrOtherModel)}})
	if !errors.Is(err, audio.ErrOtherModel) || isRetryableError(err) || publicVideoFailureMessage(err) != videoOtherModelMessage {
		t.Errorf("err = %v, video message %q", err, publicVideoFailureMessage(err))
	}
	if _, category := classifyAudioTimingError(err, "provider"); category != diagnostics.ErrorModelUnavailable {
		t.Errorf("category = %s", category)
	}
}

func TestPieceGapsMatchWhatMinuteChunksReported(t *testing.T) {
	silence := func(start, end float64) omittedAudioRange {
		return omittedAudioRange{Start: start, End: end, Kind: audio.SpeechSilence}
	}
	uncertain := omittedAudioRange{Start: 70, End: 80, Kind: audio.SpeechUncertain}
	for _, test := range []struct {
		name string
		in   []omittedAudioRange
		want string
	}{
		{"ordinary pauses", []omittedAudioRange{silence(10, 22), silence(100, 115), silence(115, 130)}, ""},
		{"a silent minute", []omittedAudioRange{silence(50, 65), silence(65, 80), silence(80, 95), silence(95, 110), silence(110, 125)}, "60-120 "},
		{"a silent ending", []omittedAudioRange{silence(170, 185), silence(185, 200)}, "180-200 "},
		{"nothing but silence", []omittedAudioRange{silence(0, 15), silence(15, 200)}, "0-200 "},
		{"uncertain words", []omittedAudioRange{silence(55, 70), uncertain, silence(80, 95)}, "70-80 "},
	} {
		var got strings.Builder
		for _, gap := range pieceGaps(test.in, 200) {
			fmt.Fprintf(&got, "%.0f-%.0f ", gap.Start, gap.End)
		}
		if got.String() != test.want {
			t.Errorf("%s: gaps = %q, want %q", test.name, got.String(), test.want)
		}
	}
}
