package benchmark

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Attempt outcomes recorded in fixture outputs.
const (
	AttemptCompleted = "completed"
	AttemptFailed    = "failed"
	AttemptAmbiguous = "ambiguous"
)

// Run statuses in the report.
const (
	RunCompleted    = "completed"
	RunFailed       = "failed"
	RunAmbiguous    = "ambiguous"
	RunAbsent       = "absent"
	RunNotPermitted = "not_permitted"
	RunUnverified   = "unverified_model"
)

// AttemptOutput is one recorded attempt. For the fixture adapter it is read
// from outputs/<candidate>/<sample>/r<repeat>-a<attempt>.json.
type AttemptOutput struct {
	Status        string    `json:"status"`
	ErrorCategory string    `json:"error_category,omitempty"`
	ActualModel   string    `json:"actual_model"`
	ActualVersion string    `json:"actual_version"`
	ElapsedMs     *int64    `json:"elapsed_ms"`
	CostMicroUSD  *int64    `json:"cost_micro_usd"`
	Segments      []Segment `json:"segments"`
	Gaps          []Span    `json:"gaps"`
}

// AttemptFailure is one failed or ambiguous attempt.
type AttemptFailure struct {
	Attempt       int    `json:"attempt"`
	Category      string `json:"category"`
	ActualModel   string `json:"actual_model"`
	ActualVersion string `json:"actual_version"`
}

// RunResult is one (candidate, sample, repeat) run across its attempts.
type RunResult struct {
	Order         int              `json:"order"`
	Candidate     string           `json:"candidate"`
	Sample        string           `json:"sample"`
	Split         string           `json:"split"`
	Group         string           `json:"group"`
	Repeat        int              `json:"repeat"`
	Status        string           `json:"status"`
	FirstPass     bool             `json:"first_pass"`
	Attempts      int              `json:"attempts"`
	Failures      []AttemptFailure `json:"failures,omitempty"`
	ElapsedSec    *float64         `json:"elapsed_sec"`
	ExtraSec      float64          `json:"extra_processing_sec"`
	CostMicro     *int64           `json:"cost_micro_usd"`
	ActualModel   string           `json:"actual_model"`
	ActualVersion string           `json:"actual_version"`
	AudioHours    float64          `json:"audio_hours"`
	Score         *SampleScore     `json:"score,omitempty"`
	Flags         []string         `json:"flags,omitempty"`
}

// RunOptions controls an offline run.
type RunOptions struct {
	Split         string // dev, heldout or all
	UnsealHeldOut bool
	Clock         Clock
}

// Run executes an offline comparison. It refuses live manifests outright:
// this build has no provider adapters, so there is nothing a live run could
// legitimately call.
func Run(m *Manifest, opts RunOptions) (*Report, error) {
	if opts.Clock == nil {
		opts.Clock = SystemClock{}
	}
	if m.Mode != ModeOffline {
		return nil, fmt.Errorf("%w: live adapters are not part of this build", ErrNetworkDisabled)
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
	codes := m.SampleCodes(opts.Split)
	if _, err := m.VerifySamples(codes); err != nil {
		return nil, err
	}
	refs := map[string]Reference{}
	for _, code := range codes {
		s, _ := m.Sample(code)
		ref, err := LoadReference(m, s)
		if err != nil {
			return nil, err
		}
		refs[code] = ref
	}

	type planned struct {
		c      *Candidate
		s      *Sample
		repeat int
	}
	var plan []planned
	for i := range m.Candidates {
		c := &m.Candidates[i]
		if c.Adapter != AdapterFixture {
			continue
		}
		for _, code := range codes {
			s, _ := m.Sample(code)
			for r := 1; r <= m.Repeats; r++ {
				plan = append(plan, planned{c, s, r})
			}
		}
	}
	// Seeded shuffle: blind, randomized order that is identical on every
	// rerun of the same manifest.
	rng := rand.New(rand.NewSource(m.Seed))
	rng.Shuffle(len(plan), func(i, j int) { plan[i], plan[j] = plan[j], plan[i] })

	var runs []RunResult
	for order, p := range plan {
		rr, err := runFixture(m, p.c, p.s, p.repeat)
		if err != nil {
			return nil, err
		}
		rr.Order = order + 1
		if rr.Status == RunCompleted || rr.Status == RunUnverified {
			sc := ScoreSample(refs[p.s.Code], rr.hyp, p.c.Capabilities, m.Scoring)
			rr.Score = &sc
		}
		rr.hyp = Hypothesis{}
		runs = append(runs, rr.RunResult)
	}
	return buildReport(m, opts, codes, refs, runs), nil
}

type runWork struct {
	RunResult
	hyp Hypothesis
}

func runFixture(m *Manifest, c *Candidate, s *Sample, repeat int) (runWork, error) {
	rr := runWork{RunResult: RunResult{
		Candidate: c.ID, Sample: s.Code, Split: s.Split, Group: s.Group, Repeat: repeat,
		AudioHours: s.DurationSec / 3600,
	}}
	if !s.permits(c.ID) {
		rr.Status = RunNotPermitted
		rr.Flags = append(rr.Flags, "sample not approved for this destination; not run")
		return rr, nil
	}
	var cost int64
	costKnown := true
	timingKnown := true
	var total float64
	for attempt := 1; attempt <= m.MaxAttempts; attempt++ {
		path := filepath.Join(c.Outputs, s.Code, fmt.Sprintf("r%d-a%d.json", repeat, attempt))
		out, err := loadAttempt(m, path)
		if errors.Is(err, os.ErrNotExist) {
			if attempt == 1 {
				rr.Status = RunAbsent
				rr.Flags = append(rr.Flags, "no recorded output; not imputed")
			}
			break
		}
		if err != nil {
			return rr, fmt.Errorf("%w: %s attempt %d: %v", ErrManifestInvalid, c.ID, attempt, err)
		}
		rr.Attempts = attempt
		if out.CostMicroUSD == nil {
			costKnown = false
		} else {
			if *out.CostMicroUSD < 0 || *out.CostMicroUSD > math.MaxInt64-cost {
				return rr, ErrUnknownCost
			}
			cost += *out.CostMicroUSD
		}
		var elapsed float64
		if out.ElapsedMs != nil {
			if *out.ElapsedMs < 0 {
				return rr, fmt.Errorf("%w: negative elapsed time", ErrManifestInvalid)
			}
			elapsed = float64(*out.ElapsedMs) / 1000
		} else {
			timingKnown = false
			rr.Flags = append(rr.Flags, fmt.Sprintf("attempt %d timing absent", attempt))
		}
		total += elapsed
		rr.ActualModel, rr.ActualVersion = out.ActualModel, out.ActualVersion

		switch out.Status {
		case AttemptCompleted:
			switch {
			case out.ActualModel == "" || out.ActualVersion == "":
				rr.Status = RunUnverified
				rr.Flags = append(rr.Flags, "actual model not recorded; run unverifiable")
			case out.ActualModel != c.Model || out.ActualVersion != c.Version:
				rr.Status = RunFailed
				rr.Failures = append(rr.Failures, AttemptFailure{attempt, "model_substituted", out.ActualModel, out.ActualVersion})
				rr.Flags = append(rr.Flags, "provider reported a different model or version than pinned")
			default:
				rr.Status = RunCompleted
			}
			if rr.Status != RunFailed {
				rr.FirstPass = attempt == 1 && rr.Status == RunCompleted
				if timingKnown {
					rr.ElapsedSec = &total
				}
				rr.ExtraSec = total - elapsed
				rr.hyp = Hypothesis{Segments: out.Segments, Gaps: out.Gaps}
			}
		case AttemptFailed:
			rr.Status = RunFailed
			rr.Failures = append(rr.Failures, AttemptFailure{attempt, category(out.ErrorCategory), out.ActualModel, out.ActualVersion})
			continue
		case AttemptAmbiguous:
			// No automatic replay after an unknown outcome.
			rr.Status = RunAmbiguous
			rr.Failures = append(rr.Failures, AttemptFailure{attempt, "ambiguous:" + category(out.ErrorCategory), out.ActualModel, out.ActualVersion})
			rr.Flags = append(rr.Flags, "ambiguous outcome; not retried")
		default:
			return rr, fmt.Errorf("%w: %s attempt %d has status %q", ErrManifestInvalid, c.ID, attempt, out.Status)
		}
		break
	}
	if rr.Status == RunFailed || rr.Status == RunAmbiguous {
		rr.ExtraSec = total // all processing time was spent without a result
	}
	if rr.Attempts > 0 {
		if costKnown {
			rr.CostMicro = &cost
		} else {
			rr.Flags = append(rr.Flags, "cost unknown for at least one attempt")
		}
	}
	return rr, nil
}

func category(c string) string {
	if c == "" {
		return "unknown"
	}
	return c
}

// All fixture paths stay relative to the reviewed directory, including symlinks.
func (m *Manifest) readFile(path string) (data []byte, err error) {
	f, err := os.OpenInRoot(m.Dir, path)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	return io.ReadAll(f)
}

func loadAttempt(m *Manifest, path string) (AttemptOutput, error) {
	raw, err := m.readFile(path)
	if err != nil {
		return AttemptOutput{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if !json.Valid(raw) {
		return AttemptOutput{}, ErrManifestInvalid
	}
	var out AttemptOutput
	err = dec.Decode(&out)
	return out, err
}

// LoadReference reads a sample's checked reference and checks it belongs to
// that sample.
func LoadReference(m *Manifest, s *Sample) (Reference, error) {
	raw, err := m.readFile(s.Reference)
	if err != nil {
		return Reference{}, fmt.Errorf("%w: reference for %q unreadable: %w", ErrManifestInvalid, s.Code, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if DigestBytes(raw) != s.ReferenceSHA256 || !json.Valid(raw) {
		return Reference{}, fmt.Errorf("%w: reference differs from reviewed input for %s", ErrManifestInvalid, s.Code)
	}
	var ref Reference
	if err := dec.Decode(&ref); err != nil {
		return Reference{}, fmt.Errorf("%w: reference for %q: %v", ErrManifestInvalid, s.Code, err)
	}
	if len(ref.Excerpts) == 0 || ref.Checked && strings.TrimSpace(ref.CheckedBy) == "" {
		return Reference{}, fmt.Errorf("%w: missing reference excerpts or reviewer for %s", ErrManifestInvalid, s.Code)
	}
	if ref.Sample != s.Code || math.Abs(ref.DurationSec-s.DurationSec) > 0.5 {
		return Reference{}, fmt.Errorf("%w: reference does not match sample %q", ErrManifestInvalid, s.Code)
	}
	for i, ex := range ref.Excerpts {
		if ex.Start < 0 || ex.End <= ex.Start || ex.End > ref.DurationSec || !ex.Inaudible && len(normalize(ex.Text)) == 0 {
			return Reference{}, fmt.Errorf("%w: reference excerpt out of range for %q", ErrManifestInvalid, s.Code)
		}
		if ex.Inaudible {
			continue
		}
		// Each speaker's reference speech is counted once. Simultaneous
		// speech by different speakers is a valid overlap control.
		for _, other := range ref.Excerpts[:i] {
			if !other.Inaudible && strings.TrimSpace(other.Speaker) == strings.TrimSpace(ex.Speaker) && overlaps(ex.Start, ex.End, other.Start, other.End) > 0 {
				return Reference{}, fmt.Errorf("%w: overlapping audible excerpts for the same speaker in %q", ErrManifestInvalid, s.Code)
			}
		}
	}
	for _, span := range ref.Silence {
		if span.Start < 0 || span.End <= span.Start || span.End > ref.DurationSec {
			return Reference{}, fmt.Errorf("%w: invalid silence range for %q", ErrManifestInvalid, s.Code)
		}
	}
	for _, a := range ref.Anchors {
		if a.Time < 0 || a.Time > ref.DurationSec || len(normalize(a.Word)) == 0 {
			return Reference{}, fmt.Errorf("%w: invalid timing anchor for %q", ErrManifestInvalid, s.Code)
		}
	}
	for _, e := range ref.Entities {
		if len(normalize(e.Text)) == 0 {
			return Reference{}, fmt.Errorf("%w: empty entity text for %q", ErrManifestInvalid, s.Code)
		}
		for _, alias := range e.Aliases {
			if len(normalize(alias)) == 0 {
				return Reference{}, fmt.Errorf("%w: empty entity alias for %q", ErrManifestInvalid, s.Code)
			}
		}
	}
	for _, alias := range ref.FigureAliases {
		hasNum := false
		for _, t := range normalize(alias) {
			if isNumeric(t) {
				hasNum = true
				break
			}
		}
		if !hasNum {
			return Reference{}, fmt.Errorf("%w: figure alias %q has no numeric token for %q", ErrManifestInvalid, alias, s.Code)
		}
	}
	return ref, nil
}

// Inspection is a reference sample opened side by side with one run's output,
// for an operator to verify words, timing, recorded model and cost by eye.
// It is printed locally and never written to the report.
type Inspection struct {
	ReferenceChecked bool
	Evidence         string
	Candidate        string
	PinnedModel      string
	PinnedVersion    string
	Run              RunResult
	Excerpts         []InspectedExcerpt
	Anchors          []InspectedAnchor
}

// InspectedExcerpt pairs a reference excerpt with the hypothesis words in it.
type InspectedExcerpt struct {
	Start, End  float64
	Reference   string
	Hypothesis  string
	GapDeclared bool
	Inaudible   bool
}

// InspectedAnchor shows where a reference word landed.
type InspectedAnchor struct {
	Word      string
	RefTime   float64
	Found     bool
	Estimated float64
}

// Inspect opens one run for manual review. The held-out split stays sealed
// unless explicitly unsealed.
func Inspect(m *Manifest, candidate, sample string, repeat int, unseal bool) (*Inspection, error) {
	c, ok := m.Candidate(candidate)
	if !ok {
		return nil, fmt.Errorf("%w: unknown candidate %q", ErrManifestInvalid, candidate)
	}
	s, ok := m.Sample(sample)
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrSampleNotApproved, sample)
	}
	if s.Split == SplitHeldOut && !unseal {
		return nil, ErrHeldOutSealed
	}
	if _, err := m.VerifySamples([]string{sample}); err != nil {
		return nil, err
	}
	ref, err := LoadReference(m, s)
	if err != nil {
		return nil, err
	}
	ins := &Inspection{ReferenceChecked: ref.Checked, Evidence: m.Evidence, Candidate: c.ID, PinnedModel: c.Model, PinnedVersion: c.Version}
	if c.Adapter != AdapterFixture {
		ins.Run = RunResult{Candidate: c.ID, Sample: sample, Status: RunAbsent, Flags: []string{"route unavailable: " + c.UnavailableReason}}
		return ins, nil
	}
	rw, err := runFixture(m, c, s, repeat)
	if err != nil {
		return nil, err
	}
	ins.Run = rw.RunResult
	for _, ex := range ref.Excerpts {
		ie := InspectedExcerpt{Start: ex.Start, End: ex.End, Reference: ex.Text, Inaudible: ex.Inaudible}
		ie.Hypothesis = excerptHypothesisText(rw.hyp, ex)
		ie.GapDeclared = unionDuration(ex, append([]Span(nil), rw.hyp.Gaps...)) > 0
		ins.Excerpts = append(ins.Excerpts, ie)
	}
	for _, a := range ref.Anchors {
		ia := InspectedAnchor{Word: a.Word, RefTime: a.Time}
		best := nearestAnchor(rw.hyp, a)
		if !math.IsInf(best, 1) {
			ia.Found, ia.Estimated = true, best
		}
		ins.Anchors = append(ins.Anchors, ia)
	}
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
