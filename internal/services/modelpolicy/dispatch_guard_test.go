package modelpolicy

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDispatchGuardRunsPerAttemptAndNeverRefundsDispatched(t *testing.T) {
	leaseLost := errors.New("lease lost")
	var live atomic.Bool
	live.Store(true)

	var guardCalls atomic.Int32
	var reserveCalls atomic.Int32
	var undoCalls atomic.Int32

	ctx := WithDispatchGuard(context.Background(), func(context.Context) error {
		guardCalls.Add(1)
		if !live.Load() {
			return leaseLost
		}
		return nil
	})
	ctx = WithReservation(ctx, func(c context.Context) error {
		reserveCalls.Add(1)
		OnRefusal(c, func(context.Context) error {
			undoCalls.Add(1)
			return nil
		})
		return nil
	})

	allow := func() error { return nil }
	if err := ReserveForDispatch(ctx, allow); err != nil {
		t.Fatalf("attempt 0 unexpectedly failed: %v", err)
	}
	if reserveCalls.Load() != 1 {
		t.Fatalf("reserveCalls = %d, want 1", reserveCalls.Load())
	}

	// Second attempt while lease is still active succeeds without recharging.
	if err := ReserveForDispatch(ctx, allow); err != nil {
		t.Fatalf("attempt 1 unexpectedly failed: %v", err)
	}
	if reserveCalls.Load() != 1 {
		t.Fatalf("reserveCalls after attempt 1 = %d, want 1", reserveCalls.Load())
	}

	// Lose lease before attempt 2 (e.g., Stop during retry backoff or between chunks).
	live.Store(false)
	err := ReserveForDispatch(ctx, allow)
	if !errors.Is(err, leaseLost) {
		t.Fatalf("attempt 2 err = %v, want %v", err, leaseLost)
	}
	if reserveCalls.Load() != 1 {
		t.Fatalf("reserveCalls after lease loss = %d, want 1", reserveCalls.Load())
	}
	if undoCalls.Load() != 0 {
		t.Fatalf("undoCalls = %d, want 0 (must not refund already-dispatched request)", undoCalls.Load())
	}
	if guardCalls.Load() < 3 {
		t.Fatalf("guardCalls = %d, want >= 3", guardCalls.Load())
	}
}

func TestDispatchGuardBlocksBeforeFirstReservation(t *testing.T) {
	leaseLost := errors.New("lease lost")
	var reserveCalls atomic.Int32

	ctx := WithDispatchGuard(context.Background(), func(context.Context) error {
		return leaseLost
	})
	ctx = WithReservation(ctx, func(context.Context) error {
		reserveCalls.Add(1)
		return nil
	})

	err := ReserveForDispatch(ctx, func() error { return nil })
	if !errors.Is(err, leaseLost) {
		t.Fatalf("ReserveForDispatch err = %v, want %v", err, leaseLost)
	}
	if reserveCalls.Load() != 0 {
		t.Fatalf("reserveCalls = %d, want 0 when guard fails before first reservation", reserveCalls.Load())
	}
}

func TestDispatchGuardParallelWaitRechecksAfterReservation(t *testing.T) {
	leaseLost := errors.New("lease lost")
	var live atomic.Bool
	live.Store(true)

	inReserve := make(chan struct{})
	releaseReserve := make(chan struct{})
	var reserveCalls atomic.Int32

	ctx := WithDispatchGuard(context.Background(), func(context.Context) error {
		if !live.Load() {
			return leaseLost
		}
		return nil
	})
	ctx = WithReservation(ctx, func(context.Context) error {
		reserveCalls.Add(1)
		close(inReserve)
		<-releaseReserve
		return nil
	})

	allow := func() error { return nil }
	var wg sync.WaitGroup
	errs := make([]error, 2)

	wg.Add(1)
	go func() {
		defer wg.Done()
		errs[0] = ReserveForDispatch(ctx, allow)
	}()

	<-inReserve
	// Start second parallel chunk while first is inside reserve().
	// Both chunks must observe the refusal before either can dispatch.
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs[1] = ReserveForDispatch(ctx, allow)
	}()

	// Lose lease while reserve() is in flight, then let reserve() finish.
	live.Store(false)
	close(releaseReserve)
	wg.Wait()

	if reserveCalls.Load() != 1 {
		t.Fatalf("reserveCalls = %d, want 1", reserveCalls.Load())
	}
	for i, err := range errs {
		if !errors.Is(err, leaseLost) {
			t.Fatalf("goroutine %d err = %v, want %v", i, err, leaseLost)
		}
	}
}

func TestDispatchGuardWithoutReservationStillGuardsEveryAttempt(t *testing.T) {
	leaseLost := errors.New("lease lost")
	var live atomic.Bool
	live.Store(true)

	ctx := WithDispatchGuard(context.Background(), func(context.Context) error {
		if !live.Load() {
			return leaseLost
		}
		return nil
	})

	allow := func() error { return nil }
	if err := ReserveForDispatch(ctx, allow); err != nil {
		t.Fatalf("attempt 0 err = %v, want nil", err)
	}
	live.Store(false)
	if err := ReserveForDispatch(ctx, allow); !errors.Is(err, leaseLost) {
		t.Fatalf("attempt 1 err = %v, want %v", err, leaseLost)
	}
}

func TestDispatchGuardPreservesModelCutoffAndCommitRefusalUndo(t *testing.T) {
	var guardCalls atomic.Int32
	var undoCalls atomic.Int32
	var retired atomic.Bool

	ctx := WithDispatchGuard(context.Background(), func(context.Context) error {
		guardCalls.Add(1)
		return nil
	})
	ctx = WithReservation(ctx, func(c context.Context) error {
		OnRefusal(c, func(context.Context) error {
			undoCalls.Add(1)
			return nil
		})
		// Simulate cutoff passing during reservation COMMIT.
		retired.Store(true)
		return nil
	})

	check := func() error {
		if retired.Load() {
			return &Unavailable{Operation: Speech}
		}
		return nil
	}
	err := ReserveForDispatch(ctx, check)
	if !Refused(err) {
		t.Fatalf("err = %v, want modelpolicy refusal", err)
	}
	if undoCalls.Load() != 1 {
		t.Fatalf("undoCalls = %d, want 1", undoCalls.Load())
	}

	// Already-retired model refuses before calling DB guard.
	before := guardCalls.Load()
	err = ReserveForDispatch(ctx, check)
	if !Refused(err) {
		t.Fatalf("retired check err = %v, want modelpolicy refusal", err)
	}
	if guardCalls.Load() != before {
		t.Fatalf("guard called for already-retired model: before=%d after=%d", before, guardCalls.Load())
	}
}

func TestDispatchGuardDirectNonWorkerTrafficUnaffected(t *testing.T) {
	var reserveCalls atomic.Int32
	ctx := WithReservation(context.Background(), func(context.Context) error {
		reserveCalls.Add(1)
		return nil
	})
	allow := func() error { return nil }
	for i := 0; i < 3; i++ {
		if err := ReserveForDispatch(ctx, allow); err != nil {
			t.Fatalf("attempt %d err = %v, want nil", i, err)
		}
	}
	if reserveCalls.Load() != 1 {
		t.Fatalf("reserveCalls = %d, want 1", reserveCalls.Load())
	}
}

func TestDispatchGuardShortCircuitsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var guardCalls atomic.Int32
	var reserveCalls atomic.Int32
	ctx = WithDispatchGuard(ctx, func(context.Context) error {
		guardCalls.Add(1)
		return nil
	})
	ctx = WithReservation(ctx, func(context.Context) error {
		reserveCalls.Add(1)
		return nil
	})

	err := ReserveForDispatch(ctx, func() error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if guardCalls.Load() != 0 || reserveCalls.Load() != 0 {
		t.Fatalf("guardCalls=%d reserveCalls=%d, want 0, 0", guardCalls.Load(), reserveCalls.Load())
	}
}

func TestDispatchGuardComposesOuterToInner(t *testing.T) {
	var order []string
	ctx := WithDispatchGuard(context.Background(), func(context.Context) error {
		order = append(order, "outer")
		return nil
	})
	ctx = WithDispatchGuard(ctx, func(context.Context) error {
		order = append(order, "inner")
		return nil
	})
	if err := ReserveForDispatch(ctx, func() error { return nil }); err != nil {
		t.Fatalf("ReserveForDispatch err = %v", err)
	}
	if len(order) != 2 || order[0] != "outer" || order[1] != "inner" {
		t.Fatalf("guard order = %v, want [outer inner]", order)
	}
}

func TestDispatchGuardFirstRefusalReleasesOnlyUndispatchedUsage(t *testing.T) {
	lost := errors.New("claim ended during commit")
	committed := false
	refunds := 0
	ctx := WithDispatchGuard(context.Background(), func(context.Context) error {
		if committed {
			return lost
		}
		return nil
	})
	ctx = WithReservation(ctx, func(c context.Context) error {
		OnRefusal(c, func(context.Context) error { refunds++; return nil })
		committed = true
		return nil
	})
	for range 2 {
		if err := ReserveForDispatch(ctx, func() error { return nil }); !errors.Is(err, lost) {
			t.Fatalf("unexpected refusal: %v", err)
		}
	}
	if refunds != 1 {
		t.Fatalf("refunded %d times before any dispatch, want once", refunds)
	}
}

func TestDispatchGuardRechecksCutoffAfterDatabaseWait(t *testing.T) {
	retired := false
	ctx := WithDispatchGuard(context.Background(), func(context.Context) error {
		retired = true
		return nil
	})
	err := ReserveForDispatch(ctx, func() error {
		if retired {
			return &Unavailable{Operation: Speech}
		}
		return nil
	})
	if !Refused(err) {
		t.Fatalf("cutoff during guard did not block dispatch: %v", err)
	}
}

func TestDispatchGuardCleanSkipVersusFailedRefund(t *testing.T) {
	changed := errors.New("title changed")
	failed := errors.New("refund failed")
	for _, refundErr := range []error{nil, failed} {
		var reserved bool
		ctx := WithDispatchGuard(t.Context(), func(context.Context) error {
			if reserved {
				return changed
			}
			return nil
		})
		ctx = WithReservation(ctx, func(c context.Context) error {
			reserved = true
			OnRefusal(c, func(context.Context) error { return refundErr })
			return nil
		})
		err := ReserveForDispatch(ctx, func() error { return nil })
		if refundErr == nil && err != changed {
			t.Fatalf("clean refusal lost its identity: %v", err)
		}
		if refundErr != nil && (err == changed || !errors.Is(err, failed) || !errors.Is(err, changed)) {
			t.Fatalf("refund failure hidden by refusal: %v", err)
		}
	}
}
