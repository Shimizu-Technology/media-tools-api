package textbench

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"time"
)

// SyntheticLabel is printed on every synthetic text benchmark report.
const SyntheticLabel = "SYNTHETIC TEXT FIXTURES - not provider evidence; no production route recommendation"

// Report is the full offline text benchmark comparison.
type Report struct {
	Tool                string             `json:"tool"`
	Schema              int                `json:"schema"`
	Evidence            string             `json:"evidence"`
	EvidenceLabel       string             `json:"evidence_label"`
	ScreeningDisclaimer string             `json:"screening_disclaimer"`
	Mode                string             `json:"mode"`
	TrialID             string             `json:"trial_id"`
	ManifestRevision    int                `json:"manifest_revision"`
	ManifestDigest      string             `json:"manifest_digest"`
	GeneratedAt         time.Time          `json:"generated_at"`
	Seed                int64              `json:"seed"`
	Repeats             int                `json:"repeats"`
	MaxAttempts         int                `json:"max_attempts"`
	Weights             map[string]float64 `json:"weights"`
	Splits              []SplitReport      `json:"splits"`
	Runs                []RunResult        `json:"runs"`
}

// SplitReport summarizes one split (dev or heldout).
type SplitReport struct {
	Split          string             `json:"split"`
	Cases          int                `json:"cases"`
	Candidates     []CandidateSummary `json:"candidates"`
	Ranking        []string           `json:"ranking"`
	TieBreaks      []string           `json:"tie_breaks,omitempty"`
	Recommendation string             `json:"recommendation"`
}

// Latency summarizes end-to-end milliseconds over completed runs.
type Latency struct {
	N        int     `json:"n"`
	MedianMs float64 `json:"median_ms"`
	P90Ms    float64 `json:"p90_ms"`
	MaxMs    float64 `json:"max_ms"`
}

// CandidateSummary is one route's aggregate result on one split.
type CandidateSummary struct {
	ID                     string              `json:"id"`
	Role                   string              `json:"role"`
	Adapter                string              `json:"adapter"`
	Provider               string              `json:"provider"`
	Route                  string              `json:"route"`
	PinnedModel            string              `json:"pinned_model"`
	PinnedVersion          string              `json:"pinned_version"`
	ActualModels           []string            `json:"actual_models"`
	Available              bool                `json:"available"`
	UnavailableReason      string              `json:"unavailable_reason,omitempty"`
	Retention              RetentionCheck      `json:"retention_check"`
	RetentionPassed        bool                `json:"retention_passed"`
	Runs                   int                 `json:"runs"`
	FirstPass              int                 `json:"first_pass_completed"`
	Eventual               int                 `json:"eventual_completed"`
	Failed                 int                 `json:"failed"`
	Ambiguous              int                 `json:"ambiguous"`
	Absent                 int                 `json:"absent"`
	NotPermitted           int                 `json:"not_permitted"`
	Unverified             int                 `json:"unverified_model"`
	InputMismatches        int                 `json:"input_mismatches"`
	AbstentionsPending     int                 `json:"abstentions_pending_review"`
	AbstentionsCorrect     int                 `json:"abstentions_correct"`
	AbstentionsMissed      int                 `json:"abstentions_missed"`
	AbstentionsUnjustified int                 `json:"abstentions_unjustified"`
	HumanReviewsPassed     int                 `json:"human_reviews_passed"`
	HumanReviewsFailed     int                 `json:"human_reviews_failed"`
	HumanReviewsMissing    int                 `json:"human_reviews_missing"`
	HumanReviewComplete    bool                `json:"human_review_complete"`
	FailedAttempts         map[string]int      `json:"failed_attempts"`
	Latency                Latency             `json:"latency"`
	ExtraLowerBound        bool                `json:"extra_processing_is_lower_bound"`
	ExtraMs                float64             `json:"extra_processing_ms"`
	CostKnown              bool                `json:"cost_known"`
	TotalCostMicro         int64               `json:"total_cost_micro_usd"`
	CostPerCaseMicro       *float64            `json:"cost_per_completed_case_micro_usd"`
	Categories             map[string]*float64 `json:"categories"`
	Total                  float64             `json:"total"`
	Critical               []string            `json:"critical,omitempty"`
	Disqualified           []string            `json:"disqualified,omitempty"`
	Flags                  []string            `json:"flags,omitempty"`
	Eligible               bool                `json:"eligible"`
	Complete               bool                `json:"complete"`
}

func buildReport(m *Manifest, opts RunOptions, codes []string, refs map[string]Reference, runs []RunResult) *Report {
	r := &Report{
		Tool:                "mtbench-text",
		Schema:              1,
		Evidence:            m.Evidence,
		ScreeningDisclaimer: ScreeningDisclaimer,
		Mode:                m.Mode,
		TrialID:             m.TrialID,
		ManifestRevision:    m.Revision,
		ManifestDigest:      m.Digest,
		GeneratedAt:         opts.Clock.Now().UTC(),
		Seed:                m.Seed,
		Repeats:             m.Repeats,
		MaxAttempts:         m.MaxAttempts,
		Weights:             m.Scoring.Weights,
		Runs:                runs,
	}
	if m.Evidence == EvidenceSynthetic {
		r.EvidenceLabel = SyntheticLabel
	} else {
		r.EvidenceLabel = "OFFLINE REPLAY - provider origin and authorization require separate verification"
	}
	splits := []string{opts.Split}
	if opts.Split == "all" {
		splits = []string{SplitDev, SplitHeldOut}
	}
	for _, sp := range splits {
		var spCodes []string
		for _, code := range codes {
			if cs, _ := m.Case(code); cs.Split == sp {
				spCodes = append(spCodes, code)
			}
		}
		r.Splits = append(r.Splits, buildSplit(m, sp, spCodes, refs, runs))
	}
	return r
}

func buildSplit(m *Manifest, split string, codes []string, refs map[string]Reference, runs []RunResult) SplitReport {
	sr := SplitReport{Split: split, Cases: len(codes)}
	inSplit := map[string]bool{}
	allChecked := true
	for _, code := range codes {
		inSplit[code] = true
		allChecked = allChecked && refs[code].Checked
	}

	var sums []*CandidateSummary
	for i := range m.Candidates {
		c := &m.Candidates[i]
		retOK, retReasons := c.Retention.Passed(c.Route, c.Provider)
		cs := &CandidateSummary{
			ID:              c.ID,
			Role:            c.Role,
			Adapter:         c.Adapter,
			Provider:        c.Provider,
			Route:           c.Route,
			PinnedModel:     c.Model,
			PinnedVersion:   c.Version,
			Available:       c.Adapter == AdapterFixture,
			Retention:       c.Retention,
			RetentionPassed: retOK,
			FailedAttempts:  map[string]int{},
			Categories:      map[string]*float64{},
		}
		for _, reason := range retReasons {
			cs.Flags = append(cs.Flags, "retention check failed: "+reason)
		}
		if !cs.Available {
			cs.UnavailableReason = c.UnavailableReason
			if c.Adapter != AdapterUnavailable {
				cs.UnavailableReason = "live adapter not part of this build"
			}
			cs.Flags = append(cs.Flags, "route unavailable; no results")
			sums = append(sums, cs)
			continue
		}
		summarize(m, cs, inSplit, codes, refs, runs, allChecked)
		sums = append(sums, cs)
	}

	var cheapest *float64
	for _, cs := range sums {
		if cs.Eligible && cs.Complete && cs.CostPerCaseMicro != nil && (cheapest == nil || *cs.CostPerCaseMicro < *cheapest) {
			cheapest = cs.CostPerCaseMicro
		}
	}
	for _, cs := range sums {
		if !cs.Available {
			continue
		}
		var v float64
		switch {
		case cs.CostPerCaseMicro == nil:
			v = 0
		case *cs.CostPerCaseMicro == 0:
			v = 100
		case cheapest != nil:
			v = 100 * math.Min(1, (*cheapest)/(*cs.CostPerCaseMicro))
		}
		cs.Categories[CatCost] = &v
		cs.Total = weightedTotal(m.Scoring.Weights, cs.Categories)
	}

	var ranked []*CandidateSummary
	for _, cs := range sums {
		if cs.Eligible && cs.Complete {
			ranked = append(ranked, cs)
		}
	}
	sr.Ranking, sr.TieBreaks = rankCandidates(ranked, m.Scoring.TieMargin)
	for _, cs := range sums {
		sr.Candidates = append(sr.Candidates, *cs)
	}

	switch {
	case m.Evidence == EvidenceSynthetic:
		sr.Recommendation = "none: synthetic evidence is not provider evidence; authorized live evidence required before switching routes"
	default:
		// Replay files can be edited locally. The manifest alone cannot
		// establish that providers actually returned these answers.
		sr.Recommendation = "none: offline comparison only; verify authorized live evidence and all required cases before choosing a production route"
	}
	return sr
}

func summarize(m *Manifest, cs *CandidateSummary, inSplit map[string]bool, codes []string, refs map[string]Reference, runs []RunResult, allChecked bool) {
	perCase := map[string]map[string][]float64{}
	models := map[string]bool{}
	var latencies []float64
	costKnown := true
	crit, disq := map[string]bool{}, map[string]bool{}
	reviewedRuns := 0

	for _, run := range runs {
		if run.Candidate != cs.ID || !inSplit[run.CaseCode] {
			continue
		}
		cs.Runs++
		switch run.Status {
		case RunNotPermitted:
			cs.NotPermitted++
			continue
		case RunAbsent:
			cs.Absent++
		case RunInvalidSequence:
			cs.Failed++
			disq[run.CaseCode+": invalid_attempt_sequence"] = true
		case RunFailed:
			cs.Failed++
		case RunAmbiguous:
			cs.Ambiguous++
		case RunUnverified:
			cs.Unverified++
		case RunCompleted:
			cs.Eventual++
		}
		if run.InputMismatch || run.Status == RunInputMismatch {
			cs.InputMismatches++
			disq[run.CaseCode+": comparable_input_mismatch"] = true
		}
		if run.FirstPass {
			cs.FirstPass++
		}
		for _, f := range run.Failures {
			cs.FailedAttempts[f.Category]++
			if f.ActualModel != "" {
				models[f.ActualModel+"@"+f.ActualVersion] = true
			}
		}
		if run.ActualModel != "" {
			models[run.ActualModel+"@"+run.ActualVersion] = true
		}
		cs.ExtraMs += run.ExtraMs
		cs.ExtraLowerBound = cs.ExtraLowerBound || run.ExtraLowerBound
		if run.Score != nil && len(run.Score.ReviewPhrases) > 0 {
			cs.Flags = append(cs.Flags, fmt.Sprintf("%s repeat %d: check denial of flagged phrases in text show", run.CaseCode, run.Repeat))
		}
		if run.Score != nil && run.Score.ReviewFigure {
			cs.Flags = append(cs.Flags, fmt.Sprintf("%s repeat %d: verify the figure in the abstention reason", run.CaseCode, run.Repeat))
		}
		if run.Attempts > 0 {
			amount := run.CostMicro
			if amount == nil {
				costKnown = false
				amount = run.CostLowerBound
			}
			if amount != nil {
				if *amount > math.MaxInt64-cs.TotalCostMicro {
					costKnown = false
					cs.TotalCostMicro = math.MaxInt64
				} else {
					cs.TotalCostMicro += *amount
				}
			}
		}

		// A verdict applies only to the specific output the reviewer saw.
		reviewedRuns++
		switch {
		case run.HumanReview == nil:
			cs.HumanReviewsMissing++
		case run.HumanReview.Passed():
			cs.HumanReviewsPassed++
		default:
			cs.HumanReviewsFailed++
			disq[run.CaseCode+": human_review_failed"] = true
		}

		if perCase[run.CaseCode] == nil {
			perCase[run.CaseCode] = map[string][]float64{}
		}
		vals := perCase[run.CaseCode]
		if run.Score == nil || run.Status != RunCompleted {
			for _, cat := range AllCategories {
				if cat != CatCost {
					vals[cat] = append(vals[cat], 0)
				}
			}
			continue
		}
		if run.ElapsedMs != nil {
			latencies = append(latencies, *run.ElapsedMs)
		}
		sc := run.Score
		if sc.ExpectedAbstain {
			if sc.AbstentionPending {
				cs.AbstentionsPending++
			} else if sc.Abstained && sc.Categories[CatAbstention] == 100 {
				cs.AbstentionsCorrect++
			} else {
				cs.AbstentionsMissed++
			}
		} else if sc.Abstained {
			cs.AbstentionsUnjustified++
		}

		vals[CatCitations] = append(vals[CatCitations], sc.Categories[CatCitations])
		vals[CatFacts] = append(vals[CatFacts], sc.Categories[CatFacts])
		vals[CatAbstention] = append(vals[CatAbstention], sc.Categories[CatAbstention])
		rel := 50.0
		if run.FirstPass {
			rel = 100
		}
		vals[CatReliable] = append(vals[CatReliable], rel)
		latScore := 0.0
		if run.ElapsedMs != nil && *run.ElapsedMs > 0 {
			latScore = 100 * math.Min(1, m.Scoring.LatencyTargetMs / *run.ElapsedMs)
		}
		vals[CatLatency] = append(vals[CatLatency], latScore)

		for _, c := range sc.Critical {
			crit[run.CaseCode+": "+c] = true
		}
		for _, d := range sc.Disqualify {
			disq[run.CaseCode+": "+d] = true
		}
	}

	cs.HumanReviewComplete = reviewedRuns > 0 && reviewedRuns == cs.Runs && cs.HumanReviewsPassed == cs.Runs

	for _, cat := range AllCategories {
		if cat == CatCost {
			continue
		}
		var sum float64
		n := 0
		for _, code := range sortedCaseKeys(perCase) {
			if xs := perCase[code][cat]; len(xs) > 0 {
				sum += mean(xs)
				n++
			}
		}
		v := 0.0
		if n > 0 {
			v = sum / float64(n)
		}
		cs.Categories[cat] = &v
	}

	sort.Float64s(latencies)
	cs.Latency = Latency{N: len(latencies), MedianMs: median(latencies), P90Ms: percentile(latencies, 0.9)}
	if len(latencies) > 0 {
		cs.Latency.MaxMs = latencies[len(latencies)-1]
	}
	cs.CostKnown = costKnown && cs.Runs > cs.NotPermitted
	if cs.CostKnown && cs.Eventual > 0 {
		// Retain fractional microdollars through ranking. A rounded rate
		// can reverse the order of otherwise closely matched candidates.
		rate := float64(cs.TotalCostMicro) / float64(cs.Eventual)
		cs.CostPerCaseMicro = &rate
	}

	for k := range models {
		cs.ActualModels = append(cs.ActualModels, k)
	}
	sort.Strings(cs.ActualModels)
	cs.Critical = sortedBoolKeys(crit)
	cs.Disqualified = sortedBoolKeys(disq)

	if !cs.CostKnown {
		cs.Flags = append(cs.Flags, "cost unknown: incomplete run; cost scores zero")
	}
	if cs.Absent > 0 {
		cs.Flags = append(cs.Flags, fmt.Sprintf("planned runs with no recorded output: %d", cs.Absent))
	}
	if cs.Unverified > 0 {
		cs.Flags = append(cs.Flags, fmt.Sprintf("runs without a recorded actual model: %d", cs.Unverified))
	}
	if cs.InputMismatches > 0 {
		cs.Flags = append(cs.Flags, fmt.Sprintf("comparable input mismatches: %d", cs.InputMismatches))
	}
	if cs.NotPermitted > 0 {
		cs.Flags = append(cs.Flags, fmt.Sprintf("cases not approved for this route: %d (unmatched inputs)", cs.NotPermitted))
	}
	if !allChecked {
		cs.Flags = append(cs.Flags, "some references are not human-checked")
	}
	if !cs.HumanReviewComplete {
		cs.Flags = append(cs.Flags, fmt.Sprintf("human review incomplete (%d passed, %d failed, %d missing): automated screening does not prove factuality",
			cs.HumanReviewsPassed, cs.HumanReviewsFailed, cs.HumanReviewsMissing))
	}

	cs.Eligible = cs.RetentionPassed && len(cs.Critical) == 0 && len(cs.Disqualified) == 0 && cs.NotPermitted == 0 && cs.InputMismatches == 0
	cs.Complete = cs.CostKnown && cs.Runs > 0 && cs.Eventual == cs.Runs && len(latencies) == cs.Runs && allChecked && cs.HumanReviewComplete
}

func rankCandidates(candidates []*CandidateSummary, margin float64) (ranking []string, tieBreaks []string) {
	if len(candidates) == 0 {
		return nil, nil
	}
	remaining := append([]*CandidateSummary(nil), candidates...)
	sort.Slice(remaining, func(i, j int) bool {
		if remaining[i].Total != remaining[j].Total {
			return remaining[i].Total > remaining[j].Total
		}
		return tieBreakLess(remaining[i], remaining[j])
	})
	for len(remaining) > 0 {
		top := remaining[0].Total
		cut := 1
		for cut < len(remaining) && (remaining[cut].Total == top || top-remaining[cut].Total < margin) {
			cut++
		}
		group := append([]*CandidateSummary(nil), remaining[:cut]...)
		remaining = remaining[cut:]
		if len(group) > 1 {
			sort.Slice(group, func(i, j int) bool { return tieBreakLess(group[i], group[j]) })
			for i := 1; i < len(group); i++ {
				tieBreaks = append(tieBreaks, fmt.Sprintf("%s vs %s within %.1f points of %.1f; tie-break applied", group[i-1].ID, group[i].ID, margin, top))
			}
		}
		for _, cs := range group {
			ranking = append(ranking, cs.ID)
		}
	}
	return ranking, tieBreaks
}

func tieBreakLess(a, b *CandidateSummary) bool {
	if len(a.Critical) != len(b.Critical) {
		return len(a.Critical) < len(b.Critical)
	}
	ac, bc := val(a.Categories[CatCitations]), val(b.Categories[CatCitations])
	if ac != bc {
		return ac > bc
	}
	aa, ba := val(a.Categories[CatAbstention]), val(b.Categories[CatAbstention])
	if aa != ba {
		return aa > ba
	}
	if a.Latency.MedianMs != b.Latency.MedianMs {
		return a.Latency.MedianMs < b.Latency.MedianMs
	}
	if a.Total != b.Total {
		return a.Total > b.Total
	}
	return a.ID < b.ID
}

func weightedTotal(w map[string]float64, cats map[string]*float64) float64 {
	var total, weight float64
	for _, k := range AllCategories {
		weight += w[k]
		total += w[k] * val(cats[k])
	}
	if weight == 0 {
		return 0
	}
	return total / weight
}

func val(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func mean(xs []float64) float64 {
	var s float64
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

func sortedCaseKeys(m map[string]map[string][]float64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedBoolKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// FormatExtra shows when missing attempt timings make a sum incomplete.
func FormatExtra(ms float64, lowerBound bool) string {
	if lowerBound {
		return fmt.Sprintf("at least %.0fms (incomplete)", math.Floor(ms))
	}
	return fmt.Sprintf("%.0fms", ms)
}

func usd(micro float64) string { return fmt.Sprintf("$%.7f", micro/1e6) }

func orNone(xs []string) []string {
	if len(xs) == 0 {
		return []string{"none"}
	}
	return xs
}

// WriteText renders a compact human summary without printing raw source text.
func (r *Report) WriteText(dst io.Writer) error {
	w := bufio.NewWriter(dst)
	fmt.Fprintf(w, "%s\n", r.EvidenceLabel)
	fmt.Fprintf(w, "note: %s\n", r.ScreeningDisclaimer)
	fmt.Fprintf(w, "trial %s  manifest rev %d  %s\n", r.TrialID, r.ManifestRevision, r.ManifestDigest[:12])
	fmt.Fprintf(w, "seed %d  repeats %d  max attempts %d\n", r.Seed, r.Repeats, r.MaxAttempts)
	for _, sp := range r.Splits {
		fmt.Fprintf(w, "\n== split %s (%d cases) ==\n", sp.Split, sp.Cases)
		for _, c := range sp.Candidates {
			if !c.Available {
				fmt.Fprintf(w, "- %s [%s/%s]: UNAVAILABLE (%s)  retention_passed=%v\n",
					c.ID, c.Role, c.Route, c.UnavailableReason, c.RetentionPassed)
				for _, f := range c.Flags {
					fmt.Fprintf(w, "    flag %s\n", f)
				}
				continue
			}
			cost := "unknown"
			if c.CostPerCaseMicro != nil {
				cost = usd(*c.CostPerCaseMicro) + "/completed case"
			} else if !c.CostKnown {
				cost = "unknown (at least " + usd(float64(c.TotalCostMicro)) + " total)"
			} else {
				cost = usd(float64(c.TotalCostMicro)) + " total"
			}
			fmt.Fprintf(w, "- %s [%s/%s]  pinned %s@%s  actual %s  retention_passed=%v\n",
				c.ID, c.Role, c.Route, c.PinnedModel, c.PinnedVersion, strings.Join(orNone(c.ActualModels), ", "), c.RetentionPassed)
			fmt.Fprintf(w, "    total %.1f  eligible %v  complete %v  first-pass %d/%d  eventual %d/%d  failed %d  ambiguous %d  absent %d\n",
				c.Total, c.Eligible, c.Complete, c.FirstPass, c.Runs, c.Eventual, c.Runs, c.Failed, c.Ambiguous, c.Absent)
			fmt.Fprintf(w, "    abstention correct=%d missed=%d unjustified=%d pending=%d  human-review pass=%d fail=%d missing=%d\n",
				c.AbstentionsCorrect, c.AbstentionsMissed, c.AbstentionsUnjustified, c.AbstentionsPending, c.HumanReviewsPassed, c.HumanReviewsFailed, c.HumanReviewsMissing)
			fmt.Fprintf(w, "    latency n=%d median %.0fms p90 %.0fms max %.0fms  extra %s  cost %s\n",
				c.Latency.N, c.Latency.MedianMs, c.Latency.P90Ms, c.Latency.MaxMs, FormatExtra(c.ExtraMs, c.ExtraLowerBound), cost)
			var failures []string
			for cat, cnt := range c.FailedAttempts {
				failures = append(failures, fmt.Sprintf("%s=%d", cat, cnt))
			}
			if len(failures) > 0 {
				sort.Strings(failures)
				fmt.Fprintf(w, "    failed attempts %s\n", strings.Join(failures, ", "))
			}
			var cats []string
			for _, k := range AllCategories {
				if v, ok := c.Categories[k]; ok {
					cats = append(cats, fmt.Sprintf("%s %.1f", k, *v))
				}
			}
			fmt.Fprintf(w, "    %s\n", strings.Join(cats, "  "))
			for _, d := range c.Disqualified {
				fmt.Fprintf(w, "    DISQUALIFIED %s\n", d)
			}
			for _, cr := range c.Critical {
				fmt.Fprintf(w, "    critical %s\n", cr)
			}
			for _, f := range c.Flags {
				fmt.Fprintf(w, "    flag %s\n", f)
			}
		}
		fmt.Fprintf(w, "ranking: %s\n", strings.Join(orNone(sp.Ranking), " > "))
		for _, tb := range sp.TieBreaks {
			fmt.Fprintf(w, "  %s\n", tb)
		}
		fmt.Fprintf(w, "recommendation: %s\n", sp.Recommendation)
	}
	return w.Flush()
}
