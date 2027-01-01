package worker

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
)

// forgetProviders keeps one test's pauses away from the next.
func forgetProviders(t *testing.T, db *database.DB) {
	t.Helper()
	t.Cleanup(func() {
		if _, err := db.Exec(`DELETE FROM provider_credit_state`); err != nil {
			t.Error(err)
		}
	})
}

// The whole path: an upload made while the account is paused is saved, the job
// fails in plain words and costs nothing, and one retry after another request
// has shown the account works finishes the same recording.
func TestRecordingMadeDuringAPauseFinishesWithOneRetry(t *testing.T) {
	db := backfillDB(t)
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe required")
	}
	forgetProviders(t, db)
	account := useSpeechAccount(t)
	account.answer = empty
	// A restart keeps nothing in memory, so build a new guard for each step.
	guard := func() *providerguard.Guard {
		return providerguard.New(db.ProviderCreditStore(), map[providerguard.Provider]string{providerguard.OpenAI: "synthetic-key"})
	}
	ask := func() error {
		transcriber := audio.NewTranscriberWithOptions("synthetic-key", audio.TranscriberOptions{Model: "fixture-speech"})
		transcriber.Guard = guard()
		_, err := transcriber.Transcribe(t.Context(), strings.NewReader("synthetic"), "s.mp3")
		return err
	}
	if err := ask(); !isOutOfCredits(err) {
		t.Fatal(err)
	}
	account.take()

	userID, audioID := ownedAudio(t.Context(), t, db, "synthetic.wav")
	source := filepath.Join(t.TempDir(), "synthetic.wav")
	writeSyntheticWAV(t, source)
	at := runRecordingWith(t, db, audioID, source, audio.TranscriberOptions{}, guard())
	if at.Status != "failed" || at.ErrorMessage != outOfCreditsMessage || account.take() != 0 {
		t.Fatalf("status=%q message=%q, want it refused before any request", at.Status, at.ErrorMessage)
	}
	var seconds int
	if err := db.Get(&seconds, `SELECT COALESCE(SUM(transcription_seconds),0) FROM account_monthly_usage WHERE user_id=$1`, userID); err != nil || seconds != 0 {
		t.Fatalf("charged %d seconds (%v) for a recording that was never sent", seconds, err)
	}

	account.answer = func(int, string) (int, string) { return 200, speechAnswer("We can begin.") }
	if _, err := db.Exec(`UPDATE provider_credit_state SET next_test_at=clock_timestamp()`); err != nil {
		t.Fatal(err)
	}
	if err := ask(); err != nil {
		t.Fatalf("the test after the cooldown: %v", err)
	}
	at.Status, at.ProcessingStage, at.ErrorMessage = "pending", "queued", "" // As the retry handler does.
	if _, ok, err := db.PrepareAudioRetranscriptionForActor(t.Context(), at, &userID, nil); err != nil || !ok {
		t.Fatalf("retry not accepted: %v", err)
	}
	if at = runRecordingWith(t, db, audioID, source, audio.TranscriberOptions{}, guard()); at.Status != "completed" || at.TranscriptText != "We can begin." || at.ErrorMessage != "" {
		t.Fatalf("retry: status=%q text=%q message=%q", at.Status, at.TranscriptText, at.ErrorMessage)
	}
}
