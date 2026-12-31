package benchmark

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is safe for concurrent use.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2027, 1, 5, 12, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func ledgerManifest(rev int, cap int64) *Manifest {
	return &Manifest{TrialID: "trial-x", Revision: rev, ApprovalRef: "test", Digest: fmt.Sprintf("%064d", rev),
		Budget: Budget{CapMicroUSD: cap}, MaxAttempts: 3}
}

func reserveReq(m *Manifest, op string, attempt int, amount int64) ReserveRequest {
	return ReserveRequest{OpID: op, Attempt: attempt, MaxAttempts: m.MaxAttempts, ManifestRev: m.Revision,
		ManifestDigest: m.Digest, Breakdown: map[string]int64{"speech:audio": amount}, Lease: time.Minute}
}

func openTestLedger(t *testing.T, dir string, clock Clock, m *Manifest) *Ledger {
	t.Helper()
	l, err := OpenLedger(dir, "trial-x", clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.RegisterManifest(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestLedgerReserveSettleAndCap(t *testing.T) {
	clock := newFakeClock()
	m := ledgerManifest(1, 1000)
	l := openTestLedger(t, t.TempDir(), clock, m)

	if _, err := l.Reserve(t.Context(), reserveReq(m, "op1", 1, 600)); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op2", 1, 500)); !errors.Is(err, ErrOverCap) {
		t.Fatalf("want over cap while 600 is outstanding, got %v", err)
	}
	if err := l.Settle(t.Context(), "op1", 1, 450); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op2", 1, 550)); err != nil {
		t.Fatalf("450 settled leaves 550: %v", err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op3", 1, 1)); !errors.Is(err, ErrOverCap) {
		t.Fatalf("cap exhausted, got %v", err)
	}
	s, err := l.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s.SettledMicro != 450 || s.PendingMicro != 550 || s.RemainingMicro != 0 {
		t.Fatalf("unexpected snapshot %+v", s)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op2", 1, 1)); !errors.Is(err, ErrDuplicateOperation) {
		t.Fatalf("duplicate attempt must be refused, got %v", err)
	}
	if err := l.Settle(t.Context(), "op1", 1, 1); !errors.Is(err, ErrDuplicateOperation) {
		t.Fatalf("double settle must be refused, got %v", err)
	}
}

func TestLedgerRetriesNeedSettledPriorAttempt(t *testing.T) {
	clock := newFakeClock()
	m := ledgerManifest(1, 10_000)
	l := openTestLedger(t, t.TempDir(), clock, m)

	if _, err := l.Reserve(t.Context(), reserveReq(m, "op", 2, 10)); !errors.Is(err, ErrDuplicateOperation) {
		t.Fatalf("attempt 2 before 1 must be refused, got %v", err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op", 1, 10)); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op", 2, 10)); !errors.Is(err, ErrAmbiguousPrior) {
		t.Fatalf("retry while attempt 1 is outstanding must be refused, got %v", err)
	}
	if err := l.Settle(t.Context(), "op", 1, 4); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op", 2, 10)); err != nil {
		t.Fatalf("retry after a settled failure: %v", err)
	}
	if err := l.MarkAmbiguous(t.Context(), "op", 2, "lost response"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op", 3, 10)); !errors.Is(err, ErrAmbiguousPrior) {
		t.Fatalf("no automatic replay after an ambiguous attempt, got %v", err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op", 4, 10)); !errors.Is(err, ErrAttemptLimit) {
		t.Fatalf("attempt limit, got %v", err)
	}
	s, setupErr := l.Status(t.Context())
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	if s.SettledMicro != 4 || s.AmbiguousMicro != 10 || s.CommittedMicro != 14 {
		t.Fatalf("ambiguous attempt must stay counted at full reservation: %+v", s)
	}
}

func TestLedgerExpiryCountsAndBlocksLateSettlement(t *testing.T) {
	clock := newFakeClock()
	m := ledgerManifest(1, 100)
	l := openTestLedger(t, t.TempDir(), clock, m)
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op", 1, 70)); err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Minute)
	if err := l.Settle(t.Context(), "op", 1, 0); !errors.Is(err, ErrExpiredReservation) {
		t.Fatalf("late settle must not release an expired reservation, got %v", err)
	}
	if err := l.MarkAmbiguous(t.Context(), "op", 1, "late"); !errors.Is(err, ErrExpiredReservation) {
		t.Fatalf("got %v", err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op", 2, 10)); !errors.Is(err, ErrAmbiguousPrior) {
		t.Fatalf("retry after expiry must be refused, got %v", err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "other", 1, 31)); !errors.Is(err, ErrOverCap) {
		t.Fatalf("expired reservation must still count, got %v", err)
	}
	s, setupErr := l.Status(t.Context())
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	if s.AmbiguousMicro != 70 || s.Reservations[0].State != StateExpired {
		t.Fatalf("snapshot %+v", s)
	}
}

func TestLedgerManifestRevisions(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock()
	m1 := ledgerManifest(1, 500)
	l := openTestLedger(t, dir, clock, m1)
	if _, err := l.Reserve(t.Context(), reserveReq(m1, "a", 1, 300)); err != nil {
		t.Fatal(err)
	}

	// Another process registers revision 2. The first process still holds
	// revision 1 and must be refused, not allowed to spend under old terms.
	other, setupErr := OpenLedger(dir, "trial-x", clock)
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	m2 := ledgerManifest(2, 500)
	if err := other.RegisterManifest(t.Context(), m2); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m1, "b", 1, 10)); !errors.Is(err, ErrStaleManifest) {
		t.Fatalf("stale manifest must be refused, got %v", err)
	}
	// Spend is trial-wide across revisions.
	if _, err := other.Reserve(t.Context(), reserveReq(m2, "b", 1, 201)); !errors.Is(err, ErrOverCap) {
		t.Fatalf("revision 2 must see revision 1 spend, got %v", err)
	}
	if err := l.RegisterManifest(t.Context(), m1); !errors.Is(err, ErrStaleManifest) {
		t.Fatalf("going back to revision 1 must be refused, got %v", err)
	}
	forged := ledgerManifest(2, 500)
	forged.Digest = strings.Repeat("f", 64)
	if err := l.RegisterManifest(t.Context(), forged); !errors.Is(err, ErrStaleManifest) {
		t.Fatalf("reused revision with different contents must be refused, got %v", err)
	}
	raised := ledgerManifest(3, 5000)
	if err := l.RegisterManifest(t.Context(), raised); !errors.Is(err, ErrCapMismatch) {
		t.Fatalf("a manifest edit must not raise the cap, got %v", err)
	}
	wrongTrial := ledgerManifest(3, 500)
	wrongTrial.TrialID = "trial-y"
	if err := l.RegisterManifest(t.Context(), wrongTrial); !errors.Is(err, ErrStaleManifest) {
		t.Fatalf("got %v", err)
	}
}

func TestLedgerConcurrentManifestChangeAndReserve(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock()
	m1 := ledgerManifest(1, 1_000_000)
	openTestLedger(t, dir, clock, m1)
	var wg sync.WaitGroup
	var granted, stale atomic.Int64
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			l, openErr := OpenLedger(dir, "trial-x", clock)
			if openErr != nil {
				t.Error(openErr)
				return
			}
			if i == 10 {
				if err := l.RegisterManifest(t.Context(), ledgerManifest(2, 1_000_000)); err != nil {
					t.Error(err)
				}
				return
			}
			_, err := l.Reserve(t.Context(), reserveReq(m1, fmt.Sprintf("op%d", i), 1, 10))
			switch {
			case err == nil:
				granted.Add(1)
			case errors.Is(err, ErrStaleManifest):
				stale.Add(1)
			default:
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	l, setupErr := OpenLedger(dir, "trial-x", clock)
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	s, err := l.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s.ManifestRev != 2 || int64(len(s.Reservations)) != granted.Load() || granted.Load()+stale.Load() != 19 {
		t.Fatalf("rev %d, reservations %d, granted %d, stale %d", s.ManifestRev, len(s.Reservations), granted.Load(), stale.Load())
	}
	for _, r := range s.Reservations {
		if r.ManifestRev != 1 {
			t.Fatalf("reservation recorded under wrong revision: %+v", r)
		}
	}
}

func TestLedgerGoroutineContentionNeverExceedsCap(t *testing.T) {
	dir := t.TempDir()
	m := ledgerManifest(1, 1000)
	openTestLedger(t, dir, SystemClock{}, m)
	var wg sync.WaitGroup
	var ok atomic.Int64
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			l, openErr := OpenLedger(dir, "trial-x", SystemClock{})
			if openErr != nil {
				t.Error(openErr)
				return
			}
			_, err := l.Reserve(t.Context(), reserveReq(m, fmt.Sprintf("g%d", i), 1, 70))
			if err == nil {
				ok.Add(1)
			} else if !errors.Is(err, ErrOverCap) {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if ok.Load() != 1000/70 {
		t.Fatalf("granted %d, want %d", ok.Load(), 1000/70)
	}
}

// The helper process modes below are re-executions of this test binary. They
// give a real second (and third, ...) process holding its own file handles.
const helperEnv = "MTBENCH_LEDGER_HELPER"

func TestMain(m *testing.M) {
	if mode := os.Getenv(helperEnv); mode != "" {
		os.Exit(ledgerHelper(mode))
	}
	os.Exit(m.Run())
}

func ledgerHelper(mode string) int {
	dir := os.Getenv("MTBENCH_LEDGER_DIR")
	m := ledgerManifest(1, 1000)
	l, err := OpenLedger(dir, "trial-x", SystemClock{})
	if err != nil {
		fmt.Println("ERR", err)
		return 1
	}
	switch mode {
	case "contend":
		granted := 0
		for i := 0; i < 20; i++ {
			_, err := l.Reserve(context.Background(), reserveReq(m, fmt.Sprintf("p%d-%d", os.Getpid(), i), 1, 30))
			if err == nil {
				granted++
			} else if !errors.Is(err, ErrOverCap) {
				fmt.Println("ERR", err)
				return 1
			}
		}
		fmt.Println("GRANTED", granted)
		return 0
	case "crash":
		if _, err := l.Reserve(context.Background(), reserveReq(m, "crashing-op", 1, 400)); err != nil {
			fmt.Println("ERR", err)
			return 1
		}
		// Simulate a hard crash after the reservation is durable and before
		// the outcome is known: no settle, no cleanup, no deferred calls.
		os.Exit(3)
	}
	return 1
}

func helperCmd(t *testing.T, mode, dir string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), helperEnv+"="+mode, "MTBENCH_LEDGER_DIR="+dir)
	return cmd
}

func TestLedgerCrossProcessContention(t *testing.T) {
	dir := t.TempDir()
	m := ledgerManifest(1, 1000)
	openTestLedger(t, dir, SystemClock{}, m)
	const procs = 4
	outs := make([][]byte, procs)
	errs := make([]error, procs)
	var wg sync.WaitGroup
	for i := 0; i < procs; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			outs[i], errs[i] = helperCmd(t, "contend", dir).Output()
		}(i)
	}
	wg.Wait()
	total := 0
	for i := 0; i < procs; i++ {
		if errs[i] != nil {
			t.Fatalf("helper %d: %v %s", i, errs[i], outs[i])
		}
		f := strings.Fields(string(outs[i]))
		if len(f) != 2 || f[0] != "GRANTED" {
			t.Fatalf("helper %d output %q", i, outs[i])
		}
		n, setupErr := strconv.Atoi(f[1])
		if setupErr != nil {
			t.Fatal(setupErr)
		}
		total += n
	}
	if total != 1000/30 {
		t.Fatalf("processes were granted %d reservations, want exactly %d", total, 1000/30)
	}
	l, setupErr := OpenLedger(dir, "trial-x", SystemClock{})
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	s, err := l.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s.CommittedMicro > s.CapMicro || len(s.Reservations) != total {
		t.Fatalf("snapshot %+v", s)
	}
}

func TestLedgerSurvivesProcessCrash(t *testing.T) {
	dir := t.TempDir()
	m := ledgerManifest(1, 1000)
	openTestLedger(t, dir, SystemClock{}, m)
	err := helperCmd(t, "crash", dir).Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("helper should crash with exit 3, got %v", err)
	}
	// The crashed process's lock is gone (the kernel released it) and its
	// reservation is still counted after the restart.
	l, setupErr := OpenLedger(dir, "trial-x", SystemClock{})
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	s, err := l.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if s.PendingMicro != 400 || s.RemainingMicro != 600 {
		t.Fatalf("crash reservation not counted: %+v", s)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "after", 1, 601)); !errors.Is(err, ErrOverCap) {
		t.Fatalf("got %v", err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "crashing-op", 2, 10)); !errors.Is(err, ErrAmbiguousPrior) {
		t.Fatalf("crashed attempt must not be replayed automatically, got %v", err)
	}
}

func TestLedgerTornWriteFailsClosedUntilRecovered(t *testing.T) {
	dir := t.TempDir()
	m := ledgerManifest(1, 1000)
	l := openTestLedger(t, dir, SystemClock{}, m)
	if _, err := l.Reserve(t.Context(), reserveReq(m, "ok", 1, 100)); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "trial-x.ledger.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.WriteString(`{"seq":4,"prev":"abc","type":"reserve","amou`) // crash mid-append
	if err := errors.Join(writeErr, f.Close()); err != nil {
		t.Fatalf("create torn journal: %v", err)
	}

	if _, err := l.Reserve(t.Context(), reserveReq(m, "next", 1, 10)); !errors.Is(err, ErrLedgerCorrupt) {
		t.Fatalf("torn tail must refuse new reservations, got %v", err)
	}
	if _, err := l.Status(t.Context()); !errors.Is(err, ErrLedgerCorrupt) {
		t.Fatalf("got %v", err)
	}
	ok, err := l.Recover(t.Context(), "test crash")
	if err != nil || !ok {
		t.Fatalf("recover: %v %v", ok, err)
	}
	ok, err = l.Recover(t.Context(), "again")
	if err != nil || ok {
		t.Fatalf("second recover should be a no-op: %v %v", ok, err)
	}
	s, err := l.Status(t.Context())
	if err != nil || s.PendingMicro != 100 {
		t.Fatalf("after recovery %+v %v", s, err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "next", 1, 10)); err != nil {
		t.Fatal(err)
	}
}

func TestLedgerTamperingIsRefused(t *testing.T) {
	dir := t.TempDir()
	m := ledgerManifest(1, 1000)
	l := openTestLedger(t, dir, SystemClock{}, m)
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op", 1, 900)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "trial-x.ledger.jsonl")
	raw, setupErr := os.ReadFile(path)
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	edited := strings.Replace(string(raw), `"amount_micro_usd":900`, `"amount_micro_usd":9`, 1)
	if edited == string(raw) {
		t.Fatal("fixture edit did not apply")
	}
	if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op2", 1, 10)); !errors.Is(err, ErrLedgerCorrupt) {
		t.Fatalf("edited journal must be refused, got %v", err)
	}
	if _, err := l.Recover(t.Context(), "try"); !errors.Is(err, ErrLedgerCorrupt) {
		t.Fatalf("recover must not repair a broken chain, got %v", err)
	}
}

func TestLedgerUnavailableFailsClosed(t *testing.T) {
	if _, err := OpenLedger(filepath.Join(t.TempDir(), "missing"), "trial-x", nil); !errors.Is(err, ErrLedgerUnavailable) {
		t.Fatalf("got %v", err)
	}
	if _, err := OpenLedger(t.TempDir(), "../escape", nil); !errors.Is(err, ErrLedgerUnavailable) {
		t.Fatalf("got %v", err)
	}
	dir := t.TempDir()
	l, setupErr := OpenLedger(dir, "trial-x", nil)
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	m := ledgerManifest(1, 1000)
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op", 1, 1)); !errors.Is(err, ErrLedgerUnavailable) {
		t.Fatalf("reserve before the trial opens must fail, got %v", err)
	}
	ro := t.TempDir()
	if err := os.Chmod(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(ro, 0o700) })
	if os.Geteuid() != 0 {
		rol, setupErr := OpenLedger(ro, "trial-x", nil)
		if setupErr != nil {
			t.Fatal(setupErr)
		}
		if err := rol.RegisterManifest(t.Context(), m); !errors.Is(err, ErrLedgerUnavailable) {
			t.Fatalf("unwritable directory must fail closed, got %v", err)
		}
	}
	busy, setupErr := OpenLedger(t.TempDir(), "trial-x", nil)
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	busy.lockTimeout = 20 * time.Millisecond
	lock, setupErr := os.OpenFile(busy.lockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	defer lock.Close()
	if err := lockFile(context.Background(), lock, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := busy.RegisterManifest(t.Context(), m); !errors.Is(err, ErrLedgerBusy) {
		t.Fatalf("held lock must time out closed, got %v", err)
	}
	if err := unlockFile(lock); err != nil {
		t.Fatal(err)
	}
}

func TestLedgerOverrunFreezesTrial(t *testing.T) {
	m := ledgerManifest(1, 1000)
	l := openTestLedger(t, t.TempDir(), newFakeClock(), m)
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op", 1, 100)); err != nil {
		t.Fatal(err)
	}
	if err := l.Settle(t.Context(), "op", 1, 150); !errors.Is(err, ErrTrialFrozen) {
		t.Fatalf("overrun must be reported, got %v", err)
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "op2", 1, 1)); !errors.Is(err, ErrTrialFrozen) {
		t.Fatalf("frozen trial must refuse, got %v", err)
	}
	s, setupErr := l.Status(t.Context())
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	if s.SettledMicro != 150 || !s.Frozen {
		t.Fatalf("snapshot %+v", s)
	}
}

func TestLedgerExpiredAndAmbiguousOverrunFreezesAndDoesNotRefund(t *testing.T) {
	t.Run("expired reservation overrun", func(t *testing.T) {
		clock := newFakeClock()
		m := ledgerManifest(1, 100)
		l := openTestLedger(t, t.TempDir(), clock, m)
		if _, err := l.Reserve(t.Context(), reserveReq(m, "op1", 1, 60)); err != nil {
			t.Fatal(err)
		}
		clock.Advance(2 * time.Minute)
		// Lower actual must not refund an expired reservation.
		if err := l.Settle(t.Context(), "op1", 1, 30); !errors.Is(err, ErrExpiredReservation) {
			t.Fatalf("lower settle after expiry: got %v", err)
		}
		s, err := l.Status(t.Context())
		if err != nil || s.AmbiguousMicro != 60 || s.Frozen {
			t.Fatalf("lower settle mutated expired state: %+v %v", s, err)
		}
		// Actual cost 95 > reserved 60 must record overrun and freeze atomically.
		err = l.Settle(t.Context(), "op1", 1, 95)
		if !errors.Is(err, ErrTrialFrozen) || !errors.Is(err, ErrExpiredReservation) {
			t.Fatalf("expired overrun must freeze and report expiry: got %v", err)
		}
		s, err = l.Status(t.Context())
		if err != nil || !s.Frozen || s.SettledMicro != 95 || s.CommittedMicro != 95 {
			t.Fatalf("unexpected state after expired overrun: %+v %v", s, err)
		}
		// Remaining 40 (or even 1) must not be allowed.
		if _, err := l.Reserve(t.Context(), reserveReq(m, "op2", 1, 40)); !errors.Is(err, ErrTrialFrozen) {
			t.Fatalf("expected frozen refusal for 40, got %v", err)
		}
		if _, err := l.Reserve(t.Context(), reserveReq(m, "op2", 1, 1)); !errors.Is(err, ErrTrialFrozen) {
			t.Fatalf("expected frozen refusal for 1, got %v", err)
		}
	})

	t.Run("ambiguous reservation overrun", func(t *testing.T) {
		clock := newFakeClock()
		m := ledgerManifest(1, 100)
		l := openTestLedger(t, t.TempDir(), clock, m)
		if _, err := l.Reserve(t.Context(), reserveReq(m, "op1", 1, 60)); err != nil {
			t.Fatal(err)
		}
		if err := l.MarkAmbiguous(t.Context(), "op1", 1, "timeout"); err != nil {
			t.Fatal(err)
		}
		// Lower actual must not refund an ambiguous reservation.
		if err := l.Settle(t.Context(), "op1", 1, 20); !errors.Is(err, ErrDuplicateOperation) {
			t.Fatalf("lower settle after ambiguous: got %v", err)
		}
		s, err := l.Status(t.Context())
		if err != nil || s.AmbiguousMicro != 60 || s.Frozen {
			t.Fatalf("lower settle mutated ambiguous state: %+v %v", s, err)
		}
		// Known overrun 95 > 60 records overrun and freezes atomically.
		if err := l.Settle(t.Context(), "op1", 1, 95); !errors.Is(err, ErrTrialFrozen) {
			t.Fatalf("ambiguous overrun must freeze: got %v", err)
		}
		s, err = l.Status(t.Context())
		if err != nil || !s.Frozen || s.SettledMicro != 95 || s.CommittedMicro != 95 {
			t.Fatalf("unexpected state after ambiguous overrun: %+v %v", s, err)
		}
		if _, err := l.Reserve(t.Context(), reserveReq(m, "op2", 1, 1)); !errors.Is(err, ErrTrialFrozen) {
			t.Fatalf("frozen trial must refuse: got %v", err)
		}
	})
}

func TestLedgerSharedCapCannotResetAcrossTrialsOrApprovalChanges(t *testing.T) {
	dir := t.TempDir()
	clock := newFakeClock()

	m1 := ledgerManifest(1, 100)
	m1.TrialID = "trial-1"
	m1.ApprovalRef = "APR-2027-01"
	l1, err := OpenLedger(dir, m1.TrialID, clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := l1.RegisterManifest(t.Context(), m1); err != nil {
		t.Fatal(err)
	}
	if _, err := l1.Reserve(t.Context(), reserveReq(m1, "op1", 1, 100)); err != nil {
		t.Fatal(err)
	}

	// Second trial ID reusing the same approval must fail closed.
	m2 := ledgerManifest(1, 100)
	m2.TrialID = "trial-2"
	m2.ApprovalRef = "APR-2027-01"
	l2, err := OpenLedger(dir, m2.TrialID, clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := l2.RegisterManifest(t.Context(), m2); !errors.Is(err, ErrApprovalConflict) {
		t.Fatalf("second trial with same approval must be refused, got %v", err)
	}

	// Changing approval_ref on the same trial must fail closed.
	m1Rev2 := ledgerManifest(2, 100)
	m1Rev2.TrialID = "trial-1"
	m1Rev2.ApprovalRef = "APR-2027-02"
	if err := l1.RegisterManifest(t.Context(), m1Rev2); !errors.Is(err, ErrApprovalConflict) {
		t.Fatalf("changing approval on same trial must be refused, got %v", err)
	}

	// The rejected approval change must not block a distinct trial using APR-2027-02.
	m3 := ledgerManifest(1, 100)
	m3.TrialID = "trial-3"
	m3.ApprovalRef = "APR-2027-02"
	l3, err := OpenLedger(dir, m3.TrialID, clock)
	if err != nil {
		t.Fatal(err)
	}
	if err := l3.RegisterManifest(t.Context(), m3); err != nil {
		t.Fatalf("distinct approval on distinct trial should succeed: %v", err)
	}

	// Concurrent trials racing to claim the same approval: only one may succeed.
	var wg sync.WaitGroup
	var won, conflict atomic.Int64
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tid := fmt.Sprintf("race-trial-%d", i)
			rm := ledgerManifest(1, 100)
			rm.TrialID = tid
			rm.ApprovalRef = "APR-RACE"
			rl, openErr := OpenLedger(dir, tid, clock)
			if openErr != nil {
				t.Error(openErr)
				return
			}
			err := rl.RegisterManifest(t.Context(), rm)
			switch {
			case err == nil:
				won.Add(1)
			case errors.Is(err, ErrApprovalConflict):
				conflict.Add(1)
			default:
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if won.Load() != 1 || conflict.Load() != 7 {
		t.Fatalf("concurrent approval claim: won=%d conflict=%d", won.Load(), conflict.Load())
	}
}

func TestLedgerRecoverDoesNotTruncateOnlyTornFirstLine(t *testing.T) {
	dir := t.TempDir()
	l, err := OpenLedger(dir, "trial-x", newFakeClock())
	if err != nil {
		t.Fatal(err)
	}
	torn := `{"seq":1,"prev":"","type":"open","trial":"trial-x"`
	path := filepath.Join(dir, "trial-x.ledger.jsonl")
	if err := os.WriteFile(path, []byte(torn), 0o600); err != nil {
		t.Fatal(err)
	}
	recovered, err := l.Recover(t.Context(), "test torn first line")
	if recovered || !errors.Is(err, ErrLedgerUnavailable) {
		t.Fatalf("expected ErrLedgerUnavailable without recovery, got recovered=%v err=%v", recovered, err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != torn {
		t.Fatalf("torn first line was truncated before validation: got %q, want %q", string(after), torn)
	}
}

func TestApprovalCannotRestartWithMissingJournal(t *testing.T) {
	m := ledgerManifest(1, 100)
	l := openTestLedger(t, t.TempDir(), newFakeClock(), m)
	if _, err := l.Reserve(t.Context(), reserveReq(m, "charged", 1, 100)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(l.journalPath()); err != nil {
		t.Fatal(err)
	}
	if err := l.RegisterManifest(t.Context(), m); !errors.Is(err, ErrLedgerCorrupt) {
		t.Fatalf("lost journal reopened with fresh cap: %v", err)
	}
}

func TestLedgerRejectsDamagedApprovalIndex(t *testing.T) {
	m := ledgerManifest(1, 100)
	l := openTestLedger(t, t.TempDir(), newFakeClock(), m)
	path := l.approvalClaimPath(m.ApprovalRef)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{string(original) + "{}", strings.Replace(string(original), "test", "wrong", 1)} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if err := l.RegisterManifest(t.Context(), m); !errors.Is(err, ErrLedgerCorrupt) {
			t.Errorf("damaged approval record accepted: %v", err)
		}
	}
}

func TestUnconfirmedChargesReduceAvailableProviderBalance(t *testing.T) {
	for _, state := range []string{StateExpired, StateAmbiguous} {
		t.Run(state, func(t *testing.T) {
			clock := newFakeClock()
			m := ledgerManifest(1, 1000)
			l := openTestLedger(t, t.TempDir(), clock, m)
			first := reserveReq(m, "first", 1, 300)
			first.Provider = "speech"
			if _, err := l.Reserve(t.Context(), first); err != nil {
				t.Fatal(err)
			}
			if state == StateExpired {
				clock.Advance(2 * time.Minute)
			} else if err := l.MarkAmbiguous(t.Context(), "first", 1, "lost reply"); err != nil {
				t.Fatal(err)
			}
			req := reserveReq(m, "next", 1, 250)
			balance := int64(500)
			req.Provider, req.AvailableBalance = "speech", &balance
			if _, err := l.Reserve(t.Context(), req); !errors.Is(err, ErrInsufficientBalance) {
				t.Fatalf("unconfirmed spend ignored: %v", err)
			}
			req.Provider = "other"
			if _, err := l.Reserve(t.Context(), req); err != nil {
				t.Fatalf("unrelated balance: %v", err)
			}
		})
	}
}

func TestSnapshotRejectsAggregateOverflow(t *testing.T) {
	m := ledgerManifest(1, 1000)
	l := openTestLedger(t, t.TempDir(), newFakeClock(), m)
	for _, op := range []string{"one", "two"} {
		if _, err := l.Reserve(t.Context(), reserveReq(m, op, 1, 100)); err != nil {
			t.Fatal(err)
		}
	}
	for _, op := range []string{"one", "two"} {
		if err := l.Settle(t.Context(), op, 1, math.MaxInt64); !errors.Is(err, ErrTrialFrozen) {
			t.Fatal(err)
		}
		if s, err := l.Status(t.Context()); err == nil {
			t.Errorf("overflow accepted: committed=%d remaining=%d", s.CommittedMicro, s.RemainingMicro)
		}
	}
	if _, err := l.Reserve(t.Context(), reserveReq(m, "three", 1, 1)); !errors.Is(err, ErrTrialFrozen) {
		t.Fatal(err)
	}
}

func TestLedgerContextCancellation(t *testing.T) {
	m := ledgerManifest(1, 1000)
	l := openTestLedger(t, t.TempDir(), newFakeClock(), m)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := l.RegisterManifest(ctx, m); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := l.Status(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := l.Recover(ctx, "test"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := l.Reserve(ctx, reserveReq(m, "op", 1, 100)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := l.Settle(ctx, "op", 1, 100); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := l.MarkAmbiguous(ctx, "op", 1, "test"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}

	for _, path := range []string{l.lockPath(), l.approvalLockPath(m.ApprovalRef)} {
		lock, err := os.OpenFile(path, os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if err := lockFile(t.Context(), lock, time.Second); err != nil {
			t.Fatal(errors.Join(err, lock.Close()))
		}
		wait, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
		err = l.RegisterManifest(wait, m)
		stop()
		if closeErr := errors.Join(unlockFile(lock), lock.Close()); closeErr != nil {
			t.Fatal(closeErr)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waiting for %s: %v", path, err)
		}
	}

	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	err := l.withTxn(ctx, false, func(tx *txn) error {
		cancel()
		return tx.append(record{Type: recRecover, Reason: "cancel during transaction"})
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if s, err := l.Status(t.Context()); err != nil || s.Records != 2 {
		t.Fatalf("cancelled changes committed: %+v %v", s, err)
	}
}

func TestLedgerOversizedRecoveryKeepsTornRecord(t *testing.T) {
	l := openTestLedger(t, t.TempDir(), newFakeClock(), ledgerManifest(1, 1000))
	before, err := os.ReadFile(l.journalPath())
	if err != nil {
		t.Fatal(err)
	}
	before = append(before, '{')
	if err := os.WriteFile(l.journalPath(), before, 0600); err != nil {
		t.Fatal(err)
	}
	if ok, err := l.Recover(t.Context(), strings.Repeat("x", maxJournalLine)); ok || !errors.Is(err, ErrLedgerUnavailable) {
		t.Fatalf("recovered=%v err=%v", ok, err)
	}
	after, err := os.ReadFile(l.journalPath())
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("rejected recovery modified journal: %v", err)
	}
	if ok, err := l.Recover(t.Context(), "valid"); !ok || err != nil {
		t.Fatalf("recovered=%v err=%v", ok, err)
	}
}

func TestLedgerOversizedHeaderDoesNotBindApproval(t *testing.T) {
	m := ledgerManifest(1, 1000)
	m.ApprovalRef = strings.Repeat("a", maxJournalLine)
	l, err := OpenLedger(t.TempDir(), m.TrialID, newFakeClock())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.RegisterManifest(t.Context(), m); !errors.Is(err, ErrLedgerUnavailable) {
		t.Fatal(err)
	}
	if _, err := os.Stat(l.approvalClaimPath(m.ApprovalRef)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected approval claim: %v", err)
	}
	if err := l.RegisterManifest(t.Context(), ledgerManifest(1, 1000)); err != nil {
		t.Fatal(err)
	}
}
