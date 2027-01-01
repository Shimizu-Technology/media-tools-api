// Package providerguard stops requests to an AI provider whose account has run
// out of credits, and lets one real request at a time find out whether credits
// were added. Every worker and instance shares the answer through a Store.
//
//	active ──out of credits──▶ paused ──cooldown over, one request──▶ recovering
//	   ▲                         ▲                                        │
//	   │                         ├──── out of credits: longer cooldown ───┤
//	   │                         ├──── any other failure: may test again ─┤
//	   └───────────────────── the request succeeded ──────────────────────┘
//
// docs/PROVIDER_CREDIT_PAUSES.md describes the rules for operators.
package providerguard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Provider names an account we pay for AI requests.
type Provider string

const (
	OpenAI     Provider = "openai"
	OpenRouter Provider = "openrouter"
)

// Store keeps one Record per provider key. Changes are decided here and written
// with compare-and-swap, so a store needs no rules of its own.
type Store interface {
	// Load returns the saved record and the store's current time. A key it has
	// not seen before starts active.
	Load(ctx context.Context, provider Provider, fingerprint string) (Record, time.Time, error)
	// Save writes next if the stored version is still next.Version, and raises
	// that version. It returns false when someone else saved first.
	Save(ctx context.Context, provider Provider, fingerprint string, next Record) (bool, error)
}

const (
	storeTimeout = 3 * time.Second
	saveAttempts = 20
)

// PausedError means a request was refused before it reached the provider.
type PausedError struct {
	Provider Provider
}

func (e *PausedError) Error() string {
	return fmt.Sprintf("%s requests are paused until credits are added", e.Provider)
}

// IsPaused reports whether err holds a PausedError.
func IsPaused(err error) bool {
	var paused *PausedError
	return errors.As(err, &paused)
}

// ErrNotConfigured means the server has no key for that provider.
var ErrNotConfigured = errors.New("provider is not configured")

// Guard decides whether a request may be sent. A nil Guard admits everything.
type Guard struct {
	store      Store
	keys       map[Provider]string
	httpClient *http.Client
	keyChecks  sync.WaitGroup
}

// New creates a Guard for the configured keys. Providers without one are left out.
func New(store Store, keys map[Provider]string) *Guard {
	configured := make(map[Provider]string, len(keys))
	for provider, key := range keys {
		if key = strings.TrimSpace(key); key != "" {
			configured[provider] = key
		}
	}
	return &Guard{store: store, keys: configured, httpClient: &http.Client{Timeout: 10 * time.Second}}
}

// Wait returns once key checks that already started have finished.
func (g *Guard) Wait() {
	if g != nil {
		g.keyChecks.Wait()
	}
}

// fingerprint identifies a key without revealing it. Replacing a key changes the
// fingerprint, so the new key starts active.
func (g *Guard) fingerprint(provider Provider) string {
	sum := sha256.Sum256([]byte(g.keys[provider]))
	return hex.EncodeToString(sum[:8])
}

// update applies change to the saved record until it wins the race to save.
// change may run several times, and returns false when there is nothing to save.
func (g *Guard) update(ctx context.Context, provider Provider, change func(r *Record, now time.Time) bool) error {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	fingerprint := g.fingerprint(provider)
	for range saveAttempts {
		record, now, err := g.store.Load(ctx, provider, fingerprint)
		if err != nil {
			return err
		}
		if !change(&record, now) {
			return nil
		}
		saved, err := g.store.Save(ctx, provider, fingerprint, record)
		if err != nil || saved {
			return err
		}
	}
	return errors.New("provider state kept changing")
}

// Outcome is what one admitted request showed about the account.
type Outcome int

const (
	// Unproven covers timeouts, outages, cancellation and rejected input. None
	// of them says whether the account has credits.
	Unproven Outcome = iota
	Succeeded
	OutOfCredits
)

// Permit allows one provider request. Call Done exactly once, even if the
// request is never sent. A nil Permit does nothing.
type Permit struct {
	guard    *Guard
	provider Provider
	epoch    int64
	testing  bool
	grace    bool
	settled  func()
}

// Acquire must be called right before a request is sent. It returns a
// PausedError when the account is paused. A request that was already admitted
// counts as in flight and finishes normally if a pause starts meanwhile.
//
// If the saved state cannot be read, the request is admitted. The database also
// holds job leases and usage, so a full outage already stops dispatch. What is
// left is a fault in this guard, such as a missing table. Refusing then would
// stop a funded account until someone fixed it, while admitting costs an empty
// account some refused requests, which are free.
func (g *Guard) Acquire(ctx context.Context, provider Provider) (*Permit, error) {
	if g == nil || g.keys[provider] == "" {
		return nil, nil
	}
	job, _ := ctx.Value(jobKey{}).(*jobTests)
	if job == nil {
		return g.admit(ctx, provider)
	}
	for {
		permit, test, err := job.admit(provider, func() (*Permit, error) { return g.admit(ctx, provider) })
		if test == nil {
			return permit, err
		}
		select {
		case <-test:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (g *Guard) admit(ctx context.Context, provider Provider) (*Permit, error) {
	var permit *Permit
	var checkKey bool
	err := g.update(ctx, provider, func(r *Record, now time.Time) bool {
		permit, checkKey = nil, provider == OpenRouter && keyCheckDue(r, now)
		if checkKey {
			r.KeyCheckedAt = &now
		}
		if r.refusing(now) {
			return checkKey
		}
		testing := r.State != Active
		if testing {
			r.startTest(now)
		}
		permit = &Permit{guard: g, provider: provider, epoch: r.Epoch, testing: testing, grace: r.inGrace(provider, now)}
		return testing || checkKey
	})
	if ctx.Err() != nil {
		if err == nil {
			// The test was claimed for a request that will not be sent.
			permit.Done(ctx, Unproven)
		}
		return nil, ctx.Err()
	}
	if err != nil {
		logEvent("state_unavailable", provider, "admitting=true error=%q", err)
		return nil, nil
	}
	if checkKey {
		g.startKeyCheck(ctx, false)
	}
	if permit == nil {
		return nil, &PausedError{Provider: provider}
	}
	if permit.testing {
		logEvent("test_started", provider, "")
	}
	return permit, nil
}

// Check returns a PausedError if a request would be refused now. Use it to skip
// expensive preparation. It reserves nothing, so Acquire still decides.
func (g *Guard) Check(ctx context.Context, provider Provider) error {
	if g == nil || g.keys[provider] == "" {
		return nil
	}
	refusing := false
	err := g.update(ctx, provider, func(r *Record, now time.Time) bool {
		refusing = r.refusing(now)
		return false
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		logEvent("state_unavailable", provider, "admitting=true error=%q", err)
		return nil
	}
	if refusing {
		return &PausedError{Provider: provider}
	}
	return nil
}

// Done records what the request showed. It saves even when ctx was canceled.
func (p *Permit) Done(ctx context.Context, outcome Outcome) {
	if p == nil {
		return
	}
	if p.settled != nil {
		defer p.settled()
	}
	if !p.testing && (outcome == Unproven || outcome == Succeeded && !p.grace) {
		return // Nothing to learn, which is almost every request.
	}
	ctx = context.WithoutCancel(ctx)
	event, details := "", ""
	err := p.guard.update(ctx, p.provider, func(r *Record, now time.Time) bool {
		event, details = "", ""
		if r.Epoch != p.epoch {
			return false // The state changed since this request was admitted.
		}
		switch {
		case p.testing && outcome == Unproven:
			r.enter(Paused) // The cooldown is already over, so the next request may test.
			event = "test_inconclusive"
		case p.testing && outcome == Succeeded:
			r.recover(now)
			event = "recovered"
		case p.testing:
			r.pause(now, r.CooldownStep+1)
			event = "paused"
		case outcome == Succeeded:
			if r.Refusals == 0 {
				return false
			}
			r.Refusals = 0
			return true
		case r.inGrace(p.provider, now) && r.Refusals+1 < graceRefusals:
			r.Refusals++
			event, details = "refused_after_recovery", fmt.Sprintf("in_a_row=%d", r.Refusals)
			return true
		default:
			r.pause(now, 0)
			event = "paused"
		}
		if event == "paused" {
			details = fmt.Sprintf("cooldown=%s next_test_at=%s", cooldowns[r.CooldownStep], r.NextTestAt.UTC().Format(time.RFC3339))
		}
		if p.provider == OpenRouter && event != "test_inconclusive" {
			r.KeyCheckedAt = &now
		}
		return true
	})
	if err != nil {
		// A test that could not report ends when its lease does, and a missed
		// pause is found again by the next refused request.
		logEvent("state_not_saved", p.provider, "error=%q", err)
		return
	}
	if event != "" {
		logEvent(event, p.provider, "%s", details)
	}
	if p.provider == OpenRouter && (event == "paused" || event == "recovered") {
		p.guard.startKeyCheck(ctx, true)
	}
}

type jobKey struct{}

// jobTests holds the test one job is running for each provider. The channel
// closes when the test is over.
type jobTests struct {
	mu    sync.Mutex
	tests map[Provider]chan struct{}
}

// WithJob marks requests that are parts of one job, such as the chunks of a
// recording. While one part tests a paused account, the others wait for the
// result. Without this they would be refused, and failing the job would cancel
// the very request that could have shown the account works again.
func WithJob(ctx context.Context) context.Context {
	if _, ok := ctx.Value(jobKey{}).(*jobTests); ok {
		return ctx
	}
	return context.WithValue(ctx, jobKey{}, &jobTests{tests: map[Provider]chan struct{}{}})
}

// admit returns the job's running test to wait for, or the result of try.
func (j *jobTests) admit(provider Provider, try func() (*Permit, error)) (*Permit, <-chan struct{}, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if test := j.tests[provider]; test != nil {
		return nil, test, nil
	}
	permit, err := try()
	if permit != nil && permit.testing {
		test := make(chan struct{})
		j.tests[provider] = test
		permit.settled = func() {
			j.mu.Lock()
			delete(j.tests, provider)
			j.mu.Unlock()
			close(test)
		}
	}
	return permit, nil, err
}

// Status is the owner's view of one provider. It holds no key and no account link.
type Status struct {
	Provider          Provider   `json:"provider"`
	State             State      `json:"state"`
	ReadyToTest       bool       `json:"ready_to_test"` // The next real request will be tried.
	PausedSince       *time.Time `json:"paused_since"`
	NextTestAt        *time.Time `json:"next_test_at"`
	RecoveredAt       *time.Time `json:"recovered_at"`
	KeyLimit          *float64   `json:"key_limit"`
	KeyLimitRemaining *float64   `json:"key_limit_remaining"`
	KeyLimitLow       bool       `json:"key_limit_low"`
	KeyCheckedAt      *time.Time `json:"key_checked_at"`
}

func newStatus(provider Provider, r Record, now time.Time) Status {
	status := Status{
		Provider: provider, State: r.State, ReadyToTest: r.State != Active && !r.refusing(now),
		PausedSince: r.PausedAt, NextTestAt: r.NextTestAt, RecoveredAt: r.RecoveredAt,
		KeyLimit: r.KeyLimit, KeyLimitRemaining: r.KeyLimitRemaining, KeyLimitLow: r.lowKeyLimit(), KeyCheckedAt: r.KeyCheckedAt,
	}
	if status.ReadyToTest {
		status.State = Paused // A test whose lease ran out is no longer running.
	}
	return status
}

// Statuses reports every configured provider.
func (g *Guard) Statuses(ctx context.Context) ([]Status, error) {
	statuses := []Status{}
	for _, provider := range []Provider{OpenAI, OpenRouter} {
		status, err := g.status(ctx, provider, func(*Record, time.Time) bool { return false })
		if errors.Is(err, ErrNotConfigured) {
			continue
		}
		if err != nil {
			return nil, err
		}
		statuses = append(statuses, status)
	}
	return statuses, nil
}

// Resume ends a cooldown early, so the next real request tests the account. It
// sends nothing itself and does not mark the account as working.
func (g *Guard) Resume(ctx context.Context, provider Provider) (Status, error) {
	resumed := false
	status, err := g.status(ctx, provider, func(r *Record, now time.Time) bool {
		resumed = r.State == Paused && r.refusing(now)
		if resumed {
			r.NextTestAt = &now
		}
		return resumed
	})
	if err == nil && resumed {
		logEvent("resumed_by_owner", provider, "")
	}
	return status, err
}

func (g *Guard) status(ctx context.Context, provider Provider, change func(r *Record, now time.Time) bool) (Status, error) {
	if g == nil || g.keys[provider] == "" {
		return Status{}, ErrNotConfigured
	}
	var status Status
	err := g.update(ctx, provider, func(r *Record, now time.Time) bool {
		changed := change(r, now)
		status = newStatus(provider, *r, now)
		return changed
	})
	return status, err
}

// logEvent writes one searchable line. Never pass it a key or a response body.
func logEvent(event string, provider Provider, details string, args ...any) {
	line := fmt.Sprintf("provider_credits event=%s provider=%s", event, provider)
	if details = fmt.Sprintf(details, args...); details != "" {
		line += " " + details
	}
	log.Print(line)
}
