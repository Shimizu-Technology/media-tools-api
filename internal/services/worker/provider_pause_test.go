package worker

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/audio"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/diagnostics"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard/guardtest"
)

// speechAccount is a fake provider account that can run out of credits.
type speechAccount struct {
	mu     sync.Mutex
	answer func(call int, upload string) (int, string)
	calls  int
}

func useSpeechAccount(t *testing.T) *speechAccount {
	t.Helper()
	account := &speechAccount{}
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = checkpointTransport(func(r *http.Request) (*http.Response, error) {
		upload, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		account.mu.Lock()
		account.calls++
		call, answer := account.calls, account.answer
		account.mu.Unlock()
		status, body := answer(call, string(upload))
		if r.Context().Err() != nil {
			return nil, r.Context().Err()
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return account
}

func (a *speechAccount) take() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	calls := a.calls
	a.calls = 0
	return calls
}

func empty(int, string) (int, string) { return http.StatusTooManyRequests, noCreditsBody }

func funded(_ int, upload string) (int, string) {
	return http.StatusOK, speechAnswer("Words from " + upload[strings.Index(upload, "chunk"):][:7] + ".")
}

func guardedPool(store providerguard.Store, concurrency int) *Pool {
	return guardedModelPool(store, concurrency, "fixture-speech")
}

func guardedModelPool(store providerguard.Store, concurrency int, model string) *Pool {
	p := NewPool(1, 1, nil, nil, nil)
	p.SetTranscriptionConcurrency(concurrency, concurrency)
	transcriber := audio.NewTranscriberWithOptions("fake-key", audio.TranscriberOptions{Model: model})
	transcriber.Guard = providerguard.New(store, map[providerguard.Provider]string{providerguard.OpenAI: "fake-key"})
	p.SetAudioTranscriber(transcriber)
	return p
}

// Each pool stands for another server instance. They share only the store.
func TestOneRefusalStopsEveryWorker(t *testing.T) {
	for _, model := range []string{"fixture-speech", audio.GPTTranscribe} {
		t.Run(model, func(t *testing.T) { synctest.Test(t, func(t *testing.T) { oneRefusalStopsEveryWorker(t, model) }) })
	}
}

func oneRefusalStopsEveryWorker(t *testing.T, model string) {
	account, store := useSpeechAccount(t), guardtest.NewStore()
	account.answer = empty
	paths := chunkFiles(t, "chunk 1", "chunk 2", "chunk 3")
	transcribe := func() error {
		_, err := guardedModelPool(store, 1, model).transcribeChunks(t.Context(), "audio", "s.mp3", paths, 60, 180)
		return err
	}
	if err := transcribe(); !isOutOfCredits(err) {
		t.Fatalf("err = %v", err)
	}
	if calls := account.take(); calls != 1 {
		t.Fatalf("an empty account was asked %d times, want once", calls)
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			err := transcribe()
			if !providerguard.IsPaused(err) || isRetryableError(err) || publicAudioFailureMessage(err) != outOfCreditsMessage ||
				publicVideoFailureMessage(err) != videoOutOfCreditsMessage {
				t.Errorf("err = %v", err)
			}
			if outcome, category := classifyAudioTimingError(err, "provider"); outcome != diagnostics.OutcomeUnavailable || category != diagnostics.ErrorProviderOutOfCredits {
				t.Errorf("classified as (%s, %s)", outcome, category)
			}
		})
	}
	wg.Wait()
	if calls := account.take(); calls != 0 {
		t.Fatalf("a paused account was asked %d times", calls)
	}
}

// One bad file, a rate limit or an outage must not stop everyone's recordings.
func TestOrdinarySpeechErrorsDoNotPause(t *testing.T) {
	account, store := useSpeechAccount(t), guardtest.NewStore()
	speech := guardedPool(store, 1).audioTranscriber
	for status, body := range map[int]string{
		400: `{"error":{"type":"invalid_request_error","code":null}}`,
		401: `{"error":{"type":"invalid_request_error","code":"invalid_api_key"}}`,
		413: `too large`,
		429: `{"error":{"type":"requests","code":"rate_limit_exceeded"}}`,
		503: `{}`,
		200: `not a transcription`,
	} {
		account.answer = func(int, string) (int, string) { return status, body }
		if _, err := speech.TranscribeMeasured(t.Context(), strings.NewReader("chunk 1"), "chunk.mp3", nil); err == nil {
			t.Errorf("status %d: no error", status)
		}
		if err := speech.CheckPaused(t.Context()); err != nil {
			t.Errorf("status %d paused speech for everyone: %v", status, err)
		}
	}
}

// The first retry after credits are added must finish the whole recording, even
// though its chunks are sent at the same time and only one may test the account.
// Two other recordings retried at that moment are refused.
func TestFirstRetryAfterTheCooldownFinishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account, store := useSpeechAccount(t), guardtest.NewStore()
		account.answer = empty
		paths := chunkFiles(t, "chunk 1", "chunk 2", "chunk 3", "chunk 4")
		transcribe := func() ([]chunkTranscription, error) {
			return guardedPool(store, 3).transcribeChunks(t.Context(), "audio", "s.mp3", paths, 60, 240)
		}
		if _, err := transcribe(); !isOutOfCredits(err) {
			t.Fatalf("err = %v", err)
		}
		account.take()

		store.Advance(6 * time.Minute)
		release := make(chan struct{})
		running, most := 0, 0
		account.answer = func(call int, upload string) (int, string) {
			account.mu.Lock()
			running++
			most = max(most, running)
			account.mu.Unlock()
			if call == 1 {
				<-release
				account.mu.Lock()
				if most != 1 {
					t.Errorf("%d requests ran during the test, want 1", most)
				}
				account.mu.Unlock()
			}
			account.mu.Lock()
			running--
			account.mu.Unlock()
			return funded(call, upload)
		}
		errs := make(chan error, 3)
		for range 3 {
			go func() {
				results, err := transcribe()
				if err == nil && (len(results) != 4 || results[3].Text != "Words from chunk 4.") {
					err = fmt.Errorf("incomplete recording: %+v", results)
				}
				errs <- err
			}()
		}
		// Two recordings fail while the third one's first chunk is the test.
		for range 2 {
			if err := <-errs; !providerguard.IsPaused(err) {
				t.Errorf("err = %v, want it refused", err)
			}
		}
		close(release)
		if err := <-errs; err != nil {
			t.Errorf("the admitted retry did not finish: %v", err)
		}
		if calls := account.take(); calls != 4 {
			t.Errorf("%d requests, want one for each chunk of one recording", calls)
		}
	})
}

// For some minutes after credits are added, OpenAI still refuses an occasional
// request. That must not end a job, and an account that is empty again must not
// be asked four times for every chunk.
func TestRefusalsSoonAfterARecovery(t *testing.T) {
	for name, tc := range map[string]struct {
		answer    func(int, string) (int, string)
		wantCalls int
		wantErr   bool
	}{
		"one stray refusal per chunk": {func(call int, upload string) (int, string) {
			if call%2 == 1 {
				return empty(call, upload)
			}
			return funded(call, upload)
		}, 6, false},
		"empty again": {empty, 4, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account, store := useSpeechAccount(t), guardtest.NewStore()
				paths := chunkFiles(t, "chunk 1", "chunk 2", "chunk 3")
				p := guardedPool(store, 1)
				account.answer = empty
				_, _ = p.transcribeChunks(t.Context(), "audio", "s.mp3", paths, 60, 180)
				store.Advance(6 * time.Minute)
				account.answer = funded
				if _, err := p.transcribeChunks(t.Context(), "audio", "s.mp3", paths, 60, 180); err != nil {
					t.Fatal(err)
				}
				account.take()

				account.answer = tc.answer
				for range 2 { // The second recording of an empty account costs nothing.
					_, err := p.transcribeChunks(t.Context(), "audio", "s.mp3", paths, 60, 180)
					if isOutOfCredits(err) != tc.wantErr || !tc.wantErr && err != nil {
						t.Fatalf("err = %v", err)
					}
					if !tc.wantErr {
						break
					}
				}
				if calls := account.take(); calls != tc.wantCalls {
					t.Fatalf("%d requests, want %d", calls, tc.wantCalls)
				}
			})
		})
	}
}

// A request sent before the pause is paid for, so its chunk must be kept.
func TestChunkInFlightWhenThePauseStartsIsSaved(t *testing.T) {
	db := backfillDB(t)
	account := useSpeechAccount(t)
	store := db.ProviderCreditStore()
	p := guardedPool(store, 2)
	key := "fake-key-" + t.Name()
	p.audioTranscriber = audio.NewTranscriberWithOptions(key, audio.TranscriberOptions{Model: "fixture-speech", AcceptedModels: []string{""}})
	p.audioTranscriber.Guard = providerguard.New(store, map[providerguard.Provider]string{providerguard.OpenAI: key})
	p.db = db
	forgetProviders(t, db)
	id := pendingAudio(t, db)
	paths := chunkFiles(t, "chunk 1", "chunk 2", "chunk 3")

	inFlight, paused := make(chan struct{}), make(chan struct{})
	var once sync.Once
	account.answer = func(call int, upload string) (int, string) {
		if strings.Contains(upload, "chunk 1") {
			close(inFlight)
			<-paused
			// Give the refused chunk time to end the job if it is going to.
			time.Sleep(1500 * time.Millisecond)
			return funded(call, upload)
		}
		<-inFlight
		once.Do(func() { close(paused) })
		return empty(call, upload)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	attempt := func() (chunkTimingStats, error) {
		lease, err := claimFixtureAudio(ctx, db, id)
		if err != nil {
			t.Fatal(err)
		}
		_, stats, err := p.transcribeChunksWithLeaseAndTimings(ctx, lease, id, "s.mp3", paths, fixtureFingerprint(p, 60), 180)
		if expireErr := db.ExpireBackgroundJobLeaseWithLease(ctx, lease); expireErr != nil {
			t.Fatal(expireErr)
		}
		return stats, err
	}
	stats, err := attempt()
	if !providerguard.IsPaused(err) || stats.checkpointWrites != 1 || account.take() != 2 {
		t.Fatalf("stats=%+v err=%v, want the chunk in flight saved and no third request", stats, err)
	}
	if got, err := p.audioTranscriber.Guard.Resume(ctx, providerguard.OpenAI); err != nil || got.State != providerguard.Paused {
		t.Fatalf("the late success ended the pause: %+v %v", got, err)
	}
	account.answer = funded
	if stats, err = attempt(); err != nil || stats.checkpointHits != 1 || account.take() != 2 {
		t.Fatalf("retry stats=%+v err=%v, want only the two missing chunks", stats, err)
	}
}
