package benchmark

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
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
		rel, _ := filepath.Rel(fixtureDir, p)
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
	if precise.ExtraSec <= 0 || precise.Timing.N != 4 || precise.Timing.MedianSec <= 0 {
		t.Fatalf("timing %+v extra %v", precise.Timing, precise.ExtraSec)
	}

	fast := candidate(t, dev, "cand-fast")
	if !contains(fast.Unsupported, []string{CatSpeakers}) || *fast.Categories[CatSpeakers] != 0 {
		t.Fatalf("unsupported speakers must score zero and be flagged: %+v", fast)
	}
	if !contains(fast.Critical, []string{"C1: unsupported figure 1800"}) {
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
	if strings.Join(dev.Ranking, ",") != "cand-precise,cand-fast" {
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
		b, _ := json.Marshal(rep)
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
	// The cheaper but incomplete candidate must not set the cost reference;
	// the cheapest complete candidate (cand-fast here) does.
	wantPrecise := 100 * float64(*fast.CostPerHourMicro) / float64(*precise.CostPerHourMicro)
	if *flawed.CostPerHourMicro >= *fast.CostPerHourMicro || *fast.Categories[CatCost] != 100 ||
		math.Abs(*precise.Categories[CatCost]-wantPrecise) > 1e-9 {
		t.Fatalf("cost reference: flawed %d fast %d precise %d score %v", *flawed.CostPerHourMicro,
			*fast.CostPerHourMicro, *precise.CostPerHourMicro, *precise.Categories[CatCost])
	}
	if held.Recommendation == "" || !strings.HasPrefix(held.Recommendation, "none") {
		t.Fatalf("recommendation %q", held.Recommendation)
	}
}

func TestRunFailsClosedOnInputs(t *testing.T) {
	clock := newFakeClock()

	t.Run("modified sample bytes", func(t *testing.T) {
		dir := copyFixture(t)
		os.WriteFile(filepath.Join(dir, "samples", "a1.bin"), []byte("tampered"), 0o644)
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
		raw, _ := os.ReadFile(path)
		os.WriteFile(path, bytes.Replace(raw, []byte(`"approved": true`), []byte(`"approved": false`), 1), 0o644)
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
		raw, _ := os.ReadFile(path)
		os.WriteFile(path, bytes.Replace(raw, []byte("synthetic-speech-small"), []byte("synthetic-speech-newer"), 1), 0o644)
		m, _ := LoadManifest(filepath.Join(dir, "manifest.json"), fixturePin(t), clock.Now())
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
