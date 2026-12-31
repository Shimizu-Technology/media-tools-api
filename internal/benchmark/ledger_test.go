package benchmark

import (
	"context"
	"errors"
	"fmt"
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
	if err := l.RegisterManifest(m); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestLedgerReserveSettleAndCap(t *testing.T) {
	clock := newFakeClock()
	m := ledgerManifest(1, 1000)
	l := openTestLedger(t, t.TempDir(), clock, m)

	if _, err := l.Reserve(reserveReq(m, "op1", 1, 600)); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(reserveReq(m, "op2", 1, 500)); !errors.Is(err, ErrOverCap) {
		t.Fatalf("want over cap while 600 is outstanding, got %v", err)
	}
	if err := l.Settle("op1", 1, 450); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(reserveReq(m, "op2", 1, 550)); err != nil {
		t.Fatalf("450 settled leaves 550: %v", err)
	}
	if _, err := l.Reserve(reserveReq(m, "op3", 1, 1)); !errors.Is(err, ErrOverCap) {
		t.Fatalf("cap exhausted, got %v", err)
	}
	s, err := l.Status()
	if err != nil {
		t.Fatal(err)
	}
	if s.SettledMicro != 450 || s.PendingMicro != 550 || s.RemainingMicro != 0 {
		t.Fatalf("unexpected snapshot %+v", s)
	}
	if _, err := l.Reserve(reserveReq(m, "op2", 1, 1)); !errors.Is(err, ErrDuplicateOperation) {
		t.Fatalf("duplicate attempt must be refused, got %v", err)
	}
	if err := l.Settle("op1", 1, 1); !errors.Is(err, ErrDuplicateOperation) {
		t.Fatalf("double settle must be refused, got %v", err)
	}
}

func TestLedgerRetriesNeedSettledPriorAttempt(t *testing.T) {
	clock := newFakeClock()
	m := ledgerManifest(1, 10_000)
	l := openTestLedger(t, t.TempDir(), clock, m)

	if _, err := l.Reserve(reserveReq(m, "op", 2, 10)); !errors.Is(err, ErrDuplicateOperation) {
		t.Fatalf("attempt 2 before 1 must be refused, got %v", err)
	}
	if _, err := l.Reserve(reserveReq(m, "op", 1, 10)); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(reserveReq(m, "op", 2, 10)); !errors.Is(err, ErrAmbiguousPrior) {
		t.Fatalf("retry while attempt 1 is outstanding must be refused, got %v", err)
	}
	if err := l.Settle("op", 1, 4); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(reserveReq(m, "op", 2, 10)); err != nil {
		t.Fatalf("retry after a settled failure: %v", err)
	}
	if err := l.MarkAmbiguous("op", 2, "lost response"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(reserveReq(m, "op", 3, 10)); !errors.Is(err, ErrAmbiguousPrior) {
		t.Fatalf("no automatic replay after an ambiguous attempt, got %v", err)
	}
	if _, err := l.Reserve(reserveReq(m, "op", 4, 10)); !errors.Is(err, ErrAttemptLimit) {
		t.Fatalf("attempt limit, got %v", err)
	}
	s, setupErr := l.Status()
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
	if _, err := l.Reserve(reserveReq(m, "op", 1, 70)); err != nil {
		t.Fatal(err)
	}
	clock.Advance(2 * time.Minute)
	if err := l.Settle("op", 1, 0); !errors.Is(err, ErrExpiredReservation) {
		t.Fatalf("late settle must not release an expired reservation, got %v", err)
	}
	if err := l.MarkAmbiguous("op", 1, "late"); !errors.Is(err, ErrExpiredReservation) {
		t.Fatalf("got %v", err)
	}
	if _, err := l.Reserve(reserveReq(m, "op", 2, 10)); !errors.Is(err, ErrAmbiguousPrior) {
		t.Fatalf("retry after expiry must be refused, got %v", err)
	}
	if _, err := l.Reserve(reserveReq(m, "other", 1, 31)); !errors.Is(err, ErrOverCap) {
		t.Fatalf("expired reservation must still count, got %v", err)
	}
	s, setupErr := l.Status()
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
	if _, err := l.Reserve(reserveReq(m1, "a", 1, 300)); err != nil {
		t.Fatal(err)
	}

	// Another process registers revision 2. The first process still holds
	// revision 1 and must be refused, not allowed to spend under old terms.
	other, setupErr := OpenLedger(dir, "trial-x", clock)
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	m2 := ledgerManifest(2, 500)
	if err := other.RegisterManifest(m2); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(reserveReq(m1, "b", 1, 10)); !errors.Is(err, ErrStaleManifest) {
		t.Fatalf("stale manifest must be refused, got %v", err)
	}
	// Spend is trial-wide across revisions.
	if _, err := other.Reserve(reserveReq(m2, "b", 1, 201)); !errors.Is(err, ErrOverCap) {
		t.Fatalf("revision 2 must see revision 1 spend, got %v", err)
	}
	if err := l.RegisterManifest(m1); !errors.Is(err, ErrStaleManifest) {
		t.Fatalf("going back to revision 1 must be refused, got %v", err)
	}
	forged := ledgerManifest(2, 500)
	forged.Digest = strings.Repeat("f", 64)
	if err := l.RegisterManifest(forged); !errors.Is(err, ErrStaleManifest) {
		t.Fatalf("reused revision with different contents must be refused, got %v", err)
	}
	raised := ledgerManifest(3, 5000)
	if err := l.RegisterManifest(raised); !errors.Is(err, ErrCapMismatch) {
		t.Fatalf("a manifest edit must not raise the cap, got %v", err)
	}
	wrongTrial := ledgerManifest(3, 500)
	wrongTrial.TrialID = "trial-y"
	if err := l.RegisterManifest(wrongTrial); !errors.Is(err, ErrStaleManifest) {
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
				if err := l.RegisterManifest(ledgerManifest(2, 1_000_000)); err != nil {
					t.Error(err)
				}
				return
			}
			_, err := l.Reserve(reserveReq(m1, fmt.Sprintf("op%d", i), 1, 10))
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
	s, err := l.Status()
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
			_, err := l.Reserve(reserveReq(m, fmt.Sprintf("g%d", i), 1, 70))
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
			_, err := l.Reserve(reserveReq(m, fmt.Sprintf("p%d-%d", os.Getpid(), i), 1, 30))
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
		if _, err := l.Reserve(reserveReq(m, "crashing-op", 1, 400)); err != nil {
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
	s, err := l.Status()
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
	s, err := l.Status()
	if err != nil {
		t.Fatal(err)
	}
	if s.PendingMicro != 400 || s.RemainingMicro != 600 {
		t.Fatalf("crash reservation not counted: %+v", s)
	}
	if _, err := l.Reserve(reserveReq(m, "after", 1, 601)); !errors.Is(err, ErrOverCap) {
		t.Fatalf("got %v", err)
	}
	if _, err := l.Reserve(reserveReq(m, "crashing-op", 2, 10)); !errors.Is(err, ErrAmbiguousPrior) {
		t.Fatalf("crashed attempt must not be replayed automatically, got %v", err)
	}
}

func TestLedgerTornWriteFailsClosedUntilRecovered(t *testing.T) {
	dir := t.TempDir()
	m := ledgerManifest(1, 1000)
	l := openTestLedger(t, dir, SystemClock{}, m)
	if _, err := l.Reserve(reserveReq(m, "ok", 1, 100)); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "trial-x.ledger.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(`{"seq":4,"prev":"abc","type":"reserve","amou`) // crash mid-append
	f.Close()

	if _, err := l.Reserve(reserveReq(m, "next", 1, 10)); !errors.Is(err, ErrLedgerCorrupt) {
		t.Fatalf("torn tail must refuse new reservations, got %v", err)
	}
	if _, err := l.Status(); !errors.Is(err, ErrLedgerCorrupt) {
		t.Fatalf("got %v", err)
	}
	ok, err := l.Recover("test crash")
	if err != nil || !ok {
		t.Fatalf("recover: %v %v", ok, err)
	}
	ok, err = l.Recover("again")
	if err != nil || ok {
		t.Fatalf("second recover should be a no-op: %v %v", ok, err)
	}
	s, err := l.Status()
	if err != nil || s.PendingMicro != 100 {
		t.Fatalf("after recovery %+v %v", s, err)
	}
	if _, err := l.Reserve(reserveReq(m, "next", 1, 10)); err != nil {
		t.Fatal(err)
	}
}

func TestLedgerTamperingIsRefused(t *testing.T) {
	dir := t.TempDir()
	m := ledgerManifest(1, 1000)
	l := openTestLedger(t, dir, SystemClock{}, m)
	if _, err := l.Reserve(reserveReq(m, "op", 1, 900)); err != nil {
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
	if _, err := l.Reserve(reserveReq(m, "op2", 1, 10)); !errors.Is(err, ErrLedgerCorrupt) {
		t.Fatalf("edited journal must be refused, got %v", err)
	}
	if _, err := l.Recover("try"); !errors.Is(err, ErrLedgerCorrupt) {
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
	if _, err := l.Reserve(reserveReq(m, "op", 1, 1)); !errors.Is(err, ErrLedgerUnavailable) {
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
		if err := rol.RegisterManifest(m); !errors.Is(err, ErrLedgerUnavailable) {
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
	if err := busy.RegisterManifest(m); !errors.Is(err, ErrLedgerBusy) {
		t.Fatalf("held lock must time out closed, got %v", err)
	}
	if err := unlockFile(lock); err != nil {
		t.Fatal(err)
	}
}

func TestLedgerOverrunFreezesTrial(t *testing.T) {
	m := ledgerManifest(1, 1000)
	l := openTestLedger(t, t.TempDir(), newFakeClock(), m)
	if _, err := l.Reserve(reserveReq(m, "op", 1, 100)); err != nil {
		t.Fatal(err)
	}
	if err := l.Settle("op", 1, 150); !errors.Is(err, ErrTrialFrozen) {
		t.Fatalf("overrun must be reported, got %v", err)
	}
	if _, err := l.Reserve(reserveReq(m, "op2", 1, 1)); !errors.Is(err, ErrTrialFrozen) {
		t.Fatalf("frozen trial must refuse, got %v", err)
	}
	s, setupErr := l.Status()
	if setupErr != nil {
		t.Fatal(setupErr)
	}
	if s.SettledMicro != 150 || !s.Frozen {
		t.Fatalf("snapshot %+v", s)
	}
}
