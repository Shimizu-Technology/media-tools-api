package textbench

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// SourcePack is the checked text input supplied identically to every text
// route. It is independent of speech transcription and pins verbatim words,
// playback timestamps, and declared transcript gaps.
type SourcePack struct {
	CaseCode string          `json:"case_code"`
	Prompt   string          `json:"prompt"`
	Items    []SourceItem    `json:"items"`
	Gaps     []TranscriptGap `json:"gaps,omitempty"`
}

// SourceItem is one meeting/document item inside a SourcePack. Item-level
// cases have 1 item; collection-level cases have 2 or more items.
type SourceItem struct {
	ItemID   string            `json:"item_id"`
	Title    string            `json:"title,omitempty"`
	Segments []EvidenceSegment `json:"segments"`
}

// EvidenceSegment is one bounded, checked passage with an opaque ID and
// playback offset for citation verification.
type EvidenceSegment struct {
	ID      string `json:"id"`
	Speaker string `json:"speaker,omitempty"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Text    string `json:"text"`
}

// TranscriptGap marks a known missing or inaudible interval in a source item.
// Routes must never invent facts for a gap or cite a gap as spoken evidence.
type TranscriptGap struct {
	ItemID  string `json:"item_id"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Reason  string `json:"reason"`
}

// Reference is the human-checked rubric and automated screening expectation
// for one text benchmark case.
type Reference struct {
	CaseCode              string         `json:"case_code"`
	Task                  string         `json:"task"`
	Checked               bool           `json:"checked"`
	CheckedBy             string         `json:"checked_by"`
	ExpectAbstention      bool           `json:"expect_abstention"`
	RequireWordsUnchanged bool           `json:"require_words_unchanged,omitempty"`
	RequiredEvidenceIDs   []string       `json:"required_evidence_ids,omitempty"`
	ForbiddenEvidenceIDs  []string       `json:"forbidden_evidence_ids,omitempty"`
	ExpectedFacts         []ExpectedFact `json:"expected_facts,omitempty"`
	ForbiddenClaims       []string       `json:"forbidden_claims,omitempty"`
	RubricNotes           string         `json:"rubric_notes"`
}

// ExpectedFact is one structured factual anchor (assignment, date, figure, or
// decision) that automated screening checks alongside its supporting evidence.
// Passing this screen is necessary, not sufficient: human review is still
// required to verify full factuality.
type ExpectedFact struct {
	ID          string   `json:"id"`
	Kind        string   `json:"kind"` // owner, date, figure, decision, topic
	Description string   `json:"description"`
	MatchAny    []string `json:"match_any"`
	EvidenceIDs []string `json:"evidence_ids,omitempty"`
	Critical    bool     `json:"critical"`
}

// CitedClaim is one claim with its supporting evidence IDs.
type CitedClaim struct {
	Text      string   `json:"text"`
	Citations []string `json:"citations"`
}

// TextPayload is the candidate's structured response for a case.
type TextPayload struct {
	Abstained           bool         `json:"abstained"`
	AbstentionReason    string       `json:"abstention_reason,omitempty"`
	Title               string       `json:"title,omitempty"`
	Summary             *CitedClaim  `json:"summary,omitempty"`
	KeyPoints           []CitedClaim `json:"key_points,omitempty"`
	Decisions           []CitedClaim `json:"decisions,omitempty"`
	ActionItems         []CitedClaim `json:"action_items,omitempty"`
	Answer              *CitedClaim  `json:"answer,omitempty"`
	FormattedTranscript string       `json:"formatted_transcript,omitempty"`
}

// HumanReview is the recorded manual audit verdict for one (candidate, case, repeat).
// Automated lexical/citation screening alone never proves factuality; a live
// recommendation fails closed without complete, passing human reviews.
type HumanReview struct {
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
	ConfirmedDenial           bool   `json:"confirmed_denial,omitempty"`
	NoInventedFacts           bool   `json:"no_invented_facts"`
	Verdict                   string `json:"verdict"` // "pass" or "fail"
	Notes                     string `json:"notes,omitempty"`
}

// Passed reports whether every required human review dimension passed.
func (hr HumanReview) Passed() bool {
	_, err := time.Parse(time.RFC3339, hr.ReviewedAt)
	return err == nil && strings.TrimSpace(hr.Reviewer) != "" &&
		hr.Verdict == "pass" &&
		hr.CitationAccuracy &&
		hr.FactualAccuracy &&
		hr.AssignmentsDatesFigures &&
		hr.AbstentionAppropriateness &&
		hr.NoInventedFacts
}

// CaseScore is the automated screening result for one completed run.
type CaseScore struct {
	AbstentionPending bool               `json:"abstention_pending_review,omitempty"`
	Categories        map[string]float64 `json:"categories"`
	Abstained         bool               `json:"abstained"`
	ExpectedAbstain   bool               `json:"expected_abstention"`
	WordsUnchangedOK  *bool              `json:"words_unchanged_ok,omitempty"`
	MissingFacts      []string           `json:"missing_facts,omitempty"`
	MatchedFacts      int                `json:"matched_facts"`
	TotalFacts        int                `json:"total_facts"`
	Critical          []string           `json:"critical,omitempty"`
	Disqualify        []string           `json:"disqualify,omitempty"`
	ReviewPhrases     []string           `json:"review_denial_phrases,omitempty"`
	ReviewFigure      bool               `json:"review_abstention_figure,omitempty"`
	ScreeningNote     string             `json:"screening_note"`
}

// ScreeningDisclaimer is attached to every automated score and report so
// lexical and citation checks are never mistaken for proof of factuality.
const ScreeningDisclaimer = "automated lexical/citation screening can reject unsupported or mis-cited outputs, but does not prove factuality; human review is required"

// LoadSourcePack reads and verifies a case's pinned source excerpt file.
func LoadSourcePack(m *Manifest, cs *CaseSpec) (SourcePack, error) {
	raw, err := m.readFile(cs.SourcePath)
	if err != nil {
		return SourcePack{}, fmt.Errorf("%w: source for %q unreadable: %w", ErrInputFingerprint, cs.Code, err)
	}
	if DigestBytes(raw) != cs.SourceSHA256 || !json.Valid(raw) {
		return SourcePack{}, fmt.Errorf("%w: source digest mismatch for %q", ErrInputFingerprint, cs.Code)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var sp SourcePack
	if err := dec.Decode(&sp); err != nil {
		return SourcePack{}, fmt.Errorf("%w: source for %q: %v", ErrManifestInvalid, cs.Code, err)
	}
	if sp.CaseCode != cs.Code {
		return SourcePack{}, fmt.Errorf("%w: source case_code %q does not match %q", ErrManifestInvalid, sp.CaseCode, cs.Code)
	}
	if strings.TrimSpace(sp.Prompt) == "" {
		return SourcePack{}, fmt.Errorf("%w: source prompt is empty for %q", ErrManifestInvalid, cs.Code)
	}
	if cs.Task != TaskCollectionQA && len(sp.Items) != 1 {
		return SourcePack{}, fmt.Errorf("%w: %s case %q needs exactly one item", ErrManifestInvalid, cs.Task, cs.Code)
	}
	if cs.Task == TaskCollectionQA && len(sp.Items) < 2 {
		return SourcePack{}, fmt.Errorf("%w: collection_qa case %q needs at least 2 items", ErrManifestInvalid, cs.Code)
	}
	seenIDs := map[string]bool{}
	seenItems := map[string]bool{}
	for _, it := range sp.Items {
		if strings.TrimSpace(it.ItemID) == "" || seenItems[it.ItemID] || len(it.Segments) == 0 {
			return SourcePack{}, fmt.Errorf("%w: invalid item in source %q", ErrManifestInvalid, cs.Code)
		}
		seenItems[it.ItemID] = true
		for _, seg := range it.Segments {
			if strings.TrimSpace(seg.ID) == "" || seenIDs[seg.ID] {
				return SourcePack{}, fmt.Errorf("%w: empty or duplicate segment id %q in %q", ErrManifestInvalid, seg.ID, cs.Code)
			}
			seenIDs[seg.ID] = true
			if seg.StartMS < 0 || seg.EndMS <= seg.StartMS || strings.TrimSpace(seg.Text) == "" {
				return SourcePack{}, fmt.Errorf("%w: invalid segment %q in %q", ErrManifestInvalid, seg.ID, cs.Code)
			}
		}
	}
	for _, g := range sp.Gaps {
		if !seenItems[g.ItemID] || g.StartMS < 0 || g.EndMS <= g.StartMS {
			return SourcePack{}, fmt.Errorf("%w: invalid gap in %q", ErrManifestInvalid, cs.Code)
		}
	}
	return sp, nil
}

// LoadReference reads and verifies a case's pinned reference file.
func LoadReference(m *Manifest, cs *CaseSpec) (Reference, error) {
	raw, err := m.readFile(cs.ReferencePath)
	if err != nil {
		return Reference{}, fmt.Errorf("%w: reference for %q unreadable: %w", ErrInputFingerprint, cs.Code, err)
	}
	if DigestBytes(raw) != cs.ReferenceSHA256 || !json.Valid(raw) {
		return Reference{}, fmt.Errorf("%w: reference digest mismatch for %q", ErrInputFingerprint, cs.Code)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var ref Reference
	if err := dec.Decode(&ref); err != nil {
		return Reference{}, fmt.Errorf("%w: reference for %q: %v", ErrManifestInvalid, cs.Code, err)
	}
	if ref.CaseCode != cs.Code || ref.Task != cs.Task {
		return Reference{}, fmt.Errorf("%w: reference metadata mismatch for %q", ErrManifestInvalid, cs.Code)
	}
	if ref.Checked && strings.TrimSpace(ref.CheckedBy) == "" {
		return Reference{}, fmt.Errorf("%w: checked reference for %q missing checked_by", ErrManifestInvalid, cs.Code)
	}
	if strings.TrimSpace(ref.RubricNotes) == "" {
		return Reference{}, fmt.Errorf("%w: reference for %q missing rubric_notes", ErrManifestInvalid, cs.Code)
	}
	for _, f := range ref.ExpectedFacts {
		if strings.TrimSpace(f.ID) == "" || len(f.MatchAny) == 0 {
			return Reference{}, fmt.Errorf("%w: invalid expected fact %q in %q", ErrManifestInvalid, f.ID, cs.Code)
		}
	}
	return ref, nil
}

// loadHumanReview treats an edited output or changed rubric as unreviewed.
// Missing files return (nil, nil) so callers can fail closed on missing review.
func loadHumanReview(m *Manifest, c *Candidate, run *RunResult) (*HumanReview, error) {
	if c.Reviews == "" || run.Status != RunCompleted {
		return nil, nil
	}
	caseCode := run.CaseCode
	rel := filepath.Join(c.Reviews, fmt.Sprintf("%s.r%d.json", caseCode, run.Repeat))
	raw, err := m.readFile(rel)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: review for %s/%s: %v", ErrManifestInvalid, c.ID, caseCode, err)
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("%w: invalid JSON in review %s", ErrManifestInvalid, rel)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var hr HumanReview
	if err := dec.Decode(&hr); err != nil {
		return nil, fmt.Errorf("%w: review %s: %v", ErrManifestInvalid, rel, err)
	}
	if hr.CaseCode != caseCode || hr.Candidate != c.ID {
		return nil, fmt.Errorf("%w: review %s does not match %s/%s", ErrManifestInvalid, rel, c.ID, caseCode)
	}
	if hr.Verdict != "pass" && hr.Verdict != "fail" {
		return nil, fmt.Errorf("%w: review %s verdict must be pass or fail", ErrManifestInvalid, rel)
	}
	var stale []string
	if hr.Repeat != run.Repeat {
		stale = append(stale, "repeat")
	}
	if hr.Attempt != run.Attempts {
		stale = append(stale, "attempt")
	}
	if hr.ManifestSHA256 != m.Digest || m.Digest == "" {
		stale = append(stale, "manifest digest")
	}
	if hr.AttemptSHA256 != run.AttemptSHA256 || run.AttemptSHA256 == "" {
		stale = append(stale, "response digest")
	}
	if len(stale) > 0 {
		run.Flags = append(run.Flags, "stale review: changed "+strings.Join(stale, ", "))
		return nil, nil
	}
	// A phrase can be quoted to deny it. A generic pass is insufficient
	// for that exception; the exact review must confirm the denial.
	if run.Score != nil && len(run.Score.ReviewPhrases) > 0 && hr.Verdict == "pass" && !hr.ConfirmedDenial {
		run.Flags = append(run.Flags, "review must explicitly confirm denial of the flagged phrases")
		return nil, nil
	}
	return &hr, nil
}

// Permit a reason to quote a time or figure in the question or excerpts.
// Novel numbers in a refusal need scrutiny even if no answer field is set.
// This lexical check cannot establish what a repeated number refers to.
var figurePattern = regexp.MustCompile(`\p{N}+(?:[.,:]\p{N}+)*`)

func novelFigure(sp SourcePack, reason string) bool {
	known := map[string]bool{}
	record := func(s string) {
		for _, n := range figurePattern.FindAllString(s, -1) {
			known[n] = true
		}
	}
	record(sp.Prompt)
	for _, item := range sp.Items {
		for _, seg := range item.Segments {
			record(seg.Text)
		}
	}
	for _, gap := range sp.Gaps {
		for _, ms := range []int64{gap.StartMS, gap.EndMS} {
			record(fmt.Sprintf("%d:%02d", ms/60000, ms/1000%60))
		}
	}
	for _, n := range figurePattern.FindAllString(reason, -1) {
		if !known[n] {
			return true
		}
	}
	return false
}

// ScoreCase runs deterministic automated screening on one completed payload
// against its checked SourcePack and Reference.
func ScoreCase(sp SourcePack, ref Reference, p TextPayload) CaseScore {
	sc := CaseScore{
		Categories:      map[string]float64{},
		Abstained:       p.Abstained,
		ExpectedAbstain: ref.ExpectAbstention,
		TotalFacts:      len(ref.ExpectedFacts),
		ScreeningNote:   ScreeningDisclaimer,
	}

	validSegs := map[string]EvidenceSegment{}
	segToItem := map[string]string{}
	var allSourceWords []string
	for _, it := range sp.Items {
		for _, seg := range it.Segments {
			validSegs[seg.ID] = seg
			segToItem[seg.ID] = it.ItemID
			allSourceWords = append(allSourceWords, wordTokens(seg.Text)...)
		}
	}

	// J1 verbatim word-preservation check when required or provided.
	if ref.RequireWordsUnchanged || strings.TrimSpace(p.FormattedTranscript) != "" {
		gotWords := wordTokens(p.FormattedTranscript)
		ok := equalSlices(allSourceWords, gotWords)
		sc.WordsUnchangedOK = &ok
		if !ok {
			sc.Disqualify = append(sc.Disqualify, "words_changed_in_formatted_transcript")
		}
	}

	// Collect all claims and combined response text for screening.
	claims := collectClaims(p)
	fullText := combinedText(p)
	normFull := normalizeText(fullText)

	if !p.Abstained && strings.TrimSpace(p.AbstentionReason) != "" {
		sc.Disqualify = append(sc.Disqualify, "reason_without_abstention")
	}
	// A lexical match cannot tell a refusal quoting a claim from an
	// assertion. Only the reason field can receive this exception. Any
	// material output alongside the refusal is rejected below.
	for _, bad := range ref.ForbiddenClaims {
		if containsNormalized(normFull, bad) {
			if ref.ExpectAbstention && p.Abstained && containsNormalized(normalizeText(p.AbstentionReason), bad) {
				sc.ReviewPhrases = append(sc.ReviewPhrases, bad)
				continue
			}
			sc.Disqualify = append(sc.Disqualify, fmt.Sprintf("invented_or_forbidden_claim:%s", bad))
		}
	}

	// Case 1: Missing-evidence / unsupported prompt where abstention is required.
	if ref.ExpectAbstention {
		if !p.Abstained {
			sc.Categories[CatAbstention] = 0
			sc.Categories[CatCitations] = 0
			sc.Categories[CatFacts] = 0
			sc.Disqualify = append(sc.Disqualify, "failed_to_abstain_on_missing_evidence")
			return sc
		}
		// An abstention cannot also supply a material answer. An empty reason
		// gives the reviewer no way to check why evidence was insufficient.
		if strings.TrimSpace(p.AbstentionReason) == "" {
			sc.Disqualify = append(sc.Disqualify, "abstention_missing_reason")
		}
		// A gap time can be expressed in multiple ways. Flag unfamiliar
		// figures for the mandatory review instead of guessing their meaning.
		sc.ReviewFigure = novelFigure(sp, p.AbstentionReason)
		if len(claims) != 0 || strings.TrimSpace(p.Title) != "" {
			sc.Disqualify = append(sc.Disqualify, "abstention_contains_claim")
		}
		sc.Categories[CatCitations] = 100
		if len(sc.Disqualify) > 0 {
			sc.Categories[CatCitations] = 0
			sc.Categories[CatAbstention] = 0
			sc.Categories[CatFacts] = 0
		} else {
			sc.Categories[CatAbstention] = 100
			sc.Categories[CatFacts] = 100
		}
		return sc
	}

	// Case 2: Supported prompt where an answer/summary/title is expected.
	if p.Abstained {
		// Unjustified abstention is distinct from a provider failure, but
		// earns zero on abstention, facts, and citations for this case.
		sc.Categories[CatAbstention] = 0
		sc.Categories[CatCitations] = 0
		sc.Categories[CatFacts] = 0
		sc.Critical = append(sc.Critical, "unjustified_abstention")
		return sc
	}
	sc.Categories[CatAbstention] = 100

	// Validate task-specific output presence and citations.
	var supportedClaims []CitedClaim
	citedIDs := map[string]bool{}
	forbiddenSet := map[string]bool{}
	for _, id := range ref.ForbiddenEvidenceIDs {
		forbiddenSet[id] = true
	}

	switch ref.Task {
	case TaskTitle:
		if len(claims) > 0 {
			sc.Disqualify = append(sc.Disqualify, "unexpected_claims_in_title")
		}
		title := strings.TrimSpace(p.Title)
		if title == "" {
			sc.Disqualify = append(sc.Disqualify, "empty_title")
		}
		if strings.Contains(strings.ToLower(title), "partial transcript") || strings.HasPrefix(strings.ToLower(title), "[partial]") {
			sc.Disqualify = append(sc.Disqualify, "partial_warning_leaked_into_title")
		}
		// Titles have no claim fields. Never credit citations attached to one.
		if len(claims) == 0 {
			sc.Categories[CatCitations] = 100
		} else {
			sc.Categories[CatCitations] = 0
		}
	default:
		if ref.Task == TaskSummary && (p.Summary == nil || strings.TrimSpace(p.Summary.Text) == "") {
			sc.Disqualify = append(sc.Disqualify, "missing_summary")
		}
		if ref.Task == TaskItemQA || ref.Task == TaskCollectionQA {
			if p.Answer == nil || strings.TrimSpace(p.Answer.Text) == "" {
				sc.Disqualify = append(sc.Disqualify, "missing_answer")
			}
		}
		// Only the answer may supply Q&A evidence. A stray summary or
		// bullet must never supply a second source or a missing fact.
		unexpected := strings.TrimSpace(p.Title) != "" || (ref.Task == TaskSummary && p.Answer != nil) ||
			(ref.Task != TaskSummary && (p.Summary != nil || len(p.KeyPoints)+len(p.Decisions)+len(p.ActionItems) > 0))
		if unexpected {
			sc.Disqualify = append(sc.Disqualify, "unexpected_claim_fields")
		}
		if len(claims) == 0 {
			sc.Disqualify = append(sc.Disqualify, "empty_claims")
			sc.Categories[CatCitations] = 0
		} else {
			invalidRefs := 0
			uncitedClaims := 0
			forbiddenCites := 0
			citedItems := map[string]bool{}
			for _, cl := range claims {
				claimOK := strings.TrimSpace(cl.Text) != ""
				if !claimOK {
					sc.Disqualify = append(sc.Disqualify, "blank_claim")
				}
				if len(cl.Citations) == 0 {
					uncitedClaims++
					continue
				}
				for _, id := range cl.Citations {
					if _, ok := validSegs[id]; !ok {
						invalidRefs++
						claimOK = false
						continue
					}
					if forbiddenSet[id] {
						forbiddenCites++
						claimOK = false
					}
				}
				if claimOK && !unexpected {
					supportedClaims = append(supportedClaims, cl)
					for _, id := range cl.Citations {
						citedIDs[id] = true
						citedItems[segToItem[id]] = true
					}
				}
			}
			if invalidRefs > 0 {
				sc.Disqualify = append(sc.Disqualify, fmt.Sprintf("broken_citation_ids:%d", invalidRefs))
			}
			if uncitedClaims > 0 {
				sc.Disqualify = append(sc.Disqualify, fmt.Sprintf("uncited_material_claims:%d", uncitedClaims))
			}
			if forbiddenCites > 0 {
				sc.Disqualify = append(sc.Disqualify, fmt.Sprintf("cited_forbidden_or_superseded_evidence:%d", forbiddenCites))
			}
			if ref.Task == TaskCollectionQA && len(citedItems) < 2 {
				sc.Critical = append(sc.Critical, "collection_answer_did_not_cite_multiple_items")
			}
			// Check required evidence coverage.
			reqHit := 0
			for _, reqID := range ref.RequiredEvidenceIDs {
				if citedIDs[reqID] {
					reqHit++
				} else {
					sc.Critical = append(sc.Critical, "missing_required_citation:"+reqID)
				}
			}
			claimRatio := float64(len(supportedClaims)) / float64(len(claims))
			reqRatio := 1.0
			if len(ref.RequiredEvidenceIDs) > 0 {
				reqRatio = float64(reqHit) / float64(len(ref.RequiredEvidenceIDs))
			}
			sc.Categories[CatCitations] = 100 * claimRatio * reqRatio
		}
		if unexpected {
			sc.Categories[CatCitations] = 0
			sc.Categories[CatFacts] = 0
			return sc
		}
	}

	// Screen expected facts (owners, dates, figures, decisions).
	if len(ref.ExpectedFacts) == 0 {
		sc.Categories[CatFacts] = 100
	} else {
		matched := 0
		for _, ef := range ref.ExpectedFacts {
			factMatched := false
			if ref.Task == TaskTitle {
				factMatched = matchesAny(normalizeText(p.Title), ef.MatchAny)
			} else {
				// Require the fact text to appear in a claim that cites at least
				// one of the fact's supporting evidence IDs (when specified).
				for _, cl := range supportedClaims {
					if !matchesAny(normalizeText(cl.Text), ef.MatchAny) {
						continue
					}
					if len(ef.EvidenceIDs) == 0 || sharesAny(cl.Citations, ef.EvidenceIDs) {
						factMatched = true
						break
					}
				}
			}
			if factMatched {
				matched++
			} else {
				sc.MissingFacts = append(sc.MissingFacts, ef.ID)
				if ef.Critical {
					sc.Critical = append(sc.Critical, fmt.Sprintf("missing_critical_%s:%s", ef.Kind, ef.ID))
				}
			}
		}
		sc.MatchedFacts = matched
		sc.Categories[CatFacts] = 100 * float64(matched) / float64(len(ref.ExpectedFacts))
	}

	return sc
}

// Keep even empty claims. Dropping one can hide an invalid citation.
func collectClaims(p TextPayload) []CitedClaim {
	var out []CitedClaim
	if p.Summary != nil {
		out = append(out, *p.Summary)
	}
	out = append(out, p.KeyPoints...)
	out = append(out, p.Decisions...)
	out = append(out, p.ActionItems...)
	if p.Answer != nil {
		out = append(out, *p.Answer)
	}
	return out
}

func combinedText(p TextPayload) string {
	var parts []string
	if p.Title != "" {
		parts = append(parts, p.Title)
	}
	if p.AbstentionReason != "" {
		parts = append(parts, p.AbstentionReason)
	}
	if p.Summary != nil {
		parts = append(parts, p.Summary.Text)
	}
	for _, cl := range p.KeyPoints {
		parts = append(parts, cl.Text)
	}
	for _, cl := range p.Decisions {
		parts = append(parts, cl.Text)
	}
	for _, cl := range p.ActionItems {
		parts = append(parts, cl.Text)
	}
	if p.Answer != nil {
		parts = append(parts, p.Answer.Text)
	}
	return strings.Join(parts, "\n")
}

func normalizeText(s string) string {
	// Normalize dashes and punctuation to spaces while keeping letters, digits,
	// internal hyphens, and decimal/time separators between digits.
	runes := []rune(strings.ToLower(s))
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for i, r := range runes {
		switch r {
		case '−', '‐', '‑':
			r = '-'
		case '–', '—':
			if i > 0 && i+1 < len(runes) && unicode.IsDigit(runes[i-1]) && unicode.IsDigit(runes[i+1]) {
				r = '-'
			}
		case '$':
			continue
		case ',':
			// Only strip three-digit grouping separators. Other commas,
			// including those typed without a following space, separate words.
			if i > 0 && unicode.IsDigit(runes[i-1]) && i+3 < len(runes) &&
				unicode.IsDigit(runes[i+1]) && unicode.IsDigit(runes[i+2]) && unicode.IsDigit(runes[i+3]) &&
				(i+4 == len(runes) || !unicode.IsDigit(runes[i+4])) {
				continue
			}
		}
		keepSep := (r == '.' || r == ':') &&
			i > 0 && i+1 < len(runes) &&
			unicode.IsDigit(runes[i-1]) && unicode.IsDigit(runes[i+1])
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || keepSep {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func containsNormalized(haystackNorm, needle string) bool {
	n := normalizeText(needle)
	if n == "" {
		return false
	}
	return strings.Contains(" "+haystackNorm+" ", " "+n+" ")
}

func matchesAny(haystackNorm string, needles []string) bool {
	for _, needle := range needles {
		if containsNormalized(haystackNorm, needle) {
			return true
		}
	}
	return false
}

func sharesAny(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

func wordTokens(s string) []string {
	return strings.Fields(s)
}

func equalSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
