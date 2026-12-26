package api

import (
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/config"
)

// A client connection keeps its account. Session affinity already does that; without it, using a
// websocket by default would change which account gets a request.
func TestCodexDefaultWebsocketNeedsSessionAffinity(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*config.Config)
		want   bool
	}{
		"no affinity": {func(*config.Config) {}, false},
		"affinity":    {func(c *config.Config) { c.Routing.SessionAffinity = true }, true},
		"Home":        {func(c *config.Config) { c.Routing.SessionAffinity, c.Home.Enabled = true, true }, false},
		"steering":    {func(c *config.Config) { c.Routing.SessionAffinity, c.Codex.ResponseSteering = true, true }, false},
	} {
		cfg := &config.Config{}
		tc.change(cfg)
		if got := effectiveSDKConfig(cfg).CodexDefaultWebsocket; got != tc.want {
			t.Errorf("%s: CodexDefaultWebsocket = %v, want %v", name, got, tc.want)
		}
	}
}
