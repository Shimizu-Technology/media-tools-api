package benchmark

import (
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
	os.WriteFile(filepath.Join(dir, "s1.bin"), media, 0o600)
	os.WriteFile(filepath.Join(dir, "s1.json"), []byte(`{}`), 0o600)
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
				"duration_sec": 125, "language": "en", "format": "m4a", "approved": true, "destinations": []string{"live-a"}, "reference": "s1.json"},
			{"code": "S2", "group": "A", "split": "heldout", "path": "s1.bin", "sha256": DigestBytes(media), "size_bytes": len(media),
				"duration_sec": 125, "language": "en", "format": "m4a", "approved": false, "destinations": []string{"live-a"}, "reference": "s1.json"},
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
	raw, _ := json.MarshalIndent(doc, "", " ")
	path := filepath.Join(dir, "manifest.json")
	os.WriteFile(path, raw, 0o600)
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
	if err := l.RegisterManifest(m); err != nil {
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
	c, _ := m.Candidate("live-a")
	s, _ := m.Sample("S1")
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
	b, _ := m.Candidate("live-b")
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
			if s, _ := l.Status(); len(s.Reservations) != 0 {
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
	s, _ := l.Status()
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

	s, _ := l.Status()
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
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, url, http.NoBody)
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
	l.Settle(p.OpID, p.Attempt, 0)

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
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.example.test/", http.NoBody)
	if _, err := disabled.Do(req); !errors.Is(err, ErrNetworkDisabled) {
		t.Fatalf("zero-value transport must refuse: %v", err)
	}
	if base.calls.Load() != 1 {
		t.Fatal("refused requests reached the base transport")
	}
}
