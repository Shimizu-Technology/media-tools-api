// Package guardtest provides an in-memory providerguard.Store for tests.
package guardtest

import (
	"context"
	"sync"
	"time"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
)

// Store keeps records in memory. Its clock is time.Now plus Advance, so it also
// follows the fake clock of a synctest bubble.
type Store struct {
	mu      sync.Mutex
	records map[string]providerguard.Record
	offset  time.Duration
	err     error
}

// NewStore returns a store in which every key is active.
func NewStore() *Store { return &Store{records: map[string]providerguard.Record{}} }

// Advance moves the store's clock forward.
func (s *Store) Advance(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offset += d
}

// Fail makes every call return err until it is called with nil.
func (s *Store) Fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *Store) Load(_ context.Context, provider providerguard.Provider, fingerprint string) (providerguard.Record, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.records[string(provider)+fingerprint]
	if !ok {
		record.State = providerguard.Active
	}
	return record, time.Now().Add(s.offset), s.err
}

func (s *Store) Save(_ context.Context, provider providerguard.Provider, fingerprint string, next providerguard.Record) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := string(provider) + fingerprint
	if s.err != nil || s.records[key].Version != next.Version {
		return false, s.err
	}
	next.Version++
	s.records[key] = next
	return true, nil
}
