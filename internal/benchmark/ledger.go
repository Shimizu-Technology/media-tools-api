package benchmark

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Clock lets tests control time. Production uses SystemClock.
type Clock interface{ Now() time.Time }

// SystemClock reads the wall clock in UTC.
type SystemClock struct{}

// Now implements Clock.
func (SystemClock) Now() time.Time { return time.Now().UTC() }

// Record types in the journal.
const (
	recOpen      = "open"
	recManifest  = "manifest"
	recReserve   = "reserve"
	recSettle    = "settle"
	recAmbiguous = "ambiguous"
	recRecover   = "recover"
)

// Reservation states derived from the journal.
const (
	StateOutstanding = "outstanding"
	StateSettled     = "settled"
	StateAmbiguous   = "ambiguous"
	StateExpired     = "expired"
)

// record is one journal line. Each line carries the hash of the previous line,
// so any edit, deletion or reordering breaks the chain and the ledger refuses
// to operate.
type record struct {
	Seq            int64            `json:"seq"`
	Prev           string           `json:"prev"`
	Type           string           `json:"type"`
	At             time.Time        `json:"at"`
	Trial          string           `json:"trial"`
	CapMicroUSD    int64            `json:"cap_micro_usd,omitempty"`
	ApprovalRef    string           `json:"approval_ref,omitempty"`
	ManifestRev    int              `json:"manifest_rev,omitempty"`
	ManifestDigest string           `json:"manifest_digest,omitempty"`
	OpID           string           `json:"op_id,omitempty"`
	Attempt        int              `json:"attempt,omitempty"`
	Provider       string           `json:"provider,omitempty"`
	AmountMicroUSD int64            `json:"amount_micro_usd,omitempty"`
	Breakdown      map[string]int64 `json:"breakdown,omitempty"`
	ExpiresAt      *time.Time       `json:"expires_at,omitempty"`
	Reason         string           `json:"reason,omitempty"`
	Hash           string           `json:"hash"`
}

func (r record) computeHash() (string, error) {
	r.Hash = ""
	b, err := json.Marshal(r) // struct field order is fixed, so this is canonical
	return DigestBytes(b), err
}

// ReservationView is a read-only view of one attempt's reservation.
type ReservationView struct {
	OpID           string
	Attempt        int
	Provider       string
	ReservedMicro  int64
	ActualMicro    int64
	State          string
	ExpiresAt      time.Time
	Breakdown      map[string]int64
	ManifestRev    int
	AmbiguousCause string
	settledSeq     int64 // journal position of confirmed cost, rebuilt on replay
}

// Snapshot summarizes the trial. Committed counts settled actuals plus the
// full reserved amount of everything outstanding, expired or ambiguous.
type Snapshot struct {
	Trial          string
	CapMicro       int64
	SettledMicro   int64
	PendingMicro   int64
	AmbiguousMicro int64
	CommittedMicro int64
	RemainingMicro int64
	ManifestRev    int
	ManifestDigest string
	Frozen         bool
	Records        int
	Reservations   []ReservationView
}

type ledgerState struct {
	opened       bool
	trial        string
	capMicro     int64
	approval     string
	manifestRev  int
	manifestDig  string
	frozen       bool
	lastHash     string
	seq          int64
	reservations map[string]*ReservationView // key opID#attempt
	lastAttempt  map[string]int
}

func resKey(op string, attempt int) string { return fmt.Sprintf("%s#%d", op, attempt) }

func (r *ReservationView) state(now time.Time) string {
	if r.State == StateOutstanding && !now.Before(r.ExpiresAt) {
		return StateExpired
	}
	return r.State
}

func (st *ledgerState) snapshot(now time.Time) (Snapshot, error) {
	s := Snapshot{
		Trial: st.trial, CapMicro: st.capMicro, ManifestRev: st.manifestRev,
		ManifestDigest: st.manifestDig, Frozen: st.frozen, Records: int(st.seq),
	}
	for _, r := range st.reservations {
		v := *r
		v.State = r.state(now)
		// Every subtotal is non-negative and bounded by the checked
		// committed total, even when multiple late overruns freeze a trial.
		charge := v.ReservedMicro
		if v.State == StateSettled {
			charge = v.ActualMicro
		}
		if charge < 0 || charge > math.MaxInt64-s.CommittedMicro {
			return Snapshot{}, fmt.Errorf("%w: committed spend overflows micro-USD", ErrUnknownCost)
		}
		s.CommittedMicro += charge
		switch v.State {
		case StateSettled:
			s.SettledMicro += v.ActualMicro
		case StateOutstanding:
			s.PendingMicro += v.ReservedMicro
		case StateAmbiguous, StateExpired:
			s.AmbiguousMicro += v.ReservedMicro
		}
		s.Reservations = append(s.Reservations, v)
	}
	sort.Slice(s.Reservations, func(i, j int) bool {
		a, b := s.Reservations[i], s.Reservations[j]
		if a.OpID != b.OpID {
			return a.OpID < b.OpID
		}
		return a.Attempt < b.Attempt
	})
	s.RemainingMicro = s.CapMicro - s.CommittedMicro
	if s.RemainingMicro < 0 {
		s.RemainingMicro = 0
	}
	return s, nil
}

func (st *ledgerState) apply(r record) error {
	if r.Trial != st.trial {
		return fmt.Errorf("%w: record %d is for trial %q", ErrLedgerCorrupt, r.Seq, r.Trial)
	}
	switch r.Type {
	case recOpen:
		if st.opened {
			return fmt.Errorf("%w: trial opened twice", ErrLedgerCorrupt)
		}
		st.opened, st.capMicro, st.approval = true, r.CapMicroUSD, r.ApprovalRef
	case recManifest:
		st.manifestRev, st.manifestDig = r.ManifestRev, r.ManifestDigest
	case recReserve:
		if r.ExpiresAt == nil {
			return fmt.Errorf("%w: reservation without expiry", ErrLedgerCorrupt)
		}
		st.reservations[resKey(r.OpID, r.Attempt)] = &ReservationView{
			OpID: r.OpID, Attempt: r.Attempt, Provider: r.Provider, ReservedMicro: r.AmountMicroUSD,
			State: StateOutstanding, ExpiresAt: *r.ExpiresAt, Breakdown: r.Breakdown,
			ManifestRev: r.ManifestRev,
		}
		st.lastAttempt[r.OpID] = r.Attempt
	case recSettle:
		res, ok := st.reservations[resKey(r.OpID, r.Attempt)]
		if !ok {
			return fmt.Errorf("%w: settle without reservation", ErrLedgerCorrupt)
		}
		res.State, res.ActualMicro, res.settledSeq = StateSettled, r.AmountMicroUSD, r.Seq
		if r.AmountMicroUSD > res.ReservedMicro {
			st.frozen = true
		}
	case recAmbiguous:
		res, ok := st.reservations[resKey(r.OpID, r.Attempt)]
		if !ok {
			return fmt.Errorf("%w: ambiguous without reservation", ErrLedgerCorrupt)
		}
		res.State, res.AmbiguousCause = StateAmbiguous, r.Reason
	case recRecover:
	default:
		return fmt.Errorf("%w: unknown record type %q", ErrLedgerCorrupt, r.Type)
	}
	return nil
}

// Ledger is the durable trial-wide budget. Every method takes the exclusive
// file lock, re-reads and verifies the whole journal, decides, appends and
// fsyncs before releasing the lock. State is never cached between calls, so
// two processes (or two goroutines) always decide against the same history.
type Ledger struct {
	dir         string
	trial       string
	clock       Clock
	lockTimeout time.Duration
}

// OpenLedger prepares the ledger for a trial. The directory must already
// exist; the tool never invents a location for spend records.
func OpenLedger(dir, trial string, clock Clock) (*Ledger, error) {
	if !idPattern.MatchString(trial) {
		return nil, fmt.Errorf("%w: invalid trial id", ErrLedgerUnavailable)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, errors.Join(ErrLedgerUnavailable, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: ledger directory %q is missing", ErrLedgerUnavailable, dir)
	}
	if clock == nil {
		clock = SystemClock{}
	}
	return &Ledger{dir: dir, trial: trial, clock: clock, lockTimeout: 10 * time.Second}, nil
}

func (l *Ledger) journalPath() string { return filepath.Join(l.dir, l.trial+".ledger.jsonl") }
func (l *Ledger) lockPath() string    { return filepath.Join(l.dir, l.trial+".ledger.lock") }

// Scanner needs room for the newline as well as the serialized record.
const maxJournalLine = 4 << 20

type txn struct {
	st           *ledgerState
	l            *Ledger
	torn         bool
	pending      bytes.Buffer
	beforeCommit func() error
}

func (t *txn) append(r record) error {
	r.Seq = t.st.seq + 1
	r.Prev = t.st.lastHash
	r.Trial = t.l.trial
	r.At = t.l.clock.Now().UTC()
	hash, err := r.computeHash()
	if err != nil {
		return err
	}
	r.Hash = hash
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(line) >= maxJournalLine {
		return fmt.Errorf("%w: journal record exceeds replay limit", ErrLedgerUnavailable)
	}
	if err := t.st.apply(r); err != nil {
		return err
	}
	t.st.seq, t.st.lastHash = r.Seq, r.Hash
	t.pending.Write(line)
	t.pending.WriteByte('\n')
	return nil
}

// withTxn runs fn under the lock. Appended records are written as one write
// call followed by fsync; fn's decisions only become visible once durable.
func (l *Ledger) withTxn(ctx context.Context, allowTorn bool, fn func(t *txn) error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	lock, err := os.OpenFile(l.lockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if err := lockFile(ctx, lock, l.lockTimeout); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlockFile(lock)) }()

	f, err := os.OpenFile(l.journalPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	st, tornAt, err := l.readState(ctx, f)
	if err != nil {
		return err
	}
	if tornAt >= 0 && !allowTorn {
		return fmt.Errorf("%w: journal ends with an incomplete record (run ledger recover)", ErrLedgerCorrupt)
	}
	t := &txn{st: st, l: l, torn: tornAt >= 0}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := fn(t); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Once a claim is made durable, finish writing its journal even if
	// the caller cancels. No changes happen before validation succeeds.
	if t.beforeCommit != nil {
		if err := t.beforeCommit(); err != nil {
			return err
		}
	}
	if tornAt >= 0 {
		if err := f.Truncate(tornAt); err != nil {
			return fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
		}
	}
	if t.pending.Len() == 0 {
		if tornAt >= 0 {
			if err := f.Sync(); err != nil {
				return fmt.Errorf("%w: fsync failed: %v", ErrLedgerUnavailable, err)
			}
		}
		return nil
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
	}
	if _, err := f.Write(t.pending.Bytes()); err != nil {
		return fmt.Errorf("%w: write failed: %v", ErrLedgerUnavailable, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("%w: fsync failed: %v", ErrLedgerUnavailable, err)
	}
	return nil
}

// readState replays and verifies the journal. tornAt is the byte offset of a
// trailing partial line (a crash mid-append), or -1. A torn tail cannot hide a
// granted reservation: Reserve only returns after its line is complete and
// fsynced, so nothing was dispatched against a torn record.
func (l *Ledger) readState(ctx context.Context, f *os.File) (*ledgerState, int64, error) {
	st := &ledgerState{trial: l.trial, reservations: map[string]*ReservationView{}, lastAttempt: map[string]int{}}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, -1, fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, -1, fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
	}
	tornAt := int64(-1)
	if n := len(data); n > 0 && data[n-1] != '\n' {
		tornAt = int64(bytes.LastIndexByte(data, '\n') + 1)
		data = data[:tornAt]
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), maxJournalLine)
	for sc.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, -1, err
		}
		var r record
		dec := json.NewDecoder(bytes.NewReader(sc.Bytes()))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&r); err != nil {
			return nil, -1, fmt.Errorf("%w: record %d unreadable", ErrLedgerCorrupt, st.seq+1)
		}
		hash, err := r.computeHash()
		if err != nil {
			return nil, -1, err
		}
		if r.Seq != st.seq+1 || r.Prev != st.lastHash || r.Hash != hash {
			return nil, -1, fmt.Errorf("%w: hash chain broken at record %d", ErrLedgerCorrupt, st.seq+1)
		}
		if st.seq == 0 && r.Type != recOpen {
			return nil, -1, fmt.Errorf("%w: first record must open the trial", ErrLedgerCorrupt)
		}
		if err := st.apply(r); err != nil {
			return nil, -1, err
		}
		st.seq, st.lastHash = r.Seq, r.Hash
	}
	if err := sc.Err(); err != nil {
		return nil, -1, fmt.Errorf("%w: %v", ErrLedgerCorrupt, err)
	}
	return st, tornAt, nil
}

type approvalClaim struct {
	ApprovalRef string `json:"approval_ref"`
	Trial       string `json:"trial"`
	CapMicroUSD int64  `json:"cap_micro_usd"`
}

func (l *Ledger) approvalClaimPath(approval string) string {
	return filepath.Join(l.dir, "approval-"+DigestBytes([]byte(approval))+".claim.json")
}

func (l *Ledger) approvalLockPath(approval string) string {
	return filepath.Join(l.dir, "approval-"+DigestBytes([]byte(approval))+".ledger.lock")
}

func readApprovalClaim(path string) (*approvalClaim, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c approvalClaim
	if err := dec.Decode(&c); err != nil || !json.Valid(raw) || strings.TrimSpace(c.ApprovalRef) == "" || !idPattern.MatchString(c.Trial) {
		return nil, fmt.Errorf("%w: unreadable approval claim", ErrLedgerCorrupt)
	}
	return &c, nil
}

// A claim is immutable. If opening the trial is interrupted, keep the
// partial claim for inspection instead of silently starting a new budget.
func writeApprovalClaim(dir, path string, claim approvalClaim) (err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if err := json.NewEncoder(f).Encode(claim); err != nil {
		return fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
	}
	// Persist both directory entries (journal and claim) before accepting spend.
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
	}
	defer func() { err = errors.Join(err, d.Close()) }()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
	}
	return nil
}

func (l *Ledger) findApprovalInJournals(ctx context.Context, approval string) (string, error) {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
	}
	self := l.trial + ".ledger.jsonl"
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		name := entry.Name()
		if entry.IsDir() || name == self || !strings.HasSuffix(name, ".ledger.jsonl") {
			continue
		}
		f, err := os.Open(filepath.Join(l.dir, name))
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 16*1024), maxJournalLine)
		var r record
		present := sc.Scan()
		if err := errors.Join(sc.Err(), f.Close()); err != nil {
			return "", fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
		}
		if !present {
			continue
		} // A status query can create an empty file.
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			return "", fmt.Errorf("%w: invalid journal header", ErrLedgerCorrupt)
		}
		digest, err := r.computeHash()
		if err != nil {
			return "", err
		}
		if r.Type != recOpen || r.Seq != 1 || r.Trial+".ledger.jsonl" != name || r.Hash != digest {
			return "", fmt.Errorf("%w: inconsistent journal header", ErrLedgerCorrupt)
		}
		if strings.TrimSpace(r.ApprovalRef) == approval {
			return r.Trial, nil
		}
	}
	return "", nil
}

// RegisterManifest opens the trial on first use and records manifest
// revisions. The cap and approval reference are fixed when the trial opens:
// editing the manifest can never raise the cap or swap approvals, and a second
// trial ID in the same ledger directory cannot reuse the same approval to
// reset the shared cap. Revisions only move forward, and a reused revision
// number with different contents is refused.
func (l *Ledger) RegisterManifest(ctx context.Context, m *Manifest) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.TrialID != l.trial {
		return fmt.Errorf("%w: manifest trial %q does not match ledger %q", ErrStaleManifest, m.TrialID, l.trial)
	}
	approval := strings.TrimSpace(m.ApprovalRef)
	if approval == "" {
		return fmt.Errorf("%w: approval_ref is required", ErrManifestInvalid)
	}
	// Acquire approval lock before trial lock (fixed lock order: approval -> trial).
	alock, err := os.OpenFile(l.approvalLockPath(approval), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrLedgerUnavailable, err)
	}
	defer func() { err = errors.Join(err, alock.Close()) }()
	if err := lockFile(ctx, alock, l.lockTimeout); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, unlockFile(alock)) }()

	claimPath := l.approvalClaimPath(approval)
	return l.withTxn(ctx, false, func(t *txn) error {
		st := t.st
		claim, err := readApprovalClaim(claimPath)
		if err != nil {
			return err
		}
		if claim != nil {
			if claim.ApprovalRef != approval {
				return fmt.Errorf("%w: inconsistent approval claim", ErrLedgerCorrupt)
			}
			if claim.Trial != l.trial {
				return fmt.Errorf("%w: approval %q is already bound to trial %q", ErrApprovalConflict, approval, claim.Trial)
			}
			if claim.CapMicroUSD != m.Budget.CapMicroUSD {
				return fmt.Errorf("%w: approval cap %d, manifest %d", ErrCapMismatch, claim.CapMicroUSD, m.Budget.CapMicroUSD)
			}
		}
		if st.opened {
			if strings.TrimSpace(st.approval) != approval {
				return fmt.Errorf("%w: trial already bound to another approval", ErrApprovalConflict)
			}
			if st.capMicro != m.Budget.CapMicroUSD {
				return fmt.Errorf("%w: ledger %d, manifest %d", ErrCapMismatch, st.capMicro, m.Budget.CapMicroUSD)
			}
		} else if claim != nil {
			return fmt.Errorf("%w: approval exists without its trial journal", ErrLedgerCorrupt)
		}
		if claim == nil {
			if owner, err := l.findApprovalInJournals(ctx, approval); err != nil {
				return err
			} else if owner != "" {
				return fmt.Errorf("%w: approval already bound to trial %q", ErrApprovalConflict, owner)
			}
			t.beforeCommit = func() error {
				return writeApprovalClaim(l.dir, claimPath, approvalClaim{ApprovalRef: approval, Trial: l.trial, CapMicroUSD: m.Budget.CapMicroUSD})
			}
		}
		if !st.opened {
			if err := t.append(record{Type: recOpen, CapMicroUSD: m.Budget.CapMicroUSD, ApprovalRef: approval}); err != nil {
				return err
			}
		}
		switch {
		case m.Revision < st.manifestRev:
			return fmt.Errorf("%w: revision %d is older than %d", ErrStaleManifest, m.Revision, st.manifestRev)
		case m.Revision == st.manifestRev && m.Digest != st.manifestDig:
			return fmt.Errorf("%w: revision %d already registered with different contents", ErrStaleManifest, m.Revision)
		case m.Revision == st.manifestRev:
			return nil
		}
		return t.append(record{Type: recManifest, ManifestRev: m.Revision, ManifestDigest: m.Digest, Reason: m.ApprovalNote})
	})
}

// ReserveRequest asks for a worst-case amount before one attempt.
type ReserveRequest struct {
	OpID             string
	Attempt          int
	MaxAttempts      int
	Provider         string
	AvailableBalance *int64
	balanceSeq       *int64 // last record before the provider balance lookup
	ManifestRev      int
	ManifestDigest   string
	Breakdown        map[string]int64
	Lease            time.Duration
}

// Reservation is a granted, durable reservation.
type Reservation struct {
	OpID      string
	Attempt   int
	Amount    int64
	ExpiresAt time.Time
}

func totalCharge(parts map[string]int64) (int64, error) {
	if len(parts) == 0 {
		return 0, ErrUnknownCost
	}
	var amount int64
	for _, part := range parts {
		if part < 0 || part > math.MaxInt64-amount {
			return 0, ErrUnknownCost
		}
		amount += part
	}
	return amount, nil
}

// Reserve durably reserves the worst-case cost of one attempt. It refuses
// stale manifests, duplicate or out-of-order attempts, retries after an
// unresolved attempt, and any amount above what remains of the cap after
// counting every outstanding, expired and ambiguous reservation.
func (l *Ledger) Reserve(ctx context.Context, req ReserveRequest) (*Reservation, error) {
	if req.OpID == "" || req.Attempt < 1 || req.MaxAttempts < 1 || req.Lease <= 0 {
		return nil, ErrUnknownCost
	}
	amount, err := totalCharge(req.Breakdown)
	if err != nil {
		return nil, err
	}
	var out *Reservation
	err = l.withTxn(ctx, false, func(t *txn) error {
		st := t.st
		now := l.clock.Now()
		if !st.opened {
			return fmt.Errorf("%w: trial has not been opened", ErrLedgerUnavailable)
		}
		if st.frozen {
			return ErrTrialFrozen
		}
		if req.ManifestRev != st.manifestRev || req.ManifestDigest != st.manifestDig {
			return fmt.Errorf("%w: caller has revision %d, ledger has %d", ErrStaleManifest, req.ManifestRev, st.manifestRev)
		}
		if req.Attempt > req.MaxAttempts {
			return ErrAttemptLimit
		}
		if _, dup := st.reservations[resKey(req.OpID, req.Attempt)]; dup {
			return ErrDuplicateOperation
		}
		last := st.lastAttempt[req.OpID]
		if req.Attempt != last+1 {
			return fmt.Errorf("%w: attempt %d follows %d", ErrDuplicateOperation, req.Attempt, last)
		}
		if last > 0 {
			prev := st.reservations[resKey(req.OpID, last)]
			if s := prev.state(now); s != StateSettled {
				return fmt.Errorf("%w: attempt %d is %s", ErrAmbiguousPrior, last, s)
			}
		}
		snap, err := st.snapshot(now)
		if err != nil {
			return err
		}
		if amount > snap.RemainingMicro {
			return fmt.Errorf("%w: need %d, remaining %d", ErrOverCap, amount, snap.RemainingMicro)
		}
		if req.AvailableBalance != nil {
			// A timeout or lost reply can still result in a charge. Hold that
			// amount against the provider balance as well as the trial cap.
			// A settlement after the lookup began may be missing from the
			// balance. Include its actual cost until a fresh lookup.
			var pendingForProvider int64
			for _, r := range st.reservations {
				if req.Provider != "" && r.Provider != "" && req.Provider != r.Provider {
					continue
				}
				if r.State != StateSettled {
					pendingForProvider += r.ReservedMicro
				} else if req.balanceSeq != nil && r.settledSeq > *req.balanceSeq {
					pendingForProvider += r.ActualMicro
				}
			}
			if *req.AvailableBalance < pendingForProvider || *req.AvailableBalance-pendingForProvider < amount {
				return fmt.Errorf("%w: balance %d, pending %d, need %d", ErrInsufficientBalance, *req.AvailableBalance, pendingForProvider, amount)
			}
		}
		exp := now.Add(req.Lease).UTC()
		bd := make(map[string]int64, len(req.Breakdown))
		for k, v := range req.Breakdown {
			bd[k] = v
		}
		if err := t.append(record{
			Type: recReserve, OpID: req.OpID, Attempt: req.Attempt, Provider: req.Provider, AmountMicroUSD: amount,
			Breakdown: bd, ExpiresAt: &exp, ManifestRev: req.ManifestRev, ManifestDigest: req.ManifestDigest,
		}); err != nil {
			return err
		}
		out = &Reservation{OpID: req.OpID, Attempt: req.Attempt, Amount: amount, ExpiresAt: exp}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Settle records the confirmed actual cost of an attempt (zero when the
// request provably never left the machine). An actual above the reservation is
// recorded honestly and freezes the trial for review, even if the lease
// expired or the attempt was previously marked ambiguous. Lower actuals on an
// expired or ambiguous reservation never refund the reserved amount.
func (l *Ledger) Settle(ctx context.Context, op string, attempt int, actualMicro int64) error {
	if actualMicro < 0 {
		return fmt.Errorf("%w: negative actual cost", ErrUnknownCost)
	}
	var overrun bool
	var wasExpired bool
	err := l.withTxn(ctx, false, func(t *txn) error {
		res, ok := t.st.reservations[resKey(op, attempt)]
		if !ok {
			return ErrUnknownReservation
		}
		state := res.state(l.clock.Now())
		overrun = actualMicro > res.ReservedMicro
		switch state {
		case StateOutstanding:
			return t.append(record{Type: recSettle, OpID: op, Attempt: attempt, AmountMicroUSD: actualMicro})
		case StateExpired:
			if !overrun {
				return ErrExpiredReservation
			}
			wasExpired = true
			return t.append(record{Type: recSettle, OpID: op, Attempt: attempt, AmountMicroUSD: actualMicro})
		case StateAmbiguous:
			if !overrun {
				return fmt.Errorf("%w: attempt already %s", ErrDuplicateOperation, res.State)
			}
			return t.append(record{Type: recSettle, OpID: op, Attempt: attempt, AmountMicroUSD: actualMicro})
		default:
			return fmt.Errorf("%w: attempt already %s", ErrDuplicateOperation, res.State)
		}
	})
	if err == nil && overrun {
		if wasExpired {
			return fmt.Errorf("%w: %w", ErrTrialFrozen, ErrExpiredReservation)
		}
		return ErrTrialFrozen
	}
	return err
}

// MarkAmbiguous records that the outcome of an attempt is unknown (lost
// response, timeout, crash). The full reservation stays counted and the
// operation cannot be retried automatically.
func (l *Ledger) MarkAmbiguous(ctx context.Context, op string, attempt int, reason string) error {
	return l.withTxn(ctx, false, func(t *txn) error {
		if _, err := t.liveReservation(op, attempt, l.clock.Now()); err != nil {
			return err
		}
		return t.append(record{Type: recAmbiguous, OpID: op, Attempt: attempt, Reason: reason})
	})
}

func (t *txn) liveReservation(op string, attempt int, now time.Time) (*ReservationView, error) {
	res, ok := t.st.reservations[resKey(op, attempt)]
	if !ok {
		return nil, ErrUnknownReservation
	}
	switch res.state(now) {
	case StateOutstanding:
		return res, nil
	case StateExpired:
		return nil, ErrExpiredReservation
	default:
		return nil, fmt.Errorf("%w: attempt already %s", ErrDuplicateOperation, res.State)
	}
}

// Status returns a verified snapshot. A missing journal is reported as an
// unopened trial rather than created.
func (l *Ledger) Status(ctx context.Context) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	if _, err := os.Stat(l.journalPath()); errors.Is(err, os.ErrNotExist) {
		return Snapshot{Trial: l.trial}, nil
	} else if err != nil {
		return Snapshot{}, errors.Join(ErrLedgerUnavailable, err)
	}
	var snap Snapshot
	err := l.withTxn(ctx, false, func(t *txn) error {
		var e error
		snap, e = t.st.snapshot(l.clock.Now())
		return e
	})
	return snap, err
}

// Recover truncates a torn final line left by a crash mid-append and records
// that it did so. It never repairs a broken hash chain; that needs a human.
func (l *Ledger) Recover(ctx context.Context, reason string) (bool, error) {
	var recovered bool
	err := l.withTxn(ctx, true, func(t *txn) error {
		if !t.st.opened {
			return fmt.Errorf("%w: nothing to recover", ErrLedgerUnavailable)
		}
		if !t.torn {
			return nil
		}
		recovered = true
		return t.append(record{Type: recRecover, Reason: reason})
	})
	return recovered && err == nil, err
}
