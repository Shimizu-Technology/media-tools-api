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

// WithReservation defers metering until the first permitted provider attempt.
// Concurrent chunks share a reservation within each logical operation.
func WithReservation(ctx context.Context, reserve func() error) context.Context {
	// OnceValue shares both success and failure across all parallel chunks.
	return context.WithValue(ctx, reserveKey{}, sync.OnceValue(reserve))
}

// ReserveForDispatch charges metered requests only after policy admission.
func ReserveForDispatch(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if reserve, ok := ctx.Value(reserveKey{}).(func() error); ok {
		return reserve()
	}
	return nil
}
