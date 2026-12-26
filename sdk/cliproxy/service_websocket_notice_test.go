package cliproxy

import (
	"context"
	"strings"
	"testing"

	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	"github.com/rune-oai/t3code-proxy/sdk/config"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func TestNoticeWhenOnlyAffinityKeepsCodexOffWebsockets(t *testing.T) {
	previousHooks := log.StandardLogger().Hooks
	hook := logtest.NewLocal(log.StandardLogger())
	t.Cleanup(func() { log.StandardLogger().ReplaceHooks(previousHooks) })
	notices := func() (n int) {
		for _, entry := range hook.AllEntries() {
			if strings.HasPrefix(entry.Message, "routing.session-affinity is off") {
				n++
			}
		}
		hook.Reset()
		return n
	}
	login := map[string]any{"type": "codex", "access_token": "token"}
	affinity := func(c *config.Config) { c.Routing.SessionAffinity = true }
	for name, tc := range map[string]struct {
		change   func(*config.Config)
		metadata map[string]any
		want     int
	}{
		"ChatGPT login, no affinity": {metadata: login, want: 1},
		"affinity on":                {change: affinity, metadata: login},
		"set to false":               {metadata: map[string]any{"type": "codex", "access_token": "token", "websockets": false}},
		"set to true":                {metadata: map[string]any{"type": "codex", "access_token": "token", "websockets": true}},
		// Here affinity would change nothing.
		"response steering": {change: func(c *config.Config) { c.Codex.ResponseSteering = true }, metadata: login},
		"Home":              {change: func(c *config.Config) { c.Home.Enabled = true }, metadata: login},
		"rule about input": {change: func(c *config.Config) {
			c.Payload.Override = []config.PayloadRule{{Params: map[string]any{"input.0.role": "user"}}}
		}, metadata: login},
		"no ChatGPT login": {},
	} {
		manager := coreauth.NewManager(nil, nil, nil)
		if tc.metadata != nil {
			if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{ID: "notice", Provider: "codex", Metadata: tc.metadata}); errRegister != nil {
				t.Fatal(errRegister)
			}
		}
		cfg := &config.Config{}
		if tc.change != nil {
			tc.change(cfg)
		}
		service := &Service{coreManager: manager}
		hook.Reset()
		service.noticeCodexWebsocketsOff(cfg)
		if got := notices(); got != tc.want {
			t.Errorf("%s: %d notices, want %d", name, got, tc.want)
		}
		if tc.want == 0 {
			continue
		}
		service.noticeCodexWebsocketsOff(cfg)
		if got := notices(); got != 0 {
			t.Errorf("%s: a refreshed login file repeated the notice", name)
		}
		on := *cfg
		affinity(&on)
		service.noticeCodexWebsocketsOff(&on)
		service.noticeCodexWebsocketsOff(cfg)
		if got := notices(); got != 1 {
			t.Errorf("%s: %d notices after affinity was turned off again, want 1", name, got)
		}
	}
}
