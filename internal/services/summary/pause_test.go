package summary

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/modelpolicy"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard/guardtest"
)

const emptyOpenAI = `{"error":{"message":"Add credits at https://platform.openai.com/settings/organization/billing/.","type":"insufficient_quota","code":"credit_balance_exhausted"}}`

func useTransport(t *testing.T, transport roundTripFunc) {
	t.Helper()
	original := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = original })
}

func completionStatus(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

// fakeAccounts answers for both providers and records who was asked.
type fakeAccounts struct {
	mu      sync.Mutex
	empty   map[string]bool // By host.
	asked   []string
	running int
	most    int
	answer  string
}

func (f *fakeAccounts) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/api/v1/key" {
		return completionStatus(http.StatusOK, `{"data":{"limit":null,"limit_remaining":null}}`), nil
	}
	_, _ = io.Copy(io.Discard, r.Body)
	host := r.URL.Hostname()
	f.mu.Lock()
	f.asked = append(f.asked, host)
	empty, answer := f.empty[host], f.answer
	f.running++
	f.most = max(f.most, f.running)
	f.mu.Unlock()
	select {
	case <-time.After(5 * time.Millisecond): // Long enough for other parts to overlap.
	case <-r.Context().Done():
	}
	f.mu.Lock()
	f.running--
	f.mu.Unlock()
	if r.Context().Err() != nil {
		return nil, r.Context().Err()
	}
	if empty && host == "openrouter.ai" {
		return completionStatus(http.StatusPaymentRequired, `{"error":{"code":402}}`), nil
	}
	if empty {
		return completionStatus(http.StatusTooManyRequests, emptyOpenAI), nil
	}
	return jsonCompletionResponse(answer, "stop", 10), nil
}

func (f *fakeAccounts) take() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	asked := strings.Join(f.asked, ",")
	f.asked, f.most = nil, 0
	return asked
}

func (f *fakeAccounts) set(host string, empty bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.empty[host] = empty
}

func guardedService(t *testing.T) (*Service, *fakeAccounts, *guardtest.Store) {
	t.Helper()
	accounts := &fakeAccounts{empty: map[string]bool{}, answer: validCitedSummaryJSON()}
	useTransport(t, accounts.RoundTrip)
	store := guardtest.NewStore()
	service := New("router-fixture", "fixture/primary").WithTitleModel("fixture/title").WithOpenAIFallback("openai-fixture", "fixture-fallback")
	service.Guard = providerguard.New(store, map[providerguard.Provider]string{
		providerguard.OpenRouter: "router-fixture", providerguard.OpenAI: "openai-fixture",
	})
	t.Cleanup(service.Guard.Wait)
	return service, accounts, store
}

// Summaries, titles and chat all use the same routes.
func TestEachPausedProviderLeavesTheOtherWorking(t *testing.T) {
	const router, openAI = "openrouter.ai", "api.openai.com"
	service, accounts, _ := guardedService(t)
	evidence := []EvidenceSegment{{ID: "segment-1", Text: "Evidence."}}
	charges := 0
	work := map[string]func(context.Context) error{
		"summary": func(ctx context.Context) error {
			_, err := service.SummarizeAudioEvidence(ctx, evidence, Options{})
			return err
		},
		"title": func(ctx context.Context) error { _, _, err := service.GenerateTitle(ctx, "Words."); return err },
		"chat": func(ctx context.Context) error {
			accounts.mu.Lock()
			accounts.answer = `{"answer":"Yes.","citations":["segment-1"]}`
			accounts.mu.Unlock()
			_, err := service.ChatEvidence(ctx, "recording", evidence, false, []ChatMessage{{Role: "user", Content: "Is it?"}}, "")
			accounts.mu.Lock()
			accounts.answer = validCitedSummaryJSON()
			accounts.mu.Unlock()
			return err
		},
	}
	run := func(t *testing.T, wantAsked string, wantCharge int, wantPaused bool) {
		t.Helper()
		for name, do := range work {
			charges = 0
			ctx := modelpolicy.WithReservation(t.Context(), func(context.Context) error { charges++; return nil })
			err := do(ctx)
			if IsOutOfCredits(err) != wantPaused || !wantPaused && err != nil {
				t.Errorf("%s: err = %v", name, err)
			}
			if asked := accounts.take(); asked != wantAsked || charges != wantCharge {
				t.Errorf("%s: asked %q and charged %d, want %q and %d", name, asked, charges, wantAsked, wantCharge)
			}
		}
	}

	accounts.set(router, true)
	if err := work["title"](t.Context()); err != nil {
		t.Fatal(err)
	}
	if asked := accounts.take(); asked != router+","+openAI {
		t.Fatalf("first request asked %q", asked)
	}
	t.Run("OpenRouter paused", func(t *testing.T) { run(t, openAI, 1, false) })

	accounts.set(openAI, true)
	if err := work["title"](t.Context()); !IsOutOfCredits(err) {
		t.Fatalf("err = %v", err)
	}
	accounts.take()
	t.Run("both paused", func(t *testing.T) { run(t, "", 0, true) })

	// The owner added credits to OpenRouter only.
	accounts.set(router, false)
	if _, err := service.Guard.Resume(t.Context(), providerguard.OpenRouter); err != nil {
		t.Fatal(err)
	}
	t.Run("OpenAI paused", func(t *testing.T) { run(t, router, 1, false) })
}

// A funded primary with a short outage is worth retrying, even though the
// fallback is paused.
func TestPausedFallbackKeepsThePrimaryFailureRetryable(t *testing.T) {
	service, accounts, _ := guardedService(t)
	permit, err := service.Guard.Acquire(t.Context(), providerguard.OpenAI)
	if err != nil {
		t.Fatal(err)
	}
	permit.Done(t.Context(), providerguard.OutOfCredits)
	service.Guard.Wait()
	useTransport(t, func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/v1/key" {
			return accounts.RoundTrip(r)
		}
		if r.URL.Hostname() != "openrouter.ai" {
			t.Errorf("paused provider was asked")
		}
		return completionStatus(http.StatusServiceUnavailable, `{}`), nil
	})
	t.Cleanup(service.Guard.Wait) // Before the transport is put back.
	if _, _, err := service.GenerateTitle(t.Context(), "Words."); err == nil || IsOutOfCredits(err) {
		t.Fatalf("err = %v, want the primary's outage", err)
	}
}

// A long summary sends several parts at once. Refusing the others while one
// tests the account would cancel that test, and the account would never recover.
func TestLongSummaryRecoversAPausedAccount(t *testing.T) {
	service, accounts, store := guardedService(t)
	accounts.set("openrouter.ai", true)
	accounts.set("api.openai.com", true)
	segments := make([]EvidenceSegment, 4)
	for i := range segments {
		segments[i] = EvidenceSegment{ID: "segment-1", Ordinal: i, ItemID: string(rune('a' + i)), Text: strings.Repeat("word ", 8_000)}
	}
	segments[1].ID, segments[2].ID, segments[3].ID = "segment-2", "segment-3", "segment-4"
	summarize := func() error {
		_, err := service.SummarizeEvidence(t.Context(), segments, Options{})
		return err
	}
	if err := summarize(); !IsOutOfCredits(err) {
		t.Fatalf("err = %v", err)
	}
	accounts.take()
	if err := summarize(); !IsOutOfCredits(err) || accounts.take() != "" {
		t.Fatalf("a paused account was asked: %v", err)
	}

	// Credits are added, but only to OpenAI.
	accounts.set("api.openai.com", false)
	accounts.answer = strings.ReplaceAll(validCitedSummaryJSON(), `["segment-1"]`, `["segment-1","segment-2","segment-3","segment-4"]`)
	store.Advance(6 * time.Minute)
	if err := summarize(); err != nil {
		t.Fatalf("the first summary after the cooldown must finish: %v", err)
	}
	if asked := strings.Count(accounts.take(), "openrouter.ai"); asked != 1 {
		t.Fatalf("the empty account was asked %d times, want one test", asked)
	}
}

// A pause stops everyone, so only an account with nothing left may start one.
// The OpenRouter bodies follow https://openrouter.ai/docs/api_reference/limits
// and https://openrouter.ai/docs/api_reference/errors.
func TestOnlyExhaustedCreditsPauseAProvider(t *testing.T) {
	metadata := func(code int, fields string) string {
		return fmt.Sprintf(`{"error":{"code":%d,"message":"x","metadata":{%s}}}`, code, fields)
	}
	for name, tc := range map[string]struct {
		provider providerguard.Provider
		status   int
		body     string
		paused   bool
	}{
		"OpenRouter balance":              {providerguard.OpenRouter, 402, metadata(402, `"limit_source":"openrouter_credits"`), true},
		"OpenRouter 402 without a source": {providerguard.OpenRouter, 402, metadata(402, `"error_type":"payment_required"`), true},
		"OpenRouter key limit":            {providerguard.OpenRouter, 402, metadata(402, `"limit_source":"openrouter_key_limit"`), true},
		"other requests in flight":        {providerguard.OpenRouter, 402, metadata(402, `"reason":"in_flight_budget_exhausted","limit_source":"openrouter_in_flight_budget"`), false},
		"one request too large":           {providerguard.OpenRouter, 402, metadata(402, `"reason":"weight_exceeds_budget","limit_source":"openrouter_credits"`), false},
		"guardrail budget":                {providerguard.OpenRouter, 403, metadata(403, `"limit_source":"openrouter_guardrail_budget"`), false},
		"moderation":                      {providerguard.OpenRouter, 403, metadata(403, `"error_type":"content_policy_violation"`), false},
		"OpenRouter rate limit":           {providerguard.OpenRouter, 429, metadata(429, `"error_type":"rate_limit_exceeded"`), false},
		"OpenRouter bad request":          {providerguard.OpenRouter, 400, metadata(400, `"error_type":"invalid_request"`), false},
		"OpenRouter outage":               {providerguard.OpenRouter, 503, metadata(503, `"error_type":"provider_overloaded"`), false},
		"model refusal":                   {providerguard.OpenRouter, 200, `{"choices":[{"message":{"content":"","refusal":"No."},"finish_reason":"content_filter"}]}`, false},
		"OpenAI balance":                  {providerguard.OpenAI, 429, emptyOpenAI, true},
		"OpenAI rate limit":               {providerguard.OpenAI, 429, `{"error":{"type":"requests","code":"rate_limit_exceeded"}}`, false},
		"OpenAI bad request":              {providerguard.OpenAI, 400, `{"error":{"type":"invalid_request_error","code":"context_length_exceeded"}}`, false},
		"OpenAI rejected key":             {providerguard.OpenAI, 401, `{"error":{"type":"invalid_request_error","code":"invalid_api_key"}}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			service, accounts, store := guardedService(t)
			useTransport(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/api/v1/key" {
					return accounts.RoundTrip(r)
				}
				return completionStatus(tc.status, tc.body), nil
			})
			t.Cleanup(service.Guard.Wait) // Before the transport is put back.
			send := func() {
				_, _, _, _ = service.sendProviderCompletion(t.Context(), chatRequest{}, tc.provider, "https://provider.test", "fixture")
			}
			ready := func() bool { return service.Guard.Check(t.Context(), tc.provider) == nil }

			send()
			if ready() == tc.paused {
				t.Fatalf("paused = %v, want %v", !tc.paused, tc.paused)
			}

			// The same answer to the test of a paused account does not lengthen the pause either.
			permit, _ := service.Guard.Acquire(t.Context(), tc.provider)
			permit.Done(t.Context(), providerguard.OutOfCredits)
			store.Advance(6 * time.Minute)
			send()
			if ready() == tc.paused {
				t.Fatalf("after a test, paused = %v, want %v", !tc.paused, tc.paused)
			}
		})
	}
}

// A long summary must report the error that says whether to retry the job.
func TestOutOfCreditsInOneBatchWinsOverARateLimitInAnother(t *testing.T) {
	var calls atomic.Int64
	service := New("router-fixture", "fixture/primary").WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			for calls.Load() < 2 { // Fail only once the other batch is in flight.
				time.Sleep(time.Millisecond)
			}
			return completionStatus(http.StatusTooManyRequests, `{}`), nil
		}
		<-r.Context().Done() // The rate limit has ended the job by now.
		return completionStatus(http.StatusPaymentRequired, `{}`), nil
	})})
	_, err := service.SummarizeEvidence(t.Context(), []EvidenceSegment{
		{ID: "segment-1", ItemID: "a", Text: strings.Repeat("word ", 8_000)},
		{ID: "segment-2", ItemID: "b", Text: strings.Repeat("word ", 8_000)},
	}, Options{})
	if !IsOutOfCredits(err) {
		t.Fatalf("err = %v, want out of credits", err)
	}
}
