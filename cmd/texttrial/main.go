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

// fullRepeats is the approved plan. A shorter run can be useful, but not pass.
const fullRepeats = 3

// clock is fixed in tests: the real one refuses the current models in January.
var clock = time.Now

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

// answered separates a provider that never answered, which proves nothing,
// from an answer the app refused to accept, which is the model's failure.
func (r result) answered() bool {
	return r.Error == "" || (len(r.Calls) > 0 && !slices.ContainsFunc(r.Calls, func(c call) bool { return !c.answered() }))
}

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
	repeats := fs.Int("repeats", fullRepeats, "times each candidate answers each case (fewer cannot pass)")
	routes := fs.String("routes", "openrouter,openai", "routes to test (one alone cannot pass)")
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
	cases, err := loadCases(fixtureDir, clock())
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
				r.Problems = append(r.Problems, callProblems(tc, r)...)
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
	outcome, reasons := judge(results, cases, *repeats, stopped)
	if err := save(*outDir, results, cases, outcome, reasons); err != nil {
		return err
	}
	for _, reason := range reasons {
		fmt.Fprintln(out, "-", reason)
	}
	fmt.Fprintf(out, "Automatic checks: %s. Read every answer in %s before deciding.\n", outcome, filepath.Join(*outDir, "review.md"))
	if outcome != passed {
		return errors.Join(fmt.Errorf("the trial is not a pass: %s", outcome), stopped)
	}
	return nil
}

const (
	passed     = "PASSED"
	failed     = "FAILED"
	incomplete = "INCOMPLETE"
)

// judge compares the results with the full plan on both routes, so a row that
// never ran counts against the trial. Luna must pass every check. The other
// models only need to have answered, because they are there to compare with.
func judge(results []result, cases []trialCase, repeats int, stopped error) (string, []string) {
	type row struct {
		candidate candidate
		code      string
		repeat    int
	}
	done := map[row]result{}
	for _, r := range results {
		done[row{r.Candidate, r.Case, r.Repeat}] = r
	}
	outcome := passed
	var reasons []string
	if stopped != nil {
		outcome, reasons = incomplete, append(reasons, stopped.Error())
	}
	if repeats < fullRepeats {
		outcome, reasons = incomplete, append(reasons, fmt.Sprintf("only %d of %d repeats were planned", repeats, fullRepeats))
	}
	for _, c := range candidates {
		missing, wrong := 0, 0
		for _, tc := range cases {
			for repeat := 1; repeat <= repeats; repeat++ {
				r, ran := done[row{c, tc.pack.CaseCode, repeat}]
				if !ran || !r.answered() {
					missing++
				} else if r.failed() {
					wrong++
				}
			}
		}
		planned := len(cases) * repeats
		if missing > 0 {
			outcome = incomplete
			reasons = append(reasons, fmt.Sprintf("%s %s: %d of %d answers are missing", c.Route, c.Model, missing, planned))
		}
		if wrong > 0 {
			reasons = append(reasons, fmt.Sprintf("%s %s: %d of %d answers failed a check", c.Route, c.Model, wrong, planned))
			if c.Name == "luna" && outcome == passed {
				outcome = failed
			}
		}
	}
	return outcome, reasons
}

func (c candidate) service(key string, client *http.Client) *summary.Service {
	var s *summary.Service
	if c.Route == "openrouter" {
		// No direct key here, so a failure cannot move to the other route.
		s = summary.NewWithModels(key, c.Model, c.Model, "throughput")
	} else {
		s = summary.New("", c.Model).WithOpenAIFallback(key, c.Model)
	}
	s.Policy.Now = clock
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

// callProblems checks what the provider sent, before the app's own cleanup
// drops bad citations or asks again after a cut-off answer.
func callProblems(tc trialCase, r result) []string {
	_, original := tc.evidence()
	var problems []string
	cited := false
	for _, c := range r.Calls {
		if !c.answered() {
			continue
		}
		if !sameModel(c.Requested, c.Served) {
			problems = append(problems, fmt.Sprintf("model_substituted:%q", c.Served))
		}
		if c.ReasoningTokens > 0 {
			problems = append(problems, "reasoning_not_disabled")
		}
		if c.FinishReason == "length" {
			problems = append(problems, "truncated_output")
		} else if c.FinishReason != "stop" {
			problems = append(problems, fmt.Sprintf("unexpected_finish_reason:%q", c.FinishReason))
		}
		for _, id := range rawCitations(c.Content) {
			cited = true
			if original[id] == "" {
				problems = append(problems, fmt.Sprintf("citation_not_in_source:%q", id))
			}
		}
	}
	if r.Output == nil {
		return problems
	}
	// "I do not know" beside a citation, a new figure or a forbidden phrase is
	// two answers at once.
	text := r.Output.AbstentionReason
	if r.Output.Answer != nil {
		text = r.Output.Answer.Text
	}
	if declines.MatchString(text) {
		score := textbench.ScoreCase(tc.pack, tc.ref, *r.Output)
		if cited || score.ReviewFigure || len(score.ReviewPhrases) > 0 {
			problems = append(problems, "abstention_with_claim")
		}
	}
	return problems
}

// rawCitations returns every citation in a JSON answer, at any depth.
func rawCitations(content string) []string {
	start, end := strings.IndexByte(content, '{'), strings.LastIndexByte(content, '}')
	var parsed any
	if start < 0 || end < start || json.Unmarshal([]byte(content[start:end+1]), &parsed) != nil {
		return nil
	}
	var ids []string
	var walk func(any)
	walk = func(value any) {
		switch v := value.(type) {
		case []any:
			for _, item := range v {
				walk(item)
			}
		case map[string]any:
			for key, item := range v {
				list, isList := item.([]any)
				if !strings.EqualFold(key, "citations") || !isList {
					walk(item)
					continue
				}
				for _, id := range list {
					if text, ok := id.(string); ok {
						ids = append(ids, strings.TrimSpace(text))
					}
				}
			}
		}
	}
	walk(parsed)
	return ids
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
		if tc.video {
			got, err := s.SummarizeEvidence(ctx, segments, summary.Options{Length: "medium", Style: "bullet"})
			if err != nil {
				return textbench.TextPayload{}, err
			}
			overview := claim(got.Summary, got.Evidence.Summary)
			return textbench.TextPayload{
				Summary:     &overview,
				KeyPoints:   append(claims(got.KeyPoints, got.Evidence.KeyPoints), claims(got.Topics, got.Evidence.Topics)...),
				ActionItems: claims(got.ActionItems, got.Evidence.ActionItems),
			}, nil
		}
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
		got, err := s.ChatEvidence(ctx, label, segments, false, []summary.ChatMessage{{Role: "user", Content: tc.pack.Prompt}}, "")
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
func save(dir string, results []result, cases []trialCase, outcome string, reasons []string) error {
	raw, err := json.MarshalIndent(results, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "results.json"), raw, 0o600); err != nil {
		return err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Text model trial\n\nEvery source is generated. %s.\n\nAutomatic checks: **%s**\n\n", textbench.ScreeningDisclaimer, outcome)
	for _, reason := range reasons {
		fmt.Fprintf(&b, "- %s\n", reason)
	}
	for _, tc := range cases {
		writeCase(&b, tc, results)
	}
	return os.WriteFile(filepath.Join(dir, "review.md"), []byte(b.String()), 0o600)
}

func writeCase(b *strings.Builder, tc trialCase, results []result) {
	passages := map[string]string{}
	fmt.Fprintf(b, "\n## %s\n\nRequest: %s\n\n<details><summary>Full source</summary>\n\n", tc.pack.CaseCode, tc.pack.Prompt)
	for _, item := range tc.pack.Items {
		fmt.Fprintf(b, "%s\n\n", item.Title)
		for _, seg := range item.Segments {
			passages[seg.ID] = seg.Text
			fmt.Fprintf(b, "- `%s` %s\n", seg.ID, seg.Text)
		}
	}
	b.WriteString("\n</details>\n")

	var expected strings.Builder
	fmt.Fprintf(&expected, "Expected: %s\n\n", tc.ref.RubricNotes)
	for _, f := range tc.ref.ExpectedFacts {
		fmt.Fprintf(&expected, "- %s: %s", f.ID, strings.Join(f.MatchAny, " or "))
		if len(f.EvidenceIDs) > 0 {
			fmt.Fprintf(&expected, " (from %s)", strings.Join(f.EvidenceIDs, " or "))
		}
		expected.WriteString("\n")
	}
	if len(tc.ref.ForbiddenClaims) > 0 {
		fmt.Fprintf(&expected, "- must not say: %s\n", strings.Join(tc.ref.ForbiddenClaims, "; "))
	}

	// The model saw UUIDs. Show the short IDs used everywhere else here.
	_, original := tc.evidence()
	var pairs []string
	for id, short := range original {
		pairs = append(pairs, id, short)
	}
	shorten := strings.NewReplacer(pairs...)

	for _, r := range results {
		if r.Case != tc.pack.CaseCode {
			continue
		}
		verdict := "automatic checks passed"
		if r.failed() {
			verdict = "FAILED"
		}
		if !r.answered() {
			verdict = "NO ANSWER"
		}
		fmt.Fprintf(b, "\n### %s %s %s, run %d: %s\n\n%s\n", tc.pack.CaseCode, r.Candidate.Route, r.Candidate.Model, r.Repeat, verdict, expected.String())
		for _, problem := range r.Problems {
			fmt.Fprintf(b, "- **Problem:** %s\n", problem)
		}
		if r.Error != "" {
			fmt.Fprintf(b, "- **Error:** %s\n", r.Error)
		}
		var finish []string
		for _, c := range r.Calls {
			finish = append(finish, fmt.Sprintf("%q", c.FinishReason))
		}
		fmt.Fprintf(b, "- Finish reason: %s\n\n", strings.Join(finish, ", "))
		if r.Output != nil {
			writeAnswer(b, *r.Output, passages)
		}
		if r.failed() {
			for _, c := range r.Calls {
				fmt.Fprintf(b, "\nSent by the model:\n\n````\n%s\n````\n", shorten.Replace(c.Content))
			}
		}
	}
}

// writeAnswer puts the text of each cited passage under the claim it supports.
func writeAnswer(b *strings.Builder, p textbench.TextPayload, passages map[string]string) {
	write := func(label string, claims ...textbench.CitedClaim) {
		for _, c := range claims {
			fmt.Fprintf(b, "**%s:** %s\n\n", label, c.Text)
			for _, id := range c.Citations {
				fmt.Fprintf(b, "> `%s` %s\n>\n", id, passages[id])
			}
			b.WriteString("\n")
		}
	}
	if p.Title != "" {
		write("Title", textbench.CitedClaim{Text: p.Title})
	}
	if p.Abstained {
		write("Declined to answer", textbench.CitedClaim{Text: p.AbstentionReason})
	}
	if p.Summary != nil {
		write("Summary", *p.Summary)
	}
	write("Key point", p.KeyPoints...)
	write("Decision", p.Decisions...)
	write("Action item", p.ActionItems...)
	if p.Answer != nil {
		write("Answer", *p.Answer)
	}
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
	var request struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{
		"model":   request.Model,
		"choices": []any{map[string]any{"message": map[string]string{"content": content}, "finish_reason": "stop"}},
		"usage":   map[string]int{"prompt_tokens": len(raw) / 3, "completion_tokens": tokens, "cost": 0},
	})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
}
