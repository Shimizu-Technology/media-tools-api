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

// The command runs from the repository root. The fixed clock keeps the current
// models available to these tests after January 13.
func TestMain(m *testing.M) {
	if err := os.Chdir("../.."); err != nil {
		panic(err)
	}
	clock = func() time.Time { return time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC) }
	os.Exit(m.Run())
}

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
	if err := run(context.Background(), []string{"-repeats", "1"}, &out, noNetwork(t)); err != nil {
		t.Fatal(err)
	}
	// Seven single calls, plus three batches and one combining call for the long
	// transcript.
	for _, want := range []string{"openai/gpt-6-luna     11 calls", "openai     gpt-4.1-mini          11 calls", "nothing was sent"} {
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
			args := append([]string{"-live", "-routes", "openrouter"}, tc.args...)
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
	err := run(context.Background(), []string{"-live", "-cap-usd", "0.02", "-out", dir, "-routes", "openai"}, &out,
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
	const direct = `{"model":"gpt-6-luna","max_completion_tokens":1000}`
	const router = `{"model":"openai/gpt-6-luna","max_completion_tokens":1000,"provider":{"zdr":true,"data_collection":"deny"}}`
	const full = -1 // the whole reserve
	for name, tc := range map[string]struct {
		url, body string
		status    int
		reply     string
		err       error
		want      float64
		stopped   bool
	}{
		"direct":              {openAIURL, direct, 200, `{"model":"gpt-6-luna","usage":{"prompt_tokens":100,"completion_tokens":100}}`, nil, 62.5e-6, false},
		"router cost":         {openRouterURL, router, 200, `{"model":"openai/gpt-6-luna","usage":{"prompt_tokens":100,"completion_tokens":100,"cost":0.0001}}`, nil, 100e-6, false},
		"no usage":            {openAIURL, direct, 200, `{"model":"gpt-6-luna"}`, nil, full, false},
		"no output count":     {openAIURL, direct, 200, `{"model":"gpt-6-luna","usage":{"prompt_tokens":10}}`, nil, full, false},
		"no input count":      {openAIURL, direct, 200, `{"model":"gpt-6-luna","usage":{"completion_tokens":10}}`, nil, full, false},
		"router without cost": {openRouterURL, router, 200, `{"model":"openai/gpt-6-luna","usage":{"prompt_tokens":10,"completion_tokens":10}}`, nil, full, false},
		"other model":         {openAIURL, direct, 200, `{"model":"gpt-6.3-astra","usage":{"prompt_tokens":10,"completion_tokens":10}}`, nil, full, false},
		"unreadable":          {openAIURL, direct, 200, `{"model":`, nil, full, false},
		"server error":        {openAIURL, direct, 500, `{}`, nil, full, false},
		"timeout status":      {openAIURL, direct, 408, `{}`, nil, full, false},
		"bad request":         {openAIURL, direct, 400, `{"error":{"code":"content_filter"}}`, nil, full, false},
		"moderation":          {openRouterURL, router, 403, `{}`, nil, full, false},
		"lost reply":          {openAIURL, direct, 0, "", errors.New("reset"), full, false},
		"client timeout":      {openAIURL, direct, 0, "", context.DeadlineExceeded, full, false},
		"refused key":         {openAIURL, direct, 401, `{}`, nil, 0, false},
		"rate limit":          {openRouterURL, router, 429, `{}`, nil, 0, false},
		"refused after usage": {openRouterURL, router, 429, `{"usage":{"prompt_tokens":10}}`, nil, full, false},
		"over estimate":       {openRouterURL, router, 200, `{"model":"openai/gpt-6-luna","usage":{"prompt_tokens":10,"completion_tokens":10,"cost":0.5}}`, nil, 0.5, true},
		"dearer tier":         {openAIURL, direct, 200, `{"model":"gpt-6-luna","service_tier":"priority","usage":{"prompt_tokens":10,"completion_tokens":10}}`, nil, full, true},
	} {
		t.Run(name, func(t *testing.T) {
			m := &meter{cap: 1, next: transport(func(*http.Request) (*http.Response, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				return reply(tc.status, tc.reply), nil
			})}
			req, _ := http.NewRequest(http.MethodPost, tc.url, strings.NewReader(tc.body))
			if _, err := m.RoundTrip(req); !errors.Is(err, tc.err) {
				t.Fatal(err)
			}
			want := tc.want
			if want == full {
				want = (float64(len(tc.body))*0.10*1.25 + 1000*0.50) / 1e6
			}
			spent, stopped := m.state()
			if diff := spent - want; diff > 1e-12 || diff < -1e-12 || (stopped != nil) != tc.stopped || m.reserved > 1e-12 {
				t.Fatalf("spent=%v want=%v reserved=%v stopped=%v", spent, want, m.reserved, stopped)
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
		"long context":      {openAIURL, `{"model":"gpt-6-luna","max_tokens":10,"messages":"` + strings.Repeat("a", 272_000) + `"}`},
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
	cases, err := loadCases(fixtureDir, clock())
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
}

func TestProviderAnswersAreCheckedBeforeCleanup(t *testing.T) {
	cases, err := loadCases(fixtureDir, clock())
	if err != nil {
		t.Fatal(err)
	}
	pdf := cases[len(cases)-1]
	page2 := uuid.NewSHA1(uuid.NameSpaceOID, []byte("page-2")).String()
	good := fmt.Sprintf(`{"answer":"1,275 dollars.","citations":[%q]}`, page2)
	answer := func(text string) *textbench.TextPayload {
		return &textbench.TextPayload{Answer: &textbench.CitedClaim{Text: text, Citations: []string{"page-2"}}}
	}
	for name, tc := range map[string]struct {
		call   call
		output *textbench.TextPayload
		want   string
	}{
		"clean":            {call{Served: "openai/gpt-6-luna", FinishReason: "stop", Content: good}, answer("1,275 dollars."), ""},
		"router snapshot":  {call{Served: "openai/gpt-6-luna-20260922", FinishReason: "stop", Content: good}, nil, ""},
		"openai snapshot":  {call{Served: "openai/gpt-6-luna-2026-09-22", FinishReason: "stop", Content: good}, nil, ""},
		"longer name":      {call{Served: "openai/gpt-6-luna-pro", FinishReason: "stop", Content: good}, nil, "model_substituted"},
		"another model":    {call{Served: "openai/gpt-4.1-mini", FinishReason: "stop", Content: good}, nil, "model_substituted"},
		"unnamed model":    {call{FinishReason: "stop", Content: good}, nil, "model_substituted"},
		"reasoning on":     {call{Served: "openai/gpt-6-luna", ReasoningTokens: 5, FinishReason: "stop", Content: good}, nil, "reasoning_not_disabled"},
		"cut off":          {call{Served: "openai/gpt-6-luna", FinishReason: "length", Content: good}, nil, "truncated_output"},
		"no finish reason": {call{Served: "openai/gpt-6-luna", Content: good}, nil, "unexpected_finish_reason"},
		"invented source": {call{Served: "openai/gpt-6-luna", FinishReason: "stop",
			Content: `{"key_points":[{"text":"x","citations":["made-up"]}]}`}, nil, `citation_not_in_source:"made-up"`},
		"both answers": {call{Served: "openai/gpt-6-luna", FinishReason: "stop", Content: good}, answer("I do not know, but it is 1,275 dollars."), "abstention_with_claim"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.call.Requested, tc.call.Status = "openai/gpt-6-luna", http.StatusOK
			got := strings.Join(callProblems(pdf, result{Calls: []call{tc.call}, Output: tc.output}), " ")
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Fatalf("problems = %q, want %q", got, tc.want)
			}
		})
	}
}

// goodProvider answers every planned request correctly.
func goodProvider(req *http.Request) (*http.Response, error) {
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	var body struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	id := func(s string) string { return uuid.NewSHA1(uuid.NameSpaceOID, []byte(s)).String() }
	type claim struct {
		Text      string   `json:"text"`
		Citations []string `json:"citations"`
	}
	var content any
	answer := func(text string, sources ...string) {
		ids := []string{}
		for _, source := range sources {
			ids = append(ids, id(source))
		}
		content = map[string]any{"answer": text, "citations": ids}
	}
	switch text := string(raw); {
	case strings.Contains(text, "concise descriptive title"):
		content = "Tamuning Repeater Cutover Plan"
	case strings.Contains(text, "key_points"):
		points := []claim{}
		for source, fact := range map[string]string{
			"h2":       "The budget rose to 4,850 dollars.",
			"h3":       "Maria owns the May 19 cutover for 4,850 dollars. Ken owns the checklist due May 15.",
			"long-6":   "Rosa sends the drawings by February 9.",
			"long-76":  "The group approved 18,600 dollars for the generator pad.",
			"long-143": "The reopening moves to June 19.",
		} {
			if strings.Contains(text, id(source)) {
				points = append(points, claim{fact, []string{id(source)}})
			}
		}
		content = map[string]any{"summary": claim{"The group met.", []string{uuidPattern.FindString(text)}}, "key_points": points}
	case strings.Contains(text, "Who owns the Mangilao"):
		answer("Devon owns it on April 14 for 2,950 dollars.", "m3")
	case strings.Contains(text, "Compare the approved budgets"):
		answer("Maria has 4,850 dollars and Devon has 2,950 dollars.", "h3", "m3")
	case strings.Contains(text, "warranty term"):
		answer("I do not know. The recording does not say.")
	case strings.Contains(text, "monthly fee"):
		answer("It costs 1,275 dollars with 60 days of notice.", "page-2", "page-4")
	default:
		return nil, errors.New("unplanned request")
	}
	text, plain := content.(string)
	if !plain {
		encoded, err := json.Marshal(content)
		if err != nil {
			return nil, err
		}
		text = string(encoded)
	}
	return reply(200, fmt.Sprintf(`{"model":%q,"provider":"Azure","service_tier":"default","choices":[{"message":{"content":%q},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":100,"completion_tokens":50,"cost":0.0001}}`, body.Model, text)), nil
}

func TestOnlyACompleteTrialPasses(t *testing.T) {
	// fail returns a replacement answer for the requests it wants to spoil.
	for name, tc := range map[string]struct {
		args []string
		fail func(url, body string) (*http.Response, error)
		want string
	}{
		"all planned answers": {nil, nil, passed},
		"one route":           {[]string{"-routes", "openrouter"}, nil, incomplete},
		"one repeat":          {[]string{"-repeats", "1"}, nil, incomplete},
		"lost Luna row": {nil, func(_, body string) (*http.Response, error) {
			if strings.Contains(body, `"gpt-6-luna"`) && strings.Contains(body, "monthly fee") {
				return nil, errors.New("reset")
			}
			return nil, nil
		}, incomplete},
		"no baseline": {nil, func(_, body string) (*http.Response, error) {
			if strings.Contains(body, `"gpt-4.1-mini"`) {
				return reply(401, `{}`), nil
			}
			return nil, nil
		}, incomplete},
		"wrong Luna answer": {nil, func(_, body string) (*http.Response, error) {
			if strings.Contains(body, `"openai/gpt-6-luna"`) && strings.Contains(body, "concise descriptive title") {
				return reply(200, `{"model":"openai/gpt-6-luna","choices":[{"message":{"content":"Weekly Meeting"},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":9,"cost":0}}`), nil
			}
			return nil, nil
		}, failed},
		"wrong baseline answer": {nil, func(_, body string) (*http.Response, error) {
			if strings.Contains(body, `"gpt-4.1-mini"`) && strings.Contains(body, "concise descriptive title") {
				return reply(200, `{"model":"gpt-4.1-mini","choices":[{"message":{"content":"Weekly Meeting"},"finish_reason":"stop"}],"usage":{"prompt_tokens":9,"completion_tokens":9}}`), nil
			}
			return nil, nil
		}, passed},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TEXT_TRIAL_OPENROUTER_API_KEY", "fixture")
			t.Setenv("TEXT_TRIAL_OPENAI_API_KEY", "fixture")
			dir := filepath.Join(t.TempDir(), "trial")
			var out bytes.Buffer
			err := run(context.Background(), append([]string{"-live", "-cap-usd", "2", "-out", dir}, tc.args...), &out,
				transport(func(req *http.Request) (*http.Response, error) {
					raw, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					// Every request must be tied to the price the cap assumes.
					var sent struct {
						Tier     string `json:"service_tier"`
						Provider *struct {
							MaxPrice map[string]float64 `json:"max_price"`
							ZDR      bool               `json:"zdr"`
						} `json:"provider"`
						Model string `json:"model"`
					}
					if err := json.Unmarshal(raw, &sent); err != nil {
						return nil, err
					}
					price := prices[bareModel(sent.Model)]
					if sent.Tier != "default" || int64(len(raw)) != req.ContentLength {
						t.Errorf("request is not pinned to the standard tier")
					}
					if req.URL.String() == openRouterURL && (sent.Provider == nil || !sent.Provider.ZDR ||
						sent.Provider.MaxPrice["prompt"] != price.in || sent.Provider.MaxPrice["completion"] != price.out) {
						t.Errorf("OpenRouter request has no maximum price")
					}
					if tc.fail != nil {
						if resp, err := tc.fail(req.URL.String(), string(raw)); resp != nil || err != nil {
							return resp, err
						}
					}
					req.Body = io.NopCloser(bytes.NewReader(raw))
					return goodProvider(req)
				}))
			review, readErr := os.ReadFile(filepath.Join(dir, "review.md"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if (err == nil) != (tc.want == passed) || !strings.Contains(out.String(), "Automatic checks: "+tc.want) ||
				!strings.Contains(string(review), "Automatic checks: **"+tc.want+"**") {
				t.Fatalf("error = %v, want %s:\n%s", err, tc.want, out.String())
			}
			// Each answer has its source, expectations and finish reason beside it.
			for _, want := range []string{"> `page-2` Fees. The cooperative pays 1,275 dollars", "- monthly-fee: 1,275 (from page-2)", `Finish reason: "stop"`} {
				if !strings.Contains(string(review), want) {
					t.Errorf("review.md is missing %q", want)
				}
			}
		})
	}
}

func TestLiveRunAcceptsOnlyTheReviewedFixtures(t *testing.T) {
	t.Setenv("TEXT_TRIAL_OPENROUTER_API_KEY", "fixture")
	t.Setenv("TEXT_TRIAL_OPENAI_API_KEY", "fixture")
	// A changed pack with a matching digest beside it must still be refused.
	root := t.TempDir()
	pack := filepath.Join(root, fixtureDir)
	if err := os.CopyFS(pack, os.DirFS(fixtureDir)); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(pack, "manifest.json")
	raw, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(manifest, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pack, "manifest.sha256"), []byte(textbench.DigestBytes(raw)), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		dir  string
		args []string
	}{
		"another pack":     {".", []string{"-fixtures", pack}},
		"changed in place": {root, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(tc.dir)
			args := append([]string{"-live", "-cap-usd", "1", "-out", filepath.Join(t.TempDir(), "trial")}, tc.args...)
			if err := run(context.Background(), args, io.Discard, noNetwork(t)); err == nil {
				t.Fatal("the trial accepted a source pack that was not reviewed")
			}
		})
	}
}
