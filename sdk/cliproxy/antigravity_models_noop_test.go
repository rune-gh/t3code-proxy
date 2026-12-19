package cliproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	"github.com/rune-oai/t3code-proxy/sdk/config"
)

// countingAuthStore keeps nothing and counts saves.
type countingAuthStore struct{ saves atomic.Int32 }

func (s *countingAuthStore) List(context.Context) ([]*coreauth.Auth, error) { return nil, nil }
func (s *countingAuthStore) Delete(context.Context, string) error           { return nil }
func (s *countingAuthStore) Save(_ context.Context, auth *coreauth.Auth) (string, error) {
	s.saves.Add(1)
	return "", nil
}

func TestAntigravityUnchangedProbeSkipsPersistAndRepublish(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	antigravityNowFunc = func() time.Time { return now }
	t.Cleanup(func() { antigravityNowFunc = time.Now })
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{}},"webSearchModelIds":["gemini-3-flash"]}`))
	}))
	defer server.Close()
	store := &countingAuthStore{}
	manager := coreauth.NewManager(store, nil, nil)
	svc := &Service{cfg: &config.Config{}, coreManager: manager}
	auth, errRegister := manager.Register(t.Context(), antigravityTestAuth("unchanged", server.URL))
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })

	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	if len(GlobalModelRegistry().GetModelsForClient(auth.ID)) != 1 {
		t.Fatal("first probe did not publish the catalog")
	}
	epoch := GlobalModelRegistry().ClientRegistrationEpoch(auth.ID)
	saves := store.saves.Load()

	now = now.Add(antigravityCapabilityCacheTTL * 6 / 5)
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	if calls.Load() != 2 {
		t.Fatalf("calls=%d, want a second read after the TTL", calls.Load())
	}
	if got := GlobalModelRegistry().ClientRegistrationEpoch(auth.ID); got != epoch {
		t.Fatalf("an unchanged catalog was republished (epoch %d -> %d)", epoch, got)
	}
	if got := store.saves.Load(); got != saves {
		t.Fatalf("an unchanged catalog was persisted again (%d saves -> %d)", saves, got)
	}

	// The unchanged read still counts as fresh, so the next scan does not re-read.
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	if calls.Load() != 2 {
		t.Fatalf("calls=%d after an unchanged read, want no immediate re-read", calls.Load())
	}
}

func TestAntigravityFailureRetentionOutlivesRefreshTTL(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	antigravityNowFunc = func() time.Time { return now }
	t.Cleanup(func() { antigravityNowFunc = time.Now })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"models":{"gemini-3-flash":{}}}`))
	}))
	defer server.Close()

	// Several refresh TTLs without a failure must not reset the backoff.
	idle := 4 * antigravityCapabilityCacheTTL
	state := nextAntigravityFailure(antigravityFailureState{failures: 5, lastFailure: now.Add(-idle)}, now, func(int64) int64 { return 0 })
	if state.failures != 5 {
		t.Fatalf("failures=%d after %s idle, want the capped history kept", state.failures, idle)
	}

	// A probe evicts only histories and catalogs idle past the retention window.
	antigravityCapabilityMu.Lock()
	antigravityCapabilityCache["recent"] = antigravityCapabilityCacheEntry{lastUsed: now.Add(-idle)}
	antigravityCapabilityCache["stale"] = antigravityCapabilityCacheEntry{lastUsed: now.Add(-antigravityRetentionWindow - time.Second)}
	antigravityAuthFailureCache["recent"] = antigravityFailureState{failures: 3, lastFailure: now.Add(-idle)}
	antigravityAuthFailureCache["stale"] = antigravityFailureState{failures: 3, lastFailure: now.Add(-antigravityRetentionWindow - time.Second)}
	antigravityCapabilityMu.Unlock()
	svc := &Service{cfg: &config.Config{}}
	svc.fetchAntigravityModelCapabilityHintsForAuth(t.Context(), antigravityTestAuth("retention", server.URL))

	antigravityCapabilityMu.RLock()
	defer antigravityCapabilityMu.RUnlock()
	_, recentCatalog := antigravityCapabilityCache["recent"]
	_, staleCatalog := antigravityCapabilityCache["stale"]
	_, recentFailure := antigravityAuthFailureCache["recent"]
	_, staleFailure := antigravityAuthFailureCache["stale"]
	if !recentCatalog || !recentFailure || staleCatalog || staleFailure {
		t.Fatalf("recent catalog=%v failure=%v, stale catalog=%v failure=%v", recentCatalog, recentFailure, staleCatalog, staleFailure)
	}
}
