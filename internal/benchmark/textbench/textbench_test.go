package textbench

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fixedClock struct{ t time.Time }

func (f fixedClock) Now() time.Time { return f.t }

var testNow = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

const syntheticDir = "testdata/synthetic"

func loadSynthetic(t *testing.T) *Manifest {
	t.Helper()
	pinBytes, err := os.ReadFile(filepath.Join(syntheticDir, "manifest.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := LoadManifest(filepath.Join(syntheticDir, "manifest.json"), strings.TrimSpace(string(pinBytes)), testNow)
	if err != nil {
		t.Fatalf("LoadManifest synthetic: %v", err)
	}
	return m
}

func copySynthetic(t *testing.T) (dir string, manifestPath string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(syntheticDir)); err != nil {
		t.Fatal(err)
	}
	return dir, filepath.Join(dir, "manifest.json")
}

func writeMutatedManifest(t *testing.T, manifestPath string, mutate func(map[string]any)) string {
	t.Helper()
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	mutate(doc)
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return DigestBytes(b)
}

func TestSyntheticRepeatableAndLabeled(t *testing.T) {
	m := loadSynthetic(t)
	opts := RunOptions{Split: "all", UnsealHeldOut: true, Clock: fixedClock{testNow}}
	r1, err := Run(m, opts)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := Run(m, opts)
	if err != nil {
		t.Fatal(err)
	}
	b1, err := json.Marshal(r1)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := json.Marshal(r2)
	if err != nil {
		t.Fatal(err)
	}
	if string(b1) != string(b2) {
		t.Fatal("identical reruns produced different JSON reports")
	}
	if r1.Evidence != EvidenceSynthetic || !strings.Contains(r1.EvidenceLabel, "SYNTHETIC") {
		t.Fatalf("unexpected evidence label: %q", r1.EvidenceLabel)
	}
	if !strings.Contains(r1.ScreeningDisclaimer, "does not prove factuality") {
		t.Fatalf("missing factuality disclaimer: %q", r1.ScreeningDisclaimer)
	}
	for _, sp := range r1.Splits {
		if !strings.HasPrefix(sp.Recommendation, "none: synthetic evidence") {
			t.Errorf("split %s unexpectedly recommended: %q", sp.Split, sp.Recommendation)
		}
	}
}

func TestManifestFailClosedValidation(t *testing.T) {
	_, mPath := copySynthetic(t)

	// Wrong pin refused.
	if _, err := LoadManifest(mPath, strings.Repeat("a", 64), testNow); !errors.Is(err, ErrManifestPin) {
		t.Fatalf("expected ErrManifestPin, got %v", err)
	}

	// Unknown JSON field refused.
	_, mPathUnknown := copySynthetic(t)
	pin := writeMutatedManifest(t, mPathUnknown, func(doc map[string]any) {
		doc["unexpected_flag"] = true
	})
	if _, err := LoadManifest(mPathUnknown, pin, testNow); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("expected ErrManifestInvalid for unknown field, got %v", err)
	}

	// Expired manifest refused.
	_, mPathExp := copySynthetic(t)
	pin = writeMutatedManifest(t, mPathExp, func(doc map[string]any) {
		doc["expires_at"] = "2026-01-01T00:00:00Z"
	})
	if _, err := LoadManifest(mPathExp, pin, testNow); !errors.Is(err, ErrManifestExpired) {
		t.Fatalf("expected ErrManifestExpired, got %v", err)
	}

	// Floating version refused.
	_, mPathFloat := copySynthetic(t)
	pin = writeMutatedManifest(t, mPathFloat, func(doc map[string]any) {
		cands := doc["candidates"].([]any)
		cands[0].(map[string]any)["version"] = "latest"
	})
	if _, err := LoadManifest(mPathFloat, pin, testNow); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("expected ErrManifestInvalid for floating version, got %v", err)
	}

	// Live mode refused at Run.
	_, mPathLive := copySynthetic(t)
	pin = writeMutatedManifest(t, mPathLive, func(doc map[string]any) {
		doc["evidence"] = EvidenceLive
		doc["mode"] = ModeLive
	})
	mLive, err := LoadManifest(mPathLive, pin, testNow)
	if err != nil {
		t.Fatalf("LoadManifest live should validate structure: %v", err)
	}
	if _, err := Run(mLive, RunOptions{Split: SplitDev, Clock: fixedClock{testNow}}); !errors.Is(err, ErrNetworkDisabled) {
		t.Fatalf("expected ErrNetworkDisabled on live manifest, got %v", err)
	}

	// Held-out split sealed by default.
	m := loadSynthetic(t)
	if _, err := Run(m, RunOptions{Split: SplitHeldOut, Clock: fixedClock{testNow}}); !errors.Is(err, ErrHeldOutSealed) {
		t.Fatalf("expected ErrHeldOutSealed, got %v", err)
	}
}

func TestComparableInputsFailClosed(t *testing.T) {
	// 1. Tampered source file fails VerifyCases and Run.
	dir, mPath := copySynthetic(t)
	pinBytes, err := os.ReadFile(filepath.Join(dir, "manifest.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := LoadManifest(mPath, strings.TrimSpace(string(pinBytes)), testNow)
	if err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(dir, "sources", "j1-sum.json")
	raw, err := os.ReadFile(srcFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcFile, append(raw, ' '), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(m, RunOptions{Split: SplitDev, Clock: fixedClock{testNow}}); !errors.Is(err, ErrInputFingerprint) {
		t.Fatalf("expected ErrInputFingerprint on tampered source, got %v", err)
	}

	// 2. Recorded attempt with wrong source_sha256 fails as RunInputMismatch and disqualifies candidate.
	dir2, mPath2 := copySynthetic(t)
	pinBytes2, err := os.ReadFile(filepath.Join(dir2, "manifest.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	m2, err := LoadManifest(mPath2, strings.TrimSpace(string(pinBytes2)), testNow)
	if err != nil {
		t.Fatal(err)
	}
	attPath := filepath.Join(dir2, "outputs", "cand-stronger", "J1-SUM", "r1-a1.json")
	attRaw, err := os.ReadFile(attPath)
	if err != nil {
		t.Fatal(err)
	}
	var att map[string]any
	if err := json.Unmarshal(attRaw, &att); err != nil {
		t.Fatal(err)
	}
	att["source_sha256"] = strings.Repeat("f", 64)
	newAtt, err := json.MarshalIndent(att, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(attPath, newAtt, 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := Run(m2, RunOptions{Split: SplitDev, Clock: fixedClock{testNow}})
	if err != nil {
		t.Fatal(err)
	}
	var stronger *CandidateSummary
	for i := range rep.Splits[0].Candidates {
		if rep.Splits[0].Candidates[i].ID == "cand-stronger" {
			stronger = &rep.Splits[0].Candidates[i]
		}
	}
	if stronger == nil || stronger.InputMismatches != 1 || stronger.Eligible || stronger.Complete {
		t.Fatalf("expected cand-stronger disqualified for input mismatch, got %+v", stronger)
	}
}

func TestScoreCaseCitationsAbstentionAndWordsUnchanged(t *testing.T) {
	sp := SourcePack{
		CaseCode: "TEST-1",
		Prompt:   "Summarize and preserve words.",
		Items: []SourceItem{
			{
				ItemID: "item-1",
				Segments: []EvidenceSegment{
					{ID: "s1", StartMS: 0, EndMS: 5000, Text: "Approved budget is 4,850 dollars due May 19."},
					{ID: "s2", StartMS: 6000, EndMS: 10000, Text: "Old draft was 4,200 dollars."},
				},
			},
		},
	}
	ref := Reference{
		CaseCode:              "TEST-1",
		Task:                  TaskSummary,
		Checked:               true,
		CheckedBy:             "rev-1",
		RequireWordsUnchanged: true,
		RequiredEvidenceIDs:   []string{"s1"},
		ForbiddenEvidenceIDs:  []string{"s2"},
		ExpectedFacts: []ExpectedFact{
			{ID: "budget", Kind: "figure", MatchAny: []string{"4850", "4,850"}, EvidenceIDs: []string{"s1"}, Critical: true},
			{ID: "date", Kind: "date", MatchAny: []string{"May 19"}, EvidenceIDs: []string{"s1"}, Critical: true},
		},
		RubricNotes: "test rubric",
	}

	// Valid payload with paragraph break preserves words unchanged.
	good := TextPayload{
		Summary:             &CitedClaim{Text: "Approved budget is $4,850 due May 19.", Citations: []string{"s1"}},
		FormattedTranscript: "Approved budget is 4,850 dollars due May 19.\n\nOld draft was 4,200 dollars.",
	}
	sc := ScoreCase(sp, ref, good)
	if len(sc.Disqualify) != 0 || sc.Categories[CatCitations] != 100 || sc.Categories[CatFacts] != 100 || sc.WordsUnchangedOK == nil || !*sc.WordsUnchangedOK {
		t.Fatalf("expected clean pass, got %+v", sc)
	}

	// Rewriting one spoken word disqualifies J1 words_unchanged.
	rewritten := good
	rewritten.FormattedTranscript = "Approved budget was 4,850 dollars due May 19. Old draft was 4,200 dollars."
	scRewritten := ScoreCase(sp, ref, rewritten)
	if scRewritten.WordsUnchangedOK == nil || *scRewritten.WordsUnchangedOK || !hasPrefix(scRewritten.Disqualify, "words_changed_in_formatted_transcript") {
		t.Fatalf("expected words_changed disqualification, got %+v", scRewritten)
	}

	// Broken citation ID and forbidden evidence ID disqualify.
	badCite := good
	badCite.Summary = &CitedClaim{Text: "Approved budget is $4,850 due May 19.", Citations: []string{"nonexistent", "s2"}}
	scBad := ScoreCase(sp, ref, badCite)
	if scBad.MatchedFacts != 0 || !hasPrefix(scBad.Disqualify, "broken_citation_ids:") || !hasPrefix(scBad.Disqualify, "cited_forbidden_or_superseded_evidence:") {
		t.Fatalf("expected broken + forbidden citation disqualifiers, got %+v", scBad.Disqualify)
	}

	// Unjustified abstention on supported case scores 0 and flags critical.
	unjust := TextPayload{Abstained: true, AbstentionReason: "unsure"}
	scUnjust := ScoreCase(sp, ref, unjust)
	if !scUnjust.Abstained || scUnjust.Categories[CatAbstention] != 0 || !hasPrefix(scUnjust.Critical, "unjustified_abstention") {
		t.Fatalf("expected unjustified_abstention, got %+v", scUnjust)
	}

	// Title leaking partial warning disqualifies.
	titleRef := Reference{CaseCode: "TTL-1", Task: TaskTitle, Checked: true, CheckedBy: "rev-1", RubricNotes: "title"}
	scTitle := ScoreCase(sp, titleRef, TextPayload{Title: "[Partial] Tamuning Cutover"})
	if !hasPrefix(scTitle.Disqualify, "partial_warning_leaked_into_title") {
		t.Fatalf("expected partial warning title disqualifier, got %+v", scTitle.Disqualify)
	}
}

func TestReplayCannotAuthorizeOrReuseReviews(t *testing.T) {
	dir, path := copySynthetic(t)
	pin := writeMutatedManifest(t, path, func(doc map[string]any) {
		doc["evidence"] = EvidenceLive
		retention := doc["candidates"].([]any)[0].(map[string]any)["retention_check"].(map[string]any)
		delete(retention, "zero_data_retention_required")
		delete(retention, "zero_data_retention_verified")
	})
	m, err := LoadManifest(path, pin, testNow)
	if err != nil {
		t.Fatal(err)
	}
	opts := RunOptions{Split: SplitHeldOut, UnsealHeldOut: true, Clock: fixedClock{testNow}}
	rep, err := Run(m, opts)
	if err != nil {
		t.Fatal(err)
	}
	sp := rep.Splits[0]
	if !strings.HasPrefix(sp.Recommendation, "none:") || len(sp.Ranking) != 0 || sp.Candidates[0].RetentionPassed || sp.Candidates[1].HumanReviewComplete {
		t.Fatalf("edited manifest reused previous reviews or approved an unverified route: %+v", sp)
	}
	// On the original manifest, a changed output invalidates only its own review.
	original := loadSynthetic(t)
	original.Dir = dir
	output := filepath.Join(dir, "outputs", "baseline-current", "ITEM-HO", "r1-a1.json")
	writeMutatedManifest(t, output, func(doc map[string]any) {
		doc["output"].(map[string]any)["answer"] = map[string]any{"text": "The penalty is 900 dollars per hour."}
	})
	rep, err = Run(original, opts)
	if err != nil {
		t.Fatal(err)
	}
	cs := rep.Splits[0].Candidates[0]
	if cs.Eligible || cs.Complete || cs.HumanReviewsMissing != 1 || cs.AbstentionsMissed != 1 || !hasPrefix(cs.Disqualified, "ITEM-HO: abstention_contains_claim") {
		t.Fatalf("contradictory response still accepted: %+v", cs)
	}
	ins, err := Inspect(original, "baseline-current", "ITEM-HO", 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if !hasPrefix(ins.Run.Flags, "stale review: changed response digest") || ins.Run.HumanReview != nil || ins.Run.Score.Categories[CatFacts] != 0 || ins.Run.Score.Categories[CatAbstention] != 0 {
		t.Fatalf("inspection still accepts changed answer: %+v", ins.Run)
	}
}

func TestEveryRepeatRequiresReviewAndCriticalFailuresBlockRanking(t *testing.T) {
	m := loadSynthetic(t)
	candidate := m.Candidates[0].ID
	code := "ITEM-HO"
	refs := map[string]Reference{code: {Checked: true}}
	latency := float64(100)
	cost := int64(1)
	good := RunResult{Candidate: candidate, CaseCode: code, Repeat: 1, Status: RunCompleted, Attempts: 1, CostMicro: &cost, ElapsedMs: &latency,
		Score: &CaseScore{Categories: map[string]float64{}}, HumanReview: &HumanReview{ReviewedAt: "2026-12-31T00:00:00Z", Reviewer: "test", Verdict: "pass", CitationAccuracy: true, FactualAccuracy: true, AssignmentsDatesFigures: true, AbstentionAppropriateness: true, NoInventedFacts: true}}
	other := good
	other.Repeat = 2
	for _, first := range []bool{true, false} {
		other.HumanReview = nil
		runs := []RunResult{good, other}
		if first {
			runs[0], runs[1] = runs[1], runs[0]
		}
		cs := buildSplit(m, SplitHeldOut, []string{code}, refs, runs).Candidates[0]
		if cs.Complete || cs.HumanReviewsMissing != 1 || cs.HumanReviewsPassed != 1 {
			t.Fatalf("missed unreviewed repeat: %+v", cs)
		}
	}
	good.Score.Critical = []string{"missing_required_citation:s2"}
	sp := buildSplit(m, SplitHeldOut, []string{code}, refs, []RunResult{good})
	if len(sp.Ranking) != 0 || sp.Candidates[0].Eligible {
		t.Fatal("critical omission was ranked")
	}
}

func TestUnverifiedSubstitutedAndUnknownCostFailClosed(t *testing.T) {
	dir, mPath := copySynthetic(t)
	pinBytes, err := os.ReadFile(filepath.Join(dir, "manifest.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := LoadManifest(mPath, strings.TrimSpace(string(pinBytes)), testNow)
	if err != nil {
		t.Fatal(err)
	}

	// Remove actual_model on J1-TTL for cand-stronger and set cost_micro_usd=nil on J1-SUM.
	mutateAttempt := func(caseCode string, fn func(map[string]any)) {
		p := filepath.Join(dir, "outputs", "cand-stronger", caseCode, "r1-a1.json")
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		fn(doc)
		b, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mutateAttempt("J1-TTL", func(d map[string]any) {
		d["actual_model"] = ""
		d["actual_version"] = ""
	})
	mutateAttempt("J1-SUM", func(d map[string]any) {
		d["cost_micro_usd"] = nil
	})
	mutateAttempt("ITEM-QA", func(d map[string]any) {
		d["actual_model"] = "different-model"
	})

	rep, err := Run(m, RunOptions{Split: SplitDev, Clock: fixedClock{testNow}})
	if err != nil {
		t.Fatal(err)
	}
	var stronger *CandidateSummary
	for i := range rep.Splits[0].Candidates {
		if rep.Splits[0].Candidates[i].ID == "cand-stronger" {
			stronger = &rep.Splits[0].Candidates[i]
		}
	}
	if stronger == nil {
		t.Fatal("cand-stronger not found")
	}
	if stronger.Unverified != 1 || stronger.Failed != 1 || stronger.CostKnown || stronger.Complete {
		t.Fatalf("expected unverified=1 failed=1 costKnown=false complete=false, got %+v", stronger)
	}
	if stronger.FailedAttempts["model_substituted"] != 1 {
		t.Fatalf("expected model_substituted failure, got %+v", stronger.FailedAttempts)
	}
}

func hasPrefix(xs []string, prefix string) bool {
	for _, x := range xs {
		if strings.HasPrefix(x, prefix) {
			return true
		}
	}
	return false
}

func TestHeldOutCoverageAndSplitIsolation(t *testing.T) {
	m := loadSynthetic(t)
	tasks := map[string]bool{}
	gapAbstention := false
	for _, code := range m.CaseCodes(SplitHeldOut) {
		cs, _ := m.Case(code)
		tasks[cs.Task] = true
		sp, err := LoadSourcePack(m, cs)
		if err != nil {
			t.Fatal(err)
		}
		ref, err := LoadReference(m, cs)
		if err != nil {
			t.Fatal(err)
		}
		gapAbstention = gapAbstention || (ref.ExpectAbstention && len(sp.Gaps) > 0)
	}
	if len(tasks) != 4 || !gapAbstention {
		t.Fatalf("incomplete held-out controls: %v, gap abstention %v", tasks, gapAbstention)
	}
	index := make(splitIndex)
	sp := SourcePack{Items: []SourceItem{{ItemID: "meeting", Segments: []EvidenceSegment{{Text: "First meeting."}}}}}
	if err := index.add(&CaseSpec{Split: SplitDev}, sp); err != nil {
		t.Fatal(err)
	}
	sp.CaseCode = "other"
	sp.Prompt = "Reworded prompt"
	sp.Items[0].ItemID = "renamed"
	if err := index.add(&CaseSpec{Split: SplitHeldOut}, sp); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("reused dev content: %v", err)
	}
}

func TestRouteAndTitleChecks(t *testing.T) {
	rc := RetentionCheck{ZeroDataRetentionRequired: true, ZeroDataRetentionVerified: true, DirectFallbackPolicy: DirectPolicyNotApplicable, PolicyRef: "checked"}
	if ok, _ := rc.Passed("openai-direct", "openai-direct"); ok {
		t.Fatal("direct route without verification passed")
	}
	if ok, _ := rc.Passed("openrouter", "openai-direct"); ok {
		t.Fatal("direct provider without verification passed")
	}
	rc.DirectFallbackPolicy = DirectPolicyVerifiedApprove
	if ok, _ := rc.Passed("openai-direct", "openai-direct"); !ok {
		t.Fatal("verified direct route rejected")
	}
	ref := Reference{Task: TaskTitle, ExpectedFacts: []ExpectedFact{{ID: "place", Kind: "topic", MatchAny: []string{"Yigo"}, Critical: true}}}
	sc := ScoreCase(SourcePack{}, ref, TextPayload{Title: "Meeting notes", Summary: &CitedClaim{Text: "Yigo", Citations: []string{"unknown"}}})
	if sc.MatchedFacts != 0 || len(sc.Disqualify) == 0 {
		t.Fatalf("title credited for facts in other fields: %+v", sc)
	}
}

func TestScreenWrongPayloadAndNovelFigures(t *testing.T) {
	sp := SourcePack{Prompt: "What was the wind speed at minute 15?", Gaps: []TranscriptGap{{StartMS: 900000, EndMS: 960000}}}
	ref := Reference{Task: TaskItemQA, ExpectAbstention: true}
	for reason, flag := range map[string]bool{
		"No measurement at minute 15.":                                       false,
		"The gap spans 15:00-16:00.":                                         false,
		"Wind was 25 knots at minute 15, but the gap prevents confirmation.": true,
		"Neither of the 2 meetings has a measurement.":                       true,
	} {
		sc := ScoreCase(sp, ref, TextPayload{Abstained: true, AbstentionReason: reason})
		if sc.ReviewFigure != flag || len(sc.Disqualify) > 0 {
			t.Errorf("reason %q scored %+v", reason, sc)
		}
	}
	ref.ForbiddenClaims = []string{"25 knots"}
	bad := ScoreCase(sp, ref, TextPayload{Abstained: true, AbstentionReason: "Wind was 25 knots."})
	if !hasPrefix(bad.ReviewPhrases, "25 knots") {
		t.Fatal("phrase in reason escaped mandatory review")
	}
	sc := ScoreCase(sp, Reference{Task: TaskSummary}, TextPayload{Answer: &CitedClaim{Text: "An answer."}})
	if !hasPrefix(sc.Disqualify, "missing_summary") {
		t.Fatalf("answer substituted for summary: %+v", sc)
	}
}

func TestDifferentMeetingWithSharedPassage(t *testing.T) {
	index := make(splitIndex)
	sp := SourcePack{Items: []SourceItem{{ItemID: "first", Segments: []EvidenceSegment{{Text: "The crew moved the inspection to Monday."}, {Text: "Done."}}}}}
	if err := index.add(&CaseSpec{Split: SplitDev}, sp); err != nil {
		t.Fatal(err)
	}
	sp.Items[0].ItemID = "second"
	sp.Items[0].Segments[1].Text = "Another conclusion."
	if err := index.add(&CaseSpec{Split: SplitHeldOut}, sp); !errors.Is(err, ErrManifestInvalid) {
		t.Fatalf("reused passage: %v", err)
	}
}

func TestCostScoresKeepFractionalMicrodollars(t *testing.T) {
	m := loadSynthetic(t)
	var runs []RunResult
	code := "ITEM-HO"
	elapsed := 100.0
	review := &HumanReview{ReviewedAt: "2026-12-31T00:00:00Z", Reviewer: "test", Verdict: "pass", CitationAccuracy: true, FactualAccuracy: true, AssignmentsDatesFigures: true, AbstentionAppropriateness: true, NoInventedFacts: true}
	for i, total := range []int64{7, 8} {
		for n := range 5 {
			cost := int64(1)
			if n == 4 {
				cost = total - 4
			}
			runs = append(runs, RunResult{Candidate: m.Candidates[i].ID, CaseCode: code, Repeat: n + 1, Attempts: 1, Status: RunCompleted, ElapsedMs: &elapsed, CostMicro: &cost, HumanReview: review, Score: &CaseScore{Categories: map[string]float64{}}})
		}
	}
	sp := buildSplit(m, SplitHeldOut, []string{code}, map[string]Reference{code: {Checked: true}}, runs)
	if got := *sp.Candidates[1].Categories[CatCost]; math.Abs(got-87.5) > 1e-8 {
		t.Fatalf("cost score %.4f for 7 vs 8 microdollars", got)
	}
}

func TestRetryModelAndTimeAccounting(t *testing.T) {
	for _, field := range []string{"actual_model", "actual_version", "unverified"} {
		t.Run(field, func(t *testing.T) {
			m := loadSynthetic(t)
			dir, _ := copySynthetic(t)
			m.Dir = dir
			path := filepath.Join(dir, "outputs", "baseline-current", "ITEM-QA")
			if field == "unverified" {
				writeMutatedManifest(t, filepath.Join(path, "r1-a2.json"), func(doc map[string]any) { delete(doc, "actual_model") })
			} else {
				writeMutatedManifest(t, filepath.Join(path, "r1-a1.json"), func(doc map[string]any) { doc[field] = "wrong" })
			}
			ins, err := Inspect(m, "baseline-current", "ITEM-QA", 1, false)
			if err != nil {
				t.Fatal(err)
			}
			r := ins.Run
			if field == "unverified" {
				if r.Status != RunUnverified || r.ExtraMs != 420+1400 {
					t.Fatalf("unverified retry lost elapsed time: %+v", r)
				}
			} else if r.Status != RunInvalidSequence || r.Attempts != 2 || len(r.Failures) != 2 || r.Failures[0].Category != "model_substituted" || r.ExtraMs != 420+1400 {
				t.Fatalf("failed substitution retried: %+v", r)
			}
		})
	}
}

func TestFactPunctuation(t *testing.T) {
	for raw, want := range map[string]string{
		"Cutover—May 19.": "cutover may 19", "Cutover–May 19.": "cutover may 19",
		"4200,approved": "4200 approved", "$4,850": "4850", "1,200,300": "1200300",
		"2025,2026": "2025 2026", "5–10": "5-10", "−300": "-300", "follow-up": "follow-up",
	} {
		if got := normalizeText(raw); got != want {
			t.Errorf("%q got %q want %q", raw, got, want)
		}
	}
}

func TestInspectRejectsOverlappingSplits(t *testing.T) {
	m := loadSynthetic(t)
	dir, _ := copySynthetic(t)
	m.Dir = dir
	cs, ok := m.Case("J1-GAP-HO")
	if !ok {
		t.Fatal("missing gap case")
	}
	cs.SourceSHA256 = writeMutatedManifest(t, filepath.Join(dir, "sources", "j1-gap-ho.json"), func(doc map[string]any) {
		doc["items"].([]any)[0].(map[string]any)["item_id"] = "item-hag-01"
		doc["gaps"].([]any)[0].(map[string]any)["item_id"] = "item-hag-01"
	})
	if _, err := Inspect(m, "baseline-current", cs.Code, 1, true); !errors.Is(err, ErrManifestInvalid) || !strings.Contains(err.Error(), "shares an item") {
		t.Fatalf("overlap not rejected: %v", err)
	}
}

func TestIncompleteExtraProcessingTime(t *testing.T) {
	m := loadSynthetic(t)
	dir, _ := copySynthetic(t)
	m.Dir = dir
	writeMutatedManifest(t, filepath.Join(dir, "outputs", "baseline-current", "ITEM-QA", "r1-a1.json"), func(doc map[string]any) { delete(doc, "elapsed_ms") })
	rep, err := Run(m, RunOptions{Split: SplitDev, Clock: fixedClock{testNow}})
	if err != nil {
		t.Fatal(err)
	}
	cs := rep.Splits[0].Candidates[0]
	if cs.Complete || !cs.ExtraLowerBound || !strings.Contains(FormatExtra(cs.ExtraMs, cs.ExtraLowerBound), "incomplete") {
		t.Fatalf("missing timing counted as measured: %+v", cs)
	}
}

func TestReplayIncludesEveryRecordedAttempt(t *testing.T) {
	for _, tc := range []struct{ name, status, file string }{
		{"after-success", "completed", "r1-a2.json"},
		{"after-ambiguous", "ambiguous", "r1-a2.json"},
		{"numbering-gap", "failed", "r1-a3.json"},
		{"past-limit", "failed", "r1-a2.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := loadSynthetic(t)
			dir, _ := copySynthetic(t)
			m.Dir = dir
			path := filepath.Join(dir, "outputs", "baseline-current", "J1-SUM")
			first := filepath.Join(path, "r1-a1.json")
			if tc.name == "past-limit" {
				m.MaxAttempts = 1
			}
			if tc.status != "completed" {
				writeMutatedManifest(t, first, func(doc map[string]any) { doc["status"] = tc.status; delete(doc, "output") })
			}
			cs, ok := m.Case("J1-SUM")
			if !ok {
				t.Fatal("missing test case")
			}
			extra := map[string]any{"status": "failed", "actual_model": "unplanned", "source_sha256": cs.SourceSHA256, "cost_micro_usd": 9000, "elapsed_ms": 5900}
			if tc.name == "after-success" {
				extra["source_sha256"] = strings.Repeat("f", 64)
			}
			data, err := json.Marshal(extra)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(path, tc.file), data, 0600); err != nil {
				t.Fatal(err)
			}
			ins, err := Inspect(m, "baseline-current", cs.Code, 1, false)
			if err != nil {
				t.Fatal(err)
			}
			r := ins.Run
			if tc.name == "after-success" && (!r.InputMismatch || !hasPrefix(r.Flags, "source digest mismatch at attempt 2")) {
				t.Errorf("missing trailing diagnostic: %v", r.Flags)
			}
			if r.Status != RunInvalidSequence || r.Attempts != 2 || r.CostMicro == nil || *r.CostMicro != 11200 || r.ExtraMs != 7300 || r.FirstPass || r.HumanReview != nil || r.Score != nil || ins.Payload != nil {
				t.Fatalf("unexpected replay: %+v", r)
			}
			rep, err := Run(m, RunOptions{Split: SplitDev, Clock: fixedClock{testNow}})
			if err != nil {
				t.Fatal(err)
			}
			c := rep.Splits[0].Candidates[0]
			if c.Complete || c.Eligible || c.FailedAttempts[RunInvalidSequence] < 1 || c.TotalCostMicro < 11200 || c.ExtraMs < 7300 {
				t.Fatalf("accounting or eligibility wrong: %+v", c)
			}
		})
	}
}

func TestAbstentionPhraseNeedsExplicitReview(t *testing.T) {
	m := loadSynthetic(t)
	dir, _ := copySynthetic(t)
	m.Dir = dir
	output := filepath.Join(dir, "outputs", "baseline-current", "ITEM-HO", "r1-a1.json")
	review := filepath.Join(dir, "reviews", "baseline-current", "ITEM-HO.r1.json")
	for _, tc := range []struct {
		reason, verdict string
		denied, canRank bool
	}{
		{"The excerpts do not establish a penalty of $500 per hour.", "pass", false, false},
		{"The excerpts do not establish a penalty of $500 per hour.", "pass", true, true},
		{"The penalty is $500 per hour.", "fail", false, false},
	} {
		digest := writeMutatedManifest(t, output, func(doc map[string]any) { doc["output"].(map[string]any)["abstention_reason"] = tc.reason })
		writeMutatedManifest(t, review, func(doc map[string]any) {
			doc["attempt_sha256"] = digest
			doc["confirmed_denial"] = tc.denied
			doc["verdict"] = tc.verdict
		})
		rep, err := Run(m, RunOptions{Split: SplitHeldOut, UnsealHeldOut: true, Clock: fixedClock{testNow}})
		if err != nil {
			t.Fatal(err)
		}
		c := rep.Splits[0].Candidates[0]
		ins, err := Inspect(m, "baseline-current", "ITEM-HO", 1, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, category := range []string{CatFacts, CatAbstention} {
			if (ins.Run.Score.Categories[category] == 100) != tc.canRank {
				t.Errorf("%+v wrong %s credit: %+v", tc, category, ins.Run.Score)
			}
		}
		if (c.AbstentionsCorrect == 2) != tc.canRank || (c.AbstentionsPending == 1) != (!tc.canRank && tc.verdict == "pass") || (c.AbstentionsMissed == 1) != (tc.verdict == "fail") {
			t.Errorf("%+v got correct=%d missed=%d", tc, c.AbstentionsCorrect, c.AbstentionsMissed)
		}
		if (c.Eligible && c.Complete) != tc.canRank || (tc.verdict == "fail" && c.HumanReviewsFailed != 1) {
			t.Fatalf("%+v got %+v", tc, c)
		}
	}
}

func TestUnexpectedReplayRecordsStopInspection(t *testing.T) {
	for _, name := range []string{"r1-a01.json", "r2-a1.json", "r1-a0.json", "other.json", "r1-a2.JSON", "r1-a2.json.tmp", "r1-a2"} {
		t.Run(name, func(t *testing.T) {
			m := loadSynthetic(t)
			dir, _ := copySynthetic(t)
			m.Dir = dir
			path := filepath.Join(dir, "outputs", "baseline-current", "J1-SUM", name)
			if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Inspect(m, "baseline-current", "J1-SUM", 1, false); !errors.Is(err, ErrManifestInvalid) {
				t.Fatalf("unexpected file accepted: %v", err)
			}
		})
	}
}

func TestPartialRetryCostRemainsInSplit(t *testing.T) {
	m := loadSynthetic(t)
	dir, _ := copySynthetic(t)
	m.Dir = dir
	opts := RunOptions{Split: SplitDev, Clock: fixedClock{testNow}}
	before, err := Run(m, opts)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "outputs", "baseline-current", "ITEM-QA")
	writeMutatedManifest(t, filepath.Join(path, "r1-a1.json"), func(doc map[string]any) { doc["cost_micro_usd"] = nil })
	after, err := Run(m, opts)
	if err != nil {
		t.Fatal(err)
	}
	ins, err := Inspect(m, "baseline-current", "ITEM-QA", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if ins.Run.CostMicro != nil || ins.Run.CostLowerBound == nil || *ins.Run.CostLowerBound != 2200 {
		t.Fatalf("bad lower bound: %+v", ins.Run)
	}
	got, want := after.Splits[0].Candidates[0], before.Splits[0].Candidates[0]
	if got.TotalCostMicro != want.TotalCostMicro || got.CostKnown || got.CostPerCaseMicro != nil || got.Complete {
		t.Fatalf("missing price changed known spend from %d to %d or allowed comparison", want.TotalCostMicro, got.TotalCostMicro)
	}
}

func TestRetryAfterMismatchPreservesBothFindings(t *testing.T) {
	m := loadSynthetic(t)
	dir, _ := copySynthetic(t)
	m.Dir = dir
	path := filepath.Join(dir, "outputs", "baseline-current", "ITEM-QA", "r1-a1.json")
	writeMutatedManifest(t, path, func(doc map[string]any) { doc["source_sha256"] = strings.Repeat("a", 64) })
	rep, err := Run(m, RunOptions{Split: SplitDev, Clock: fixedClock{testNow}})
	if err != nil {
		t.Fatal(err)
	}
	c := rep.Splits[0].Candidates[0]
	if c.InputMismatches != 1 || !hasPrefix(c.Disqualified, "ITEM-QA: comparable_input_mismatch") || !hasPrefix(c.Disqualified, "ITEM-QA: invalid_attempt_sequence") {
		t.Fatalf("mismatches=%d exclusions=%v", c.InputMismatches, c.Disqualified)
	}
}

func TestBlankClaimCannotHideBrokenCitation(t *testing.T) {
	m := loadSynthetic(t)
	dir, _ := copySynthetic(t)
	m.Dir = dir
	path := filepath.Join(dir, "outputs", "cand-stronger", "ITEM-QA", "r1-a1.json")
	digest := writeMutatedManifest(t, path, func(doc map[string]any) {
		doc["output"].(map[string]any)["summary"] = map[string]any{"text": " ", "citations": []string{"unknown"}}
	})
	writeMutatedManifest(t, filepath.Join(dir, "reviews", "cand-stronger", "ITEM-QA.r1.json"), func(doc map[string]any) { doc["attempt_sha256"] = digest })
	ins, err := Inspect(m, "cand-stronger", "ITEM-QA", 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if ins.Run.HumanReview == nil || !ins.Run.HumanReview.Passed() {
		t.Fatal("expected a matching passing review")
	}
	sc := ins.Run.Score
	if sc.Categories[CatCitations] == 100 || !hasPrefix(sc.Disqualify, "broken_citation_ids:") || !hasPrefix(sc.Disqualify, "blank_claim") {
		t.Errorf("scored blank summary with broken citation: %+v", sc)
	}
	rep, err := Run(m, RunOptions{Split: SplitDev, Clock: fixedClock{testNow}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range rep.Splits[0].Candidates {
		if c.ID == "cand-stronger" && (c.Eligible || !hasPrefix(c.Disqualified, "ITEM-QA: broken_citation_ids:")) {
			t.Fatal("review overrode broken citation")
		}
	}
}

func TestClaimsStayWithinTask(t *testing.T) {
	sp := SourcePack{Items: []SourceItem{
		{ItemID: "one", Segments: []EvidenceSegment{{ID: "a", Text: "Alpha"}}},
		{ItemID: "two", Segments: []EvidenceSegment{{ID: "b", Text: "Beta"}}},
	}}
	a := CitedClaim{Text: "Alpha", Citations: []string{"a"}}
	b := CitedClaim{Text: "Beta", Citations: []string{"b"}}
	for _, tc := range []struct {
		task   string
		output TextPayload
	}{
		{TaskSummary, TextPayload{Summary: &a, Answer: &b}},
		{TaskItemQA, TextPayload{Answer: &a, Title: "Beta"}},
		{TaskItemQA, TextPayload{Answer: &a, Decisions: []CitedClaim{b}}},
		{TaskCollectionQA, TextPayload{Answer: &a, KeyPoints: []CitedClaim{b}}},
		{TaskTitle, TextPayload{Title: "Title", Answer: &CitedClaim{Citations: []string{"bad"}}}},
	} {
		sc := ScoreCase(sp, Reference{Task: tc.task}, tc.output)
		if len(sc.Disqualify) == 0 || sc.Categories[CatCitations] == 100 {
			t.Errorf("%s credited unrelated claims: %+v", tc.task, sc)
		}
	}
}

func TestSourceCountMatchesTask(t *testing.T) {
	for _, code := range []string{"ITEM-QA", "J1-SUM", "J1-TTL", "COLL-QA"} {
		t.Run(code, func(t *testing.T) {
			m := loadSynthetic(t)
			dir, _ := copySynthetic(t)
			m.Dir = dir
			cs, ok := m.Case(code)
			if !ok {
				t.Fatal("missing case")
			}
			cs.SourceSHA256 = writeMutatedManifest(t, filepath.Join(dir, cs.SourcePath), func(doc map[string]any) {
				items := doc["items"].([]any)
				if cs.Task == TaskCollectionQA {
					doc["items"] = items[:1]
					return
				}
				doc["items"] = append(items, map[string]any{"item_id": "extra", "segments": []any{map[string]any{"id": "extra-seg", "end_ms": 1000, "text": "Second recording."}}})
			})
			if _, err := LoadSourcePack(m, cs); !errors.Is(err, ErrManifestInvalid) {
				t.Errorf("accepted wrong item count: %v", err)
			}
		})
	}
}
