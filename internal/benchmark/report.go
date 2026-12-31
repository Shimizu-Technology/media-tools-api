package benchmark

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"time"
)

// SyntheticLabel is printed on every synthetic report and summary line.
const SyntheticLabel = "SYNTHETIC FIXTURES - not provider evidence; no production recommendation"

// Report is the full comparison. Except for GeneratedAt it is a pure function
// of the manifest, fixtures and split, so reruns are byte-for-byte comparable.
type Report struct {
	Tool             string             `json:"tool"`
	Schema           int                `json:"schema"`
	Evidence         string             `json:"evidence"`
	EvidenceLabel    string             `json:"evidence_label"`
	Mode             string             `json:"mode"`
	TrialID          string             `json:"trial_id"`
	ManifestRevision int                `json:"manifest_revision"`
	ManifestDigest   string             `json:"manifest_digest"`
	GeneratedAt      time.Time          `json:"generated_at"`
	Seed             int64              `json:"seed"`
	Repeats          int                `json:"repeats"`
	MaxAttempts      int                `json:"max_attempts"`
	Weights          map[string]float64 `json:"weights"`
	Splits           []SplitReport      `json:"splits"`
	Runs             []RunResult        `json:"runs"`
}

// SplitReport keeps development and held-out results apart.
type SplitReport struct {
	Split          string             `json:"split"`
	Samples        int                `json:"samples"`
	Applicable     []string           `json:"applicable_categories"`
	Candidates     []CandidateSummary `json:"candidates"`
	Ranking        []string           `json:"ranking"`
	TieBreaks      []string           `json:"tie_breaks,omitempty"`
	Recommendation string             `json:"recommendation"`
}

// Timing summarizes acceptance-to-readable seconds over completed runs.
type Timing struct {
	N         int     `json:"n"`
	MedianSec float64 `json:"median_sec"`
	P90Sec    float64 `json:"p90_sec"`
	MaxSec    float64 `json:"max_sec"`
}

// CandidateSummary is one candidate on one split.
type CandidateSummary struct {
	ID                string              `json:"id"`
	Adapter           string              `json:"adapter"`
	Provider          string              `json:"provider"`
	PinnedModel       string              `json:"pinned_model"`
	PinnedVersion     string              `json:"pinned_version"`
	ActualModels      []string            `json:"actual_models"`
	Preprocess        string              `json:"preprocess"`
	Steps             int                 `json:"steps"`
	Available         bool                `json:"available"`
	UnavailableReason string              `json:"unavailable_reason,omitempty"`
	Runs              int                 `json:"runs"`
	FirstPass         int                 `json:"first_pass_completed"`
	Eventual          int                 `json:"eventual_completed"`
	Failed            int                 `json:"failed"`
	Ambiguous         int                 `json:"ambiguous"`
	Absent            int                 `json:"absent"`
	NotPermitted      int                 `json:"not_permitted"`
	Unverified        int                 `json:"unverified_model"`
	Duplicates        int                 `json:"duplicates"`
	FailedAttempts    map[string]int      `json:"failed_attempts"`
	Timing            Timing              `json:"timing"`
	ExtraSec          float64             `json:"extra_processing_sec"`
	CostKnown         bool                `json:"cost_known"`
	TotalCostMicro    int64               `json:"total_cost_micro_usd"`
	FinishedHours     float64             `json:"finished_audio_hours"`
	CostPerHourMicro  *int64              `json:"cost_per_finished_hour_micro_usd"`
	Categories        map[string]*float64 `json:"categories"`
	Total             float64             `json:"total"`
	Unsupported       []string            `json:"unsupported,omitempty"`
	Critical          []string            `json:"critical,omitempty"`
	Disqualified      []string            `json:"disqualified,omitempty"`
	Flags             []string            `json:"flags,omitempty"`
	Eligible          bool                `json:"eligible"`
	// Complete means every planned run was measured with a verified model and
	// known cost against checked references. Only complete candidates can be
	// put forward for review.
	Complete bool `json:"complete"`
}

func buildReport(m *Manifest, opts RunOptions, codes []string, refs map[string]Reference, runs []RunResult) *Report {
	r := &Report{
		Tool: "mtbench", Schema: 1, Evidence: m.Evidence, Mode: m.Mode, TrialID: m.TrialID,
		ManifestRevision: m.Revision, ManifestDigest: m.Digest, GeneratedAt: opts.Clock.Now().UTC(),
		Seed: m.Seed, Repeats: m.Repeats, MaxAttempts: m.MaxAttempts, Weights: m.Scoring.Weights, Runs: runs,
	}
	if m.Evidence == EvidenceSynthetic {
		r.EvidenceLabel = SyntheticLabel
	} else {
		r.EvidenceLabel = "LIVE - recorded provider responses"
	}
	splits := []string{opts.Split}
	if opts.Split == "all" {
		splits = []string{SplitDev, SplitHeldOut}
	}
	for _, sp := range splits {
		var spCodes []string
		for _, c := range codes {
			if s, _ := m.Sample(c); s.Split == sp {
				spCodes = append(spCodes, c)
			}
		}
		r.Splits = append(r.Splits, buildSplit(m, sp, spCodes, refs, runs))
	}
	return r
}

func applicable(cat string, ref Reference) bool {
	switch cat {
	case CatSpeakers:
		return ref.Speakers >= 2
	case CatTiming:
		return len(ref.Anchors) > 0
	}
	return true
}

func buildSplit(m *Manifest, split string, codes []string, refs map[string]Reference, runs []RunResult) SplitReport {
	sr := SplitReport{Split: split, Samples: len(codes)}
	for _, cat := range AllCategories {
		for _, c := range codes {
			if applicable(cat, refs[c]) {
				sr.Applicable = append(sr.Applicable, cat)
				break
			}
		}
	}
	inSplit := map[string]bool{}
	for _, c := range codes {
		inSplit[c] = true
	}
	allChecked := true
	for _, c := range codes {
		allChecked = allChecked && refs[c].Checked
	}

	var sums []*CandidateSummary
	for i := range m.Candidates {
		c := &m.Candidates[i]
		cs := &CandidateSummary{
			ID: c.ID, Adapter: c.Adapter, Provider: c.Provider, PinnedModel: c.Model, PinnedVersion: c.Version,
			Preprocess: c.Preprocess, Steps: len(c.Steps), FailedAttempts: map[string]int{},
			Categories: map[string]*float64{}, Available: c.Adapter == AdapterFixture,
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
		summarize(m, cs, inSplit, refs, runs, allChecked, sr.Applicable)
		sums = append(sums, cs)
	}

	// Cost is scored relative to the cheapest qualifying candidate: eligible
	// and complete, so an unverifiable or partly absent run cannot set the
	// reference price.
	var cheapest *int64
	for _, cs := range sums {
		if cs.Eligible && cs.Complete && cs.CostPerHourMicro != nil && (cheapest == nil || *cs.CostPerHourMicro < *cheapest) {
			cheapest = cs.CostPerHourMicro
		}
	}
	for _, cs := range sums {
		if !cs.Available {
			continue
		}
		var v float64
		switch {
		case cs.CostPerHourMicro == nil:
			v = 0
		case *cs.CostPerHourMicro == 0:
			v = 100
		case cheapest != nil:
			v = 100 * math.Min(1, float64(*cheapest)/float64(*cs.CostPerHourMicro))
		}
		cs.Categories[CatCost] = &v
		cs.Total = weightedTotal(m.Scoring.Weights, cs.Categories, sr.Applicable)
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
		sr.Recommendation = "none: synthetic evidence is not provider evidence"
	case split != SplitHeldOut:
		sr.Recommendation = "none: confirm finalists once on the held-out split"
	case !allChecked:
		sr.Recommendation = "none: reference excerpts are not all human-checked"
	default:
		sr.Recommendation = "none: no candidate is eligible and complete; keep sources recoverable and escalate"
		if len(sr.Ranking) > 0 {
			sr.Recommendation = "manual review required before any route decision; leading complete candidate: " + sr.Ranking[0]
		}
	}
	return sr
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
			sort.Slice(group, func(i, j int) bool {
				return tieBreakLess(group[i], group[j])
			})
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
	at, bt := val(a.Categories[CatTiming]), val(b.Categories[CatTiming])
	if at != bt {
		return at > bt
	}
	if a.Timing.MedianSec != b.Timing.MedianSec {
		return a.Timing.MedianSec < b.Timing.MedianSec
	}
	if a.Steps != b.Steps {
		return a.Steps < b.Steps
	}
	if a.Total != b.Total {
		return a.Total > b.Total
	}
	return a.ID < b.ID
}

func val(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func weightedTotal(w map[string]float64, cats map[string]*float64, applicableCats []string) float64 {
	var total, weight float64
	for _, k := range applicableCats {
		weight += w[k]
		total += w[k] * val(cats[k])
	}
	if weight == 0 {
		return 0
	}
	return total / weight
}

func summarize(m *Manifest, cs *CandidateSummary, inSplit map[string]bool, refs map[string]Reference, runs []RunResult, allChecked bool, applicableCats []string) {
	perSample := map[string]map[string][]float64{} // sample -> category -> values over repeats
	models := map[string]bool{}
	var elapsed []float64
	costKnown := true
	crit, disq := map[string]bool{}, map[string]bool{}
	unclear := map[string]bool{}
	for _, run := range runs {
		if run.Candidate != cs.ID || !inSplit[run.Sample] {
			continue
		}
		cs.Runs++
		ref := refs[run.Sample]
		switch run.Status {
		case RunNotPermitted:
			cs.NotPermitted++
			continue
		case RunAbsent:
			cs.Absent++
		case RunFailed:
			cs.Failed++
		case RunAmbiguous:
			cs.Ambiguous++
		case RunUnverified:
			// Not a verified completion, so not counted as eventual success.
			cs.Unverified++
		case RunCompleted:
			cs.Eventual++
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
		cs.ExtraSec += run.ExtraSec
		if run.Attempts > 0 {
			if run.CostMicro == nil {
				costKnown = false
			} else {
				if *run.CostMicro > math.MaxInt64-cs.TotalCostMicro {
					costKnown = false
				} else {
					cs.TotalCostMicro += *run.CostMicro
				}
			}
		}
		if perSample[run.Sample] == nil {
			perSample[run.Sample] = map[string][]float64{}
		}
		vals := perSample[run.Sample]
		if run.Score == nil || run.Status != RunCompleted {
			// A failed, absent, ambiguous or unverifiable required run scores
			// zero in every applicable category.
			for _, cat := range AllCategories {
				if cat != CatCost && applicable(cat, ref) {
					vals[cat] = append(vals[cat], 0)
				}
			}
			continue
		}
		cs.FinishedHours += run.AudioHours
		if run.ElapsedSec != nil {
			elapsed = append(elapsed, *run.ElapsedSec)
		}
		sc := run.Score
		cs.Duplicates += sc.Duplicates
		if sc.OverlapUnclear {
			unclear[run.Sample] = true
		}
		for _, cat := range []string{CatWords, CatEntities, CatSpeakers, CatTiming} {
			if v, ok := sc.Categories[cat]; ok && applicable(cat, ref) {
				vals[cat] = append(vals[cat], v)
			}
		}
		first := 0.0
		if run.FirstPass {
			first = 100
		}
		vals[CatReliable] = append(vals[CatReliable], (first+sc.Categories[CatReliable])/2)
		speed := 0.0
		if run.ElapsedSec != nil && *run.ElapsedSec > 0 {
			s, _ := m.Sample(run.Sample)
			speed = 100 * math.Min(1, m.Scoring.SpeedTarget(s.DurationSec) / *run.ElapsedSec)
		}
		vals[CatSpeed] = append(vals[CatSpeed], speed)
		for _, u := range sc.Unsupported {
			if !contains(cs.Unsupported, []string{u}) {
				cs.Unsupported = append(cs.Unsupported, u)
			}
		}
		for _, c := range sc.Critical {
			crit[run.Sample+": "+c] = true
		}
		for _, d := range sc.Disqualify {
			disq[run.Sample+": "+d] = true
		}
	}

	// Equal weight per recording: average repeats within a sample first.
	for _, cat := range applicableCats {
		if cat == CatCost {
			continue
		}
		var sum float64
		n := 0
		// Sorted order keeps float sums identical across reruns.
		for _, code := range sortedSampleKeys(perSample) {
			if xs := perSample[code][cat]; len(xs) > 0 {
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

	sort.Float64s(elapsed)
	cs.Timing = Timing{N: len(elapsed), MedianSec: median(elapsed), P90Sec: percentile(elapsed, 0.9)}
	if len(elapsed) > 0 {
		cs.Timing.MaxSec = elapsed[len(elapsed)-1]
	}
	cs.CostKnown = costKnown && cs.Runs > cs.NotPermitted
	if cs.CostKnown && cs.FinishedHours > 0 {
		rate := math.Round(float64(cs.TotalCostMicro) / cs.FinishedHours)
		if rate >= float64(math.MaxInt64) {
			cs.CostKnown = false
		} else {
			v := int64(rate)
			cs.CostPerHourMicro = &v
		}
	}
	for k := range models {
		cs.ActualModels = append(cs.ActualModels, k)
	}
	sort.Strings(cs.ActualModels)
	cs.Critical = sortedKeys(crit)
	cs.Disqualified = sortedKeys(disq)
	sort.Strings(cs.Unsupported)

	if !cs.CostKnown {
		cs.Flags = append(cs.Flags, "cost unknown: incomplete run; cost scores zero")
	}
	if cs.Absent > 0 {
		cs.Flags = append(cs.Flags, fmt.Sprintf("planned runs with no recorded output: %d", cs.Absent))
	}
	if cs.Unverified > 0 {
		cs.Flags = append(cs.Flags, fmt.Sprintf("runs without a recorded actual model: %d", cs.Unverified))
	}
	if cs.NotPermitted > 0 {
		cs.Flags = append(cs.Flags, fmt.Sprintf("samples not approved for this destination: %d", cs.NotPermitted))
	}
	if !allChecked {
		cs.Flags = append(cs.Flags, "some reference excerpts are not human-checked")
	}
	for _, u := range cs.Unsupported {
		cs.Flags = append(cs.Flags, "unsupported capability scored zero: "+u)
	}
	cs.Eligible = len(cs.Disqualified) == 0 && cs.NotPermitted == 0
	if cs.NotPermitted > 0 {
		cs.Flags = append(cs.Flags, "not eligible: unmatched inputs across candidates")
	}
	for _, sample := range sortedKeys(unclear) {
		cs.Flags = append(cs.Flags, sample+": overlapping speech requires manual review before ranking")
	}
	cs.Complete = len(unclear) == 0 && cs.CostKnown && cs.Runs > 0 && cs.Eventual == cs.Runs && len(elapsed) == cs.Runs && allChecked
}

func sortedSampleKeys(m map[string]map[string][]float64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func mean(xs []float64) float64 {
	var s float64
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func usd(micro int64) string { return fmt.Sprintf("$%.4f", float64(micro)/1e6) }

// WriteText renders a compact human summary. It never prints transcript text.
func (r *Report) WriteText(dst io.Writer) error {
	w := bufio.NewWriter(dst)
	fmt.Fprintf(w, "%s\n", r.EvidenceLabel)
	fmt.Fprintf(w, "trial %s  manifest rev %d  %s\n", r.TrialID, r.ManifestRevision, r.ManifestDigest[:12])
	fmt.Fprintf(w, "seed %d  repeats %d  max attempts %d\n", r.Seed, r.Repeats, r.MaxAttempts)
	for _, sp := range r.Splits {
		fmt.Fprintf(w, "\n== split %s (%d samples) ==\n", sp.Split, sp.Samples)
		for _, c := range sp.Candidates {
			if !c.Available {
				fmt.Fprintf(w, "- %s: UNAVAILABLE (%s)\n", c.ID, c.UnavailableReason)
				continue
			}
			cost := "unknown"
			if c.CostPerHourMicro != nil {
				cost = usd(*c.CostPerHourMicro) + "/finished hour"
			}
			fmt.Fprintf(w, "- %s  pinned %s@%s  actual %s\n", c.ID, c.PinnedModel, c.PinnedVersion, strings.Join(orNone(c.ActualModels), ", "))
			fmt.Fprintf(w, "    total %.1f  eligible %v  complete %v  first-pass %d/%d  eventual %d/%d  failed %d  ambiguous %d  absent %d  duplicates %d\n",
				c.Total, c.Eligible, c.Complete, c.FirstPass, c.Runs, c.Eventual, c.Runs, c.Failed, c.Ambiguous, c.Absent, c.Duplicates)
			fmt.Fprintf(w, "    timing n=%d median %.1fs p90 %.1fs max %.1fs  extra %.1fs  cost %s\n",
				c.Timing.N, c.Timing.MedianSec, c.Timing.P90Sec, c.Timing.MaxSec, c.ExtraSec, cost)
			var failures []string
			for category, count := range c.FailedAttempts {
				failures = append(failures, fmt.Sprintf("%s=%d", category, count))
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
			for _, f := range c.Disqualified {
				fmt.Fprintf(w, "    DISQUALIFIED %s\n", f)
			}
			for _, f := range c.Critical {
				fmt.Fprintf(w, "    critical %s\n", f)
			}
			for _, f := range c.Flags {
				fmt.Fprintf(w, "    flag %s\n", f)
			}
		}
		fmt.Fprintf(w, "ranking: %s\n", strings.Join(orNone(sp.Ranking), " > "))
		for _, t := range sp.TieBreaks {
			fmt.Fprintf(w, "  %s\n", t)
		}
		fmt.Fprintf(w, "recommendation: %s\n", sp.Recommendation)
	}
	return w.Flush()
}

func orNone(xs []string) []string {
	if len(xs) == 0 {
		return []string{"none"}
	}
	return xs
}
