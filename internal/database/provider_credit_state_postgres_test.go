package database

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
)

// providerInstance is a guard with its own connection pool, like a second server.
func providerInstance(t *testing.T, key string) (*providerguard.Guard, *DB) {
	t.Helper()
	db := openPostgresIntegrationDB(t)
	return providerguard.New(db.ProviderCreditStore(), map[providerguard.Provider]string{providerguard.OpenAI: key}), db
}

func providerFixture(t *testing.T) (key string, a, b *providerguard.Guard, db *DB) {
	t.Helper()
	key = "sk-fixture-" + uuid.NewString()
	// Registered first, so it runs while the pools below are already closed.
	t.Cleanup(func() {
		cleanup := openPostgresIntegrationDB(t)
		if _, err := cleanup.Exec(`DELETE FROM provider_credit_state`); err != nil {
			t.Error(err)
		}
	})
	a, db = providerInstance(t, key)
	b, _ = providerInstance(t, key)
	return key, a, b, db
}

func oneStatus(t *testing.T, g *providerguard.Guard) providerguard.Status {
	t.Helper()
	statuses, err := g.Statuses(t.Context())
	if err != nil || len(statuses) != 1 {
		t.Fatalf("statuses = %+v, %v", statuses, err)
	}
	return statuses[0]
}

func TestProviderPauseIsSharedAndAdmitsOneTestInPostgres(t *testing.T) {
	key, a, b, db := providerFixture(t)
	ctx := t.Context()
	settle := func(g *providerguard.Guard, outcome providerguard.Outcome) {
		t.Helper()
		permit, err := g.Acquire(ctx, providerguard.OpenAI)
		if err != nil {
			t.Fatal(err)
		}
		permit.Done(ctx, outcome)
	}
	settle(a, providerguard.OutOfCredits)
	if _, err := b.Acquire(ctx, providerguard.OpenAI); !providerguard.IsPaused(err) {
		t.Fatalf("the other instance was not paused: %v", err)
	}

	for round := range 5 {
		if _, err := db.ExecContext(ctx, `UPDATE provider_credit_state SET next_test_at=clock_timestamp()-interval '1 second'`); err != nil {
			t.Fatal(err)
		}
		var admitted atomic.Int64
		var test atomic.Pointer[providerguard.Permit]
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range 24 {
			guard := []*providerguard.Guard{a, b}[i%2]
			wg.Go(func() {
				<-start
				permit, err := guard.Acquire(ctx, providerguard.OpenAI)
				if err == nil {
					admitted.Add(1)
					test.Store(permit)
				} else if !providerguard.IsPaused(err) {
					t.Error(err)
				}
			})
		}
		close(start)
		wg.Wait()
		if admitted.Load() != 1 {
			t.Fatalf("round %d: %d of 24 requests tested the account, want 1", round, admitted.Load())
		}
		test.Load().Done(ctx, providerguard.OutOfCredits)
		if got := oneStatus(t, b); got.State != providerguard.Paused || got.ReadyToTest {
			t.Fatalf("round %d: %+v", round, got)
		}
	}
	var step int
	if err := db.GetContext(ctx, &step, `SELECT cooldown_step FROM provider_credit_state`); err != nil || step != 3 {
		t.Fatalf("cooldown step = %d, %v, want the last one", step, err)
	}

	// The instance running a test restarts. Its lease must end by itself.
	if _, err := a.Resume(ctx, providerguard.OpenAI); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Acquire(ctx, providerguard.OpenAI); err != nil {
		t.Fatal(err)
	}
	restarted, _ := providerInstance(t, key)
	if _, err := restarted.Acquire(ctx, providerguard.OpenAI); !providerguard.IsPaused(err) {
		t.Fatalf("a restart forgot the running test: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE provider_credit_state SET lease_expires_at=clock_timestamp()-interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if got := oneStatus(t, restarted); got.State != providerguard.Paused || !got.ReadyToTest {
		t.Fatalf("expired lease = %+v", got)
	}
	settle(restarted, providerguard.Succeeded)
	if got := oneStatus(t, b); got.State != providerguard.Active || got.RecoveredAt == nil || time.Since(*got.RecoveredAt).Abs() > time.Minute {
		t.Fatalf("after recovery = %+v", got)
	}

	var row string
	if err := db.GetContext(ctx, &row, `SELECT p::text FROM provider_credit_state p`); err != nil || strings.Contains(row, "sk-") || strings.Contains(row, key) {
		t.Fatalf("row = %q, %v, want no key in it", row, err)
	}
}

// Runs in its own schema, so other tests keep their table.
func TestMigration063UpDownUp(t *testing.T) {
	db := openPostgresIntegrationDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	schema := "provider_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`CREATE SCHEMA %s; SET LOCAL search_path = %s`, schema, schema)); err != nil {
		t.Fatal(err)
	}
	for _, direction := range []string{"up", "down", "up"} {
		script, err := os.ReadFile(filepath.Join("..", "..", "migrations", "063_provider_credit_state."+direction+".sql"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, string(script)); err != nil {
			t.Fatalf("%s: %v", direction, err)
		}
		var exists bool
		if err := tx.GetContext(ctx, &exists, `SELECT to_regclass($1) IS NOT NULL`, schema+".provider_credit_state"); err != nil || exists != (direction == "up") {
			t.Fatalf("after %s: table exists=%v, %v", direction, exists, err)
		}
		if direction == "up" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO provider_credit_state(provider,key_fingerprint) VALUES('openai','abc')`); err != nil {
				t.Fatal(err)
			}
		}
	}
}
