package cliproxy

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	"github.com/rune-oai/t3code-proxy/sdk/config"
)

func startAntigravityRefreshLoop(t *testing.T, svc *Service) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); svc.runAntigravityModelRefresh(ctx) }()
	synctest.Wait()
	return func() {
		cancel()
		<-done
		svc.WaitAntigravityProbes()
		synctest.Wait()
	}
}

// advance moves the bubble's synthetic clock and lets the loop react.
func advance(d time.Duration) {
	<-time.After(d)
	synctest.Wait()
}

// Every look copies the whole pool, and every account of a starting hub sends
// wakes, so looks must not keep pace with them.
func TestAntigravityWakesShareOneLookPerSecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetAntigravityCapabilityCache()
		defer resetAntigravityCapabilityCache()
		var looks atomic.Int32
		antigravityNowFunc = func() time.Time { looks.Add(1); return time.Now() }
		defer func() { antigravityNowFunc = time.Now }()
		svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
		stop := startAntigravityRefreshLoop(t, svc)
		defer stop()

		looks.Store(0)
		const wakes = 5000
		for range wakes {
			svc.signalAntigravityModelRefresh()
			advance(time.Millisecond)
		}
		// A look reads the clock twice, once for the delay and once for its deadline.
		if got := looks.Load(); got > 2*6 {
			t.Fatalf("%d wakes in 5s read the clock %d times, want at most 2 per second", wakes, got)
		}
	})
}

func TestAntigravityWakeDuringThePauseIsNotLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetAntigravityCapabilityCache()
		defer resetAntigravityCapabilityCache()
		var reads atomic.Int32
		transport := http.DefaultTransport
		http.DefaultTransport = antigravityReviewTransport(func(r *http.Request) (*http.Response, error) {
			reads.Add(1)
			return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		})
		defer func() { http.DefaultTransport = transport }()
		svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
		stop := startAntigravityRefreshLoop(t, svc)
		defer stop()

		svc.signalAntigravityModelRefresh()
		synctest.Wait() // The loop has looked and is now pausing.
		auth, errRegister := svc.coreManager.Register(t.Context(), antigravityTestAuth("pause-retry", "https://pause.invalid"))
		if errRegister != nil {
			t.Fatal(errRegister)
		}
		defer GlobalModelRegistry().UnregisterClient(auth.ID)
		antigravityCapabilityMu.Lock()
		antigravityCapabilityCache[svc.antigravityCapabilityKey(auth)] = antigravityCapabilityCacheEntry{expiresAt: time.Now().Add(5 * time.Second)}
		antigravityCapabilityMu.Unlock()
		svc.signalAntigravityModelRefresh()

		advance(4 * time.Second)
		if got := reads.Load(); got != 0 {
			t.Fatalf("model list read %d times before it was due", got)
		}
		advance(2 * time.Second)
		if got := reads.Load(); got != 1 {
			t.Fatalf("model list read %d times by one second after it was due, want 1", got)
		}
	})
}
