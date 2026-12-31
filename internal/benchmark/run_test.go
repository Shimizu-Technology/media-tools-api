package benchmark

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fixtureDir = "testdata/synthetic"

func fixturePin(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(fixtureDir, "manifest.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(raw))
}

func loadFixture(t *testing.T) *Manifest {
	t.Helper()
	m, err := LoadManifest(filepath.Join(fixtureDir, "manifest.json"), fixturePin(t), newFakeClock().Now())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// copyFixture copies the synthetic fixture so a test can modify it.
func copyFixture(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	err := filepath.Walk(fixtureDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(fixtureDir, p)
		if err != nil {
			return err
		}
		if info.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

func TestFixtureManifestPinIsCurrent(t *testing.T) {
	d, _, err := DigestFile(filepath.Join(fixtureDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if d != fixturePin(t) {
		t.Fatalf("manifest.sha256 is stale; rerun gen.go (have %s)", d)
	}
}

func candidate(t *testing.T, sr SplitReport, id string) CandidateSummary {
	t.Helper()
	for _, c := range sr.Candidates {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("candidate %s missing", id)
	return CandidateSummary{}
}

func TestSyntheticRunReportsEverythingTheTicketNeeds(t *testing.T) {
	clock := newFakeClock()
	rep, err := Run(loadFixture(t), RunOptions{Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Evidence != EvidenceSynthetic || rep.EvidenceLabel != SyntheticLabel {
		t.Fatalf("synthetic evidence must be labeled: %q", rep.EvidenceLabel)
	}
	if len(rep.Splits) != 1 || rep.Splits[0].Split != SplitDev {
		t.Fatalf("default run must be the dev split only: %+v", rep.Splits)
	}
	dev := rep.Splits[0]
	if !strings.HasPrefix(dev.Recommendation, "none: synthetic") {
		t.Fatalf("synthetic evidence must never recommend: %q", dev.Recommendation)
	}
	for _, r := range rep.Runs {
		if r.Split != SplitDev {
			t.Fatalf("held-out sample %s scored without unsealing", r.Sample)
		}
	}

	precise := candidate(t, dev, "cand-precise")
	if precise.FirstPass != 3 || precise.Eventual != 4 || precise.FailedAttempts["rate_limited"] != 1 {
		t.Fatalf("first-pass and eventual outcomes must be separate: %+v", precise)
	}
	if precise.ActualModels[0] != "synthetic-speech-large@2026-11-01" || !precise.Complete {
		t.Fatalf("actual model not reported: %+v", precise.ActualModels)
	}
	// Cost per finished hour includes the failed attempt: dev audio is
	// 45 s + 30 min + 60 min + 5 min, costed per started minute at 6,000
	// micro-USD, plus a quarter-cost failed C1 attempt.
	wantCost := int64(1+30+60+5)*6000 + 60*6000/4
	hours := (45.0 + 1800 + 3600 + 300) / 3600
	if precise.TotalCostMicro != wantCost || *precise.CostPerHourMicro != int64(float64(wantCost)/hours+0.5) {
		t.Fatalf("cost %d per hour %d", precise.TotalCostMicro, *precise.CostPerHourMicro)
	}
	if precise.Timing.MaxSec != 120 || precise.ExtraSec <= 0 || precise.Timing.N != 4 || precise.Timing.MedianSec <= 0 {
		t.Fatalf("timing %+v extra %v", precise.Timing, precise.ExtraSec)
	}

	fast := candidate(t, dev, "cand-fast")
	if !contains(fast.Unsupported, []string{CatSpeakers}) || *fast.Categories[CatSpeakers] != 0 {
		t.Fatalf("unsupported speakers must score zero and be flagged: %+v", fast)
	}
	if fast.Eligible || !contains(fast.Critical, []string{"C1: unsupported figure 1800"}) {
		t.Fatalf("fabricated amount must be critical: %v", fast.Critical)
	}

	flawed := candidate(t, dev, "cand-flawed")
	if flawed.Eligible || len(flawed.Disqualified) == 0 || flawed.CostKnown || flawed.CostPerHourMicro != nil {
		t.Fatalf("hidden omission must disqualify and unknown cost must stay unknown: %+v", flawed)
	}

	pending := candidate(t, dev, "cand-live-pending")
	if pending.Available || pending.UnavailableReason == "" || len(pending.Categories) != 0 {
		t.Fatalf("unavailable route must be explicit with no scores: %+v", pending)
	}
	if strings.Join(dev.Ranking, ",") != "cand-precise" {
		t.Fatalf("ranking %v", dev.Ranking)
	}
}

func TestSyntheticRunIsRepeatable(t *testing.T) {
	clock := newFakeClock()
	render := func() []byte {
		rep, err := Run(loadFixture(t), RunOptions{Split: "all", UnsealHeldOut: true, Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		b, setupErr := json.Marshal(rep)
		if setupErr != nil {
			t.Fatal(setupErr)
		}
		return b
	}
	a, b := render(), render()
	if !bytes.Equal(a, b) {
		t.Fatal("two runs of the same manifest differ")
	}
}

func TestHeldOutIsSealedAndSeparate(t *testing.T) {
	m := loadFixture(t)
	clock := newFakeClock()
	for _, split := range []string{SplitHeldOut, "all"} {
		if _, err := Run(m, RunOptions{Split: split, Clock: clock}); !errors.Is(err, ErrHeldOutSealed) {
			t.Fatalf("%s: %v", split, err)
		}
	}
	if _, err := Inspect(m, "cand-precise", "A2", 1, false); !errors.Is(err, ErrHeldOutSealed) {
		t.Fatalf("inspect held-out: %v", err)
	}
	rep, err := Run(m, RunOptions{Split: "all", UnsealHeldOut: true, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Splits) != 2 || rep.Splits[1].Split != SplitHeldOut || rep.Splits[1].Samples != 4 {
		t.Fatalf("splits %+v", rep.Splits)
	}
	held := rep.Splits[1]
	fast := candidate(t, held, "cand-fast")
	if fast.Ambiguous != 1 || fast.FailedAttempts["ambiguous:timeout"] != 1 || fast.Eventual != 3 {
		t.Fatalf("ambiguous held-out run must be reported, not retried: %+v", fast)
	}
	flawed := candidate(t, held, "cand-flawed")
	precise := candidate(t, held, "cand-precise")
	if flawed.Unverified != 1 || flawed.Complete || flawed.Eventual != 3 {
		t.Fatalf("missing actual model must be flagged unverifiable: %+v", flawed)
	}
	// An ambiguous or unverified candidate cannot set the cost reference.
	if fast.Complete || !precise.Complete || *precise.Categories[CatCost] != 100 {
		t.Fatalf("cost baseline must be the complete candidate, got %v", *precise.Categories[CatCost])
	}
	if held.Recommendation == "" || !strings.HasPrefix(held.Recommendation, "none") {
		t.Fatalf("recommendation %q", held.Recommendation)
	}
}

func TestRunFailsClosedOnInputs(t *testing.T) {
	clock := newFakeClock()

	t.Run("modified sample bytes", func(t *testing.T) {
		dir := copyFixture(t)
		if err := os.WriteFile(filepath.Join(dir, "samples", "a1.bin"), []byte("tampered"), 0o644); err != nil {
			t.Fatal(err)
		}
		m, err := LoadManifest(filepath.Join(dir, "manifest.json"), fixturePin(t), clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Run(m, RunOptions{Clock: clock}); !errors.Is(err, ErrSampleFingerprint) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("edited manifest no longer matches pin", func(t *testing.T) {
		dir := copyFixture(t)
		path := filepath.Join(dir, "manifest.json")
		raw, setupErr := os.ReadFile(path)
		if setupErr != nil {
			t.Fatal(setupErr)
		}
		if err := os.WriteFile(path, bytes.Replace(raw, []byte(`"approved": true`), []byte(`"approved": false`), 1), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadManifest(path, fixturePin(t), clock.Now()); !errors.Is(err, ErrManifestPin) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("unapproved sample", func(t *testing.T) {
		m := loadFixture(t)
		m.Samples[0].Approved = false
		if _, err := Run(m, RunOptions{Clock: clock}); !errors.Is(err, ErrSampleNotApproved) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("live manifest", func(t *testing.T) {
		m := liveManifest(t, clock, nil)
		if _, err := Run(m, RunOptions{Clock: clock}); !errors.Is(err, ErrNetworkDisabled) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("expired", func(t *testing.T) {
		m := loadFixture(t)
		later := &fakeClock{t: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)}
		if _, err := Run(m, RunOptions{Clock: later}); !errors.Is(err, ErrManifestExpired) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("destination not approved is reported, not run", func(t *testing.T) {
		m := loadFixture(t)
		for i := range m.Samples {
			if m.Samples[i].Code == "A1" {
				m.Samples[i].Destinations = []string{"cand-precise"}
			}
		}
		rep, err := Run(m, RunOptions{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		fast := candidate(t, rep.Splits[0], "cand-fast")
		if fast.NotPermitted != 1 || fast.Eligible {
			t.Fatalf("unmatched inputs must make a candidate ineligible: %+v", fast)
		}
	})

	t.Run("absent output is not imputed", func(t *testing.T) {
		dir := copyFixture(t)
		os.Remove(filepath.Join(dir, "outputs", "cand-precise", "D1", "r1-a1.json"))
		m, err := LoadManifest(filepath.Join(dir, "manifest.json"), fixturePin(t), clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		rep, err := Run(m, RunOptions{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		p := candidate(t, rep.Splits[0], "cand-precise")
		if p.Absent != 1 || p.Complete || p.Eventual != 3 {
			t.Fatalf("absent run: %+v", p)
		}
	})

	t.Run("model substitution fails the run", func(t *testing.T) {
		dir := copyFixture(t)
		path := filepath.Join(dir, "outputs", "cand-fast", "A1", "r1-a1.json")
		raw, setupErr := os.ReadFile(path)
		if setupErr != nil {
			t.Fatal(setupErr)
		}
		if err := os.WriteFile(path, bytes.Replace(raw, []byte("synthetic-speech-small"), []byte("synthetic-speech-newer"), 1), 0o644); err != nil {
			t.Fatal(err)
		}
		m, setupErr := LoadManifest(filepath.Join(dir, "manifest.json"), fixturePin(t), clock.Now())
		if setupErr != nil {
			t.Fatal(setupErr)
		}
		rep, err := Run(m, RunOptions{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		f := candidate(t, rep.Splits[0], "cand-fast")
		if f.Failed != 1 || f.FailedAttempts["model_substituted"] != 1 {
			t.Fatalf("silent upgrade must fail the run: %+v", f)
		}
	})
}

func TestInspectShowsWordsTimingModelAndCost(t *testing.T) {
	ins, err := Inspect(loadFixture(t), "cand-fast", "C1", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if ins.Run.ActualModel != "synthetic-speech-small" || ins.Run.CostMicro == nil || ins.Run.ElapsedSec == nil {
		t.Fatalf("run %+v", ins.Run)
	}
	if len(ins.Excerpts) != 4 || !strings.Contains(ins.Excerpts[2].Hypothesis, "1,800") || !strings.Contains(ins.Excerpts[2].Reference, "1,500") {
		t.Fatalf("excerpts %+v", ins.Excerpts)
	}
	for _, a := range ins.Anchors {
		if !a.Found {
			t.Fatalf("anchor %+v not found", a)
		}
	}
	ins, err = Inspect(loadFixture(t), "cand-live-pending", "C1", 1, false)
	if err != nil || ins.Run.Status != RunAbsent || !strings.Contains(ins.Run.Flags[0], "unavailable") {
		t.Fatalf("unavailable route must be explicit: %+v %v", ins, err)
	}
}

func TestManifestValidation(t *testing.T) {
	clock := newFakeClock()
	cases := map[string]func(map[string]any){
		"unknown field":  func(d map[string]any) { d["allow_everything"] = true },
		"synthetic live": func(d map[string]any) { d["evidence"] = "synthetic" },
		"weights":        func(d map[string]any) { d["scoring"].(map[string]any)["weights"].(map[string]float64)["cost"] = 50 },
		"escaping path":  func(d map[string]any) { d["samples"].([]map[string]any)[0]["path"] = "../secret.m4a" },
		"absolute path":  func(d map[string]any) { d["samples"].([]map[string]any)[0]["reference"] = "/etc/hosts" },
		"no held-out":    func(d map[string]any) { d["samples"] = d["samples"].([]map[string]any)[:1] },
		"bad host": func(d map[string]any) {
			d["candidates"].([]map[string]any)[0]["steps"].([]map[string]any)[0]["host"] = "https://x.test/path"
		},
		"live without cap":      func(d map[string]any) { d["budget"].(map[string]any)["cap_micro_usd"] = 0 },
		"unknown destination":   func(d map[string]any) { d["samples"].([]map[string]any)[0]["destinations"] = []string{"ghost"} },
		"text route":            func(d map[string]any) { d["candidates"].([]map[string]any)[0]["kind"] = "text" },
		"duplicate sample code": func(d map[string]any) { d["samples"].([]map[string]any)[1]["code"] = "S1" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			path := writeLiveManifest(t, clock, mutate)
			if _, err := LoadManifest(path, mustDigest(t, path), clock.Now()); !errors.Is(err, ErrManifestInvalid) {
				t.Fatalf("got %v", err)
			}
		})
	}
	path := writeLiveManifest(t, clock, nil)
	if _, err := LoadManifest(path, "", clock.Now()); !errors.Is(err, ErrManifestPin) {
		t.Fatalf("missing pin: %v", err)
	}
}

func TestReferenceIntegrityAndHeldOutSeparation(t *testing.T) {
	dir := copyFixture(t)
	m, err := LoadManifest(filepath.Join(dir, "manifest.json"), fixturePin(t), newFakeClock().Now())
	if err != nil {
		t.Fatal(err)
	}
	sample := &m.Samples[0]
	raw, err := os.ReadFile(m.Resolve(sample.Reference))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.Resolve(sample.Reference), append(raw, ' '), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadReference(m, sample); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("changed reference accepted: %v", err)
	}
	var ref Reference
	if err := json.Unmarshal(raw, &ref); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*Reference){
		func(r *Reference) { r.CheckedBy = "" },
		func(r *Reference) { r.Excerpts = nil },
	} {
		invalid := ref
		mutate(&invalid)
		changed, err := json.Marshal(invalid)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(m.Resolve(sample.Reference), changed, 0600); err != nil {
			t.Fatal(err)
		}
		sample.ReferenceSHA256 = DigestBytes(changed)
		if _, err := LoadReference(m, sample); !errors.Is(err, ErrManifestInvalid) {
			t.Fatalf("empty review accepted: %v", err)
		}
	}
	for i := range m.Samples {
		if m.Samples[i].Split != sample.Split {
			m.Samples[i].SHA256 = sample.SHA256
			if err := m.Validate(newFakeClock().Now()); !errors.Is(err, ErrManifestInvalid) {
				t.Fatalf("duplicate across splits accepted: %v", err)
			}
			return
		}
	}
	t.Fatal("fixture has no held-out source")
}

func TestRankCandidatesDeterministicAcrossPermutations(t *testing.T) {
	mk := func(id string, total float64, critCount int) *CandidateSummary {
		crit := make([]string, critCount)
		for i := range crit {
			crit[i] = "c"
		}
		timing := 100.0
		return &CandidateSummary{
			ID:         id,
			Total:      total,
			Critical:   crit,
			Categories: map[string]*float64{CatTiming: &timing},
			Timing:     Timing{MedianSec: 10},
			Steps:      1,
		}
	}
	a := mk("cand-a", 90.0, 2)
	b := mk("cand-b", 88.5, 1)
	c := mk("cand-c", 87.0, 0)

	perms := [][]*CandidateSummary{
		{a, b, c}, {a, c, b}, {b, a, c}, {b, c, a}, {c, a, b}, {c, b, a},
	}
	// Tie group 1 relative to highest remaining (90.0) with margin 2.0 is {a, b} -> sorted by critical count: [b, a].
	// Tie group 2 relative to highest remaining (87.0) is {c} -> [c].
	want := "cand-b,cand-a,cand-c"
	for i, p := range perms {
		ranking, ties := rankCandidates(p, 2.0)
		if got := strings.Join(ranking, ","); got != want {
			t.Fatalf("perm %d: got %s, want %s", i, got, want)
		}
		if len(ties) != 1 || !strings.Contains(ties[0], "cand-b vs cand-a") {
			t.Fatalf("perm %d: unexpected tie-breaks %v", i, ties)
		}
	}
}

func TestReportIncludesDuplicateCountsInSummaryAndText(t *testing.T) {
	dir := copyFixture(t)
	// Inject a duplicated boundary segment into cand-precise A1 output.
	outPath := filepath.Join(dir, "outputs", "cand-precise", "A1", "r1-a1.json")
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	var att AttemptOutput
	if err := json.Unmarshal(raw, &att); err != nil {
		t.Fatal(err)
	}
	dup := att.Segments[0]
	dup.Start += 0.1
	att.Segments = append([]Segment{att.Segments[0], dup}, att.Segments[1:]...)
	updated, err := json.Marshal(att)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, updated, 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := LoadManifest(filepath.Join(dir, "manifest.json"), fixturePin(t), newFakeClock().Now())
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Run(m, RunOptions{Clock: newFakeClock()})
	if err != nil {
		t.Fatal(err)
	}
	p := candidate(t, rep.Splits[0], "cand-precise")
	if p.Duplicates != 1 {
		t.Fatalf("expected 1 duplicate, got %d", p.Duplicates)
	}
	var text bytes.Buffer
	if err := rep.WriteText(&text); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text.String(), "duplicates 1") {
		t.Fatalf("text report missing duplicate count:\n%s", text.String())
	}
}

func TestHeldOutLeaderAlwaysMatchesRanking(t *testing.T) {
	// Exercise the reporting branch with fabricated scores, without a provider.
	m := loadFixture(t)
	m.Evidence = EvidenceLive
	sample := m.Samples[0].Code
	refs := map[string]Reference{sample: {Checked: true}}
	m.Candidates = []Candidate{{ID: "slow", Adapter: AdapterFixture}, {ID: "fast", Adapter: AdapterFixture}}
	cost := int64(1)
	slow, fast := 9000.0, 1.0
	result := func(id string, elapsed *float64) RunResult {
		return RunResult{Candidate: id, Sample: sample, Status: RunCompleted, Attempts: 1, FirstPass: true,
			AudioHours: 1, ElapsedSec: elapsed, CostMicro: &cost, Score: &SampleScore{Categories: map[string]float64{CatWords: 100, CatReliable: 100, CatEntities: 100}}}
	}
	for range 2 {
		sr := buildSplit(m, SplitHeldOut, []string{sample}, refs, []RunResult{result("slow", &slow), result("fast", &fast)})
		if len(sr.Ranking) != 2 || sr.Ranking[0] != "fast" || !strings.HasSuffix(sr.Recommendation, "candidate: fast") {
			t.Fatalf("ranking %v but report says %q", sr.Ranking, sr.Recommendation)
		}
		m.Candidates[0], m.Candidates[1] = m.Candidates[1], m.Candidates[0]
	}
}

func TestTrimmedOverlapCannotLeadRanking(t *testing.T) {
	ref := Reference{DurationSec: 12, Checked: true, Speakers: 2, Excerpts: []Excerpt{
		{End: 4, Speaker: "A", Text: "one two three four"},
		{End: 4, Speaker: "B", Text: "hafa adai"},
		{Start: 4, End: 12, Speaker: "A", Text: "five six seven eight"},
	}}
	h := Hypothesis{Segments: []Segment{
		{End: 4, Speaker: "x", Text: ref.Excerpts[0].Text},
		{End: 4, Speaker: "y", Text: ref.Excerpts[1].Text},
		{Start: 0.1, End: 12, Speaker: "x", Text: "hoffa a day"},
	}}
	assertUnrankedOverlap(t, ref, ScoreSample(ref, h, Capabilities{Speakers: true}, testScoring))
}

func TestUnclearOverlapCannotLeadRanking(t *testing.T) {
	ref := Reference{DurationSec: 10, Checked: true, Speakers: 2, Excerpts: []Excerpt{
		{Start: 0, End: 10, Speaker: "A", Text: "one two three four"},
		{Start: 0, End: 10, Speaker: "B", Text: "hafa adai"},
	}}
	score := ScoreSample(ref, Hypothesis{Segments: []Segment{
		{End: 10, Speaker: "x", Text: "one two three four"},
		{End: 10, Speaker: "y", Text: "hoffa a day"},
	}}, Capabilities{Speakers: true}, testScoring)
	assertUnrankedOverlap(t, ref, score)
}

func assertUnrankedOverlap(t *testing.T, ref Reference, score SampleScore) {
	t.Helper()
	m := loadFixture(t)
	m.Evidence = EvidenceLive
	code := m.Samples[0].Code
	m.Candidates = []Candidate{{ID: "unclear", Adapter: AdapterFixture}}
	if !score.OverlapUnclear || score.HiddenOmission != 0 || len(score.Disqualify) != 0 {
		t.Fatalf("expected uncertain overlap, got %+v", score)
	}
	elapsed, cost := 1.0, int64(5)
	run := RunResult{Candidate: "unclear", Sample: code, Status: RunCompleted, Attempts: 1, FirstPass: true, AudioHours: 1, ElapsedSec: &elapsed, CostMicro: &cost, Score: &score}
	sr := buildSplit(m, SplitHeldOut, []string{code}, map[string]Reference{code: ref}, []RunResult{run})
	c := candidate(t, sr, "unclear")
	if c.Complete || len(sr.Ranking) != 0 || !strings.Contains(strings.Join(c.Flags, " "), "manual review") {
		t.Fatalf("ambiguous result entered ranking: %+v", sr)
	}
}

func TestReferenceControls(t *testing.T) {
	dir := t.TempDir()
	m := &Manifest{Dir: dir}
	s := &Sample{Code: "A1", Reference: "ref.json", DurationSec: 10}
	a := Excerpt{End: 10, Speaker: "A", Text: "one two three four"}
	for _, tc := range []struct {
		name    string
		second  Excerpt
		silence []Span
		anchors []Anchor
		valid   bool
	}{
		{"same speaker", Excerpt{Start: 5, End: 10, Speaker: "A", Text: "three four"}, nil, nil, false},
		{"other speaker", Excerpt{Start: 5, End: 10, Speaker: "B", Text: "three four"}, nil, nil, true},
		{"inaudible", Excerpt{Start: 5, End: 10, Speaker: "A", Inaudible: true}, nil, nil, true},
		{"reversed silence", Excerpt{}, []Span{{Start: 3, End: 2}}, nil, false},
		{"negative silence", Excerpt{}, []Span{{Start: -1, End: 2}}, nil, false},
		{"late silence", Excerpt{}, []Span{{Start: 9, End: 11}}, nil, false},
		{"bad anchor", Excerpt{}, nil, []Anchor{{Word: "one", Time: 1000}}, false},
		{"negative anchor", Excerpt{}, nil, []Anchor{{Word: "one", Time: -1}}, false},
	} {
		r := Reference{Sample: s.Code, DurationSec: 10, Checked: true, CheckedBy: "test", Excerpts: []Excerpt{a}, Silence: tc.silence, Anchors: tc.anchors}
		if tc.second.End > 0 {
			r.Excerpts = append(r.Excerpts, tc.second)
		}
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(m.Resolve(s.Reference), raw, 0600); err != nil {
			t.Fatal(err)
		}
		s.ReferenceSHA256 = DigestBytes(raw)
		if _, err = LoadReference(m, s); tc.valid && err != nil || !tc.valid && !errors.Is(err, ErrManifestInvalid) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}
