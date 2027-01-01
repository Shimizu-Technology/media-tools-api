package benchmark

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

// Evidence and mode labels. Synthetic evidence is never provider evidence, so
// a synthetic manifest can only ever run offline.
const (
	EvidenceSynthetic = "synthetic"
	EvidenceLive      = "live"

	ModeOffline = "offline"
	ModeLive    = "live"

	SplitDev     = "dev"
	SplitHeldOut = "heldout"

	// AdapterFixture replays recorded outputs from disk. It never touches the
	// network and is the only adapter this build can execute.
	AdapterFixture = "fixture"
	// AdapterUnavailable declares a route that exists in the plan but cannot be
	// exercised. The report lists it explicitly instead of hiding it.
	AdapterUnavailable = "unavailable"
)

// Score category keys. The weights themselves are predeclared in each
// manifest so they are frozen by the manifest digest before any run.
const (
	CatWords    = "words"
	CatEntities = "names_numbers"
	CatReliable = "reliability"
	CatSpeed    = "speed"
	CatSpeakers = "speakers"
	CatTiming   = "timing"
	CatCost     = "cost"
)

// AllCategories is the fixed report order.
var AllCategories = []string{CatWords, CatEntities, CatReliable, CatSpeed, CatSpeakers, CatTiming, CatCost}

// Manifest is the reviewed description of one trial. The JSON tags are the
// on-disk format. Pointer fields distinguish "absent" from zero: a missing
// price is unknown, not free.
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
	Budget      Budget      `json:"budget"`
	Scoring     Scoring     `json:"scoring"`
	Samples     []Sample    `json:"samples"`
	Candidates  []Candidate `json:"candidates"`

	// ApprovalNote is what the operator typed. It is recorded and never checked.
	ApprovalNote string `json:"approval_note,omitempty"`

	// Set by LoadManifest, never read from JSON.
	Digest string `json:"-"`
	Dir    string `json:"-"`
	source string
}

// Budget is the hard ceiling for the whole trial, in micro-USD (1e-6 USD) so
// all arithmetic is exact integer math.
type Budget struct {
	CapMicroUSD int64  `json:"cap_micro_usd"`
	Currency    string `json:"currency"`
	// LeaseSeconds bounds how long a reservation may stay unsettled before it
	// is treated as ambiguous and permanently counted.
	LeaseSeconds int `json:"lease_seconds"`
}

// Scoring is predeclared before any run and frozen by the manifest digest.
type Scoring struct {
	Weights            map[string]float64 `json:"weights"`
	TieMargin          float64            `json:"tie_margin"`
	TimingToleranceSec float64            `json:"timing_tolerance_sec"`
	SpeedTargets       []SpeedTarget      `json:"speed_targets"`
}

// SpeedTarget maps a source duration to the target time from acceptance to
// readable evidence. Targets are interpolated linearly and clamped at the ends.
type SpeedTarget struct {
	Minutes float64 `json:"minutes"`
	Seconds float64 `json:"seconds"`
}

// Sample is one approved source. The manifest carries only a non-identifying
// code and a fingerprint; the media and reference stay in private local files.
type Sample struct {
	Code            string   `json:"code"`
	Group           string   `json:"group"`
	Split           string   `json:"split"`
	Path            string   `json:"path"`
	SHA256          string   `json:"sha256"`
	SizeBytes       int64    `json:"size_bytes"`
	DurationSec     float64  `json:"duration_sec"`
	Language        string   `json:"language"`
	Format          string   `json:"format"`
	Approved        bool     `json:"approved"`
	Destinations    []string `json:"destinations"`
	Reference       string   `json:"reference"`
	ReferenceSHA256 string   `json:"reference_sha256"`
}

// Candidate is one pinned route under test.
type Candidate struct {
	ID           string       `json:"id"`
	Kind         string       `json:"kind"`
	Adapter      string       `json:"adapter"`
	Provider     string       `json:"provider"`
	Model        string       `json:"model"`
	Version      string       `json:"version"`
	Preprocess   string       `json:"preprocess"`
	Capabilities Capabilities `json:"capabilities"`
	Steps        []Step       `json:"steps"`
	Outputs      string       `json:"outputs"`
	// UnavailableReason explains an AdapterUnavailable route.
	UnavailableReason string `json:"unavailable_reason"`
}

// Capabilities says what a candidate claims to support. An unsupported
// capability scores zero and is flagged; success is never imputed.
type Capabilities struct {
	Speakers   bool `json:"speakers"`
	Timestamps bool `json:"timestamps"`
}

// Step is one billable processing step of a candidate (speech, alignment,
// conversion). Alignment is a step like any other and is budgeted the same.
type Step struct {
	Name    string  `json:"name"`
	Host    string  `json:"host"`
	Pricing Pricing `json:"pricing"`
}

// Pricing lists every cost component that a step can incur. All are
// required for live dispatch; nil means unknown and refuses dispatch.
type Pricing struct {
	PerAudioMinuteMicroUSD *int64 `json:"per_audio_minute_micro_usd"`
	PerRequestMicroUSD     *int64 `json:"per_request_micro_usd"`
	PerMBEgressMicroUSD    *int64 `json:"per_mb_egress_micro_usd"`
	PerMBStorageMicroUSD   *int64 `json:"per_mb_storage_micro_usd"`
}

var (
	idPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	codePattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)
	sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	hostPattern   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
)

// floatingVersions are names that let a provider silently swap the model.
var floatingVersions = map[string]bool{"": true, "latest": true, "default": true, "current": true, "stable": true, "*": true}

// DigestBytes returns the lowercase hex SHA-256 used for manifest pins and
// sample fingerprints.
func DigestBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// DigestFile fingerprints a file without loading it all into memory.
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

// LoadManifest reads a manifest and refuses it unless its digest equals the
// reviewed pin. Unknown JSON fields are refused too, so a typo cannot silently
// drop a constraint.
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
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var m Manifest
	if !json.Valid(raw) {
		return nil, ErrManifestInvalid
	}
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManifestInvalid, err)
	}
	m.Digest = digest
	abs, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManifestInvalid, err)
	}
	m.Dir = abs
	m.source = filepath.Join(abs, filepath.Base(path))
	if err := m.Validate(now); err != nil {
		return nil, err
	}
	return &m, nil
}

// Validate checks internal consistency. It collects every problem so a
// reviewer sees them all at once.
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
	if m.Budget.CapMicroUSD < 0 {
		add("budget cap cannot be negative")
	}
	if m.Mode == ModeLive {
		if m.Budget.CapMicroUSD <= 0 {
			add("live mode requires a positive budget cap")
		}
		if m.Budget.LeaseSeconds < 30 || m.Budget.LeaseSeconds > 3600 {
			add("live mode requires lease_seconds between 30 and 3600")
		}
	}
	if m.Budget.Currency != "USD" {
		add("budget currency must be USD")
	}
	m.validateScoring(add)

	codes := map[string]bool{}
	groupsDev := map[string]int{}
	groupsHeld := map[string]int{}
	candidateIDs := map[string]bool{}
	for _, c := range m.Candidates {
		candidateIDs[c.ID] = true
	}
	bySource := map[string]string{}
	for i, s := range m.Samples {
		where := fmt.Sprintf("samples[%d]", i)
		if !codePattern.MatchString(s.Code) {
			add("%s code must match %s", where, codePattern)
		}
		if codes[s.Code] {
			add("%s duplicate code %q", where, s.Code)
		}
		codes[s.Code] = true
		if !sha256Pattern.MatchString(s.SHA256) {
			add("%s sha256 must be lowercase hex", where)
		}
		if !sha256Pattern.MatchString(s.ReferenceSHA256) {
			add("%s must pin reference_sha256", where)
		}
		if previous, exists := bySource[s.SHA256]; exists && previous != s.Split {
			add("%s repeats a source across dev and heldout", where)
		}
		bySource[s.SHA256] = s.Split
		if s.SizeBytes <= 0 {
			add("%s size_bytes must be positive", where)
		}
		if s.DurationSec <= 0 {
			add("%s duration_sec must be positive", where)
		}
		if !safeRelative(s.Path) || !safeRelative(s.Reference) {
			add("%s path and reference must be relative paths inside the manifest directory", where)
		}
		switch s.Split {
		case SplitDev:
			groupsDev[s.Group]++
		case SplitHeldOut:
			groupsHeld[s.Group]++
		default:
			add("%s split must be dev or heldout", where)
		}
		if s.Group == "" {
			add("%s group is required", where)
		}
		for _, d := range s.Destinations {
			if !candidateIDs[d] {
				add("%s destination %q is not a declared candidate", where, d)
			}
		}
	}
	if len(m.Samples) == 0 {
		add("at least one sample is required")
	}
	for g := range groupsDev {
		if groupsHeld[g] == 0 {
			add("group %q has no held-out sample", g)
		}
	}

	seen := map[string]bool{}
	for i, c := range m.Candidates {
		where := fmt.Sprintf("candidates[%d]", i)
		if !idPattern.MatchString(c.ID) {
			add("%s id must match %s", where, idPattern)
		}
		if seen[c.ID] {
			add("%s duplicate id %q", where, c.ID)
		}
		seen[c.ID] = true
		if c.Kind != "speech" {
			add("%s kind must be speech (text routes are compared separately)", where)
		}
		switch c.Adapter {
		case AdapterFixture:
			if !safeRelative(c.Outputs) {
				add("%s fixture outputs must be a relative path inside the manifest directory", where)
			}
		case AdapterUnavailable:
			if strings.TrimSpace(c.UnavailableReason) == "" {
				add("%s unavailable route needs unavailable_reason", where)
			}
		default:
			if m.Mode != ModeLive {
				add("%s adapter %q needs a live manifest", where, c.Adapter)
			}
		}
		if c.Adapter != AdapterUnavailable && floatingVersions[strings.ToLower(strings.TrimSpace(c.Version))] {
			add("%s %v: version %q", where, ErrVersionUnpinned, c.Version)
		}
		if c.Model == "" && c.Adapter != AdapterUnavailable {
			add("%s model is required", where)
		}
		stepNames := map[string]bool{}
		for j, st := range c.Steps {
			if stepNames[st.Name] {
				add("%s duplicate step %q", where, st.Name)
			}
			stepNames[st.Name] = true
			if st.Name == "" {
				add("%s steps[%d] name is required", where, j)
			}
			if st.Host != "" && !hostPattern.MatchString(st.Host) {
				add("%s steps[%d] host must be a bare lowercase hostname", where, j)
			}
		}
		if len(c.Steps) == 0 && c.Adapter != AdapterUnavailable {
			add("%s needs at least one step", where)
		}
	}
	if len(m.Candidates) == 0 {
		add("at least one candidate is required")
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
		add("scoring weights must name exactly the categories %v", AllCategories)
	}
	if total < 99.999 || total > 100.001 {
		add("scoring weights must sum to 100 (got %.3f)", total)
	}
	if m.Scoring.TieMargin < 0 {
		add("tie_margin cannot be negative")
	}
	if m.Scoring.TimingToleranceSec <= 0 {
		add("timing_tolerance_sec must be positive")
	}
	if len(m.Scoring.SpeedTargets) == 0 {
		add("speed_targets are required")
	}
	for i := 1; i < len(m.Scoring.SpeedTargets); i++ {
		if m.Scoring.SpeedTargets[i].Minutes <= m.Scoring.SpeedTargets[i-1].Minutes {
			add("speed_targets must be strictly increasing by minutes")
		}
	}
	for _, t := range m.Scoring.SpeedTargets {
		if t.Seconds <= 0 || t.Minutes <= 0 {
			add("speed_targets must be positive")
		}
	}
}

// safeRelative rejects absolute paths and any path that escapes the manifest
// directory, so a manifest cannot point the tool at arbitrary files.
func safeRelative(p string) bool {
	if p == "" || filepath.IsAbs(p) {
		return false
	}
	clean := filepath.Clean(p)
	return clean != ".." && !strings.HasPrefix(clean, ".."+string(filepath.Separator))
}

// Resolve turns a manifest-relative path into an absolute one.
func (m *Manifest) Resolve(rel string) string {
	return filepath.Join(m.Dir, filepath.Clean(rel))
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

// Sample looks up a sample by code.
func (m *Manifest) Sample(code string) (*Sample, bool) {
	for i := range m.Samples {
		if m.Samples[i].Code == code {
			return &m.Samples[i], true
		}
	}
	return nil, false
}

// VerifiedSamples maps each verified sample code to the reviewed manifest digest.
type VerifiedSamples map[string]string

func (s *Sample) permits(candidate string) bool { return slices.Contains(s.Destinations, candidate) }

// VerifySamples fingerprints every selected sample and fails closed on the
// first unapproved, missing or modified one. Nothing is read beyond the
// manifest directory and nothing leaves the machine.
func (m *Manifest) VerifySamples(codes []string) (VerifiedSamples, error) {
	verified := VerifiedSamples{}
	for _, code := range codes {
		s, ok := m.Sample(code)
		if !ok {
			return nil, fmt.Errorf("%w: %q is not in the manifest", ErrSampleNotApproved, code)
		}
		if !s.Approved {
			return nil, fmt.Errorf("%w: %q", ErrSampleNotApproved, code)
		}
		f, err := os.OpenInRoot(m.Dir, s.Path)
		if err != nil {
			return nil, fmt.Errorf("%w: %q: %w", ErrSampleFingerprint, code, err)
		}
		digest, size, err := fingerprint(f)
		if err != nil {
			return nil, fmt.Errorf("%w: %q could not be read: %w", ErrSampleFingerprint, code, err)
		}
		if digest != s.SHA256 || size != s.SizeBytes {
			return nil, fmt.Errorf("%w: %q", ErrSampleFingerprint, code)
		}
		verified[code] = m.Digest
	}
	return verified, nil
}

// SampleCodes returns the codes for the requested split in manifest order.
func (m *Manifest) SampleCodes(split string) []string {
	var out []string
	for _, s := range m.Samples {
		if split == "all" || s.Split == split {
			out = append(out, s.Code)
		}
	}
	return out
}

// SpeedTarget returns the predeclared seconds-to-readable target for a source
// of the given duration.
func (sc Scoring) SpeedTarget(durationSec float64) float64 {
	t := sc.SpeedTargets
	min := durationSec / 60
	if min <= t[0].Minutes {
		return t[0].Seconds
	}
	for i := 1; i < len(t); i++ {
		if min <= t[i].Minutes {
			frac := (min - t[i-1].Minutes) / (t[i].Minutes - t[i-1].Minutes)
			return t[i-1].Seconds + frac*(t[i].Seconds-t[i-1].Seconds)
		}
	}
	return t[len(t)-1].Seconds
}
