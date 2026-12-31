package textbench

import (
	"encoding/json"
	"errors"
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
	pinBytes, _ := os.ReadFile(filepath.Join(dir, "manifest.sha256"))
	m, err := LoadManifest(mPath, strings.TrimSpace(string(pinBytes)), testNow)
	if err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(dir, "sources", "j1-sum.json")
	raw, _ := os.ReadFile(srcFile)
	if err := os.WriteFile(srcFile, append(raw, ' '), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(m, RunOptions{Split: SplitDev, Clock: fixedClock{testNow}}); !errors.Is(err, ErrInputFingerprint) {
		t.Fatalf("expected ErrInputFingerprint on tampered source, got %v", err)
	}

	// 2. Recorded attempt with wrong source_sha256 fails as RunInputMismatch and disqualifies candidate.
	dir2, mPath2 := copySynthetic(t)
	pinBytes2, _ := os.ReadFile(filepath.Join(dir2, "manifest.sha256"))
	m2, err := LoadManifest(mPath2, strings.TrimSpace(string(pinBytes2)), testNow)
	if err != nil {
		t.Fatal(err)
	}
	attPath := filepath.Join(dir2, "outputs", "cand-stronger", "J1-SUM", "r1-a1.json")
	attRaw, _ := os.ReadFile(attPath)
	var att map[string]any
	if err := json.Unmarshal(attRaw, &att); err != nil {
		t.Fatal(err)
	}
	att["source_sha256"] = strings.Repeat("f", 64)
	newAtt, _ := json.MarshalIndent(att, "", "  ")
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
	if !hasPrefix(scBad.Disqualify, "broken_citation_ids:") || !hasPrefix(scBad.Disqualify, "cited_forbidden_or_superseded_evidence:") {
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

func TestLiveHeldOutFailsClosedWithoutRetentionAndHumanReview(t *testing.T) {
	// Start from a live+offline copy of the synthetic fixture to test the
	// recommendation gate under retention and human review failures.
	dir, mPath := copySynthetic(t)
	pin := writeMutatedManifest(t, mPath, func(doc map[string]any) {
		doc["evidence"] = EvidenceLive
		doc["mode"] = ModeOffline
	})
	m, err := LoadManifest(mPath, pin, testNow)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Run(m, RunOptions{Split: SplitHeldOut, UnsealHeldOut: true, Clock: fixedClock{testNow}})
	if err != nil {
		t.Fatal(err)
	}
	sp := rep.Splits[0]
	// On held-out, baseline-current and cand-stronger have complete passing
	// human reviews and verified retention, while cand-luna is missing COLL-HO review.
	if !strings.HasPrefix(sp.Recommendation, "manual sign-off required before switching production text routes") {
		t.Fatalf("expected manual sign-off recommendation when live held-out gates pass, got %q", sp.Recommendation)
	}

	// Now fail retention on baseline-current and remove human review on cand-stronger:
	// recommendation must fail closed to "none: ...".
	if err := os.Remove(filepath.Join(dir, "reviews", "cand-stronger", "COLL-HO.json")); err != nil {
		t.Fatal(err)
	}
	pin2 := writeMutatedManifest(t, mPath, func(doc map[string]any) {
		cands := doc["candidates"].([]any)
		ret := cands[0].(map[string]any)["retention_check"].(map[string]any)
		ret["zero_data_retention_verified"] = false
	})
	m2, err := LoadManifest(mPath, pin2, testNow)
	if err != nil {
		t.Fatal(err)
	}
	rep2, err := Run(m2, RunOptions{Split: SplitHeldOut, UnsealHeldOut: true, Clock: fixedClock{testNow}})
	if err != nil {
		t.Fatal(err)
	}
	sp2 := rep2.Splits[0]
	if len(sp2.Ranking) != 0 || !strings.HasPrefix(sp2.Recommendation, "none: no candidate is eligible, retention-verified, and human-reviewed") {
		t.Fatalf("expected fail-closed recommendation, got ranking=%v rec=%q", sp2.Ranking, sp2.Recommendation)
	}
}

func TestUnverifiedSubstitutedAndUnknownCostFailClosed(t *testing.T) {
	dir, mPath := copySynthetic(t)
	pinBytes, _ := os.ReadFile(filepath.Join(dir, "manifest.sha256"))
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
		b, _ := json.MarshalIndent(doc, "", "  ")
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
