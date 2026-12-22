package auth

import (
	"context"
	"testing"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/config"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
)

func TestAccountOrderNewSessionsAndFallback(t *testing.T) {
	setPlanRouting(t, nil, nil)
	now := time.Now()
	first := resetAuth("order-early", "codex", now.Add(24*time.Hour))
	second := resetAuth("order-later", "codex", now.Add(48*time.Hour))
	first.EnsureIndex()
	second.EnsureIndex()
	forgetReadings(t, first.ID, second.ID)
	s := NewSessionAffinitySelectorWithConfig(SessionAffinityConfig{Fallback: &SoonestResetFirstSelector{}, TTL: time.Hour})
	t.Cleanup(s.Stop)
	pick := func(session string, want *Auth) {
		t.Helper()
		opts := cliproxyexecutor.Options{Headers: map[string][]string{"X-Session-Id": {session}}}
		got, err := s.Pick(context.Background(), "mixed", "gpt-6.3-astra", opts, []*Auth{first, second})
		if err != nil || got == nil || got.ID != want.ID {
			t.Fatalf("%s: got %v (%v), want %s", session, got, err, want.ID)
		}
	}
	pick("bound", first)
	cfg := &config.Config{}
	cfg.Routing.AccountOrder = map[string][]string{"codex": {"removed", second.Index, first.Index}}
	applyPlanRoutingConfig(cfg)
	pick("manual", second)
	pick("bound", first)
	second.Disabled = true
	pick("disabled", first)
	second.Disabled = false
	ObserveShortWindowUsage(second.ID, now.Add(-time.Minute), 99, now.Add(time.Hour))
	pick("reserve", second)
	ObserveShortWindowUsage(second.ID, now, 100, now.Add(time.Hour))
	pick("spent", first)
	ForgetShortWindowUsage(second.ID)
	applyPlanRoutingConfig(nil)
	pick("default", first)
	pick("manual", second)
}
