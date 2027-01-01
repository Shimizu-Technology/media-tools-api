package benchmark

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync/atomic"
	"time"
)

// WorstCase returns the conservative per-attempt cost of one step on one
// sample, split by component. Minutes and megabytes are rounded up. Any
// unknown component refuses the estimate rather than assuming it is free.
func WorstCase(step Step, s *Sample) (map[string]int64, error) {
	if s == nil || s.DurationSec <= 0 || math.IsNaN(s.DurationSec) || s.DurationSec/60 >= float64(math.MaxInt64) || s.SizeBytes <= 0 {
		return nil, ErrUnknownCost
	}
	megabytes := 1 + (s.SizeBytes-1)/1_000_000
	p := step.Pricing
	parts := []struct {
		name  string
		rate  *int64
		units int64
	}{
		{"audio", p.PerAudioMinuteMicroUSD, int64(math.Ceil(s.DurationSec / 60))},
		{"request", p.PerRequestMicroUSD, 1},
		{"egress", p.PerMBEgressMicroUSD, megabytes},
		{"storage", p.PerMBStorageMicroUSD, megabytes},
	}
	out := map[string]int64{}
	for _, part := range parts {
		if part.rate == nil || *part.rate < 0 {
			return nil, fmt.Errorf("%w: step %q has no %s price", ErrUnknownCost, step.Name, part.name)
		}
		if part.units > 0 && *part.rate > math.MaxInt64/part.units {
			return nil, fmt.Errorf("%w: step %q %s price overflows", ErrUnknownCost, step.Name, part.name)
		}
		out[step.Name+":"+part.name] = *part.rate * part.units
	}
	return out, nil
}

// BalanceSource reports the funded balance for a provider account. It must
// include charges settled before the lookup, or report unknown. known is
// false when the provider exposes no trustworthy signal; that refuses dispatch.
type BalanceSource interface {
	Available(ctx context.Context, provider string) (micro int64, known bool, err error)
}

// Gate is the only route from the benchmark to the network. Its zero value
// refuses everything.
type Gate struct {
	Manifest *Manifest
	Verified VerifiedSamples
	Ledger   *Ledger
	Balance  BalanceSource
	Clock    Clock
	// AllowNetwork is set only from an explicit operator flag for one run.
	AllowNetwork bool
}

// DispatchRequest names one billable attempt.
type DispatchRequest struct {
	Candidate string
	Step      string
	Sample    string
	OpID      string
	Attempt   int
	// DurationSec and SizeBytes measure what this request really sends. A
	// caller that sends the sample as it is leaves both at zero.
	DurationSec float64
	SizeBytes   int64
}

// Permit opens exactly one HTTPS request to one host before it expires.
// Copies share one approval and one atomic claim. Only the gate can issue it.
type Permit struct{ grant *grant }
type grant struct {
	host, op, digest string
	attempt          int
	expires          time.Time
	ledger           *Ledger
	used             atomic.Bool
}

type permitKey struct{}

// WithPermit attaches a permit to a request context.
func WithPermit(ctx context.Context, p *Permit) context.Context {
	return context.WithValue(ctx, permitKey{}, p)
}

// Authorize runs every check in a fixed order and reserves budget last, so a
// refusal for any other reason never touches the ledger.
func (g *Gate) Authorize(ctx context.Context, req DispatchRequest) (*Permit, error) {
	m := g.Manifest
	if m == nil || g.Clock == nil {
		return nil, ErrNetworkDisabled
	}
	if m.Mode != ModeLive || m.Evidence != EvidenceLive {
		return nil, ErrOffline
	}
	if !g.AllowNetwork {
		return nil, ErrNetworkDisabled
	}
	now := g.Clock.Now()
	if !now.Before(m.ExpiresAt) {
		return nil, ErrManifestExpired
	}
	// A caller may still have a mutable copy of the manifest. Only the
	// original reviewed file can authorize a new billable operation.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	reviewed, err := LoadManifest(m.source, m.Digest, now)
	if err != nil {
		return nil, err
	}
	m = reviewed
	c, ok := m.Candidate(req.Candidate)
	if !ok || c.Adapter == AdapterFixture || c.Adapter == AdapterUnavailable {
		return nil, fmt.Errorf("%w: candidate %q", ErrDestinationRefused, req.Candidate)
	}
	if floatingVersions[c.Version] {
		return nil, ErrVersionUnpinned
	}
	var step *Step
	for i := range c.Steps {
		if c.Steps[i].Name == req.Step {
			step = &c.Steps[i]
		}
	}
	if step == nil || step.Host == "" || !hostPattern.MatchString(step.Host) {
		return nil, fmt.Errorf("%w: step %q has no approved host", ErrDestinationRefused, req.Step)
	}
	s, ok := m.Sample(req.Sample)
	if !ok || !s.Approved {
		return nil, fmt.Errorf("%w: %q", ErrSampleNotApproved, req.Sample)
	}
	if g.Verified[s.Code] != m.Digest {
		return nil, fmt.Errorf("%w: %q was not fingerprinted in this run", ErrSampleFingerprint, s.Code)
	}
	if !s.permits(c.ID) {
		return nil, fmt.Errorf("%w: %q may not go to %q", ErrDestinationRefused, s.Code, c.ID)
	}
	if _, err := m.VerifySamples([]string{s.Code}); err != nil {
		return nil, err
	}
	sent := *s
	if req.DurationSec != 0 || req.SizeBytes != 0 {
		sent.DurationSec, sent.SizeBytes = req.DurationSec, req.SizeBytes
	}
	breakdown, err := WorstCase(*step, &sent)
	if err != nil {
		return nil, err
	}
	need, err := totalCharge(breakdown)
	if err != nil {
		return nil, err
	}
	if g.Balance == nil {
		return nil, ErrUnknownBalance
	}
	if g.Ledger == nil {
		return nil, ErrLedgerUnavailable
	}
	// Capture the journal position before asking for the balance. No file
	// lock is held across provider I/O. Reserve accounts for intervening
	// settlements while it holds the same cross-process lock.
	var seq int64
	if err := g.Ledger.withTxn(ctx, false, func(t *txn) error {
		seq = t.st.seq
		return nil
	}); err != nil {
		return nil, err
	}
	bal, known, err := g.Balance.Available(ctx, c.Provider)
	if err != nil {
		return nil, errors.Join(ErrUnknownBalance, err)
	}
	if !known {
		return nil, ErrUnknownBalance
	}
	if bal < need {
		return nil, ErrInsufficientBalance
	}
	_, err = g.Ledger.Reserve(ctx, ReserveRequest{
		OpID: req.OpID, Attempt: req.Attempt, MaxAttempts: m.MaxAttempts,
		Provider: c.Provider, AvailableBalance: &bal, balanceSeq: &seq,
		ManifestRev: m.Revision, ManifestDigest: m.Digest, Breakdown: breakdown,
		Lease: time.Duration(m.Budget.LeaseSeconds) * time.Second,
	})
	if err != nil {
		return nil, err
	}
	return &Permit{grant: &grant{host: step.Host, op: req.OpID, attempt: req.Attempt, expires: m.ExpiresAt, digest: m.Digest, ledger: g.Ledger}}, nil
}

// GuardedTransport wraps the real transport. Without a valid, unused permit
// for the exact host it refuses before any byte leaves the machine.
type GuardedTransport struct {
	Base  http.RoundTripper
	Clock Clock
}

// ErrNotSent marks refusals that provably happened before any network I/O.
var ErrNotSent = errors.New("request was not sent")

// RoundTrip implements http.RoundTripper.
func (t *GuardedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	p, _ := r.Context().Value(permitKey{}).(*Permit)
	switch {
	case t.Base == nil || t.Clock == nil:
		return nil, fmt.Errorf("%w: %w", ErrNotSent, ErrNetworkDisabled)
	case p == nil || p.grant == nil || r.URL == nil || r.URL.Scheme != "https" || r.URL.Hostname() != p.grant.host || r.URL.User != nil || r.Host != "" && r.Host != r.URL.Host ||
		r.URL.Port() != "" && r.URL.Port() != "443":
		return nil, fmt.Errorf("%w: %w", ErrNotSent, ErrPermitInvalid)
	}
	// A reservation can outlive the approval, or the trial may have been
	// revised, frozen or settled by another process since authorization.
	a := p.grant
	err := a.ledger.withTxn(r.Context(), false, func(tx *txn) error {
		now := t.Clock.Now()
		if tx.st.frozen || tx.st.manifestDig != a.digest || !now.Before(a.expires) {
			return ErrPermitInvalid
		}
		if _, err := tx.liveReservation(a.op, a.attempt, now); err != nil {
			return errors.Join(ErrPermitInvalid, err)
		}
		if !a.used.CompareAndSwap(false, true) {
			return ErrPermitInvalid
		}
		return nil
	})
	if err != nil {
		return nil, errors.Join(ErrNotSent, err)
	}
	return t.Base.RoundTrip(r)
}

// Outcome is what a dispatch reports back to the gate.
type Outcome struct {
	// ActualMicro is the provider-confirmed cost when CostKnown is true.
	ActualMicro int64
	CostKnown   bool
}

// Execute authorizes, runs do with the permit attached, and settles the
// reservation. Only a confirmed cost settles it; a provable pre-network
// refusal settles at zero; anything else (timeouts, lost replies, panics,
// unknown cost) is recorded as ambiguous and stays counted.
func (g *Gate) Execute(ctx context.Context, req DispatchRequest, do func(ctx context.Context) (Outcome, error)) (out Outcome, err error) {
	p, err := g.Authorize(ctx, req)
	if err != nil {
		return Outcome{}, err
	}
	// A cancelled caller must not prevent recording the provider's bill.
	// Start the bounded cleanup window only once the callback has finished.
	settled := false
	defer func() {
		p.grant.used.Store(true)
		if settled {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), g.Ledger.lockTimeout)
		defer cancel()
		cause := "panic or unknown outcome"
		if err != nil {
			cause = "ambiguous failure"
		}
		if r := recover(); r != nil {
			if markErr := g.Ledger.MarkAmbiguous(cleanup, req.OpID, req.Attempt, cause); markErr != nil {
				panic(fmt.Errorf("adapter panic (%v), recording ambiguous spend: %w", r, markErr))
			}
			panic(r)
		}
		if mErr := g.Ledger.MarkAmbiguous(cleanup, req.OpID, req.Attempt, cause); mErr != nil {
			err = errors.Join(err, mErr)
		}
	}()
	out, err = do(WithPermit(ctx, p))
	if out.CostKnown || (errors.Is(err, ErrNotSent) && p.grant.used.CompareAndSwap(false, true)) {
		// A second refusal cannot erase a confirmed first charge. Without
		// that confirmation, only an unused permit proves zero spend.
		p.grant.used.Store(true)
		settled = true
		cost := int64(0)
		if out.CostKnown {
			cost = out.ActualMicro
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), g.Ledger.lockTimeout)
		defer cancel()
		if sErr := g.Ledger.Settle(cleanup, req.OpID, req.Attempt, cost); sErr != nil {
			return out, errors.Join(err, sErr)
		}
		return out, err
	}
	if err == nil {
		err = ErrUnknownCost
	}
	return out, err
}
