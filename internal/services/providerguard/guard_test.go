package providerguard_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard/guardtest"
)

const secretKey = "sk-secret-fixture"

func newGuard(provider providerguard.Provider) (*providerguard.Guard, *guardtest.Store) {
	store := guardtest.NewStore()
	return providerguard.New(store, map[providerguard.Provider]string{provider: secretKey}), store
}

// request makes one attempt and reports whether it was admitted.
func request(t *testing.T, g *providerguard.Guard, outcome providerguard.Outcome) bool {
	t.Helper()
	permit, err := g.Acquire(t.Context(), providerguard.OpenAI)
	if err != nil {
		if !providerguard.IsPaused(err) {
			t.Fatalf("Acquire: %v", err)
		}
		return false
	}
	permit.Done(t.Context(), outcome)
	return true
}

func status(t *testing.T, g *providerguard.Guard) providerguard.Status {
	t.Helper()
	statuses, err := g.Statuses(t.Context())
	if err != nil || len(statuses) != 1 {
		t.Fatalf("statuses = %+v, %v", statuses, err)
	}
	return statuses[0]
}

func TestCooldownsGrowToAnHourAndOnlySuccessRecovers(t *testing.T) {
	g, store := newGuard(providerguard.OpenAI)
	if !request(t, g, providerguard.OutOfCredits) {
		t.Fatal("a new key must start active")
	}
	for _, wait := range []time.Duration{5, 15, 30, 60, 60} {
		store.Advance(wait*time.Minute - time.Second)
		if request(t, g, providerguard.Succeeded) {
			t.Fatalf("a request was admitted before the %d-minute cooldown ended", wait)
		}
		store.Advance(2 * time.Second)
		if !status(t, g).ReadyToTest || !request(t, g, providerguard.OutOfCredits) {
			t.Fatalf("no test was admitted after %d minutes", wait)
		}
	}
	store.Advance(61 * time.Minute)
	if !request(t, g, providerguard.Succeeded) || status(t, g).State != providerguard.Active {
		t.Fatalf("a successful test must recover the account: %+v", status(t, g))
	}
}

func TestInconclusiveTestKeepsTheCooldownStep(t *testing.T) {
	g, store := newGuard(providerguard.OpenAI)
	request(t, g, providerguard.OutOfCredits)
	store.Advance(6 * time.Minute)
	for range 3 {
		if !request(t, g, providerguard.Unproven) || status(t, g).State != providerguard.Paused {
			t.Fatal("a timeout must leave the account paused and ready for another test")
		}
	}
	// The next refusal is the second step, as if the timeouts never happened.
	request(t, g, providerguard.OutOfCredits)
	store.Advance(14 * time.Minute)
	if request(t, g, providerguard.Succeeded) {
		t.Fatal("the cooldown did not grow to 15 minutes")
	}
	store.Advance(2 * time.Minute)
	if !request(t, g, providerguard.Succeeded) {
		t.Fatal("the cooldown grew past 15 minutes")
	}
}

func TestSimultaneousRetriesAdmitExactlyOneTest(t *testing.T) {
	g, store := newGuard(providerguard.OpenAI)
	request(t, g, providerguard.OutOfCredits)
	store.Advance(6 * time.Minute)

	var admitted atomic.Int64
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := g.Acquire(t.Context(), providerguard.OpenAI); err == nil {
				admitted.Add(1)
			}
		})
	}
	wg.Wait()
	if admitted.Load() != 1 {
		t.Fatalf("admitted %d tests, want 1", admitted.Load())
	}
}

func TestLostTestCanBeTakenOverWhenItsLeaseEnds(t *testing.T) {
	g, store := newGuard(providerguard.OpenAI)
	request(t, g, providerguard.OutOfCredits)
	store.Advance(6 * time.Minute)
	lost, err := g.Acquire(t.Context(), providerguard.OpenAI)
	if err != nil || status(t, g).State != providerguard.Recovering {
		t.Fatalf("test not started: %v", err)
	}
	store.Advance(5 * time.Minute) // The slowest request may still be running.
	if request(t, g, providerguard.Succeeded) {
		t.Fatal("a second test started beside the first")
	}
	store.Advance(2 * time.Minute)
	if got := status(t, g); got.State != providerguard.Paused || !got.ReadyToTest {
		t.Fatalf("an expired lease must count as paused: %+v", got)
	}
	second, err := g.Acquire(t.Context(), providerguard.OpenAI)
	if err != nil {
		t.Fatal(err)
	}
	lost.Done(t.Context(), providerguard.Succeeded)
	if status(t, g).State != providerguard.Recovering {
		t.Fatal("an overtaken test changed the state")
	}
	second.Done(t.Context(), providerguard.Succeeded)
	if status(t, g).State != providerguard.Active {
		t.Fatal("the second test did not recover the account")
	}
}

func TestRequestsInFlightWhenThePauseStarted(t *testing.T) {
	g, store := newGuard(providerguard.OpenAI)
	var inFlight []*providerguard.Permit
	for range 4 {
		permit, err := g.Acquire(t.Context(), providerguard.OpenAI)
		if err != nil {
			t.Fatal(err)
		}
		inFlight = append(inFlight, permit)
	}
	inFlight[0].Done(t.Context(), providerguard.OutOfCredits)
	before := status(t, g)
	inFlight[1].Done(t.Context(), providerguard.Succeeded)
	inFlight[2].Done(t.Context(), providerguard.OutOfCredits)
	if after := status(t, g); after.State != providerguard.Paused || !after.NextTestAt.Equal(*before.NextTestAt) {
		t.Fatalf("a late answer changed the pause: %+v, then %+v", before, after)
	}
	store.Advance(6 * time.Minute)
	request(t, g, providerguard.Succeeded)
	inFlight[3].Done(t.Context(), providerguard.OutOfCredits)
	if status(t, g).State != providerguard.Active {
		t.Fatal("a refusal from before the pause paused the recovered account")
	}
}

func TestStrayRefusalsSoonAfterRecovery(t *testing.T) {
	recovered := func() (*providerguard.Guard, *guardtest.Store) {
		g, store := newGuard(providerguard.OpenAI)
		request(t, g, providerguard.OutOfCredits)
		store.Advance(6 * time.Minute)
		request(t, g, providerguard.Succeeded)
		return g, store
	}
	t.Run("an answer in between keeps it active", func(t *testing.T) {
		g, _ := recovered()
		for range 3 {
			for range 3 {
				request(t, g, providerguard.OutOfCredits)
			}
			if !request(t, g, providerguard.Succeeded) {
				t.Fatal("stray refusals paused a funded account")
			}
		}
	})
	t.Run("four in a row pause it", func(t *testing.T) {
		g, _ := recovered()
		calls := 0
		for range 20 {
			if request(t, g, providerguard.OutOfCredits) {
				calls++
			}
		}
		if calls != 4 {
			t.Fatalf("an empty account was asked %d times, want 4", calls)
		}
	})
	t.Run("one is enough later", func(t *testing.T) {
		g, store := recovered()
		store.Advance(11 * time.Minute)
		request(t, g, providerguard.OutOfCredits)
		if request(t, g, providerguard.Succeeded) {
			t.Fatal("one refusal must pause the account outside the grace period")
		}
	})
}

func TestPartsOfOneJobWaitForItsTest(t *testing.T) {
	g, store := newGuard(providerguard.OpenAI)
	request(t, g, providerguard.OutOfCredits)
	store.Advance(6 * time.Minute)

	for name, outcome := range map[string]providerguard.Outcome{"recovered": providerguard.Succeeded, "still empty": providerguard.OutOfCredits} {
		t.Run(name, func(t *testing.T) {
			if _, err := g.Resume(t.Context(), providerguard.OpenAI); err != nil {
				t.Fatal(err)
			}
			job := providerguard.WithJob(t.Context())
			test, err := g.Acquire(job, providerguard.OpenAI)
			if err != nil {
				t.Fatal(err)
			}
			sibling := make(chan error, 1)
			go func() {
				permit, err := g.Acquire(job, providerguard.OpenAI)
				permit.Done(job, providerguard.Succeeded)
				sibling <- err
			}()
			if request(t, g, providerguard.Succeeded) {
				t.Fatal("another job must be refused at once")
			}
			select {
			case err := <-sibling:
				t.Fatalf("the sibling did not wait: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			test.Done(job, outcome)
			if err := <-sibling; providerguard.IsPaused(err) != (outcome == providerguard.OutOfCredits) {
				t.Fatalf("sibling err = %v", err)
			}
			// Leave the account paused for the next case.
			store.Advance(11 * time.Minute)
			request(t, g, providerguard.OutOfCredits)
		})
	}

	t.Run("a canceled sibling stops waiting", func(t *testing.T) {
		store.Advance(2 * time.Hour)
		job, cancel := context.WithCancel(providerguard.WithJob(t.Context()))
		test, err := g.Acquire(job, providerguard.OpenAI)
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		if _, err := g.Acquire(job, providerguard.OpenAI); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		test.Done(job, providerguard.Unproven)
		if !status(t, g).ReadyToTest {
			t.Fatal("a canceled test must give its lease back")
		}
	})
}

func TestResumeAllowsOneTestAndNothingMore(t *testing.T) {
	g, _ := newGuard(providerguard.OpenAI)
	request(t, g, providerguard.OutOfCredits)
	got, err := g.Resume(t.Context(), providerguard.OpenAI)
	if err != nil || got.State != providerguard.Paused || !got.ReadyToTest {
		t.Fatalf("resume = %+v, %v; it must not mark the account active", got, err)
	}
	test, err := g.Acquire(t.Context(), providerguard.OpenAI)
	if err != nil {
		t.Fatal(err)
	}
	if got, err = g.Resume(t.Context(), providerguard.OpenAI); err != nil || got.State != providerguard.Recovering {
		t.Fatalf("resume during a test = %+v, %v", got, err)
	}
	if request(t, g, providerguard.Succeeded) {
		t.Fatal("resume let a second test start")
	}
	test.Done(t.Context(), providerguard.Succeeded)
	if got, err = g.Resume(t.Context(), providerguard.OpenAI); err != nil || got.State != providerguard.Active {
		t.Fatalf("resume when active = %+v, %v", got, err)
	}
	if _, err := g.Resume(t.Context(), providerguard.OpenRouter); !errors.Is(err, providerguard.ErrNotConfigured) {
		t.Fatalf("unconfigured provider err = %v", err)
	}
}

// Losing the guard's own state must not stop an account that has credits.
func TestUnreadableStateAdmitsRequests(t *testing.T) {
	g, store := newGuard(providerguard.OpenAI)
	store.Fail(errors.New(`relation "provider_credit_state" does not exist`))
	for _, outcome := range []providerguard.Outcome{providerguard.Succeeded, providerguard.OutOfCredits, providerguard.Succeeded} {
		if !request(t, g, outcome) {
			t.Fatal("a fault in the guard refused a request")
		}
	}
	if err := g.Check(t.Context(), providerguard.OpenAI); err != nil {
		t.Fatalf("Check = %v", err)
	}
	if _, err := g.Statuses(t.Context()); err == nil {
		t.Fatal("the owner must see that the status is unknown")
	}

	// It works again by itself, including a test whose result was lost.
	store.Fail(nil)
	request(t, g, providerguard.OutOfCredits)
	store.Advance(6 * time.Minute)
	test, err := g.Acquire(t.Context(), providerguard.OpenAI)
	if err != nil {
		t.Fatal(err)
	}
	store.Fail(errors.New("connection reset"))
	test.Done(t.Context(), providerguard.Succeeded)
	store.Fail(nil)
	store.Advance(7 * time.Minute)
	if !request(t, g, providerguard.Succeeded) || status(t, g).State != providerguard.Active {
		t.Fatal("the account stayed paused after the fault cleared")
	}
}

func TestCanceledRequestIsNotAdmitted(t *testing.T) {
	g, _ := newGuard(providerguard.OpenAI)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.Acquire(ctx, providerguard.OpenAI); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestANewKeyStartsActive(t *testing.T) {
	g, store := newGuard(providerguard.OpenAI)
	request(t, g, providerguard.OutOfCredits)
	replaced := providerguard.New(store, map[providerguard.Provider]string{providerguard.OpenAI: "sk-other-fixture"})
	if !request(t, replaced, providerguard.Succeeded) {
		t.Fatal("the pause belongs to the old key")
	}
	if request(t, g, providerguard.Succeeded) {
		t.Fatal("the old key must stay paused")
	}
}

type keyTransport func(*http.Request) (*http.Response, error)

func (f keyTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// keyAnswers serves the free key check and counts its requests.
func keyAnswers(t *testing.T, answer *atomic.Value) *atomic.Int64 {
	t.Helper()
	calls := &atomic.Int64{}
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = keyTransport(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.URL.String() != "https://openrouter.ai/api/v1/key" || r.Header.Get("Authorization") != "Bearer "+secretKey {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		body := answer.Load().(string)
		if body == "" {
			return nil, errors.New("connection refused")
		}
		code := http.StatusOK
		if body == "401" {
			code = http.StatusUnauthorized
		}
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return calls
}

func TestKeyCheckIsRareAndOnlyARestoredLimitEndsACooldown(t *testing.T) {
	limit := func(remaining string) string {
		return fmt.Sprintf(`{"data":{"label":"sk-or-v1-abc...xyz","limit":100,"limit_remaining":%s}}`, remaining)
	}
	for name, tc := range map[string]struct {
		atPause, later string
		ended          bool
	}{
		"limit raised":               {limit("0"), limit("25"), true},
		"still used up":              {limit("0"), limit("0"), false},
		"no limit on the key":        {limit("null"), limit("null"), false},
		"limit added later":          {limit("null"), limit("25"), false},
		"room left at the refusal":   {limit("25"), limit("25"), false},
		"check fails":                {limit("0"), "", false},
		"check refused":              {limit("0"), "401", false},
		"check fails at the refusal": {"", limit("25"), false},
	} {
		t.Run(name, func(t *testing.T) {
			var answer atomic.Value
			answer.Store(tc.atPause)
			calls := keyAnswers(t, &answer)
			g, store := newGuard(providerguard.OpenRouter)
			try := func(outcome providerguard.Outcome) bool {
				permit, err := g.Acquire(t.Context(), providerguard.OpenRouter)
				permit.Done(t.Context(), outcome)
				g.Wait()
				return err == nil
			}

			try(providerguard.OutOfCredits)
			if calls.Load() != 2 {
				t.Fatalf("%d checks, want one on first use and one on the pause", calls.Load())
			}
			store.Advance(6 * time.Minute)
			try(providerguard.OutOfCredits) // A 15-minute cooldown, with its own check.
			for range 5 {
				if try(providerguard.Succeeded) {
					t.Fatal("admitted during the cooldown")
				}
			}
			if calls.Load() != 3 {
				t.Fatalf("%d checks, want no more within 15 minutes", calls.Load())
			}

			// Make the next cooldown outlast the check interval.
			store.Advance(16 * time.Minute)
			try(providerguard.OutOfCredits)
			before := calls.Load()
			answer.Store(tc.later)
			store.Advance(16 * time.Minute)
			if try(providerguard.Succeeded) {
				t.Fatal("the check itself must not admit the request that started it")
			}
			if calls.Load() != before+1 {
				t.Fatalf("%d checks after 15 minutes, want 1", calls.Load()-before)
			}
			if got := status(t, g); got.State != providerguard.Paused || got.ReadyToTest != tc.ended {
				t.Fatalf("status = %+v, want paused with ready_to_test=%v", got, tc.ended)
			}
		})
	}
}

func TestLogsReportExhaustionWithoutSecrets(t *testing.T) {
	var logs bytes.Buffer
	original := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(original) })

	var answer atomic.Value
	answer.Store(`{"data":{"label":"sk-or-v1-abc...xyz","limit":100,"limit_remaining":4}}`)
	keyAnswers(t, &answer)
	g, store := newGuard(providerguard.OpenRouter)
	for _, outcome := range []providerguard.Outcome{providerguard.OutOfCredits, providerguard.Unproven, providerguard.Succeeded} {
		permit, err := g.Acquire(t.Context(), providerguard.OpenRouter)
		if err != nil {
			t.Fatal(err)
		}
		permit.Done(t.Context(), outcome)
		g.Wait()
		store.Advance(6 * time.Minute)
	}
	answer.Store("")
	store.Advance(time.Hour)
	_, _ = g.Acquire(t.Context(), providerguard.OpenRouter)
	g.Wait()

	for _, want := range []string{
		"event=paused provider=openrouter cooldown=5m0s", "event=test_started", "event=test_inconclusive",
		"event=recovered", "event=key_limit_low provider=openrouter remaining=4.00 limit=100.00", "event=key_check_failed",
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs lack %q:\n%s", want, logs.String())
		}
	}
	for _, private := range []string{"sk-", "http", "secret"} {
		if strings.Contains(logs.String(), private) {
			t.Errorf("logs leak %q:\n%s", private, logs.String())
		}
	}
}
