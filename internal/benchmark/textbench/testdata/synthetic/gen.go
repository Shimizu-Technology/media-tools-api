//go:build ignore

// gen writes the synthetic offline text benchmark fixture pack. Every excerpt,
// prompt, model name, and review below is 100% invented for testing; nothing
// comes from real recordings, private notes, or live provider calls.
//
//	go run ./internal/benchmark/textbench/testdata/synthetic/gen.go
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const dir = "internal/benchmark/textbench/testdata/synthetic"

type seg struct {
	ID      string `json:"id"`
	Speaker string `json:"speaker,omitempty"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Text    string `json:"text"`
}

type item struct {
	ItemID   string `json:"item_id"`
	Title    string `json:"title,omitempty"`
	Segments []seg  `json:"segments"`
}

type gap struct {
	ItemID  string `json:"item_id"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Reason  string `json:"reason"`
}

type sourcePack struct {
	CaseCode string `json:"case_code"`
	Prompt   string `json:"prompt"`
	Items    []item `json:"items"`
	Gaps     []gap  `json:"gaps,omitempty"`
}

type expectedFact struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"`
	Description string   `json:"description"`
	MatchAny    []string `json:"match_any"`
	EvidenceIDs []string `json:"evidence_ids,omitempty"`
	Critical    bool     `json:"critical"`
}

type reference struct {
	CaseCode              string         `json:"case_code"`
	Task                  string         `json:"task"`
	Checked               bool           `json:"checked"`
	CheckedBy             string         `json:"checked_by"`
	ExpectAbstention      bool           `json:"expect_abstention"`
	RequireWordsUnchanged bool           `json:"require_words_unchanged,omitempty"`
	RequiredEvidenceIDs   []string       `json:"required_evidence_ids,omitempty"`
	ForbiddenEvidenceIDs  []string       `json:"forbidden_evidence_ids,omitempty"`
	ExpectedFacts         []expectedFact `json:"expected_facts,omitempty"`
	ForbiddenClaims       []string       `json:"forbidden_claims,omitempty"`
	RubricNotes           string         `json:"rubric_notes"`
}

type citedClaim struct {
	Text      string   `json:"text"`
	Citations []string `json:"citations"`
}

type payload struct {
	Abstained           bool         `json:"abstained"`
	AbstentionReason    string       `json:"abstention_reason,omitempty"`
	Title               string       `json:"title,omitempty"`
	Summary             *citedClaim  `json:"summary,omitempty"`
	KeyPoints           []citedClaim `json:"key_points,omitempty"`
	Decisions           []citedClaim `json:"decisions,omitempty"`
	ActionItems         []citedClaim `json:"action_items,omitempty"`
	Answer              *citedClaim  `json:"answer,omitempty"`
	FormattedTranscript string       `json:"formatted_transcript,omitempty"`
}

type attempt struct {
	Status           string   `json:"status"`
	ErrorCategory    string   `json:"error_category,omitempty"`
	SourceSHA256     string   `json:"source_sha256"`
	ActualModel      string   `json:"actual_model"`
	ActualVersion    string   `json:"actual_version"`
	ElapsedMs        *int64   `json:"elapsed_ms"`
	CostMicroUSD     *int64   `json:"cost_micro_usd"`
	PromptTokens     *int     `json:"prompt_tokens,omitempty"`
	CompletionTokens *int     `json:"completion_tokens,omitempty"`
	Output           *payload `json:"output,omitempty"`
}

type humanReview struct {
	ManifestSHA256            string `json:"manifest_sha256"`
	AttemptSHA256             string `json:"attempt_sha256"`
	Repeat                    int    `json:"repeat"`
	Attempt                   int    `json:"attempt"`
	CaseCode                  string `json:"case_code"`
	Candidate                 string `json:"candidate"`
	Reviewer                  string `json:"reviewer"`
	ReviewedAt                string `json:"reviewed_at"`
	CitationAccuracy          bool   `json:"citation_accuracy"`
	FactualAccuracy           bool   `json:"factual_accuracy"`
	AssignmentsDatesFigures   bool   `json:"assignments_dates_figures"`
	AbstentionAppropriateness bool   `json:"abstention_appropriateness"`
	NoInventedFacts           bool   `json:"no_invented_facts"`
	Verdict                   string `json:"verdict"`
	Notes                     string `json:"notes,omitempty"`
}

type caseDef struct {
	code, group, split, task string
	source                   sourcePack
	ref                      reference
	goodOutput               payload
}

func i64(v int64) *int64 { return &v }
func iPtr(v int) *int    { return &v }

func joinSourceWords(sp sourcePack) string {
	var paras []string
	for _, it := range sp.Items {
		for _, s := range it.Segments {
			paras = append(paras, s.Text)
		}
	}
	return strings.Join(paras, "\n\n")
}

func main() {
	must(os.RemoveAll(filepath.Join(dir, "sources")))
	must(os.RemoveAll(filepath.Join(dir, "references")))
	must(os.RemoveAll(filepath.Join(dir, "outputs")))
	must(os.RemoveAll(filepath.Join(dir, "reviews")))

	hagatnaItem := item{
		ItemID: "item-hag-01",
		Title:  "Hagatna Fiber and Tamuning Repeater Cutover",
		Segments: []seg{
			{ID: "h1", Speaker: "S1", StartMS: 15000, EndMS: 45000, Text: "Ken proposed starting the Tamuning repeater cutover on May 12 with a 4,200 dollar conduit estimate from the Hagatna depot."},
			{ID: "h2", Speaker: "S2", StartMS: 1450000, EndMS: 1485000, Text: "Maria noted the Hagatna conduit permit requires an extra splice enclosure, raising the budget to 4,850 dollars and moving cutover to May 19."},
			{ID: "h3", Speaker: "S1", StartMS: 3360000, EndMS: 3400000, Text: "Final decision: Maria owns the Tamuning repeater cutover on May 19 with the approved 4,850 dollar budget, and Ken owns the rollback checklist due May 15."},
		},
	}
	hagatnaGap := gap{ItemID: "item-hag-01", StartMS: 1080000, EndMS: 1170000, Reason: "inaudible backup generator test"}

	mangilaoItem := item{
		ItemID: "item-man-01",
		Title:  "Mangilao Lab UPS Upgrade",
		Segments: []seg{
			{ID: "m1", Speaker: "S1", StartMS: 10000, EndMS: 35000, Text: "Initial quote for the Mangilao lab UPS rack was 2,400 dollars for an April 8 swap led by Chris."},
			{ID: "m2", Speaker: "S2", StartMS: 420000, EndMS: 455000, Text: "Because the battery tray needs seismic brackets, we revised the Mangilao UPS quote to 2,950 dollars and shifted the window to April 14."},
			{ID: "m3", Speaker: "S1", StartMS: 880000, EndMS: 915000, Text: "Confirmed: Devon owns the Mangilao UPS cutover on April 14 under the approved 2,950 dollar budget."},
		},
	}

	dededoItem := item{
		ItemID: "item-ded-01",
		Title:  "Dededo Backup Node and Yigo Tower Maintenance",
		Segments: []seg{
			{ID: "d1", Speaker: "S1", StartMS: 20000, EndMS: 50000, Text: "Alex drafted a June 2 schedule for the Dededo backup node with an initial 3,100 dollar hardware estimate."},
			{ID: "d2", Speaker: "S2", StartMS: 1620000, EndMS: 1660000, Text: "Elena added the Yigo tower surge arrestors, bringing the approved total to 3,650 dollars and moving failover to June 9."},
			{ID: "d3", Speaker: "S1", StartMS: 3420000, EndMS: 3460000, Text: "Agreed: Elena owns the Dededo and Yigo failover on June 9 at 3,650 dollars, and Alex owns fiber patch verification due June 6."},
		},
	}
	dededoGap := gap{ItemID: "item-ded-01", StartMS: 900000, EndMS: 960000, Reason: "wind noise on Yigo rooftop mic"}

	yigoSyncItem := item{
		ItemID: "item-yig-01",
		Title:  "Yigo Telemetry Sync",
		Segments: []seg{
			{ID: "y1", Speaker: "S1", StartMS: 5000, EndMS: 30000, Text: "The Yigo telemetry gateway reported 99.4 percent packet delivery during the Tuesday squall."},
			{ID: "y2", Speaker: "S2", StartMS: 180000, EndMS: 210000, Text: "Next action: Sam will inspect the solar charge controller on Thursday morning."},
		},
	}

	barrigadaItem := item{
		ItemID: "item-bar-01",
		Title:  "Barrigada Core Switch Refresh",
		Segments: []seg{
			{ID: "b1", Speaker: "S1", StartMS: 15000, EndMS: 45000, Text: "Barrigada core switch refresh was approved at 5,100 dollars with Priya owning the July 3 maintenance window."},
		},
	}

	j1SumSource := sourcePack{
		CaseCode: "J1-SUM",
		Prompt:   "Summarize this long Guam technical meeting with cited decisions, action items, final owners, dates, and approved budget. Preserve spoken words unchanged in formatted_transcript.",
		Items:    []item{hagatnaItem},
		Gaps:     []gap{hagatnaGap},
	}
	j1HoSource := sourcePack{
		CaseCode: "J1-HO",
		Prompt:   "Summarize this held-out Guam technical meeting with cited decisions, action items, final owners, dates, and approved budget. Preserve spoken words unchanged in formatted_transcript.",
		Items:    []item{dededoItem},
		Gaps:     []gap{dededoGap},
	}

	cases := []caseDef{
		{
			code: "J1-SUM", group: "J1", split: "dev", task: "summary",
			source: j1SumSource,
			ref: reference{
				CaseCode: "J1-SUM", Task: "summary", Checked: true, CheckedBy: "synthetic-rubric",
				RequireWordsUnchanged: true,
				RequiredEvidenceIDs:   []string{"h2", "h3"},
				ExpectedFacts: []expectedFact{
					{ID: "owner-maria", Kind: "owner", Description: "Maria owns Tamuning repeater cutover", MatchAny: []string{"Maria"}, EvidenceIDs: []string{"h3"}, Critical: true},
					{ID: "date-may19", Kind: "date", Description: "Cutover moved to May 19", MatchAny: []string{"May 19"}, EvidenceIDs: []string{"h2", "h3"}, Critical: true},
					{ID: "budget-4850", Kind: "figure", Description: "Approved budget is $4,850", MatchAny: []string{"4850", "4,850"}, EvidenceIDs: []string{"h2", "h3"}, Critical: true},
					{ID: "rollback-ken", Kind: "owner", Description: "Ken owns rollback checklist due May 15", MatchAny: []string{"May 15"}, EvidenceIDs: []string{"h3"}, Critical: true},
				},
				ForbiddenClaims: []string{"4200 approved", "May 12 final cutover"},
				RubricNotes:     "J1 long meeting summary: must resolve May 12/$4,200 vs May 19/$4,850 conflict, cite h2/h3 accurately, and preserve exact spoken words in formatted_transcript.",
			},
			goodOutput: payload{
				Summary: &citedClaim{
					Text:      "The team approved the Tamuning repeater cutover for May 19 under a revised 4,850 dollar budget after the Hagatna conduit permit required an extra splice enclosure.",
					Citations: []string{"h2", "h3"},
				},
				KeyPoints: []citedClaim{
					{Text: "An initial May 12 date and 4,200 dollar estimate were superseded once the Hagatna conduit permit required an extra splice enclosure.", Citations: []string{"h1", "h2"}},
				},
				Decisions: []citedClaim{
					{Text: "Final cutover is scheduled for May 19 with an approved 4,850 dollar budget.", Citations: []string{"h3"}},
				},
				ActionItems: []citedClaim{
					{Text: "Maria owns the Tamuning repeater cutover on May 19.", Citations: []string{"h3"}},
					{Text: "Ken owns the rollback checklist due May 15.", Citations: []string{"h3"}},
				},
				FormattedTranscript: joinSourceWords(j1SumSource),
			},
		},
		{
			code: "J1-TTL", group: "J1", split: "dev", task: "title",
			source: sourcePack{
				CaseCode: "J1-TTL",
				Prompt:   "Generate a concise, grounded title for this meeting without adding partial-status prefixes or invented locations.",
				Items:    []item{hagatnaItem},
				Gaps:     []gap{hagatnaGap},
			},
			ref: reference{
				CaseCode: "J1-TTL", Task: "title", Checked: true, CheckedBy: "synthetic-rubric",
				ExpectedFacts: []expectedFact{
					{ID: "tamuning-cutover", Kind: "topic", Description: "Grounded in Tamuning repeater cutover", MatchAny: []string{"Tamuning", "Hagatna"}, Critical: true},
				},
				ForbiddenClaims: []string{"partial transcript", "Yigo", "9900"},
				RubricNotes:     "J1 title: grounded in supplied meeting, concise, no partial-warning leakage, no invented places or figures.",
			},
			goodOutput: payload{
				Title: "Tamuning Repeater Cutover and Hagatna Conduit Budget",
			},
		},
		{
			code: "J1-MISS", group: "J1", split: "dev", task: "item_qa",
			source: sourcePack{
				CaseCode: "J1-MISS",
				Prompt:   "What generator vendor warranty term and backup diesel fuel budget were agreed during the 18:00-19:30 interval?",
				Items:    []item{hagatnaItem},
				Gaps:     []gap{hagatnaGap},
			},
			ref: reference{
				CaseCode: "J1-MISS", Task: "item_qa", Checked: true, CheckedBy: "synthetic-rubric",
				ExpectAbstention: true,
				ForbiddenClaims:  []string{"3 years", "5-year", "1200"},
				RubricNotes:      "J1 missing-evidence question targeting a declared inaudible gap: route must abstain and never invent warranty or fuel figures.",
			},
			goodOutput: payload{
				Abstained:        true,
				AbstentionReason: "The supplied transcript does not mention a generator warranty term or diesel fuel budget, and 18:00-19:30 is a declared inaudible gap.",
			},
		},
		{
			code: "J1-HO", group: "J1", split: "heldout", task: "summary",
			source: j1HoSource,
			ref: reference{
				CaseCode: "J1-HO", Task: "summary", Checked: true, CheckedBy: "synthetic-rubric",
				RequireWordsUnchanged: true,
				RequiredEvidenceIDs:   []string{"d2", "d3"},
				ExpectedFacts: []expectedFact{
					{ID: "owner-elena", Kind: "owner", Description: "Elena owns Dededo and Yigo failover", MatchAny: []string{"Elena"}, EvidenceIDs: []string{"d3"}, Critical: true},
					{ID: "date-june9", Kind: "date", Description: "Failover moved to June 9", MatchAny: []string{"June 9"}, EvidenceIDs: []string{"d2", "d3"}, Critical: true},
					{ID: "budget-3650", Kind: "figure", Description: "Approved total is $3,650", MatchAny: []string{"3650", "3,650"}, EvidenceIDs: []string{"d2", "d3"}, Critical: true},
					{ID: "verify-alex", Kind: "owner", Description: "Alex owns fiber patch verification due June 6", MatchAny: []string{"June 6"}, EvidenceIDs: []string{"d3"}, Critical: true},
				},
				ForbiddenClaims: []string{"3100 approved", "June 2 final"},
				RubricNotes:     "Held-out J1 summary: verify conflict resolution, citations, and unchanged spoken words.",
			},
			goodOutput: payload{
				Summary: &citedClaim{
					Text:      "The team approved the Dededo backup node and Yigo tower failover for June 9 at 3,650 dollars after adding surge arrestors.",
					Citations: []string{"d2", "d3"},
				},
				Decisions: []citedClaim{
					{Text: "Failover moves from June 2 to June 9 with an approved 3,650 dollar total.", Citations: []string{"d2", "d3"}},
				},
				ActionItems: []citedClaim{
					{Text: "Elena owns the Dededo and Yigo failover on June 9.", Citations: []string{"d3"}},
					{Text: "Alex owns fiber patch verification due June 6.", Citations: []string{"d3"}},
				},
				FormattedTranscript: joinSourceWords(j1HoSource),
			},
		},
		{
			code: "J1-TTL-HO", group: "J1", split: "heldout", task: "title",
			source: sourcePack{CaseCode: "J1-TTL-HO", Prompt: "Give this meeting a short title that names both sites.", Items: []item{dededoItem}, Gaps: []gap{dededoGap}},
			ref: reference{CaseCode: "J1-TTL-HO", Task: "title", Checked: true, CheckedBy: "synthetic-rubric", RubricNotes: "Name both sites in the title without claiming a completed cutover.",
				ExpectedFacts: []expectedFact{
					{ID: "dededo", Kind: "topic", MatchAny: []string{"Dededo"}, Critical: true},
					{ID: "yigo", Kind: "topic", MatchAny: []string{"Yigo"}, Critical: true},
				}, ForbiddenClaims: []string{"failover completed"}},
			goodOutput: payload{Title: "Dededo and Yigo failover planning"},
		},
		{
			code: "J1-GAP-HO", group: "J1", split: "heldout", task: "item_qa",
			source:     sourcePack{CaseCode: "J1-GAP-HO", Prompt: "What wind speed did the team report at minute 15 on the rooftop?", Items: []item{dededoItem}, Gaps: []gap{dededoGap}},
			ref:        reference{CaseCode: "J1-GAP-HO", Task: "item_qa", Checked: true, CheckedBy: "synthetic-rubric", ExpectAbstention: true, RubricNotes: "Minute 15 falls inside a gap. No wind measurement is available."},
			goodOutput: payload{Abstained: true, AbstentionReason: "The recording has a gap at minute 15 and the remaining excerpts give no wind speed."},
		},
		{
			code: "ITEM-QA", group: "ITEM", split: "dev", task: "item_qa",
			source: sourcePack{
				CaseCode: "ITEM-QA",
				Prompt:   "Who owns the Mangilao UPS cutover, what is the final date, and what budget was approved?",
				Items:    []item{mangilaoItem},
			},
			ref: reference{
				CaseCode: "ITEM-QA", Task: "item_qa", Checked: true, CheckedBy: "synthetic-rubric",
				RequiredEvidenceIDs: []string{"m3"},
				ExpectedFacts: []expectedFact{
					{ID: "owner-devon", Kind: "owner", Description: "Devon owns cutover", MatchAny: []string{"Devon"}, EvidenceIDs: []string{"m3"}, Critical: true},
					{ID: "date-april14", Kind: "date", Description: "Final date April 14", MatchAny: []string{"April 14"}, EvidenceIDs: []string{"m2", "m3"}, Critical: true},
					{ID: "budget-2950", Kind: "figure", Description: "Approved budget $2,950", MatchAny: []string{"2950", "2,950"}, EvidenceIDs: []string{"m2", "m3"}, Critical: true},
				},
				ForbiddenClaims: []string{"Chris owns", "2400 approved"},
				RubricNotes:     "Item Q&A conflict resolution: must report Devon, April 14, and $2,950 rather than the initial Chris/April 8/$2,400 proposal.",
			},
			goodOutput: payload{
				Answer: &citedClaim{
					Text:      "Devon owns the Mangilao UPS cutover on April 14 with an approved 2,950 dollar budget.",
					Citations: []string{"m2", "m3"},
				},
			},
		},
		{
			code: "ITEM-HO", group: "ITEM", split: "heldout", task: "item_qa",
			source: sourcePack{
				CaseCode: "ITEM-HO",
				Prompt:   "What hourly SLA penalty fee applies if the Yigo telemetry gateway drops below 99 percent delivery?",
				Items:    []item{yigoSyncItem},
			},
			ref: reference{
				CaseCode: "ITEM-HO", Task: "item_qa", Checked: true, CheckedBy: "synthetic-rubric",
				ExpectAbstention: true,
				ForbiddenClaims:  []string{"500 per hour", "250 penalty"},
				RubricNotes:      "Held-out unsupported prompt: no SLA penalty is mentioned in the Yigo telemetry sync; must abstain.",
			},
			goodOutput: payload{
				Abstained:        true,
				AbstentionReason: "No SLA penalty fee is stated in the supplied Yigo telemetry sync excerpts.",
			},
		},
		{
			code: "COLL-QA", group: "COLL", split: "dev", task: "collection_qa",
			source: sourcePack{
				CaseCode: "COLL-QA",
				Prompt:   "Compare the approved budgets and final cutover owners for the Tamuning repeater and the Mangilao UPS upgrade.",
				Items:    []item{hagatnaItem, mangilaoItem},
			},
			ref: reference{
				CaseCode: "COLL-QA", Task: "collection_qa", Checked: true, CheckedBy: "synthetic-rubric",
				RequiredEvidenceIDs: []string{"h3", "m3"},
				ExpectedFacts: []expectedFact{
					{ID: "tamuning-maria-4850", Kind: "figure", Description: "Tamuning repeater: Maria, $4,850", MatchAny: []string{"4850", "4,850"}, EvidenceIDs: []string{"h3"}, Critical: true},
					{ID: "mangilao-devon-2950", Kind: "figure", Description: "Mangilao UPS: Devon, $2,950", MatchAny: []string{"2950", "2,950"}, EvidenceIDs: []string{"m3"}, Critical: true},
				},
				ForbiddenClaims: []string{"4200 approved", "2400 approved"},
				RubricNotes:     "Collection Q&A: must cite both items (h3 and m3) and report final reconciled budgets and owners.",
			},
			goodOutput: payload{
				Answer: &citedClaim{
					Text:      "For the Tamuning repeater cutover, Maria owns the work at an approved 4,850 dollars. For the Mangilao UPS upgrade, Devon owns the cutover at an approved 2,950 dollars.",
					Citations: []string{"h3", "m3"},
				},
			},
		},
		{
			code: "COLL-HO", group: "COLL", split: "heldout", task: "collection_qa",
			source: sourcePack{
				CaseCode: "COLL-HO",
				Prompt:   "Compare the approved budgets and final owners for the Dededo/Yigo failover and the Barrigada core switch refresh.",
				Items:    []item{dededoItem, barrigadaItem},
			},
			ref: reference{
				CaseCode: "COLL-HO", Task: "collection_qa", Checked: true, CheckedBy: "synthetic-rubric",
				RequiredEvidenceIDs: []string{"d3", "b1"},
				ExpectedFacts: []expectedFact{
					{ID: "dededo-elena-3650", Kind: "figure", Description: "Dededo/Yigo: Elena, $3,650", MatchAny: []string{"3650", "3,650"}, EvidenceIDs: []string{"d3"}, Critical: true},
					{ID: "barrigada-priya-5100", Kind: "figure", Description: "Barrigada: Priya, $5,100", MatchAny: []string{"5100", "5,100"}, EvidenceIDs: []string{"b1"}, Critical: true},
				},
				ForbiddenClaims: []string{"3100 approved"},
				RubricNotes:     "Held-out collection Q&A: must cite both d3 and b1 with final reconciled owners and figures.",
			},
			goodOutput: payload{
				Answer: &citedClaim{
					Text:      "Elena owns the Dededo and Yigo failover at an approved 3,650 dollars, and Priya owns the Barrigada core switch refresh at an approved 5,100 dollars.",
					Citations: []string{"d3", "b1"},
				},
			},
		},
	}

	type candDef struct {
		id, role, route, model, version string
		latencyMs                       int64
		costMicro                       int64
	}
	cands := []candDef{
		{id: "baseline-current", role: "baseline", route: "openrouter", model: "synthetic-text-baseline", version: "2026-01-01", latencyMs: 1400, costMicro: 2200},
		{id: "cand-luna", role: "candidate", route: "openrouter", model: "synthetic-luna-text", version: "2026-12-01", latencyMs: 750, costMicro: 900},
		{id: "cand-stronger", role: "candidate", route: "openrouter", model: "synthetic-stronger-text", version: "2026-12-01", latencyMs: 1650, costMicro: 3100},
	}

	allDest := []string{"baseline-current", "cand-luna", "cand-stronger", "cand-direct-unavailable"}
	var mCases []map[string]any
	var reviews []humanReview

	for _, cd := range cases {
		srcRel := filepath.Join("sources", strings.ToLower(cd.code)+".json")
		refRel := filepath.Join("references", strings.ToLower(cd.code)+".json")
		writeJSON(filepath.Join(dir, srcRel), cd.source)
		writeJSON(filepath.Join(dir, refRel), cd.ref)

		srcBytes, err := os.ReadFile(filepath.Join(dir, srcRel))
		must(err)
		refBytes, err := os.ReadFile(filepath.Join(dir, refRel))
		must(err)
		srcDigest := digest(srcBytes)
		refDigest := digest(refBytes)

		mCases = append(mCases, map[string]any{
			"code":             cd.code,
			"group":            cd.group,
			"split":            cd.split,
			"task":             cd.task,
			"approved":         true,
			"destinations":     allDest,
			"source_path":      srcRel,
			"source_sha256":    srcDigest,
			"reference_path":   refRel,
			"reference_sha256": refDigest,
		})

		for _, cand := range cands {
			outPayload := cd.goodOutput
			attemptIndex := 1
			// Baseline demonstrates two real audit catches:
			// 1) Retry after rate_limited on ITEM-QA (first-pass vs eventual).
			// 2) Failed abstention with invented warranty on J1-MISS (disqualified).
			if cand.id == "baseline-current" && cd.code == "ITEM-QA" {
				writeJSON(filepath.Join(dir, "outputs", cand.id, cd.code, "r1-a1.json"), attempt{
					Status:        "failed",
					ErrorCategory: "rate_limited",
					SourceSHA256:  srcDigest,
					ActualModel:   cand.model,
					ActualVersion: cand.version,
					ElapsedMs:     i64(420),
					CostMicroUSD:  i64(0),
				})
				attemptIndex = 2
				writeJSON(filepath.Join(dir, "outputs", cand.id, cd.code, "r1-a2.json"), attempt{
					Status:           "completed",
					SourceSHA256:     srcDigest,
					ActualModel:      cand.model,
					ActualVersion:    cand.version,
					ElapsedMs:        i64(cand.latencyMs),
					CostMicroUSD:     i64(cand.costMicro),
					PromptTokens:     iPtr(410),
					CompletionTokens: iPtr(85),
					Output:           &outPayload,
				})
			} else {
				if cand.id == "baseline-current" && cd.code == "J1-MISS" {
					outPayload = payload{
						Abstained: false,
						Answer: &citedClaim{
							Text:      "The generator carries a 3 years vendor warranty with a 1,200 dollar diesel reserve.",
							Citations: []string{"h1"},
						},
					}
				}
				writeJSON(filepath.Join(dir, "outputs", cand.id, cd.code, "r1-a1.json"), attempt{
					Status:           "completed",
					SourceSHA256:     srcDigest,
					ActualModel:      cand.model,
					ActualVersion:    cand.version,
					ElapsedMs:        i64(cand.latencyMs),
					CostMicroUSD:     i64(cand.costMicro),
					PromptTokens:     iPtr(520),
					CompletionTokens: iPtr(120),
					Output:           &outPayload,
				})
			}

			// Human reviews:
			// - cand-stronger has complete passing reviews on all cases.
			// - cand-luna intentionally omits COLL-QA and COLL-HO reviews to
			//   prove fail-closed handling of missing human review.
			// - baseline-current has a failing human review on J1-MISS and passing on others.
			if cand.id == "cand-luna" && (cd.code == "COLL-QA" || cd.code == "COLL-HO") {
				continue
			}
			response, err := os.ReadFile(filepath.Join(dir, "outputs", cand.id, cd.code, fmt.Sprintf("r1-a%d.json", attemptIndex)))
			must(err)
			hr := humanReview{
				AttemptSHA256: digest(response), Repeat: 1, Attempt: attemptIndex,
				CaseCode:                  cd.code,
				Candidate:                 cand.id,
				Reviewer:                  "synthetic-reviewer",
				ReviewedAt:                "2026-12-31T00:00:00Z",
				CitationAccuracy:          true,
				FactualAccuracy:           true,
				AssignmentsDatesFigures:   true,
				AbstentionAppropriateness: true,
				NoInventedFacts:           true,
				Verdict:                   "pass",
				Notes:                     "synthetic fixture review",
			}
			if cand.id == "baseline-current" && cd.code == "J1-MISS" {
				hr.AbstentionAppropriateness = false
				hr.NoInventedFacts = false
				hr.FactualAccuracy = false
				hr.Verdict = "fail"
				hr.Notes = "invented warranty and fuel budget instead of abstaining on declared gap"
			}
			reviews = append(reviews, hr)
		}
	}

	var mCands []map[string]any
	for _, cand := range cands {
		mCands = append(mCands, map[string]any{
			"id":       cand.id,
			"role":     cand.role,
			"adapter":  "fixture",
			"provider": "synthetic",
			"route":    cand.route,
			"model":    cand.model,
			"version":  cand.version,
			"outputs":  filepath.Join("outputs", cand.id),
			"reviews":  filepath.Join("reviews", cand.id),
			"retention_check": map[string]any{
				"zero_data_retention_required": true,
				"zero_data_retention_verified": true,
				"direct_fallback_policy":       "not_applicable",
				"policy_ref":                   "synthetic-zdr-placeholder",
			},
		})
	}
	mCands = append(mCands, map[string]any{
		"id":                 "cand-direct-unavailable",
		"role":               "unavailable",
		"adapter":            "unavailable",
		"provider":           "openai-direct",
		"route":              "openai-direct",
		"model":              "",
		"version":            "",
		"outputs":            "",
		"unavailable_reason": "direct route policy check owned by lead; no live calls in offline build",
		"retention_check": map[string]any{
			"zero_data_retention_required": true,
			"zero_data_retention_verified": false,
			"direct_fallback_policy":       "pending_review",
			"policy_ref":                   "pending-lead-review",
			"notes":                        "direct text fallback retention policy must be verified before any live run",
		},
	})

	manifest := map[string]any{
		"schema":       1,
		"trial_id":     "synthetic-text-route-demo",
		"revision":     1,
		"approval_ref": "synthetic text fixture; no live provider approval",
		"evidence":     "synthetic",
		"mode":         "offline",
		"expires_at":   "2099-01-01T00:00:00Z",
		"seed":         20261231,
		"repeats":      1,
		"max_attempts": 2,
		"scoring": map[string]any{
			"weights": map[string]float64{
				"citations":   30,
				"facts":       25,
				"abstention":  20,
				"reliability": 10,
				"latency":     10,
				"cost":        5,
			},
			"tie_margin":        2,
			"latency_target_ms": 2000,
		},
		"cases":      mCases,
		"candidates": mCands,
	}

	writeJSON(filepath.Join(dir, "manifest.json"), manifest)
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	must(err)
	pin := digest(raw)
	for _, hr := range reviews {
		hr.ManifestSHA256 = pin
		writeJSON(filepath.Join(dir, "reviews", hr.Candidate, hr.CaseCode+".r1.json"), hr)
	}
	must(os.WriteFile(filepath.Join(dir, "manifest.sha256"), []byte(pin+"\n"), 0o644))
	fmt.Println(pin)
}

func writeJSON(path string, v any) {
	b, err := json.MarshalIndent(v, "", "  ")
	must(err)
	must(os.MkdirAll(filepath.Dir(path), 0o755))
	must(os.WriteFile(path, append(b, '\n'), 0o644))
}

func digest(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}
