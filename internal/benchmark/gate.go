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
	p := step.Pricing
	parts := []struct {
		name  string
		rate  *int64
		units int64
	}{
		{"audio", p.PerAudioMinuteMicroUSD, int64(math.Ceil(s.DurationSec / 60))},
		{"request", p.PerRequestMicroUSD, 1},
		{"egress", p.PerMBEgressMicroUSD, int64(math.Ceil(float64(s.SizeBytes) / 1e6))},
		{"storage", p.PerMBStorageMicroUSD, int64(math.Ceil(float64(s.SizeBytes) / 1e6))},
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

// BalanceSource reports the funded balance for a provider account. known is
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
}

// Permit opens exactly one HTTPS request to one host before it expires.
type Permit struct {
	Host        string
	OpID        string
	Attempt     int
	ExpiresAt   time.Time
	Reservation *Reservation
	used        atomic.Bool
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
	if !g.Verified[s.Code] {
		return nil, fmt.Errorf("%w: %q was not fingerprinted in this run", ErrSampleFingerprint, s.Code)
	}
	allowed := false
	for _, d := range s.Destinations {
		allowed = allowed || d == c.ID
	}
	if !allowed {
		return nil, fmt.Errorf("%w: %q may not go to %q", ErrDestinationRefused, s.Code, c.ID)
	}
	breakdown, err := WorstCase(*step, s)
	if err != nil {
		return nil, err
	}
	var need int64
	for _, v := range breakdown {
		need += v
	}
	if g.Balance == nil {
		return nil, ErrUnknownBalance
	}
	bal, known, err := g.Balance.Available(ctx, c.Provider)
	if err != nil || !known {
		return nil, ErrUnknownBalance
	}
	if bal < need {
		return nil, ErrInsufficientBalance
	}
	if g.Ledger == nil {
		return nil, ErrLedgerUnavailable
	}
	res, err := g.Ledger.Reserve(ReserveRequest{
		OpID: req.OpID, Attempt: req.Attempt, MaxAttempts: m.MaxAttempts,
		ManifestRev: m.Revision, ManifestDigest: m.Digest, Breakdown: breakdown,
		Lease: time.Duration(m.Budget.LeaseSeconds) * time.Second,
	})
	if err != nil {
		return nil, err
	}
	return &Permit{Host: step.Host, OpID: req.OpID, Attempt: req.Attempt, ExpiresAt: res.ExpiresAt, Reservation: res}, nil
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
	case p == nil, r.URL.Scheme != "https", r.URL.Hostname() != p.Host, r.URL.User != nil,
		r.URL.Port() != "" && r.URL.Port() != "443", !t.Clock.Now().Before(p.ExpiresAt):
		return nil, fmt.Errorf("%w: %w", ErrNotSent, ErrPermitInvalid)
	}
	if !p.used.CompareAndSwap(false, true) {
		return nil, fmt.Errorf("%w: %w", ErrNotSent, ErrPermitInvalid)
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
	settled := false
	defer func() {
		if settled {
			return
		}
		cause := "panic or unknown outcome"
		if err != nil {
			cause = "ambiguous failure"
		}
		if r := recover(); r != nil {
			_ = g.Ledger.MarkAmbiguous(p.OpID, p.Attempt, cause)
			panic(r)
		}
		if mErr := g.Ledger.MarkAmbiguous(p.OpID, p.Attempt, cause); mErr != nil && err == nil {
			err = mErr
		}
	}()
	out, err = do(WithPermit(ctx, p))
	switch {
	case err != nil && errors.Is(err, ErrNotSent):
		settled = true
		if sErr := g.Ledger.Settle(p.OpID, p.Attempt, 0); sErr != nil {
			return out, sErr
		}
		return out, err
	case out.CostKnown:
		settled = true
		if sErr := g.Ledger.Settle(p.OpID, p.Attempt, out.ActualMicro); sErr != nil {
			return out, sErr
		}
		return out, err
	}
	if err == nil {
		err = ErrUnknownCost
	}
	return out, err
}
