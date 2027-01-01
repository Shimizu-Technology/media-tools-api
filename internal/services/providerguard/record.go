package providerguard

import "time"

// State is what we know about one provider key.
type State string

const (
	Active     State = "active"
	Paused     State = "paused"
	Recovering State = "recovering" // One real request is testing the account.
)

const (
	// testLease must outlast the slowest provider request, which is a five-minute
	// speech upload. Otherwise a second test could start beside the first.
	testLease = 6 * time.Minute

	// OpenAI refused an occasional request for about four minutes after credits
	// were added. Within this time of a recovery, a refusal may be one of those.
	recoveryGrace = 10 * time.Minute

	// graceRefusals in a row within recoveryGrace mean the account is empty again.
	graceRefusals = 4
)

// cooldowns are the waits before each test. The last one repeats.
var cooldowns = []time.Duration{5 * time.Minute, 15 * time.Minute, 30 * time.Minute, 60 * time.Minute}

// Record is the saved state of one provider key. Times come from the store's
// clock, so instances with different clocks agree.
type Record struct {
	State State `db:"state"`
	// Version changes with every save. Save uses it to detect a lost race.
	Version int64 `db:"version"`
	// Epoch changes whenever State does. A request remembers the epoch it was
	// admitted in, so an answer from before a pause or recovery is ignored.
	Epoch int64 `db:"epoch"`

	CooldownStep   int        `db:"cooldown_step"`
	Refusals       int        `db:"refusals"` // In a row, during the grace after a recovery.
	PausedAt       *time.Time `db:"paused_at"`
	NextTestAt     *time.Time `db:"next_test_at"`
	LeaseExpiresAt *time.Time `db:"lease_expires_at"`
	RecoveredAt    *time.Time `db:"recovered_at"`

	KeyCheckedAt      *time.Time `db:"key_checked_at"`
	KeyLimit          *float64   `db:"key_limit"`
	KeyLimitRemaining *float64   `db:"key_limit_remaining"`
}

// refusing reports whether requests must be turned away now. A paused account
// whose cooldown is over, or a test that never reported back, admits a new test.
func (r *Record) refusing(now time.Time) bool {
	switch r.State {
	case Paused:
		return r.NextTestAt != nil && now.Before(*r.NextTestAt)
	case Recovering:
		return r.LeaseExpiresAt != nil && now.Before(*r.LeaseExpiresAt)
	default:
		return false
	}
}

func (r *Record) enter(state State) {
	r.State = state
	r.Epoch++
	r.Refusals = 0
	r.LeaseExpiresAt = nil
}

func (r *Record) startTest(now time.Time) {
	r.enter(Recovering)
	expires := now.Add(testLease)
	r.LeaseExpiresAt = &expires
}

func (r *Record) pause(now time.Time, step int) {
	if r.State == Active {
		r.PausedAt = &now
	}
	r.enter(Paused)
	r.CooldownStep = min(step, len(cooldowns)-1)
	next := now.Add(cooldowns[r.CooldownStep])
	r.NextTestAt = &next
}

func (r *Record) recover(now time.Time) {
	r.enter(Active)
	r.CooldownStep = 0
	r.PausedAt, r.NextTestAt = nil, nil
	r.RecoveredAt = &now
}

func (r *Record) inGrace(provider Provider, now time.Time) bool {
	return provider == OpenAI && r.RecoveredAt != nil && now.Before(r.RecoveredAt.Add(recoveryGrace))
}

// lowKeyLimit reports that under a tenth of the key's own limit is left. A key
// without a limit gives no signal.
func (r *Record) lowKeyLimit() bool {
	return r.KeyLimit != nil && r.KeyLimitRemaining != nil && *r.KeyLimitRemaining <= *r.KeyLimit/10
}
