package textbench

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
)

// Attempt statuses in recorded fixture files.
const (
	AttemptCompleted = "completed"
	AttemptFailed    = "failed"
	AttemptAmbiguous = "ambiguous"
)

// Run statuses in the report.
const (
	RunCompleted       = "completed"
	RunFailed          = "failed"
	RunInvalidSequence = "invalid_attempt_sequence"
	RunAmbiguous       = "ambiguous"
	RunAbsent          = "absent"
	RunNotPermitted    = "not_permitted"
	RunUnverified      = "unverified_model"
	RunInputMismatch   = "input_mismatch"
)

// AttemptOutput is one recorded attempt for a (candidate, case, repeat, attempt).
// It is read from <candidate.Outputs>/<case_code>/r<repeat>-a<attempt>.json.
type AttemptOutput struct {
	digest           string
	Status           string       `json:"status"`
	ErrorCategory    string       `json:"error_category,omitempty"`
	SourceSHA256     string       `json:"source_sha256"`
	ActualModel      string       `json:"actual_model"`
	ActualVersion    string       `json:"actual_version"`
	ElapsedMs        *int64       `json:"elapsed_ms"`
	CostMicroUSD     *int64       `json:"cost_micro_usd"`
	PromptTokens     *int         `json:"prompt_tokens,omitempty"`
	CompletionTokens *int         `json:"completion_tokens,omitempty"`
	Output           *TextPayload `json:"output,omitempty"`
}

// AttemptFailure records one failed or ambiguous attempt.
type AttemptFailure struct {
	Attempt       int    `json:"attempt"`
	Category      string `json:"category"`
	ActualModel   string `json:"actual_model"`
	ActualVersion string `json:"actual_version"`
}

// RunResult is one (candidate, case, repeat) result across its attempts.
type RunResult struct {
	AttemptSHA256   string           `json:"attempt_sha256,omitempty"`
	Order           int              `json:"order"`
	Candidate       string           `json:"candidate"`
	CaseCode        string           `json:"case_code"`
	Task            string           `json:"task"`
	Split           string           `json:"split"`
	Group           string           `json:"group"`
	Repeat          int              `json:"repeat"`
	Status          string           `json:"status"`
	FirstPass       bool             `json:"first_pass"`
	Attempts        int              `json:"attempts"`
	Failures        []AttemptFailure `json:"failures,omitempty"`
	ElapsedMs       *float64         `json:"elapsed_ms"`
	ExtraLowerBound bool             `json:"extra_processing_is_lower_bound"`
	ExtraMs         float64          `json:"extra_processing_ms"`
	CostMicro       *int64           `json:"cost_micro_usd"`
	CostLowerBound  *int64           `json:"cost_lower_bound_micro_usd,omitempty"`
	InputMismatch   bool             `json:"input_mismatch,omitempty"`
	ActualModel     string           `json:"actual_model"`
	ActualVersion   string           `json:"actual_version"`
	Score           *CaseScore       `json:"score,omitempty"`
	HumanReview     *HumanReview     `json:"human_review,omitempty"`
	Flags           []string         `json:"flags,omitempty"`
}

// RunOptions controls an offline text benchmark run.
type RunOptions struct {
	Split         string // dev, heldout, or all
	UnsealHeldOut bool
	Clock         Clock
}

// Run executes an offline text route comparison. It refuses live manifests
// because this build contains no live text provider adapters.
func Run(m *Manifest, opts RunOptions) (*Report, error) {
	if opts.Clock == nil {
		opts.Clock = SystemClock{}
	}
	if m.Mode != ModeOffline {
		return nil, fmt.Errorf("%w: manifest mode is %q", ErrNetworkDisabled, m.Mode)
	}
	if err := m.Validate(opts.Clock.Now()); err != nil {
		return nil, err
	}
	switch opts.Split {
	case "":
		opts.Split = SplitDev
	case SplitDev:
	case SplitHeldOut, "all":
		if !opts.UnsealHeldOut {
			return nil, ErrHeldOutSealed
		}
	default:
		return nil, fmt.Errorf("%w: unknown split %q", ErrManifestInvalid, opts.Split)
	}
	if opts.Split != SplitDev {
		if err := m.VerifyCases(m.CaseCodes("all")); err != nil {
			return nil, err
		}
	}
	codes := m.CaseCodes(opts.Split)
	sources := map[string]SourcePack{}
	refs := map[string]Reference{}
	for _, code := range codes {
		cs, ok := m.Case(code)
		if !ok || !cs.Approved {
			return nil, fmt.Errorf("%w: %q", ErrCaseNotApproved, code)
		}
		sp, err := LoadSourcePack(m, cs)
		if err != nil {
			return nil, err
		}
		ref, err := LoadReference(m, cs)
		if err != nil {
			return nil, err
		}
		sources[code] = sp
		refs[code] = ref
	}

	type planned struct {
		c      *Candidate
		cs     *CaseSpec
		repeat int
	}
	var plan []planned
	for i := range m.Candidates {
		c := &m.Candidates[i]
		if c.Adapter != AdapterFixture {
			continue
		}
		for _, code := range codes {
			cs, _ := m.Case(code)
			for r := 1; r <= m.Repeats; r++ {
				plan = append(plan, planned{c: c, cs: cs, repeat: r})
			}
		}
	}
	rng := rand.New(rand.NewSource(m.Seed))
	rng.Shuffle(len(plan), func(i, j int) { plan[i], plan[j] = plan[j], plan[i] })

	var runs []RunResult
	for order, p := range plan {
		rw, err := runFixture(m, p.c, p.cs, p.repeat)
		if err != nil {
			return nil, err
		}
		rw.Order = order + 1
		if rw.Status == RunCompleted && rw.payload != nil {
			sc := ScoreCase(sources[p.cs.Code], refs[p.cs.Code], *rw.payload)
			rw.Score = &sc
		}
		hr, err := loadHumanReview(m, p.c, &rw.RunResult)
		if err != nil {
			return nil, err
		}
		rw.applyReview(hr)
		runs = append(runs, rw.RunResult)
	}
	return buildReport(m, opts, codes, refs, runs), nil
}

type runWork struct {
	RunResult
	payload *TextPayload
}

// Discover records before replaying them. Stopping at a missing attempt
// or at the first success can hide a later bill or a model substitution.
func recordedAttempts(m *Manifest, c *Candidate, cs *CaseSpec, repeat int) (numbers []int, err error) {
	dir, err := os.OpenInRoot(m.Dir, filepath.Join(c.Outputs, cs.Code))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	for _, name := range names {
		var r, a int
		if _, err := fmt.Sscanf(name, "r%d-a%d.json", &r, &a); err != nil || r < 1 || r > m.Repeats || a < 1 || name != fmt.Sprintf("r%d-a%d.json", r, a) {
			return nil, fmt.Errorf("%w: unexpected attempt file in %s/%s", ErrManifestInvalid, c.ID, cs.Code)
		}
		if r == repeat {
			numbers = append(numbers, a)
		}
	}
	sort.Ints(numbers)
	return numbers, nil
}

func runFixture(m *Manifest, c *Candidate, cs *CaseSpec, repeat int) (runWork, error) {
	rw := runWork{RunResult: RunResult{
		Candidate: c.ID,
		CaseCode:  cs.Code,
		Task:      cs.Task,
		Split:     cs.Split,
		Group:     cs.Group,
		Repeat:    repeat,
	}}
	numbers, err := recordedAttempts(m, c, cs, repeat)
	if err != nil {
		return rw, err
	}
	if !cs.permits(c.ID) {
		if len(numbers) > 0 {
			return rw, fmt.Errorf("%w: recorded output for unapproved %s/%s", ErrManifestInvalid, c.ID, cs.Code)
		}
		rw.Status = RunNotPermitted
		rw.Flags = append(rw.Flags, "case not approved for this route; not run")
		return rw, nil
	}
	var cost int64
	costKnown := true
	timingKnown := true
	var totalMs float64

	if len(numbers) == 0 {
		rw.Status = RunAbsent
		rw.Flags = append(rw.Flags, "no recorded output; not imputed")
		return rw, nil
	}
	terminal := false
	for i, attempt := range numbers {
		path := filepath.Join(c.Outputs, cs.Code, fmt.Sprintf("r%d-a%d.json", repeat, attempt))
		out, err := loadAttempt(m, path)
		if err != nil {
			return rw, fmt.Errorf("%w: %s/%s attempt %d: %v", ErrManifestInvalid, c.ID, cs.Code, attempt, err)
		}
		rw.Attempts++
		rw.AttemptSHA256 = out.digest

		if out.CostMicroUSD == nil {
			costKnown = false
		} else {
			if *out.CostMicroUSD < 0 || *out.CostMicroUSD > math.MaxInt64-cost {
				return rw, ErrUnknownCost
			}
			cost += *out.CostMicroUSD
		}
		var elapsed float64
		if out.ElapsedMs != nil {
			if *out.ElapsedMs < 0 {
				return rw, fmt.Errorf("%w: negative elapsed_ms", ErrManifestInvalid)
			}
			elapsed = float64(*out.ElapsedMs)
		} else {
			timingKnown = false
			rw.ExtraLowerBound = true
			rw.Flags = append(rw.Flags, fmt.Sprintf("attempt %d latency absent", attempt))
		}
		totalMs += elapsed
		rw.ActualModel, rw.ActualVersion = out.ActualModel, out.ActualVersion

		// Invalid sequences still contribute all recorded time and cost.
		// They cannot supply a scoreable response or reuse a prior review.
		rw.InputMismatch = rw.InputMismatch || out.SourceSHA256 != cs.SourceSHA256
		if terminal || attempt != i+1 || attempt > m.MaxAttempts {
			rw.Flags = append(rw.Flags, fmt.Sprintf("invalid attempt sequence at attempt %d", attempt))
			rw.Status = RunInvalidSequence
			rw.FirstPass = false
			rw.ElapsedMs = nil
			rw.payload = nil
			rw.Failures = append(rw.Failures, AttemptFailure{attempt, RunInvalidSequence, out.ActualModel, out.ActualVersion})
			terminal = true
			continue
		}
		terminal = true
		// Enforce comparable inputs: every recorded attempt must prove it ran
		// against the exact pinned source excerpt digest for this case.
		if rw.InputMismatch {
			rw.Status = RunInputMismatch
			rw.Failures = append(rw.Failures, AttemptFailure{attempt, "source_digest_mismatch", out.ActualModel, out.ActualVersion})
			rw.Flags = append(rw.Flags, "comparable input violation: recorded source_sha256 does not match pinned case input")
			continue
		}

		// A later successful retry must never conceal a reported model
		// substitution. A transport failure may have no model metadata.
		if (out.ActualModel != "" && out.ActualModel != c.Model) ||
			(out.ActualVersion != "" && out.ActualVersion != c.Version) {
			rw.Status = RunFailed
			rw.Failures = append(rw.Failures, AttemptFailure{attempt, "model_substituted", out.ActualModel, out.ActualVersion})
			rw.Flags = append(rw.Flags, "route reported a different model or version than pinned")
			continue
		}

		switch out.Status {
		case AttemptCompleted:
			switch {
			case out.ActualModel == "" || out.ActualVersion == "":
				rw.Status = RunUnverified
				rw.Flags = append(rw.Flags, "actual model or version not recorded; run unverifiable")
			case out.Output == nil:
				rw.Status = RunFailed
				rw.Failures = append(rw.Failures, AttemptFailure{attempt, "empty_output", out.ActualModel, out.ActualVersion})
				rw.Flags = append(rw.Flags, "completed attempt had no structured output payload")
			default:
				rw.Status = RunCompleted
				rw.FirstPass = attempt == 1
				if timingKnown {
					t := totalMs
					rw.ElapsedMs = &t
				}
				rw.ExtraMs = totalMs - elapsed
				rw.payload = out.Output
			}
		case AttemptFailed:
			terminal = false
			rw.Status = RunFailed
			rw.Failures = append(rw.Failures, AttemptFailure{attempt, fallbackCategory(out.ErrorCategory), out.ActualModel, out.ActualVersion})
			continue
		case AttemptAmbiguous:
			rw.Status = RunAmbiguous
			rw.Failures = append(rw.Failures, AttemptFailure{attempt, "ambiguous:" + fallbackCategory(out.ErrorCategory), out.ActualModel, out.ActualVersion})
			rw.Flags = append(rw.Flags, "ambiguous outcome; not retried")
		default:
			return rw, fmt.Errorf("%w: %s/%s attempt %d has status %q", ErrManifestInvalid, c.ID, cs.Code, attempt, out.Status)
		}
	}
	// With no verified successful output, every recorded attempt is extra work.
	if rw.Status != RunCompleted {
		rw.ExtraMs = totalMs
	}
	if costKnown {
		rw.CostMicro = &cost
	} else {
		// Preserve known bills without making a partial price comparable.
		rw.CostLowerBound = &cost
		rw.Flags = append(rw.Flags, "cost unknown for at least one attempt")
	}
	return rw, nil
}

// Inspection and the aggregate report must give the same credit. Lexical
// screening alone cannot establish whether the reason denies a claim.
func (rw *runWork) applyReview(hr *HumanReview) {
	rw.HumanReview = hr
	sc := rw.Score
	if sc == nil || !sc.ExpectedAbstain || !sc.Abstained || (hr != nil && hr.Passed()) {
		return
	}
	if hr == nil && sc.Categories[CatAbstention] == 100 {
		sc.AbstentionPending = true
	}
	sc.Categories[CatFacts] = 0
	sc.Categories[CatAbstention] = 0
	sc.Categories[CatCitations] = 0
}

func fallbackCategory(cat string) string {
	if cat == "" {
		return "unknown"
	}
	return cat
}

func loadAttempt(m *Manifest, rel string) (AttemptOutput, error) {
	raw, err := m.readFile(rel)
	if err != nil {
		return AttemptOutput{}, err
	}
	if !json.Valid(raw) {
		return AttemptOutput{}, ErrManifestInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var out AttemptOutput
	err = dec.Decode(&out)
	out.digest = DigestBytes(raw)
	return out, err
}

// Inspection is a side-by-side audit view of one case for manual review.
type Inspection struct {
	Provider      string
	Evidence      string
	Candidate     string
	Role          string
	Route         string
	PinnedModel   string
	PinnedVersion string
	Retention     RetentionCheck
	Case          CaseSpec
	Source        SourcePack
	Reference     Reference
	Run           RunResult
	Payload       *TextPayload
	ResolvedCites map[string]EvidenceSegment
}

// Inspect opens one (candidate, case, repeat) with its source excerpts,
// rubric expectations, recorded output, automated screening, and human review.
func Inspect(m *Manifest, candidateID, caseCode string, repeat int, unseal bool) (*Inspection, error) {
	if repeat < 1 || repeat > m.Repeats {
		return nil, fmt.Errorf("%w: repeat is outside the planned range", ErrManifestInvalid)
	}
	c, ok := m.Candidate(candidateID)
	if !ok {
		return nil, fmt.Errorf("%w: unknown candidate %q", ErrManifestInvalid, candidateID)
	}
	cs, ok := m.Case(caseCode)
	if !ok || !cs.Approved {
		return nil, fmt.Errorf("%w: %q", ErrCaseNotApproved, caseCode)
	}
	if cs.Split == SplitHeldOut {
		if !unseal {
			return nil, ErrHeldOutSealed
		}
		if err := m.VerifyCases(m.CaseCodes("all")); err != nil {
			return nil, err
		}
	}
	sp, err := LoadSourcePack(m, cs)
	if err != nil {
		return nil, err
	}
	ref, err := LoadReference(m, cs)
	if err != nil {
		return nil, err
	}
	ins := &Inspection{
		Evidence:      m.Evidence,
		Candidate:     c.ID,
		Role:          c.Role,
		Route:         c.Route,
		Provider:      c.Provider,
		PinnedModel:   c.Model,
		PinnedVersion: c.Version,
		Retention:     c.Retention,
		Case:          *cs,
		Source:        sp,
		Reference:     ref,
		ResolvedCites: map[string]EvidenceSegment{},
	}
	for _, it := range sp.Items {
		for _, seg := range it.Segments {
			ins.ResolvedCites[seg.ID] = seg
		}
	}
	if c.Adapter != AdapterFixture {
		ins.Run = RunResult{
			Candidate: c.ID,
			CaseCode:  cs.Code,
			Task:      cs.Task,
			Split:     cs.Split,
			Status:    RunAbsent,
			Flags:     []string{"route unavailable: " + c.UnavailableReason},
		}
		return ins, nil
	}
	rw, err := runFixture(m, c, cs, repeat)
	if err != nil {
		return nil, err
	}
	if rw.Status == RunCompleted && rw.payload != nil {
		sc := ScoreCase(sp, ref, *rw.payload)
		rw.Score = &sc
	}
	hr, err := loadHumanReview(m, c, &rw.RunResult)
	if err != nil {
		return nil, err
	}
	rw.applyReview(hr)
	ins.Run = rw.RunResult
	ins.Payload = rw.payload
	return ins, nil
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	return sorted[idx]
}

func median(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}
