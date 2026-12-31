package textbench

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Evidence, mode, split, task, and adapter constants.
const (
	EvidenceSynthetic = "synthetic"
	EvidenceLive      = "live"

	ModeOffline = "offline"
	ModeLive    = "live"

	SplitDev     = "dev"
	SplitHeldOut = "heldout"

	TaskSummary      = "summary"
	TaskTitle        = "title"
	TaskItemQA       = "item_qa"
	TaskCollectionQA = "collection_qa"

	AdapterFixture     = "fixture"
	AdapterUnavailable = "unavailable"

	RoleBaseline    = "baseline"
	RoleCandidate   = "candidate"
	RoleUnavailable = "unavailable"

	DirectPolicyNotApplicable   = "not_applicable"
	DirectPolicyVerifiedApprove = "verified_approved"
	DirectPolicyPendingReview   = "pending_review"
	DirectPolicyBlocked         = "blocked"
)

// Score category keys.
const (
	CatCitations  = "citations"
	CatFacts      = "facts"
	CatAbstention = "abstention"
	CatReliable   = "reliability"
	CatLatency    = "latency"
	CatCost       = "cost"
)

// AllCategories is the fixed display order for text benchmark categories.
var AllCategories = []string{CatCitations, CatFacts, CatAbstention, CatReliable, CatLatency, CatCost}

// Clock provides the current time for expiry and report timestamps.
type Clock interface{ Now() time.Time }

// SystemClock uses the host wall clock.
type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

// Manifest is the reviewed, digest-pinned definition of one offline text
// comparison trial.
type Manifest struct {
	Schema      int         `json:"schema"`
	TrialID     string      `json:"trial_id"`
	Revision    int         `json:"revision"`
	ApprovalRef string      `json:"approval_ref"`
	Evidence    string      `json:"evidence"`
	Mode        string      `json:"mode"`
	ExpiresAt   time.Time   `json:"expires_at"`
	Seed        int64       `json:"seed"`
	Repeats     int         `json:"repeats"`
	MaxAttempts int         `json:"max_attempts"`
	Scoring     Scoring     `json:"scoring"`
	Cases       []CaseSpec  `json:"cases"`
	Candidates  []Candidate `json:"candidates"`

	// Set by LoadManifest, never read from JSON.
	Digest string `json:"-"`
	Dir    string `json:"-"`
}

// Scoring holds predeclared weights and latency target frozen by the manifest.
type Scoring struct {
	Weights         map[string]float64 `json:"weights"`
	TieMargin       float64            `json:"tie_margin"`
	LatencyTargetMs float64            `json:"latency_target_ms"`
}

// CaseSpec defines one comparable text evaluation case (summary, title,
// item_qa, or collection_qa) over a pinned checked source excerpt file.
type CaseSpec struct {
	Code            string   `json:"code"`
	Group           string   `json:"group"`
	Split           string   `json:"split"`
	Task            string   `json:"task"`
	Approved        bool     `json:"approved"`
	Destinations    []string `json:"destinations"`
	SourcePath      string   `json:"source_path"`
	SourceSHA256    string   `json:"source_sha256"`
	ReferencePath   string   `json:"reference_path"`
	ReferenceSHA256 string   `json:"reference_sha256"`
}

// RetentionCheck records the privacy and retention status of a text route.
// Routes that fail retention requirements cannot be recommended.
type RetentionCheck struct {
	ZeroDataRetentionRequired bool   `json:"zero_data_retention_required"`
	ZeroDataRetentionVerified bool   `json:"zero_data_retention_verified"`
	DirectFallbackPolicy      string `json:"direct_fallback_policy"`
	PolicyRef                 string `json:"policy_ref"`
	Notes                     string `json:"notes,omitempty"`
}

// Passed reports whether the recorded retention checks satisfy policy.
func (rc RetentionCheck) Passed(route, provider string) (bool, []string) {
	var reasons []string
	switch route {
	case "openrouter":
		if !rc.ZeroDataRetentionRequired {
			reasons = append(reasons, "OpenRouter requires zero data retention")
		}
	case "openai-direct":
		if rc.DirectFallbackPolicy != DirectPolicyVerifiedApprove {
			reasons = append(reasons, "direct route lacks approval")
		}
	default:
		reasons = append(reasons, "unverified route policy")
	}
	if provider == "openai-direct" && route != "openai-direct" {
		reasons = append(reasons, "direct provider must use the verified direct route")
	}
	if !rc.ZeroDataRetentionVerified {
		reasons = append(reasons, "zero-data-retention check not verified")
	}
	switch rc.DirectFallbackPolicy {
	case DirectPolicyNotApplicable, DirectPolicyVerifiedApprove:
	case DirectPolicyPendingReview:
		reasons = append(reasons, "direct fallback route policy pending review")
	case DirectPolicyBlocked:
		reasons = append(reasons, "direct fallback route policy blocked")
	default:
		reasons = append(reasons, fmt.Sprintf("invalid direct fallback policy %q", rc.DirectFallbackPolicy))
	}
	if strings.TrimSpace(rc.PolicyRef) == "" {
		reasons = append(reasons, "retention policy_ref is missing")
	}
	return len(reasons) == 0, reasons
}

// Candidate is one pinned text route under comparison (baseline, Luna,
// stronger permitted candidate, or an explicitly unavailable route).
type Candidate struct {
	ID                string         `json:"id"`
	Role              string         `json:"role"`
	Adapter           string         `json:"adapter"`
	Provider          string         `json:"provider"`
	Route             string         `json:"route"`
	Model             string         `json:"model"`
	Version           string         `json:"version"`
	Outputs           string         `json:"outputs"`
	Reviews           string         `json:"reviews,omitempty"`
	UnavailableReason string         `json:"unavailable_reason,omitempty"`
	Retention         RetentionCheck `json:"retention_check"`
}

var (
	idPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	codePattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
	sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

var floatingVersions = map[string]bool{
	"": true, "latest": true, "default": true, "current": true, "stable": true, "*": true,
}

// DigestBytes returns the lowercase hex SHA-256 of b.
func DigestBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// DigestFile returns the lowercase hex SHA-256 and byte length of path.
func DigestFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	return fingerprint(f)
}

func fingerprint(f *os.File) (digest string, size int64, err error) {
	defer func() { err = errors.Join(err, f.Close()) }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// LoadManifest reads a text benchmark manifest and refuses it unless its
// SHA-256 equals pinnedDigest and all validation rules pass.
func LoadManifest(path, pinnedDigest string, now time.Time) (*Manifest, error) {
	pinnedDigest = strings.ToLower(strings.TrimSpace(pinnedDigest))
	if !sha256Pattern.MatchString(pinnedDigest) {
		return nil, fmt.Errorf("%w: a 64-character SHA-256 pin is required", ErrManifestPin)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManifestInvalid, err)
	}
	digest := DigestBytes(raw)
	if digest != pinnedDigest {
		return nil, fmt.Errorf("%w: file is %s", ErrManifestPin, digest)
	}
	if !json.Valid(raw) {
		return nil, ErrManifestInvalid
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManifestInvalid, err)
	}
	m.Digest = digest
	abs, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManifestInvalid, err)
	}
	m.Dir = abs
	if err := m.Validate(now); err != nil {
		return nil, err
	}
	return &m, nil
}

// Validate checks internal consistency of the manifest and fails closed.
func (m *Manifest) Validate(now time.Time) error {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	if m.Schema != 1 {
		add("schema must be 1")
	}
	if !idPattern.MatchString(m.TrialID) {
		add("trial_id must match %s", idPattern)
	}
	if m.Revision < 1 {
		add("revision must be at least 1")
	}
	if strings.TrimSpace(m.ApprovalRef) == "" {
		add("approval_ref is required")
	}
	switch {
	case m.Evidence == EvidenceSynthetic && m.Mode == ModeOffline:
	case m.Evidence == EvidenceLive && (m.Mode == ModeOffline || m.Mode == ModeLive):
	default:
		add("evidence %q with mode %q is not allowed (synthetic evidence must be offline)", m.Evidence, m.Mode)
	}
	if m.ExpiresAt.IsZero() {
		add("expires_at is required")
	}
	if m.Repeats < 1 || m.Repeats > 10 {
		add("repeats must be between 1 and 10")
	}
	if m.MaxAttempts < 1 || m.MaxAttempts > 5 {
		add("max_attempts must be between 1 and 5")
	}
	m.validateScoring(add)

	candIDs := map[string]bool{}
	seenCand := map[string]bool{}
	for i, c := range m.Candidates {
		where := fmt.Sprintf("candidates[%d]", i)
		if (c.Role == RoleUnavailable) != (c.Adapter == AdapterUnavailable) {
			add("%s unavailable role and adapter must agree", where)
		}
		if !idPattern.MatchString(c.ID) {
			add("%s id must match %s", where, idPattern)
		}
		if seenCand[c.ID] {
			add("%s duplicate id %q", where, c.ID)
		}
		seenCand[c.ID] = true
		candIDs[c.ID] = true

		switch c.Role {
		case RoleBaseline, RoleCandidate, RoleUnavailable:
		default:
			add("%s role must be baseline, candidate, or unavailable", where)
		}
		switch c.Adapter {
		case AdapterFixture:
			if !safeRelative(c.Outputs) {
				add("%s fixture outputs must be a relative path inside the manifest directory", where)
			}
			if c.Reviews != "" && !safeRelative(c.Reviews) {
				add("%s reviews path must be a relative path inside the manifest directory", where)
			}
			if floatingVersions[strings.ToLower(strings.TrimSpace(c.Version))] {
				add("%s %v: version %q", where, ErrVersionUnpinned, c.Version)
			}
			if strings.TrimSpace(c.Model) == "" {
				add("%s model is required", where)
			}
			if strings.TrimSpace(c.Route) == "" {
				add("%s route is required", where)
			}
		case AdapterUnavailable:
			if strings.TrimSpace(c.UnavailableReason) == "" {
				add("%s unavailable route requires unavailable_reason", where)
			}
		default:
			if m.Mode != ModeLive {
				add("%s adapter %q requires a live manifest", where, c.Adapter)
			}
		}
		switch c.Retention.DirectFallbackPolicy {
		case DirectPolicyNotApplicable, DirectPolicyVerifiedApprove, DirectPolicyPendingReview, DirectPolicyBlocked:
		default:
			add("%s retention_check.direct_fallback_policy %q is invalid", where, c.Retention.DirectFallbackPolicy)
		}
	}
	if len(m.Candidates) == 0 {
		add("at least one candidate is required")
	}

	seenCases := map[string]bool{}
	groupsDev := map[string]int{}
	groupsHeld := map[string]int{}
	sourceSplit := map[string]string{}
	for i, cs := range m.Cases {
		where := fmt.Sprintf("cases[%d]", i)
		if !codePattern.MatchString(cs.Code) {
			add("%s code must match %s", where, codePattern)
		}
		if seenCases[cs.Code] {
			add("%s duplicate code %q", where, cs.Code)
		}
		seenCases[cs.Code] = true
		if cs.Group == "" {
			add("%s group is required", where)
		}
		switch cs.Split {
		case SplitDev:
			groupsDev[cs.Group]++
		case SplitHeldOut:
			groupsHeld[cs.Group]++
		default:
			add("%s split must be dev or heldout", where)
		}
		switch cs.Task {
		case TaskSummary, TaskTitle, TaskItemQA, TaskCollectionQA:
		default:
			add("%s task %q must be summary, title, item_qa, or collection_qa", where, cs.Task)
		}
		if !sha256Pattern.MatchString(cs.SourceSHA256) {
			add("%s source_sha256 must be lowercase hex", where)
		}
		if !sha256Pattern.MatchString(cs.ReferenceSHA256) {
			add("%s reference_sha256 must be lowercase hex", where)
		}
		if prev, ok := sourceSplit[cs.SourceSHA256]; ok && prev != cs.Split {
			add("%s reuses a source excerpt across dev and heldout splits", where)
		}
		sourceSplit[cs.SourceSHA256] = cs.Split
		if !safeRelative(cs.SourcePath) || !safeRelative(cs.ReferencePath) {
			add("%s source_path and reference_path must be relative paths inside the manifest directory", where)
		}
		for _, dest := range cs.Destinations {
			if !candIDs[dest] {
				add("%s destination %q is not a declared candidate", where, dest)
			}
		}
	}
	if len(m.Cases) == 0 {
		add("at least one case is required")
	}
	for g := range groupsDev {
		if groupsHeld[g] == 0 {
			add("group %q has dev cases but no held-out case", g)
		}
	}

	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("%w:\n  - %s", ErrManifestInvalid, strings.Join(problems, "\n  - "))
	}
	if !now.Before(m.ExpiresAt) {
		return fmt.Errorf("%w: expired at %s", ErrManifestExpired, m.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return nil
}

func (m *Manifest) validateScoring(add func(string, ...any)) {
	total := 0.0
	for _, k := range AllCategories {
		w, ok := m.Scoring.Weights[k]
		if !ok || w < 0 {
			add("scoring weight %q is required and non-negative", k)
		}
		total += w
	}
	if len(m.Scoring.Weights) != len(AllCategories) {
		add("scoring weights must name exactly %v", AllCategories)
	}
	if total < 99.999 || total > 100.001 {
		add("scoring weights must sum to 100 (got %.3f)", total)
	}
	if m.Scoring.TieMargin < 0 {
		add("tie_margin cannot be negative")
	}
	if m.Scoring.LatencyTargetMs <= 0 {
		add("latency_target_ms must be positive")
	}
}

func safeRelative(p string) bool {
	if p == "" || filepath.IsAbs(p) {
		return false
	}
	clean := filepath.Clean(p)
	return clean != ".." && !strings.HasPrefix(clean, ".."+string(filepath.Separator))
}

func (m *Manifest) readFile(rel string) (data []byte, err error) {
	f, err := os.OpenInRoot(m.Dir, rel)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	return io.ReadAll(f)
}

// Candidate looks up a candidate by ID.
func (m *Manifest) Candidate(id string) (*Candidate, bool) {
	for i := range m.Candidates {
		if m.Candidates[i].ID == id {
			return &m.Candidates[i], true
		}
	}
	return nil, false
}

// Case looks up a case by code.
func (m *Manifest) Case(code string) (*CaseSpec, bool) {
	for i := range m.Cases {
		if m.Cases[i].Code == code {
			return &m.Cases[i], true
		}
	}
	return nil, false
}

// CaseCodes returns case codes for the requested split ("dev", "heldout", or "all").
func (m *Manifest) CaseCodes(split string) []string {
	var out []string
	for _, cs := range m.Cases {
		if split == "all" || cs.Split == split {
			out = append(out, cs.Code)
		}
	}
	return out
}

func (cs *CaseSpec) permits(candidateID string) bool {
	return slices.Contains(cs.Destinations, candidateID)
}

// VerifyCases fingerprints every selected case's source and reference files
// and fails closed on any unapproved, missing, or modified file.
func (m *Manifest) VerifyCases(codes []string) error {
	splits := make(splitIndex)
	for _, code := range codes {
		cs, ok := m.Case(code)
		if !ok || !cs.Approved {
			return fmt.Errorf("%w: %q", ErrCaseNotApproved, code)
		}
		sp, err := LoadSourcePack(m, cs)
		if err != nil {
			return err
		}
		if err := splits.add(cs, sp); err != nil {
			return err
		}
		if _, err := LoadReference(m, cs); err != nil {
			return err
		}
	}
	return nil
}

// Hash only spoken text when checking for data leakage across splits.
// The source file digest also includes the prompt and case code, so merely
// rephrasing a question would otherwise let a dev meeting into the holdout.
type splitIndex map[string]string

func (index splitIndex) add(cs *CaseSpec, sp SourcePack) error {

	for _, item := range sp.Items {
		var words []string
		for _, seg := range item.Segments {
			words = append(words, strings.Fields(seg.Text)...)
		}
		for _, key := range []string{"item:" + item.ItemID, "text:" + DigestBytes([]byte(strings.Join(words, " ")))} {
			if prior, ok := index[key]; ok && prior != cs.Split {
				return fmt.Errorf("%w: case %s shares an item across splits", ErrManifestInvalid, cs.Code)
			}
			index[key] = cs.Split
		}
	}
	return nil
}
