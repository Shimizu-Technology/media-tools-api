package database

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
)

// ProviderCreditStore saves which provider keys are out of credits. It
// implements providerguard.Store, which holds all of the rules.
type ProviderCreditStore struct{ db *DB }

// ProviderCreditStore returns the PostgreSQL store for provider pauses.
func (db *DB) ProviderCreditStore() *ProviderCreditStore { return &ProviderCreditStore{db: db} }

// Load reads a key's record and the database clock, creating the record on the
// key's first use.
func (s *ProviderCreditStore) Load(ctx context.Context, provider providerguard.Provider, fingerprint string) (providerguard.Record, time.Time, error) {
	var row struct {
		providerguard.Record
		Now time.Time `db:"now"`
	}
	load := func() error {
		return s.db.GetContext(ctx, &row, `
			SELECT state, version, epoch, cooldown_step, refusals, paused_at, next_test_at, lease_expires_at,
			       recovered_at, key_checked_at, key_limit, key_limit_remaining, clock_timestamp() AS now
			FROM provider_credit_state
			WHERE provider = $1 AND key_fingerprint = $2`, provider, fingerprint)
	}
	err := load()
	if errors.Is(err, sql.ErrNoRows) {
		if _, err = s.db.ExecContext(ctx, `
			INSERT INTO provider_credit_state (provider, key_fingerprint) VALUES ($1, $2)
			ON CONFLICT DO NOTHING`, provider, fingerprint); err == nil {
			err = load()
		}
	}
	return row.Record, row.Now, err
}

// Save writes next only if nobody has saved since it was loaded. The version in
// the WHERE clause makes this an atomic compare-and-swap across instances.
func (s *ProviderCreditStore) Save(ctx context.Context, provider providerguard.Provider, fingerprint string, next providerguard.Record) (bool, error) {
	result, err := s.db.ExecContext(ctx, `
		UPDATE provider_credit_state
		SET version = version + 1, state = $4, epoch = $5, cooldown_step = $6, refusals = $7, paused_at = $8,
		    next_test_at = $9, lease_expires_at = $10, recovered_at = $11, key_checked_at = $12,
		    key_limit = $13, key_limit_remaining = $14
		WHERE provider = $1 AND key_fingerprint = $2 AND version = $3`,
		provider, fingerprint, next.Version, next.State, next.Epoch, next.CooldownStep, next.Refusals, next.PausedAt,
		next.NextTestAt, next.LeaseExpiresAt, next.RecoveredAt, next.KeyCheckedAt,
		next.KeyLimit, next.KeyLimitRemaining)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}
