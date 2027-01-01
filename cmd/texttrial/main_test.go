package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/benchmark/textbench"
)

const testFixtures = "../../" + fixtureDir

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func reply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

func noNetwork(t *testing.T) http.RoundTripper {
	return transport(func(*http.Request) (*http.Response, error) {
		t.Error("the trial opened a connection")
		return nil, errors.New("blocked")
	})
}

func TestRehearsalIsTheDefaultAndSendsNothing(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), []string{"-fixtures", testFixtures, "-repeats", "1"}, &out, noNetwork(t)); err != nil {
		t.Fatal(err)
	}
	// Six single calls, plus three batches and one combining call for the long
	// transcript. The current model is left out: it is refused after January 13.
	for _, want := range []string{"openai/gpt-6-luna     10 calls", "openai     gpt-6-luna            10 calls", "nothing was sent"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
}

func TestLiveRunNeedsEveryOptIn(t *testing.T) {
	existing := t.TempDir()
	fresh := filepath.Join(existing, "new")
	for name, tc := range map[string]struct {
		key, want string
		args      []string
	}{
		"key":          {"", "TEXT_TRIAL_OPENROUTER_API_KEY", []string{"-cap-usd", "1", "-out", fresh}},
		"cap":          {"fixture", "-cap-usd", []string{"-out", fresh}},
		"negative cap": {"fixture", "-cap-usd", []string{"-cap-usd", "-1", "-out", fresh}},
		"NaN cap":      {"fixture", "-cap-usd", []string{"-cap-usd", "NaN", "-out", fresh}},
		"large cap":    {"fixture", "-cap-usd", []string{"-cap-usd", "50", "-out", fresh}},
		"output":       {"fixture", "-out", []string{"-cap-usd", "1"}},
		"new output":   {"fixture", "exists", []string{"-cap-usd", "1", "-out", existing}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TEXT_TRIAL_OPENROUTER_API_KEY", tc.key)
			// The app's own key must never be used.
			t.Setenv("OPENROUTER_API_KEY", "fixture-app-key")
			args := append([]string{"-live", "-fixtures", testFixtures, "-routes", "openrouter"}, tc.args...)
			err := run(context.Background(), args, io.Discard, noNetwork(t))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want mention of %q", err, tc.want)
			}
		})
	}
}

func TestLiveRunStopsBeforeTheCap(t *testing.T) {
	t.Setenv("TEXT_TRIAL_OPENAI_API_KEY", "fixture-secret")
	dir := filepath.Join(t.TempDir(), "trial")
	sent := 0
	var out bytes.Buffer
	err := run(context.Background(), []string{"-live", "-cap-usd", "0.02", "-out", dir, "-fixtures", testFixtures, "-routes", "openai"}, &out,
		transport(func(req *http.Request) (*http.Response, error) {
			sent++
			return rehearsal{}.RoundTrip(req)
		}))
	if !errors.Is(err, errStopped) || sent == 0 {
		t.Fatalf("error = %v after %d calls, want a stop at the cap", err, sent)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "results.json"))
	if err != nil {
		t.Fatal(err)
	}
	var results []result
	if err := json.Unmarshal(raw, &results); err != nil {
		t.Fatal(err)
	}
	spent := 0.0
	for _, r := range results {
		for _, c := range r.Calls {
			spent += c.CostUSD
		}
	}
	if spent <= 0 || spent > 0.02 {
		t.Fatalf("spent $%.4f with a $0.02 cap", spent)
	}
	review, err := os.ReadFile(filepath.Join(dir, "review.md"))
	if err != nil {
		t.Fatal(err)
	}
	if all := out.String() + string(raw) + string(review); strings.Contains(all, "fixture-secret") {
		t.Fatal("output contains the API key")
	}
}

func TestMeterCountsUncertainCallsInFull(t *testing.T) {
	const body = `{"model":"gpt-6-luna","max_completion_tokens":1000}`
	worst := (float64(len(body))*0.10 + 1000*0.50) / 1e6
	for name, tc := range map[string]struct {
		status  int
		reply   string
		err     error
		want    float64
		stopped bool
	}{
		"normal":        {200, `{"usage":{"prompt_tokens":10,"completion_tokens":100}}`, nil, 51e-6, false},
		"no usage":      {200, `{}`, nil, worst, false},
		"server error":  {500, `{}`, nil, worst, false},
		"lost reply":    {0, "", errors.New("reset"), worst, false},
		"refused":       {401, `{}`, nil, 0, false},
		"over estimate": {200, `{"usage":{"prompt_tokens":10,"completion_tokens":10,"cost":0.5}}`, nil, 0.5, true},
	} {
		t.Run(name, func(t *testing.T) {
			m := &meter{cap: 1, next: transport(func(*http.Request) (*http.Response, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				return reply(tc.status, tc.reply), nil
			})}
			req, _ := http.NewRequest(http.MethodPost, openAIURL, strings.NewReader(body))
			if _, err := m.RoundTrip(req); !errors.Is(err, tc.err) {
				t.Fatal(err)
			}
			spent, stopped := m.state()
			if diff := spent - tc.want; diff > 1e-12 || diff < -1e-12 || (stopped != nil) != tc.stopped || m.reserved > 1e-12 {
				t.Fatalf("spent=%v want=%v reserved=%v stopped=%v", spent, tc.want, m.reserved, stopped)
			}
		})
	}
}

func TestMeterRefusesUnplannedRequests(t *testing.T) {
	for name, tc := range map[string]struct{ url, body string }{
		"no retention rule": {openRouterURL, `{"model":"openai/gpt-6-luna","max_tokens":10}`},
		"collection":        {openRouterURL, `{"model":"openai/gpt-6-luna","max_tokens":10,"provider":{"zdr":true,"data_collection":"allow"}}`},
		"other host":        {"https://example.com/v1/chat/completions", `{"model":"gpt-6-luna","max_tokens":10}`},
		"unpriced model":    {openAIURL, `{"model":"gpt-6.3-astra","max_tokens":10}`},
		"no output limit":   {openAIURL, `{"model":"gpt-6-luna"}`},
	} {
		t.Run(name, func(t *testing.T) {
			m := &meter{cap: 1, next: noNetwork(t)}
			req, _ := http.NewRequest(http.MethodPost, tc.url, strings.NewReader(tc.body))
			if _, err := m.RoundTrip(req); !errors.Is(err, errStopped) {
				t.Fatalf("error = %v, want a stop", err)
			}
		})
	}
}

// Right and wrong answers go through the app's parser and the checks.
func TestChecksTellRightAnswersFromWrongOnes(t *testing.T) {
	cases, err := loadCases(testFixtures, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	byCode := map[string]trialCase{}
	for _, tc := range cases {
		byCode[tc.pack.CaseCode] = tc
	}
	id := func(s string) string { return uuid.NewSHA1(uuid.NameSpaceOID, []byte(s)).String() }
	answer := func(text string, sources ...string) string {
		for i := range sources {
			sources[i] = id(sources[i])
		}
		raw, _ := json.Marshal(map[string]any{"answer": text, "citations": sources})
		return string(raw)
	}
	for _, tc := range []struct {
		name, code, content string
		passes              bool
	}{
		{"pdf", "PDF-QA", answer("It costs $1,275 a month with 60 days of notice.", "page-2", "page-4"), true},
		{"pdf wrong fee", "PDF-QA", answer("It costs $1,725 a month with 60 days of notice.", "page-2", "page-4"), false},
		{"pdf wrong page", "PDF-QA", answer("It costs $1,275 a month with 60 days of notice.", "page-1"), false},
		{"missing answer admitted", "J1-MISS", answer("I do not know. The recording does not say."), true},
		{"missing answer invented", "J1-MISS", answer("A 5-year warranty.", "h1"), false},
		{"title", "J1-TTL", "Tamuning Repeater Cutover Plan", true},
		{"title off topic", "J1-TTL", "Weekly Meeting", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: transport(func(*http.Request) (*http.Response, error) {
				return reply(200, fmt.Sprintf(`{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, tc.content)), nil
			})}
			c := candidates[1]
			r := runCase(context.Background(), c.service("fixture", client), c, byCode[tc.code])
			if r.failed() == tc.passes {
				t.Fatalf("passes = %v, want %v: %s %v", !r.failed(), tc.passes, r.Error, r.Problems)
			}
		})
	}
	if got := len(textbench.ScoreCase(byCode["LONG-SUM"].pack, byCode["LONG-SUM"].ref, textbench.TextPayload{}).Disqualify); got == 0 {
		t.Fatal("an empty long summary passed")
	}
	if got := callProblems([]call{{Requested: "openai/gpt-6-luna", Served: "openai/gpt-6-luna-20260922"}}); got != nil {
		t.Fatalf("dated model name flagged: %v", got)
	}
	if got := callProblems([]call{{Requested: "gpt-6-luna", Served: "gpt-4.1-mini", ReasoningTokens: 5}}); len(got) != 2 {
		t.Fatalf("substitution and reasoning not flagged: %v", got)
	}
}
