package cliproxy

import (
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	"github.com/rune-oai/t3code-proxy/sdk/config"
)

func newAntigravityWakeService(t *testing.T, accounts int) *Service {
	t.Helper()
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	for i := range accounts {
		if _, errRegister := svc.coreManager.Register(t.Context(), antigravityTestAuth(fmt.Sprintf("wake-%d", i), "https://wake.invalid")); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	svc.antigravityModelRefreshWake()
	return svc
}

func setAntigravityRetry(t *testing.T, svc *Service, id string, at time.Time) {
	t.Helper()
	auth, found := svc.coreManager.GetByID(id)
	if !found {
		t.Fatalf("no account %s", id)
	}
	failureKey := svc.antigravityCapabilityKey(auth) + fmt.Sprintf("/%x", sha256.Sum256([]byte("token-"+id)))
	antigravityCapabilityMu.Lock()
	defer antigravityCapabilityMu.Unlock()
	antigravityAuthFailureCache[failureKey] = antigravityFailureState{failures: 1, nextRetry: at}
}

func TestAntigravityWakeCoversTheAccountsThatChanged(t *testing.T) {
	for _, tt := range []struct {
		name    string
		changed []string
		retry   bool
	}{
		{name: "the failed account", changed: []string{"wake-1"}, retry: true},
		{name: "several accounts before the loop runs", changed: []string{"wake-1", "wake-0"}, retry: true},
		{name: "every account", changed: []string{""}, retry: true},
		{name: "another account", changed: []string{"wake-0"}},
		{name: "a removed account", changed: []string{"wake-gone"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resetAntigravityCapabilityCache()
			t.Cleanup(resetAntigravityCapabilityCache)
			svc := newAntigravityWakeService(t, 3)
			schedule := svc.newAntigravityRefreshSchedule()
			setAntigravityRetry(t, svc, "wake-1", antigravityNowFunc().Add(10*time.Second))
			for _, id := range tt.changed {
				svc.signalAntigravityModelRefresh(id)
			}
			schedule.wake()
			if delay := schedule.delay(); (delay <= 10*time.Second) != tt.retry {
				t.Fatalf("delay = %v, retry due within 10s = %t", delay, tt.retry)
			}
		})
	}
}

// While the hub starts, every account wakes the refresh loop. When Google cannot
// be reached, every Antigravity account also retries at a time of its own.
// Neither may copy the pool. Allocations count the copies.
func TestAntigravityWakesAndRetriesDoNotCopyThePool(t *testing.T) {
	perAccount := func(accounts int) (wake, retry float64) {
		resetAntigravityCapabilityCache()
		t.Cleanup(resetAntigravityCapabilityCache)
		svc := newAntigravityWakeService(t, accounts)
		schedule := svc.newAntigravityRefreshSchedule()
		setAntigravityRetry(t, svc, "wake-0", antigravityNowFunc().Add(30*time.Second))
		wake = testing.AllocsPerRun(20, func() {
			svc.signalAntigravityModelRefresh("wake-0")
			schedule.wake()
			schedule.delay()
		})
		retry = testing.AllocsPerRun(20, func() {
			schedule.deadlines["wake-0"] = antigravityNowFunc()
			schedule.refresh(t.Context())
			schedule.delay()
		})
		return wake, retry
	}
	smallWake, smallRetry := perAccount(5)
	largeWake, largeRetry := perAccount(500)
	if largeWake > smallWake+5 || largeRetry > smallRetry+5 {
		t.Fatalf("allocations with 5 and 500 accounts: wake %.0f and %.0f, retry %.0f and %.0f, want no growth", smallWake, largeWake, smallRetry, largeRetry)
	}
}

func TestAntigravityWakeKeepsARetryThatIsAlreadyDue(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	svc := newAntigravityWakeService(t, 1)
	schedule := svc.newAntigravityRefreshSchedule()
	schedule.deadlines["wake-0"] = antigravityNowFunc().Add(-time.Second)
	svc.signalAntigravityModelRefresh("wake-0")
	schedule.wake()
	if delay := schedule.delay(); delay != 0 {
		t.Fatalf("a wake postponed a due retry by %v", delay)
	}
}

func TestAntigravityScanWithoutAManagerWaitsForTheNextOne(t *testing.T) {
	schedule := (&Service{cfg: &config.Config{}}).newAntigravityRefreshSchedule()
	schedule.nextScan = antigravityNowFunc()
	schedule.refresh(t.Context())
	if delay := schedule.delay(); delay <= 0 {
		t.Fatalf("delay = %v, the refresh loop would spin", delay)
	}
}
