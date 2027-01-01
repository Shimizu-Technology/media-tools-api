package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Shimizu-Technology/media-tools-api/internal/database"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard"
	"github.com/Shimizu-Technology/media-tools-api/internal/services/providerguard/guardtest"
)

func TestProviderStatusAndResumeAreForTheOwner(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	db, err := database.New(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.RunMigrations("../../migrations"); err != nil {
		t.Fatal(err)
	}
	createKey := func(name string) (id, raw string) {
		raw = "mta_" + uuid.NewString()
		if err := db.QueryRow(`INSERT INTO api_keys(key_hash,key_prefix,name) VALUES(encode(sha256($1::bytea),'hex'),'test',$2) RETURNING id`, raw, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM api_keys WHERE id=$1`, id) })
		return id, raw
	}
	ownerID, owner := createKey("Owner fixture")
	_, other := createKey("Other fixture")

	guard := providerguard.New(guardtest.NewStore(), map[providerguard.Provider]string{providerguard.OpenAI: "sk-secret-fixture"})
	permit, err := guard.Acquire(t.Context(), providerguard.OpenAI)
	if err != nil {
		t.Fatal(err)
	}
	permit.Done(t.Context(), providerguard.OutOfCredits)
	// Both keys share this prefix, which must not make the other one an owner.
	engine := Setup(RouterConfig{DB: db, OwnerKeyID: ownerID, OwnerKeyPrefix: "test", ProviderGuard: guard, DefaultRateLimit: 100})
	call := func(method, path, key string, into any) int {
		t.Helper()
		request := httptest.NewRequest(method, path, nil)
		if key != "" {
			request.Header.Set("X-API-Key", key)
		}
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, request)
		body := recorder.Body.String()
		for _, private := range []string{"sk-", "http", "billing", "fingerprint"} {
			if strings.Contains(body, private) {
				t.Errorf("%s %s leaks %q: %s", method, path, private, body)
			}
		}
		if into != nil {
			if err := json.Unmarshal([]byte(body), into); err != nil {
				t.Fatalf("%s %s: %v %s", method, path, err, body)
			}
		}
		return recorder.Code
	}

	const statusPath, resumePath = "/api/v1/ops/providers", "/api/v1/ops/providers/openai/resume"
	for path, method := range map[string]string{statusPath: http.MethodGet, resumePath: http.MethodPost} {
		if code := call(method, path, other, nil); code != http.StatusForbidden {
			t.Errorf("%s as another key = %d, want 403", path, code)
		}
		if code := call(method, path, "", nil); code != http.StatusUnauthorized {
			t.Errorf("%s without a key = %d, want 401", path, code)
		}
	}
	var list struct{ Providers []providerguard.Status }
	if code := call(http.MethodGet, statusPath, owner, &list); code != http.StatusOK || len(list.Providers) != 1 {
		t.Fatalf("status = %d %+v", code, list)
	}
	if got := list.Providers[0]; got.Provider != providerguard.OpenAI || got.State != providerguard.Paused || got.ReadyToTest || got.NextTestAt == nil {
		t.Fatalf("a refused resume changed the pause, or the status is wrong: %+v", got)
	}
	var resumed providerguard.Status
	if code := call(http.MethodPost, resumePath, owner, &resumed); code != http.StatusOK || resumed.State != providerguard.Paused || !resumed.ReadyToTest {
		t.Fatalf("resume = %d %+v, want it ready to test but not active", code, resumed)
	}
	if code := call(http.MethodPost, "/api/v1/ops/providers/openrouter/resume", owner, nil); code != http.StatusNotFound {
		t.Fatalf("resume of an unconfigured provider = %d", code)
	}
}
