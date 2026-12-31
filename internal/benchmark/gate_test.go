package benchmark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// liveManifest writes a live-mode manifest and loads it through the normal
// pinned path. mutate edits the JSON first.
func liveManifest(t *testing.T, clock Clock, mutate func(map[string]any)) *Manifest {
	t.Helper()
	path := writeLiveManifest(t, clock, mutate)
	m, err := LoadManifest(path, mustDigest(t, path), clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func writeLiveManifest(t *testing.T, clock Clock, mutate func(map[string]any)) string {
	t.Helper()
	dir := t.TempDir()
	media := []byte("SYNTHETIC LIVE GATE SAMPLE")
	if err := os.WriteFile(filepath.Join(dir, "s1.bin"), media, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "s1.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	price := map[string]any{"per_audio_minute_micro_usd": 1000, "per_request_micro_usd": 50,
		"per_mb_egress_micro_usd": 10, "per_mb_storage_micro_usd": 5}
	doc := map[string]any{
		"schema": 1, "trial_id": "gate-trial", "revision": 1, "approval_ref": "test approval",
		"evidence": "live", "mode": "live", "expires_at": clock.Now().Add(24 * time.Hour).Format(time.RFC3339),
		"seed": 1, "repeats": 1, "max_attempts": 2,
		"budget": map[string]any{"cap_micro_usd": 20_000, "currency": "USD", "lease_seconds": 60},
		"scoring": map[string]any{
			"weights":    map[string]float64{"words": 30, "names_numbers": 15, "reliability": 20, "speed": 15, "speakers": 10, "timing": 5, "cost": 5},
			"tie_margin": 2, "timing_tolerance_sec": 2,
			"speed_targets": []map[string]float64{{"minutes": 1, "seconds": 10}},
		},
		"samples": []map[string]any{
			{"code": "S1", "group": "A", "split": "dev", "path": "s1.bin", "sha256": DigestBytes(media), "size_bytes": len(media),
				"duration_sec": 125, "language": "en", "format": "m4a", "approved": true, "destinations": []string{"live-a"}, "reference": "s1.json", "reference_sha256": DigestBytes([]byte("{}"))},
			{"code": "S2", "group": "A", "split": "heldout", "path": "s2.bin", "sha256": DigestBytes([]byte("held-out source")), "size_bytes": len(media),
				"duration_sec": 125, "language": "en", "format": "m4a", "approved": false, "destinations": []string{"live-a"}, "reference": "s1.json", "reference_sha256": DigestBytes([]byte("{}"))},
		},
		"candidates": []map[string]any{
			{"id": "live-a", "kind": "speech", "adapter": "future-http", "provider": "acct-a", "model": "m", "version": "2027-01-01",
				"capabilities": map[string]any{"speakers": true, "timestamps": true},
				"steps":        []map[string]any{{"name": "transcribe", "host": "api.example.test", "pricing": price}}, "outputs": ""},
			{"id": "live-b", "kind": "speech", "adapter": "future-http", "provider": "acct-b", "model": "m", "version": "2027-01-01",
				"capabilities": map[string]any{"speakers": true, "timestamps": true},
				"steps":        []map[string]any{{"name": "transcribe", "host": "api.other.test", "pricing": map[string]any{"per_audio_minute_micro_usd": 1000}}}, "outputs": ""},
		},
	}
	if mutate != nil {
		mutate(doc)
	}
	raw, setupErr := json.MarshalIndent(doc, "", " ")
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	path := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type fakeBalance struct {
	micro int64
	known bool
	err   error
}

func (b fakeBalance) Available(context.Context, string) (int64, bool, error) {
	return b.micro, b.known, b.err
}

type countingTransport struct{ calls atomic.Int64 }

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
}

func newGate(t *testing.T, clock *fakeClock, m *Manifest) (*Gate, *Ledger) {
	t.Helper()
	l, err := OpenLedger(t.TempDir(), m.TrialID, clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.RegisterManifest(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	v, err := m.VerifySamples([]string{"S1"})
	if err != nil {
		t.Fatal(err)
	}
	return &Gate{Manifest: m, Verified: v, Ledger: l, Balance: fakeBalance{1_000_000, true, nil}, Clock: clock, AllowNetwork: true}, l
}

var dispatch = DispatchRequest{Candidate: "live-a", Step: "transcribe", Sample: "S1", OpID: "op-1", Attempt: 1}

func TestWorstCaseIncludesEveryComponent(t *testing.T) {
	clock := newFakeClock()
	m := liveManifest(t, clock, nil)
	c, ok := m.Candidate("live-a")
	if !ok {
		t.Fatal("fixture entry missing")
	}
	s, ok := m.Sample("S1")
	if !ok {
		t.Fatal("fixture entry missing")
	}
	bd, err := WorstCase(c.Steps[0], s)
	if err != nil {
		t.Fatal(err)
	}
	// 125 s rounds up to 3 minutes; 26 bytes rounds up to 1 MB.
	want := map[string]int64{"transcribe:audio": 3000, "transcribe:request": 50, "transcribe:egress": 10, "transcribe:storage": 5}
	for k, v := range want {
		if bd[k] != v {
			t.Fatalf("%s = %d, want %d (%v)", k, bd[k], v, bd)
		}
	}
	b, ok := m.Candidate("live-b")
	if !ok {
		t.Fatal("fixture entry missing")
	}
	if _, err := WorstCase(b.Steps[0], s); !errors.Is(err, ErrUnknownCost) {
		t.Fatalf("missing price components must refuse, got %v", err)
	}
}

func TestGateRefusalsNeverReserveOrDial(t *testing.T) {
	clock := newFakeClock()
	cases := []struct {
		name   string
		mutate func(g *Gate, r *DispatchRequest)
		want   error
	}{
		{"network flag off", func(g *Gate, _ *DispatchRequest) { g.AllowNetwork = false }, ErrNetworkDisabled},
		{"offline manifest", func(g *Gate, _ *DispatchRequest) {
			m := *g.Manifest
			m.Mode = ModeOffline
			g.Manifest = &m
		}, ErrOffline},
		{"expired approval", func(g *Gate, _ *DispatchRequest) { clock.Advance(48 * time.Hour) }, ErrManifestExpired},
		{"unknown candidate", func(_ *Gate, r *DispatchRequest) { r.Candidate = "nope" }, ErrDestinationRefused},
		{"unknown step", func(_ *Gate, r *DispatchRequest) { r.Step = "align" }, ErrDestinationRefused},
		{"unapproved sample", func(_ *Gate, r *DispatchRequest) { r.Sample = "S2" }, ErrSampleNotApproved},
		{"unlisted sample", func(_ *Gate, r *DispatchRequest) { r.Sample = "S9" }, ErrSampleNotApproved},
		{"not fingerprinted", func(g *Gate, _ *DispatchRequest) { g.Verified = VerifiedSamples{} }, ErrSampleFingerprint},
		{"destination not approved for sample", func(_ *Gate, r *DispatchRequest) { r.Candidate = "live-b" }, ErrDestinationRefused},
		{"unknown balance", func(g *Gate, _ *DispatchRequest) { g.Balance = fakeBalance{0, false, nil} }, ErrUnknownBalance},
		{"balance error", func(g *Gate, _ *DispatchRequest) { g.Balance = fakeBalance{5, true, errors.New("down")} }, ErrUnknownBalance},
		{"no balance source", func(g *Gate, _ *DispatchRequest) { g.Balance = nil }, ErrUnknownBalance},
		{"insufficient balance", func(g *Gate, _ *DispatchRequest) { g.Balance = fakeBalance{100, true, nil} }, ErrInsufficientBalance},
		{"no ledger", func(g *Gate, _ *DispatchRequest) { g.Ledger = nil }, ErrLedgerUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clock = newFakeClock()
			m := liveManifest(t, clock, nil)
			g, l := newGate(t, clock, m)
			req := dispatch
			tc.mutate(g, &req)
			base := &countingTransport{}
			called := false
			_, err := g.Execute(context.Background(), req, func(ctx context.Context) (Outcome, error) {
				called = true
				return Outcome{}, nil
			})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if called || base.calls.Load() != 0 {
				t.Fatal("dispatch ran after a refusal")
			}
			if s, err := l.Status(t.Context()); err != nil || len(s.Reservations) != 0 {
				t.Fatalf("refusal left a reservation: %+v", s.Reservations)
			}
		})
	}
}

func TestGateUnpinnedVersionRefusedAtLoad(t *testing.T) {
	clock := newFakeClock()
	for _, v := range []string{"", "latest", "default"} {
		path := writeLiveManifest(t, clock, func(doc map[string]any) {
			doc["candidates"].([]map[string]any)[0]["version"] = v
		})
		if _, err := LoadManifest(path, mustDigest(t, path), clock.Now()); !errors.Is(err, ErrManifestInvalid) || !strings.Contains(err.Error(), "not pinned") {
			t.Fatalf("version %q: got %v", v, err)
		}
	}
}

func mustDigest(t *testing.T, path string) string {
	d, _, err := DigestFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestGateOverCapAndConcurrentDispatch(t *testing.T) {
	clock := newFakeClock()
	m := liveManifest(t, clock, nil) // cap 20,000; one attempt reserves 3,065
	g, l := newGate(t, clock, m)
	results := make(chan error, 12)
	for i := 0; i < 12; i++ {
		go func(i int) {
			req := dispatch
			req.OpID = "op-" + string(rune('a'+i))
			_, err := g.Execute(context.Background(), req, func(context.Context) (Outcome, error) {
				return Outcome{ActualMicro: 3065, CostKnown: true}, nil
			})
			results <- err
		}(i)
	}
	ok := 0
	for i := 0; i < 12; i++ {
		err := <-results
		if err == nil {
			ok++
		} else if !errors.Is(err, ErrOverCap) {
			t.Fatal(err)
		}
	}
	if ok != 20_000/3065 {
		t.Fatalf("granted %d", ok)
	}
	s, setupErr := l.Status(t.Context())
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	if s.CommittedMicro > s.CapMicro {
		t.Fatalf("cap exceeded: %+v", s)
	}
}

func TestExecuteSettlementPaths(t *testing.T) {
	clock := newFakeClock()
	m := liveManifest(t, clock, nil)
	g, l := newGate(t, clock, m)
	run := func(op string, do func(context.Context) (Outcome, error)) error {
		req := dispatch
		req.OpID = op
		_, err := g.Execute(context.Background(), req, do)
		return err
	}

	if err := run("confirmed", func(context.Context) (Outcome, error) { return Outcome{1200, true}, nil }); err != nil {
		t.Fatal(err)
	}
	if err := run("failed-billed", func(context.Context) (Outcome, error) {
		return Outcome{300, true}, errors.New("provider error with billed usage")
	}); err == nil {
		t.Fatal("provider error should surface")
	}
	if err := run("not-sent", func(context.Context) (Outcome, error) {
		return Outcome{}, ErrNotSent
	}); !errors.Is(err, ErrNotSent) {
		t.Fatal(err)
	}
	if err := run("timeout", func(context.Context) (Outcome, error) {
		return Outcome{}, context.DeadlineExceeded
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := run("no-cost", func(context.Context) (Outcome, error) { return Outcome{}, nil }); !errors.Is(err, ErrUnknownCost) {
		t.Fatalf("completed call without a confirmed cost must be ambiguous, got %v", err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("panic should propagate")
			}
		}()
		run("panic", func(context.Context) (Outcome, error) { panic("adapter bug") })
	}()

	s, setupErr := l.Status(t.Context())
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	states := map[string]ReservationView{}
	for _, r := range s.Reservations {
		states[r.OpID] = r
	}
	expect := map[string]string{"confirmed": StateSettled, "failed-billed": StateSettled, "not-sent": StateSettled,
		"timeout": StateAmbiguous, "no-cost": StateAmbiguous, "panic": StateAmbiguous}
	for op, want := range expect {
		if states[op].State != want {
			t.Errorf("%s: state %s, want %s", op, states[op].State, want)
		}
	}
	if states["confirmed"].ActualMicro != 1200 || states["failed-billed"].ActualMicro != 300 || states["not-sent"].ActualMicro != 0 {
		t.Errorf("actuals %+v", states)
	}
	if s.AmbiguousMicro != 3*3065 {
		t.Errorf("ambiguous attempts must count at full reservation, got %d", s.AmbiguousMicro)
	}
	// An ambiguous attempt is never retried automatically.
	req := dispatch
	req.OpID, req.Attempt = "timeout", 2
	if _, err := g.Execute(context.Background(), req, func(context.Context) (Outcome, error) {
		t.Fatal("must not run")
		return Outcome{}, nil
	}); !errors.Is(err, ErrAmbiguousPrior) {
		t.Fatalf("got %v", err)
	}
}

func TestGuardedTransport(t *testing.T) {
	clock := newFakeClock()
	m := liveManifest(t, clock, nil)
	g, l := newGate(t, clock, m)
	base := &countingTransport{}
	tr := &GuardedTransport{Base: base, Clock: clock}
	client := &http.Client{Transport: tr}

	send := func(ctx context.Context, url string) error {
		req, setupErr := http.NewRequestWithContext(ctx, http.MethodPost, url, http.NoBody)
		if setupErr != nil {
			t.Fatal(setupErr)
		}
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	if err := send(context.Background(), "https://api.example.test/v1"); !errors.Is(err, ErrPermitInvalid) || !errors.Is(err, ErrNotSent) {
		t.Fatalf("no permit: %v", err)
	}
	p, err := g.Authorize(context.Background(), dispatch)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithPermit(context.Background(), p)
	for _, bad := range []string{"http://api.example.test/v1", "https://evil.example.test/v1", "https://api.example.test:8443/v1", "https://u:p@api.example.test/v1"} {
		if err := send(ctx, bad); !errors.Is(err, ErrPermitInvalid) {
			t.Fatalf("%s: %v", bad, err)
		}
	}
	if err := send(ctx, "https://api.example.test/v1"); err != nil {
		t.Fatal(err)
	}
	if err := send(ctx, "https://api.example.test/v1"); !errors.Is(err, ErrPermitInvalid) {
		t.Fatalf("permit reuse: %v", err)
	}
	if base.calls.Load() != 1 {
		t.Fatalf("base transport called %d times, want 1", base.calls.Load())
	}
	if err := l.Settle(t.Context(), dispatch.OpID, dispatch.Attempt, 0); err != nil {
		t.Fatal(err)
	}

	req2 := dispatch
	req2.OpID = "late"
	p2, err := g.Authorize(context.Background(), req2)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Minute)
	if err := send(WithPermit(context.Background(), p2), "https://api.example.test/v1"); !errors.Is(err, ErrPermitInvalid) {
		t.Fatalf("expired permit: %v", err)
	}
	disabled := &http.Client{Transport: &GuardedTransport{}}
	req, setupErr := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example.test/", http.NoBody)
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	if _, err := disabled.Do(req); !errors.Is(err, ErrNetworkDisabled) {
		t.Fatalf("zero-value transport must refuse: %v", err)
	}
	if base.calls.Load() != 1 {
		t.Fatal("refused requests reached the base transport")
	}
}

// A second, refused request cannot prove that the first one never left.
func TestAlreadySentAttemptCannotSettleAsUnsent(t *testing.T) {
	clock := newFakeClock()
	g, l := newGate(t, clock, liveManifest(t, clock, nil))
	base := &countingTransport{}
	tr := &GuardedTransport{Base: base, Clock: clock}
	_, err := g.Execute(context.Background(), dispatch, func(ctx context.Context) (Outcome, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.example.test/v1", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		_, err = tr.RoundTrip(req)
		return Outcome{}, err
	})
	if err == nil || base.calls.Load() != 1 {
		t.Fatalf("calls %d, error %v", base.calls.Load(), err)
	}
	s, err := l.Status(t.Context())
	if err != nil || s.AmbiguousMicro != 3065 {
		t.Fatalf("reservation after dispatch and rejected reuse: %+v, %v", s, err)
	}
}

func TestPermitRechecksApprovalBeforeSending(t *testing.T) {
	for _, reason := range []string{"expired", "revised", "settled", "frozen", "callback returned"} {
		t.Run(reason, func(t *testing.T) {
			clock := newFakeClock()
			m := liveManifest(t, clock, nil)
			g, l := newGate(t, clock, m)
			if reason == "expired" {
				clock.Advance(24*time.Hour - time.Second)
			}
			ctx := context.Background()
			if reason == "callback returned" {
				_, err := g.Execute(ctx, dispatch, func(c context.Context) (Outcome, error) { ctx = c; return Outcome{}, ErrNotSent })
				if !errors.Is(err, ErrNotSent) {
					t.Fatal(err)
				}
			} else {
				p, err := g.Authorize(ctx, dispatch)
				if err != nil {
					t.Fatal(err)
				}
				ctx = WithPermit(ctx, p)
			}
			switch reason {
			case "expired":
				clock.Advance(2 * time.Second)
			case "revised":
				rev := *m
				rev.Revision++
				rev.Digest = DigestBytes([]byte("revised"))
				if err := l.RegisterManifest(t.Context(), &rev); err != nil {
					t.Fatal(err)
				}
			case "settled":
				if err := l.Settle(t.Context(), dispatch.OpID, 1, 0); err != nil {
					t.Fatal(err)
				}
			case "frozen":
				other := dispatch
				other.OpID = "other"
				if _, err := g.Authorize(context.Background(), other); err != nil {
					t.Fatal(err)
				}
				if err := l.Settle(t.Context(), other.OpID, 1, 4000); !errors.Is(err, ErrTrialFrozen) {
					t.Fatal(err)
				}
			}
			base := &countingTransport{}
			tr := &GuardedTransport{Base: base, Clock: clock}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.example.test/v1", http.NoBody)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tr.RoundTrip(req); !errors.Is(err, ErrNotSent) || base.calls.Load() != 0 {
				t.Fatalf("%s approval reached transport %d times: %v", reason, base.calls.Load(), err)
			}
		})
	}
}

func TestBudgetRejectsOverflowingTotal(t *testing.T) {
	clock := newFakeClock()
	m := liveManifest(t, clock, nil)
	_, l := newGate(t, clock, m)
	_, err := l.Reserve(t.Context(), ReserveRequest{OpID: "overflow", Attempt: 1, MaxAttempts: 1, Lease: time.Minute,
		ManifestRev: m.Revision, ManifestDigest: m.Digest, Breakdown: map[string]int64{"audio": 1<<63 - 1, "request": 1}})
	if !errors.Is(err, ErrUnknownCost) {
		t.Fatalf("overflowing charge accepted: %v", err)
	}
}

func TestApprovalRechecksInputAndContext(t *testing.T) {
	clock := newFakeClock()
	m := liveManifest(t, clock, nil)
	g, l := newGate(t, clock, m)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.Authorize(ctx, dispatch); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.Resolve(m.Samples[0].Path), []byte("new input"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Authorize(context.Background(), dispatch); !errors.Is(err, ErrSampleFingerprint) {
		t.Fatalf("changed input accepted: %v", err)
	}
	s, err := l.Status(t.Context())
	if err != nil || len(s.Reservations) != 0 {
		t.Fatalf("unexpected reservation %+v %v", s, err)
	}
}

func TestGatePendingReservationsCountAgainstSharedBalanceWithoutDoubleCountingSpent(t *testing.T) {
	clock := newFakeClock()
	m := liveManifest(t, clock, nil) // cap 20,000; one attempt reserves 3,065
	g, l := newGate(t, clock, m)
	bal := &fakeBalance{micro: 5000, known: true}
	g.Balance = bal

	// First reservation (3,065) fits within 5,000 balance.
	req1 := dispatch
	req1.OpID = "op-1"
	if _, err := g.Authorize(context.Background(), req1); err != nil {
		t.Fatalf("first authorize: %v", err)
	}

	// While op-1 is pending (3,065 in flight), a second 3,065 reservation
	// against the same 5,000 shared balance must be refused.
	req2 := dispatch
	req2.OpID = "op-2"
	if _, err := g.Authorize(context.Background(), req2); !errors.Is(err, ErrInsufficientBalance) {
		t.Fatalf("second pending reservation exceeded shared balance: got %v", err)
	}

	// Once op-1 settles at 1,200, provider balance reflects the deduction (3,800).
	// Settled spend must NOT be subtracted again, so op-2 (3,065) is now allowed.
	if err := l.Settle(t.Context(), req1.OpID, 1, 1200); err != nil {
		t.Fatal(err)
	}
	bal.micro = 3800
	if _, err := g.Authorize(context.Background(), req2); err != nil {
		t.Fatalf("settled spend was double counted against balance: %v", err)
	}
	if err := l.Settle(t.Context(), req2.OpID, 1, 1200); err != nil {
		t.Fatal(err)
	}

	// Concurrent authorization against shared balance 5,000 grants at most one 3,065 reservation.
	bal.micro = 5000
	results := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func(i int) {
			req := dispatch
			req.OpID = "conc-" + string(rune('a'+i))
			_, err := g.Authorize(context.Background(), req)
			results <- err
		}(i)
	}
	granted, insuff := 0, 0
	for i := 0; i < 4; i++ {
		err := <-results
		switch {
		case err == nil:
			granted++
		case errors.Is(err, ErrInsufficientBalance):
			insuff++
		default:
			t.Fatal(err)
		}
	}
	if granted != 1 || insuff != 3 {
		t.Fatalf("concurrent shared balance: granted=%d insuff=%d", granted, insuff)
	}
}

// Settle on another ledger handle after the provider has taken its snapshot,
// but before the authorization can reserve against it.
type settlingBalance struct{ ledger *Ledger }

func (b settlingBalance) Available(ctx context.Context, _ string) (int64, bool, error) {
	return 5000, true, b.ledger.Settle(ctx, "first", 1, 2500)
}

func TestBalanceLookupRacingSettlement(t *testing.T) {
	clock := newFakeClock()
	g, l := newGate(t, clock, liveManifest(t, clock, nil))
	first := dispatch
	first.OpID = "first"
	if _, err := g.Authorize(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	second, err := OpenLedger(l.dir, l.trial, clock)
	if err != nil {
		t.Fatal(err)
	}
	g.Balance = settlingBalance{second}
	if _, err := g.Authorize(context.Background(), dispatch); !errors.Is(err, ErrInsufficientBalance) {
		t.Fatalf("stale balance authorized another 3065 with only 2500 left: %v", err)
	}
	if s, err := l.Status(t.Context()); err != nil || s.SettledMicro != 2500 || len(s.Reservations) != 1 {
		t.Fatalf("unexpected reservations: %+v %v", s, err)
	}
}

func TestConfirmedOverrunSurvivesSecondRefusal(t *testing.T) {
	clock := newFakeClock()
	g, l := newGate(t, clock, liveManifest(t, clock, nil))
	base := &countingTransport{}
	tr := GuardedTransport{Base: base, Clock: clock}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := g.Execute(ctx, dispatch, func(c context.Context) (Outcome, error) {
		r, e := http.NewRequestWithContext(c, http.MethodPost, "https://api.example.test/v1", http.NoBody)
		if e != nil {
			t.Fatal(e)
		}
		response, e := tr.RoundTrip(r)
		if e != nil {
			t.Fatal(e)
		}
		if e = response.Body.Close(); e != nil {
			t.Fatal(e)
		}
		_, e = tr.RoundTrip(r)
		cancel()
		return Outcome{ActualMicro: 4000, CostKnown: true}, e
	})
	s, e := l.Status(t.Context())
	if e != nil || base.calls.Load() != 1 || !errors.Is(err, ErrNotSent) || !errors.Is(err, ErrTrialFrozen) || !s.Frozen || s.SettledMicro != 4000 || s.AmbiguousMicro != 0 {
		t.Fatalf("dispatch %v status %v settled=%d ambiguous=%d frozen=%v", err, e, s.SettledMicro, s.AmbiguousMicro, s.Frozen)
	}
}

func TestOversizedJournalEntryRefusedBeforeDispatch(t *testing.T) {
	clock := newFakeClock()
	g, l := newGate(t, clock, liveManifest(t, clock, nil))
	before, err := os.ReadFile(l.journalPath())
	if err != nil {
		t.Fatal(err)
	}
	req := dispatch
	req.OpID = strings.Repeat("x", 4<<20)
	p, err := g.Authorize(t.Context(), req)
	if err == nil || p != nil {
		t.Error("oversized permit issued")
	}
	after, e := os.ReadFile(l.journalPath())
	if e != nil || !bytes.Equal(before, after) {
		t.Errorf("journal changed: %v", e)
	}
	if _, e = l.Status(t.Context()); e != nil {
		t.Error(e)
	}
}
