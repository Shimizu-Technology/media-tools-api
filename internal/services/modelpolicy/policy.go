// Package modelpolicy keeps model shutdowns enforceable across API admission
// and provider dispatch, independently of deployment configuration.
package modelpolicy

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Operation distinguishes speech and text from the separately retired formatter.
type Operation string

const (
	Text   Operation = "text"
	Speech Operation = "speech"
	Format Operation = "format"

	// Stop one UTC day before each published shutdown date.
	safetyMargin = 24 * time.Hour
)

var (
	textShutdown   = time.Date(2027, time.January, 14, 0, 0, 0, 0, time.UTC)
	speechShutdown = time.Date(2027, time.February, 26, 0, 0, 0, 0, time.UTC)

	// https://developers.openai.com/api/docs/deprecations
	earlierShutdowns = map[string]time.Time{
		"gpt-4o-2024-05-13":                 time.Date(2026, time.October, 23, 0, 0, 0, 0, time.UTC),
		"gpt-4o-mini-transcribe-2025-03-20": time.Date(2027, time.January, 20, 0, 0, 0, 0, time.UTC),
	}

	snapshotSuffix = regexp.MustCompile(`-[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
)

// Policy's zero value uses the wall clock. Supply Now for an offline rehearsal.
type Policy struct {
	Now func() time.Time
}

// Unavailable is terminal for this attempt. A new request may succeed after
// an explicit model change or restoration of an approved route.
type Unavailable struct {
	Operation         Operation
	ExplicitSelection bool
}

func (e *Unavailable) Error() string {
	switch e.Operation {
	case Speech:
		return "Speech transcription is unavailable. Keep the original recording and try again when transcription is restored."
	case Format:
		return "Readable formatting is unavailable. You can still read the original transcript. Try formatting again when it is restored."
	default:
		if e.ExplicitSelection {
			return "This AI model is unavailable. Choose an available model or use the default and try again."
		}
		return "AI summaries and answers are unavailable. You can still access saved work and try again when AI processing is restored."
	}
}

// Refused uses errors.As so wrapping a refusal with context does not make it retryable.
func Refused(err error) bool {
	var unavailable *Unavailable
	return errors.As(err, &unavailable)
}

// Check rejects retired model IDs, including known aliases and dated snapshots.
// This policy adds a deny rule to the existing provider and consent controls.
func (p Policy) Check(operation Operation, model string) error {
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	current := now()
	if operation == Format && !current.Before(textShutdown.Add(-safetyMargin)) {
		return &Unavailable{Operation: Format}
	}
	model = strings.ToLower(strings.TrimSpace(model))
	// OpenRouter's routing variants retain the underlying model family. A
	// preset or the automatic router can replace it, so its model is unknown.
	base, suffix, _ := strings.Cut(model, ":")
	if operation == Text && (strings.Contains(model, "@preset/") || base == "openrouter/auto" || base == "openrouter/free") {
		return &Unavailable{Operation: operation}
	}
	base = strings.TrimPrefix(base, "openai/")
	// A colon-dated snapshot can itself have routing modifiers. Compare
	// only the date component so a modifier cannot hide an earlier cutoff.
	snapshot, _, _ := strings.Cut(suffix, ":")
	if len(snapshot) == len(time.DateOnly) && snapshotSuffix.MatchString("-"+snapshot) && !snapshotSuffix.MatchString(base) {
		base += "-" + snapshot
	}
	model = base
	shutdown := earlierShutdowns[model]
	if shutdown.IsZero() {
		switch snapshotSuffix.ReplaceAllString(model, "") {
		case "gpt-4o", "gpt-4o-mini", "gpt-4.1", "gpt-4.1-mini":
			shutdown = textShutdown
		case "whisper-1", "gpt-4o-transcribe", "gpt-4o-mini-transcribe", "gpt-4o-transcribe-diarize":
			shutdown = speechShutdown
		}
	}
	if !shutdown.IsZero() && !current.Before(shutdown.Add(-safetyMargin)) {
		return &Unavailable{Operation: operation}
	}
	return nil
}

// The private empty type keeps this request-scoped key distinct from other packages.
type reserveKey struct{}

type dispatchCheckKey struct{}

type dispatchGuardKey struct{}

type reservation struct {
	once    sync.Once
	reserve func(context.Context) error
	err     error
	undo    func(context.Context) error
}

// WithReservation shares the first attempt's charge across parallel chunks.
// The callback receives a context with the policy for that specific route.
func WithReservation(ctx context.Context, reserve func(context.Context) error) context.Context {
	return context.WithValue(ctx, reserveKey{}, &reservation{reserve: reserve})
}

// WithDispatchGuard attaches a check that runs before every actual provider
// dispatch, including retries, fallback routes, and parallel or later chunks.
// Wrapping a context that already carries a guard runs both in outer-to-inner
// order. Guards must not hold database locks across provider I/O.
func WithDispatchGuard(ctx context.Context, guard func(context.Context) error) context.Context {
	if guard == nil {
		return ctx
	}
	prev, _ := ctx.Value(dispatchGuardKey{}).(func(context.Context) error)
	if prev == nil {
		return context.WithValue(ctx, dispatchGuardKey{}, guard)
	}
	return context.WithValue(ctx, dispatchGuardKey{}, func(c context.Context) error {
		if err := prev(c); err != nil {
			return err
		}
		return guard(c)
	})
}

// CheckDispatch lets a quota transaction recheck after waiting on row locks.
// A refusal before commit rolls back the charge along with the reservation.
func CheckDispatch(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if check, ok := ctx.Value(dispatchCheckKey{}).(func() error); ok {
		return check()
	}
	return nil
}

// OnRefusal records how to undo a committed reservation if the cutoff passes
// during COMMIT. Register only inside the reservation callback, which runs once.
// A later chunk must never undo the first chunk's permitted dispatch.
func OnRefusal(ctx context.Context, undo func(context.Context) error) {
	if slot, ok := ctx.Value(reserveKey{}).(*reservation); ok {
		slot.undo = undo
	}
}

// ReserveForDispatch checks each actual route, even a fallback, retry, or later
// chunk. Recheck after waiting for another caller or the database before doing I/O.
func ReserveForDispatch(ctx context.Context, check func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	guard, _ := ctx.Value(dispatchGuardKey{}).(func(context.Context) error)
	// A live-lease query can itself wait past the model cutoff.
	verify := func() error {
		if guard != nil {
			if err := guard(ctx); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return check()
	}
	slot, ok := ctx.Value(reserveKey{}).(*reservation)
	if !ok {
		if guard == nil {
			return nil
		}
		return verify()
	}
	first := false
	slot.once.Do(func() {
		first = true
		if guard != nil {
			if slot.err = verify(); slot.err != nil {
				return
			}
		}
		slot.err = slot.reserve(context.WithValue(ctx, dispatchCheckKey{}, check))
		if slot.err != nil {
			return
		}
		// No caller can have sent a request yet. Release this attempt's
		// reservation if the claim or model expired during commit.
		slot.err = verify()
		if slot.err != nil && slot.undo != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			// Preserve a clean refusal as-is so callers can distinguish
			// an expected skip from a failed release of the charge.
			if err := slot.undo(cleanup); err != nil {
				slot.err = errors.Join(slot.err, err)
			}
		}
	})
	if first || slot.err != nil {
		return slot.err
	}
	// Waiters, retries and later chunks must still own the job. Never
	// refund here because the first request may already have been sent.
	return verify()
}
