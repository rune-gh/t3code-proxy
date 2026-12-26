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
		"rule about another field": {func(c *config.Config) {
			c.Routing.SessionAffinity = true
			c.Payload.Override = []config.PayloadRule{{Params: map[string]any{"reasoning.effort": "high", "input_format": "x"}}}
		}, true},
		"rule that edits input": {func(c *config.Config) {
			c.Routing.SessionAffinity = true
			c.Payload.Filter = []config.PayloadFilterRule{{Params: []string{"store", "input.#(type==\"reasoning\")#"}}}
		}, false},
		"rule that tests input": {func(c *config.Config) {
			c.Routing.SessionAffinity = true
			c.Payload.Default = []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gpt-*", NotMatch: []map[string]any{{"input.0.role": "developer"}}}},
				Params: map[string]any{"store": false},
			}}
		}, false},
		"modifier": {func(c *config.Config) {
			c.Routing.SessionAffinity = true
			c.Payload.OverrideRaw = []config.PayloadRule{{Params: map[string]any{"@this.input": "[]"}}}
		}, false},
	} {
		cfg := &config.Config{}
		tc.change(cfg)
		if got := effectiveSDKConfig(cfg).CodexDefaultWebsocket; got != tc.want {
			t.Errorf("%s: CodexDefaultWebsocket = %v, want %v", name, got, tc.want)
		}
	}
}
