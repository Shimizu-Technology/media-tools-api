package summary

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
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
				if !strings.Contains(message, "run out of AI credits") || !strings.Contains(message, "Once credits are added") {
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

// After OpenRouter reports no credits, later requests go straight to OpenAI for
// five minutes. That must end as soon as OpenAI cannot serve them (#155).
func TestOpenRouterIsSkippedOnlyWhileOpenAICanAnswer(t *testing.T) {
	const noCredits = `{"error":{"type":"insufficient_quota","code":"credit_balance_exhausted"}}`
	type step struct {
		openRouter, openAI int // Status each provider answers with.
		body               string
		asked              string
	}
	const both, direct, primary = "openrouter.ai,api.openai.com", "api.openai.com", "openrouter.ai"
	for name, steps := range map[string][]step{
		"OpenAI runs out during the skip, then OpenRouter is topped up": {
			{402, 200, "", both}, {402, 429, noCredits, direct}, {200, 429, noCredits, primary},
		},
		"OpenAI works":                   {{402, 200, "", both}, {200, 200, "", direct}},
		"OpenAI is busy":                 {{402, 429, "{}", both}, {200, 200, "", direct}},
		"OpenAI is down":                 {{402, 503, "{}", both}, {200, 200, "", direct}},
		"a busy OpenAI keeps the skip":   {{402, 200, "", both}, {200, 429, "{}", direct}, {200, 200, "", direct}},
		"OpenAI rejects the key":         {{402, 401, "{}", both}, {200, 401, "{}", primary}},
		"OpenAI refuses the key's scope": {{402, 403, "{}", both}, {200, 403, "{}", primary}},
		"OpenAI is empty too":            {{402, 429, noCredits, both}, {200, 429, noCredits, primary}},
	} {
		t.Run(name, func(t *testing.T) {
			service := New("fixture-key", "fixture/primary").WithOpenAIFallback("fixture-key", "fixture-fallback")
			var now step
			var hosts []string
			service.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				hosts = append(hosts, r.URL.Hostname())
				status, body := now.openRouter, "{}"
				if r.URL.Hostname() == "api.openai.com" {
					status, body = now.openAI, now.body
				}
				if status == 200 {
					body = `{"choices":[{"message":{"content":"ok"}}]}`
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			for i, next := range steps {
				now, hosts = next, nil
				_, _, _, err := service.sendJSONCompletion(context.Background(), chatRequest{Model: "fixture/primary"})
				if got := strings.Join(hosts, ","); got != next.asked {
					t.Fatalf("request %d asked %q, want %q (err %v)", i+1, got, next.asked, err)
				}
			}
			if last := steps[len(steps)-1]; last.asked == primary && service.shouldBypassOpenRouter() {
				t.Fatal("a working OpenRouter is still skipped")
			}
		})
	}
}

// One empty batch of a long summary cancels the others. Their unfinished
// requests must not start the skip, because OpenAI never answered them.
func TestAnUnansweredFallbackDoesNotSkipOpenRouter(t *testing.T) {
	for name, tc := range map[string]struct {
		cause error
		skip  bool
	}{
		"canceled":           {context.Canceled, false},
		"timed out":          {context.DeadlineExceeded, false},
		"connection refused": {errors.New("connection refused"), true},
	} {
		t.Run(name, func(t *testing.T) {
			service := New("fixture-key", "fixture/primary").WithOpenAIFallback("fixture-key", "fixture-fallback")
			service.httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Hostname() == "api.openai.com" {
					return nil, tc.cause
				}
				return &http.Response{StatusCode: 402, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})}
			_, _, _, err := service.sendJSONCompletion(context.Background(), chatRequest{Model: "fixture/primary"})
			var transportErr *ProviderTransportError
			if !errors.As(err, &transportErr) || !errors.Is(err, tc.cause) {
				t.Fatalf("error = %v, want a transport failure caused by %v", err, tc.cause)
			}
			if got := service.shouldBypassOpenRouter(); got != tc.skip {
				t.Fatalf("OpenRouter skipped = %v, want %v", got, tc.skip)
			}
		})
	}
}
