// texttrial compares the current text model with its replacements through the
// app's own summary, answer and title code (issue #144).
//
// By default it is a rehearsal: it sends nothing and prints the calls and cost
// to expect. A live run needs -live, a spending cap, a new output directory and
// its own API keys. See docs/TEXT_BENCHMARK.md.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/benchmark/textbench"
	"github.com/Shimizu-Technology/media-tools-api/internal/models"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/summary"
)

// maxCapUSD catches a mistyped cap. The whole trial costs far less.
const maxCapUSD = 5.0

const fixtureDir = "internal/benchmark/textbench/testdata/synthetic"

// candidate is one model on one route. Automatic titles have their own default
// today, so the current OpenRouter route uses two models.
type candidate struct {
	Name  string `json:"name"`
	Route string `json:"route"`
	Model string `json:"model"`
	Title string `json:"title_model"`
}

var candidates = []candidate{
	{"current", "openrouter", "openai/gpt-4.1-mini", "openai/gpt-4o-mini"},
	{"luna", "openrouter", "openai/gpt-6-luna", "openai/gpt-6-luna"},
	{"stronger", "openrouter", "openai/gpt-6.1-terra", "openai/gpt-6.1-terra"},
	{"current", "openai", "gpt-4.1-mini", "gpt-4.1-mini"},
	{"luna", "openai", "gpt-6-luna", "gpt-6-luna"},
	{"stronger", "openai", "gpt-6.1-terra", "gpt-6.1-terra"},
}

// The trial reads its own variables so a shell with the app's .env loaded
// cannot spend from the app's keys by accident.
var keyNames = map[string]string{
	"openrouter": "TEXT_TRIAL_OPENROUTER_API_KEY",
	"openai":     "TEXT_TRIAL_OPENAI_API_KEY",
}

// result is one candidate answering one case once.
type result struct {
	Candidate candidate              `json:"candidate"`
	Case      string                 `json:"case"`
	Repeat    int                    `json:"repeat"`
	Error     string                 `json:"error,omitempty"`
	Problems  []string               `json:"problems,omitempty"`
	ElapsedMS int64                  `json:"elapsed_ms"`
	Calls     []call                 `json:"calls"`
	Output    *textbench.TextPayload `json:"output,omitempty"`
}

func (r result) failed() bool { return r.Error != "" || len(r.Problems) > 0 }

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, http.DefaultTransport); err != nil {
		fmt.Fprintln(os.Stderr, "texttrial:", err)
		os.Exit(1)
	}
}

// run takes the live transport as a parameter so tests never reach a provider.
func run(ctx context.Context, args []string, out io.Writer, network http.RoundTripper) error {
	fs := flag.NewFlagSet("texttrial", flag.ContinueOnError)
	live := fs.Bool("live", false, "call the real providers and spend money")
	capUSD := fs.Float64("cap-usd", 0, "most this run may spend, in US dollars (required with -live)")
	outDir := fs.String("out", "", "new directory for results.json and review.md (required with -live)")
	repeats := fs.Int("repeats", 3, "times each candidate answers each case")
	routes := fs.String("routes", "openrouter,openai", "routes to test")
	fixtures := fs.String("fixtures", fixtureDir, "generated fixture pack")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *repeats < 1 || *repeats > 5 || fs.NArg() > 0 {
		return errors.New("-repeats must be between 1 and 5, with no other arguments")
	}
	selected := strings.Split(*routes, ",")
	keys := map[string]string{}
	for _, route := range selected {
		name, ok := keyNames[route]
		if !ok {
			return fmt.Errorf("unknown route %q", route)
		}
		keys[route] = "rehearsal"
		if *live {
			if keys[route] = strings.TrimSpace(os.Getenv(name)); keys[route] == "" {
				return fmt.Errorf("-live needs %s", name)
			}
		}
	}
	m := &meter{next: rehearsal{}, cap: maxCapUSD}
	if *live {
		if !(*capUSD > 0 && *capUSD <= maxCapUSD) {
			return fmt.Errorf("-live needs -cap-usd above 0 and at most %.2f", maxCapUSD)
		}
		if *outDir == "" {
			return errors.New("-live needs -out with a new directory")
		}
		m.next, m.cap = network, *capUSD
	}
	cases, err := loadCases(*fixtures, time.Now())
	if err != nil {
		return err
	}
	if *live {
		// Mkdir fails on an existing directory, so a rerun cannot quietly
		// replace results or spend a second cap under the same name.
		if err := os.Mkdir(*outDir, 0o700); err != nil {
			return err
		}
	}

	client := &http.Client{Transport: m, Timeout: 120 * time.Second}
	var results []result
	var stopped error
trial:
	for repeat := 1; repeat <= *repeats; repeat++ {
		for _, c := range candidates {
			if !slices.Contains(selected, c.Route) {
				continue
			}
			service := c.service(keys[c.Route], client)
			for _, tc := range cases {
				r := runCase(ctx, service, c, tc)
				r.Repeat, r.Calls = repeat, m.take()
				r.Problems = append(r.Problems, callProblems(r.Calls)...)
				results = append(results, r)
				if _, stopped = m.state(); stopped == nil {
					stopped = ctx.Err()
				}
				if stopped != nil {
					break trial
				}
			}
		}
	}
	spent, _ := m.state()
	printTotals(out, results, *live)
	if !*live {
		fmt.Fprintf(out, "\nRehearsal only: nothing was sent. Estimated cost $%.2f.\n", spent)
		return stopped
	}
	fmt.Fprintf(out, "\nSpent at most $%.4f of the $%.2f cap.\n", spent, m.cap)
	if err := save(*outDir, results, cases); err != nil {
		return err
	}
	fmt.Fprintf(out, "Read every answer in %s before deciding.\n", filepath.Join(*outDir, "review.md"))
	if stopped != nil {
		return stopped
	}
	failures := 0
	for _, r := range results {
		if r.Candidate.Name == "luna" && r.failed() {
			failures++
		}
	}
	if failures > 0 {
		return fmt.Errorf("GPT-6 Luna failed %d automatic checks", failures)
	}
	fmt.Fprintln(out, "GPT-6 Luna passed every automatic check.")
	return nil
}

func (c candidate) service(key string, client *http.Client) *summary.Service {
	var s *summary.Service
	if c.Route == "openrouter" {
		// No direct key here, so a failure cannot move to the other route.
		s = summary.NewWithModels(key, c.Model, c.Model, "throughput")
	} else {
		s = summary.New("", c.Model).WithOpenAIFallback(key, c.Model)
	}
	return s.WithTitleModel(c.Title).WithHTTPClient(client)
}

func runCase(ctx context.Context, s *summary.Service, c candidate, tc trialCase) result {
	r := result{Candidate: c, Case: tc.pack.CaseCode}
	started := time.Now()
	payload, err := ask(ctx, s, tc)
	r.ElapsedMS = time.Since(started).Milliseconds()
	if err != nil {
		r.Error = err.Error()
		return r
	}
	r.Output = &payload
	score := textbench.ScoreCase(tc.pack, tc.ref, payload)
	r.Problems = append(score.Disqualify, score.Critical...)
	return r
}

// callProblems catches a route that ignored the model or reasoning setting.
// Providers may add a date to the model name they report.
func callProblems(calls []call) []string {
	var problems []string
	for _, c := range calls {
		if c.Served != "" && !strings.HasPrefix(bareModel(c.Served), bareModel(c.Requested)) {
			problems = append(problems, "model_substituted:"+c.Served)
		}
		if c.ReasoningTokens > 0 {
			problems = append(problems, "reasoning_not_disabled")
		}
	}
	return problems
}

// ask calls the same service method the app uses for this kind of work.
func ask(ctx context.Context, s *summary.Service, tc trialCase) (textbench.TextPayload, error) {
	segments, original := tc.evidence()
	claim := func(text string, citations []models.Citation) textbench.CitedClaim {
		c := textbench.CitedClaim{Text: text, Citations: []string{}}
		for _, citation := range citations {
			c.Citations = append(c.Citations, original[citation.SegmentID])
		}
		return c
	}
	claims := func(texts []string, citations [][]models.Citation) []textbench.CitedClaim {
		var out []textbench.CitedClaim
		for i, text := range texts {
			out = append(out, claim(text, citations[i]))
		}
		return out
	}

	switch tc.ref.Task {
	case textbench.TaskTitle:
		title, _, err := s.GenerateTitle(ctx, tc.text())
		return textbench.TextPayload{Title: strings.TrimSpace(title)}, err
	case textbench.TaskSummary:
		got, err := s.SummarizeAudioEvidence(ctx, segments, summary.Options{Length: "medium", ContentType: "meeting"})
		if err != nil {
			return textbench.TextPayload{}, err
		}
		overview := claim(got.Summary, got.Evidence.Summary)
		return textbench.TextPayload{
			Summary:     &overview,
			KeyPoints:   claims(got.KeyPoints, got.Evidence.KeyPoints),
			ActionItems: claims(got.ActionItems, got.Evidence.ActionItems),
			Decisions:   claims(got.Decisions, got.Evidence.Decisions),
		}, nil
	default:
		label := "recording"
		if tc.pages {
			label = "PDF"
		} else if tc.ref.Task == textbench.TaskCollectionQA {
			label = fmt.Sprintf("collection 'Site upgrades' containing %d items", len(tc.pack.Items))
		}
		got, err := s.ChatEvidence(ctx, label, segments, []summary.ChatMessage{{Role: "user", Content: tc.pack.Prompt}}, "")
		if err != nil {
			return textbench.TextPayload{}, err
		}
		// The app has no separate "no answer" field, only the wording.
		if declines.MatchString(got.Answer) && (tc.ref.ExpectAbstention || len(got.Citations) == 0) {
			return textbench.TextPayload{Abstained: true, AbstentionReason: got.Answer}, nil
		}
		answer := claim(got.Answer, got.Citations)
		return textbench.TextPayload{Answer: &answer}, nil
	}
}

var declines = regexp.MustCompile(`(?i)do(n['’]t| not) know|not enough evidence|cannot determine`)

func printTotals(out io.Writer, results []result, live bool) {
	type total struct {
		runs, failed, calls, in, out int
		cost                         float64
		elapsed                      []int64
		providers                    map[string]int
	}
	totals := map[candidate]*total{}
	for _, r := range results {
		t := totals[r.Candidate]
		if t == nil {
			t = &total{providers: map[string]int{}}
			totals[r.Candidate] = t
		}
		t.runs++
		if r.failed() {
			t.failed++
		}
		t.elapsed = append(t.elapsed, r.ElapsedMS)
		for _, c := range r.Calls {
			t.calls++
			t.in += c.PromptTokens
			t.out += c.CompletionTokens
			t.cost += c.CostUSD
			if c.Provider != "" {
				t.providers[c.Provider]++
			}
		}
	}
	for _, c := range candidates {
		t := totals[c]
		if t == nil {
			continue
		}
		fmt.Fprintf(out, "%-10s %-20s %3d calls  %7d tokens in  %6d out  $%.4f", c.Route, c.Model, t.calls, t.in, t.out, t.cost)
		if live {
			slices.Sort(t.elapsed)
			fmt.Fprintf(out, "  %d of %d failed  median %dms", t.failed, t.runs, t.elapsed[len(t.elapsed)/2])
			if len(t.providers) > 0 {
				fmt.Fprintf(out, "  served by %v", t.providers)
			}
		}
		fmt.Fprintln(out)
	}
}

// save writes the full record and a page a person can read. Automatic checks
// cannot prove an answer is right.
func save(dir string, results []result, cases []trialCase) error {
	raw, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "results.json"), raw, 0o600); err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("# Text model trial\n\nEvery source is generated. " + textbench.ScreeningDisclaimer + ".\n")
	for _, tc := range cases {
		fmt.Fprintf(&b, "\n## %s\n\nRequest: %s\n\nExpected: %s\n", tc.pack.CaseCode, tc.pack.Prompt, tc.ref.RubricNotes)
		for _, r := range results {
			if r.Case != tc.pack.CaseCode {
				continue
			}
			verdict := "automatic checks passed"
			if r.failed() {
				verdict = "FAILED: " + strings.Join(append(r.Problems, r.Error), " ")
			}
			output, err := json.MarshalIndent(r.Output, "", "  ")
			if err != nil {
				return err
			}
			fmt.Fprintf(&b, "\n### %s %s, run %d: %s\n\n```json\n%s\n```\n", r.Candidate.Route, r.Candidate.Model, r.Repeat, verdict, output)
		}
	}
	return os.WriteFile(filepath.Join(dir, "review.md"), []byte(b.String()), 0o600)
}

// rehearsal stands in for both providers and never opens a connection. It
// answers well enough for the app to finish each flow, so the calls it counts
// are the ones a live run makes before any retry.
type rehearsal struct{}

var uuidPattern = regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`)

func (rehearsal) RoundTrip(req *http.Request) (*http.Response, error) {
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	// Assumed output sizes. About three bytes per token, because UUIDs and
	// markup take more tokens than plain English.
	content, tokens := "Rehearsal title", 15
	if id := uuidPattern.Find(raw); id != nil {
		content = fmt.Sprintf(`{"answer":"Rehearsal","citations":[%q],"summary":{"text":"Rehearsal","citations":[%q]}}`, id, id)
		if tokens = 200; bytes.Contains(raw, []byte("key_points")) {
			tokens = 1_000
		}
	}
	body, err := json.Marshal(map[string]any{
		"choices": []any{map[string]any{"message": map[string]string{"content": content}, "finish_reason": "stop"}},
		"usage":   map[string]int{"prompt_tokens": len(raw) / 3, "completion_tokens": tokens},
	})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
}
