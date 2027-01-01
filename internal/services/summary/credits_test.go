package summary

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestProviderErrorReadsBothProvidersShapes(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		body    string
		credits bool
	}{
		"OpenRouter 402":           {402, `{"error":{"code":402,"message":"x","metadata":{"error_type":"payment_required"}}}`, true},
		"OpenRouter rate limit":    {429, `{"error":{"code":429,"message":"x","metadata":{"error_type":"rate_limit_exceeded"}}}`, false},
		"OpenAI type only":         {429, `{"error":{"type":"insufficient_quota","code":null}}`, true},
		"OpenAI balance code":      {429, `{"error":{"type":"fixture","code":"credit_balance_exhausted"}}`, true},
		"OpenAI organization cap":  {429, `{"error":{"type":"fixture","code":"organization_spend_limit_exceeded"}}`, true},
		"OpenAI project cap":       {429, `{"error":{"type":"fixture","code":"project_spend_limit_exceeded"}}`, true},
		"OpenAI usage limit":       {429, `{"error":{"type":"fixture","code":"organization_usage_limit_exceeded"}}`, true},
		"OpenAI key cap":           {429, `{"error":{"type":"fixture","code":"api_key_spend_limit_exceeded"}}`, true},
		"OpenAI rate limit":        {429, `{"error":{"type":"requests","code":"rate_limit_exceeded"}}`, false},
		"reported inside a choice": {502, `{"choices":[{"error":{"type":"insufficient_quota","code":"insufficient_quota"}}]}`, true},
		"unexpected code":          {429, `{"error":{"type":"insufficient_quota","code":{"a":1}}}`, true},
		"not JSON":                 {429, `slow down`, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := IsOutOfCredits(newProviderError("fixture", tc.status, []byte(tc.body))); got != tc.credits {
				t.Fatalf("IsOutOfCredits() = %v, want %v", got, tc.credits)
			}
		})
	}
}

func TestBothProvidersOutOfCredits(t *testing.T) {
	const noOpenAICredits = `{"error":{"message":"Add credits at https://platform.openai.com/settings/organization/billing/.","type":"insufficient_quota","code":"credit_balance_exhausted"}}`
	for name, tc := range map[string]struct {
		primaryStatus int
		openAIStatus  int // A 200 can carry the error in its body.
		credits       bool
	}{
		"both empty":                         {402, 429, true},
		"reported with a 200":                {402, 200, true},
		"funded primary with a brief outage": {503, 429, false},
	} {
		t.Run(name, func(t *testing.T) {
			service := New("fixture-key", "fixture/primary").WithOpenAIFallback("fixture-key", "fixture-fallback")
			var hosts []string
			service.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				hosts = append(hosts, r.URL.Hostname())
				status, body := tc.primaryStatus, `{"error":{"code":402,"message":"Add credits at https://openrouter.ai/settings/credits"}}`
				if tc.primaryStatus != 402 {
					body = `{"error":{"message":"overloaded"}}`
				}
				if r.URL.Hostname() == "api.openai.com" {
					status, body = tc.openAIStatus, noOpenAICredits
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})}

			_, err := service.Summarize(context.Background(), "Synthetic words.", Options{})
			if got := IsOutOfCredits(err); got != tc.credits {
				t.Fatalf("IsOutOfCredits(%v) = %v, want %v", err, got, tc.credits)
			}
			if !tc.credits {
				// An empty fallback must not end work its primary can still do.
				var primary *ProviderError
				if !errors.As(err, &primary) || primary.StatusCode != tc.primaryStatus {
					t.Fatalf("lost the primary failure: %v", err)
				}
				return
			}
			for _, message := range []string{PublicErrorMessage(err), PublicChatErrorMessage(err)} {
				if !strings.Contains(message, "run out of AI credits") || !strings.Contains(message, "adds credits or raises the limit") {
					t.Errorf("message does not explain the credits: %q", message)
				}
				for _, wrong := range []string{"busy", "in a moment", "Please try again", "http", "openai", "billing"} {
					if strings.Contains(message, wrong) {
						t.Errorf("message says %q: %q", wrong, message)
					}
				}
			}

			// OpenRouter is asked first again, so adding credits there works at once.
			hosts = nil
			_, _ = service.Summarize(context.Background(), "Synthetic words.", Options{})
			if strings.Join(hosts, ",") != "openrouter.ai,api.openai.com" {
				t.Errorf("second attempt asked %v", hosts)
			}
		})
	}
}

// A paused OpenRouter is asked again after its wait, whatever OpenAI answered
// in the meantime, so credits added there are never left unused (#155).
func TestOpenRouterIsAskedAgainWhateverOpenAIAnswers(t *testing.T) {
	const router, openAI = "openrouter.ai", "api.openai.com"
	for name, tc := range map[string]struct {
		status int
		body   string
		paused string // Asked while OpenRouter is paused.
	}{
		"OpenAI works":           {200, `{"choices":[{"message":{"content":"ok"}}]}`, openAI},
		"OpenAI is busy":         {429, "{}", openAI},
		"OpenAI is down":         {503, "{}", openAI},
		"OpenAI rejects the key": {401, "{}", openAI},
		"OpenAI is empty too":    {429, emptyOpenAI, ""},
	} {
		t.Run(name, func(t *testing.T) {
			service, _, store := guardedService(t)
			routerStatus := 402
			var hosts []string
			useTransport(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/api/v1/key" {
					return completionStatus(200, `{"data":{}}`), nil
				}
				hosts = append(hosts, r.URL.Hostname())
				if r.URL.Hostname() == openAI {
					return completionStatus(tc.status, tc.body), nil
				}
				return completionStatus(routerStatus, `{"choices":[{"message":{"content":"ok"}}]}`), nil
			})
			t.Cleanup(service.Guard.Wait) // Before the transport is put back.
			ask := func(want string) {
				t.Helper()
				hosts = nil
				_, _, _, err := service.sendJSONCompletion(t.Context(), chatRequest{Model: "fixture/primary"})
				if got := strings.Join(hosts, ","); got != want {
					t.Fatalf("asked %q, want %q (err %v)", got, want, err)
				}
			}
			ask(router + "," + openAI)
			routerStatus = 200 // Credits are added.
			ask(tc.paused)
			store.Advance(6 * time.Minute)
			ask(router)
			ask(router)
		})
	}
}
