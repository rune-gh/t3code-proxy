package cliproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/constant"
	"github.com/rune-oai/t3code-proxy/internal/pluginhost"
	"github.com/rune-oai/t3code-proxy/internal/watcher"
	sdkAuth "github.com/rune-oai/t3code-proxy/sdk/auth"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	"github.com/rune-oai/t3code-proxy/sdk/config"
	sdktranslator "github.com/rune-oai/t3code-proxy/sdk/translator"
)

// Accounts are added in a batch, so each provider also covers a second account
// that finds the executor already bound, and a disabled one.
func TestEveryProviderFollowsAccountsAndConfig(t *testing.T) {
	compat := map[string]string{"compat_name": "wire", "provider_key": "wire", "base_url": "http://upstream.invalid/v1"}
	for _, tt := range []struct {
		provider, executor string
		attributes         map[string]string
	}{
		{provider: "codex", executor: "codex"},
		{provider: "claude", executor: "claude"},
		{provider: constant.Gemini, executor: constant.Gemini},
		{provider: constant.GeminiInteractions, executor: constant.GeminiInteractions},
		{provider: "vertex", executor: "vertex"},
		{provider: "antigravity", executor: "antigravity"},
		{provider: "kimi", executor: "kimi"},
		{provider: "xai", executor: "xai"},
		{provider: "devin", executor: "devin"},
		{provider: "meta", executor: "meta"},
		{provider: "openai-compatibility", executor: "openai-compatible-wire", attributes: compat},
	} {
		t.Run(tt.provider, func(t *testing.T) {
			ctx := context.Background()
			proxy := func() (string, *atomic.Int32) {
				var requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					// Adding an account may also read its model list in the background.
					if r.URL.Path == "/probe" {
						requests.Add(1)
					}
				}))
				t.Cleanup(server.Close)
				return server.URL, &requests
			}
			oldURL, oldRequests := proxy()
			newURL, newRequests := proxy()
			service := &Service{
				cfg:         &config.Config{SDKConfig: config.SDKConfig{ProxyURL: oldURL}},
				coreManager: coreauth.NewManager(nil, nil, nil),
				pluginHost:  pluginhost.New(),
			}
			t.Cleanup(func() {
				sdkAuth.RegisterPluginAuthParser(nil)
				sdktranslator.SetPluginHooks(nil)
			})
			account := func(suffix string) *coreauth.Auth {
				attributes := map[string]string{"api_key": "key-" + suffix}
				for key, value := range tt.attributes {
					attributes[key] = value
				}
				return &coreauth.Auth{
					ID: "follow-" + tt.provider + "-" + suffix, Provider: tt.provider, Status: coreauth.StatusActive, Attributes: attributes,
					Metadata: map[string]any{"access_token": "token-" + suffix, "expired": "2999-01-01T00:00:00Z"},
				}
			}
			add := func(auth *coreauth.Auth) {
				t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })
				service.handleAuthUpdate(ctx, watcher.AuthUpdate{Action: watcher.AuthUpdateActionAdd, ID: auth.ID, Auth: auth})
			}
			send := func() {
				t.Helper()
				executor, found := service.coreManager.Executor(tt.executor)
				if !found {
					t.Fatalf("no %s executor", tt.executor)
				}
				req, errRequest := http.NewRequest(http.MethodGet, "http://upstream.invalid/probe", nil)
				if errRequest != nil {
					t.Fatal(errRequest)
				}
				resp, errSend := executor.HttpRequest(ctx, account("a"), req)
				if errSend != nil {
					t.Fatal(errSend)
				}
				if errClose := resp.Body.Close(); errClose != nil {
					t.Fatal(errClose)
				}
			}

			if _, found := service.coreManager.Executor(tt.executor); found {
				t.Fatal("executor bound before its first account")
			}
			add(account("a"))
			add(account("b"))
			disabled := account("c")
			disabled.Disabled, disabled.Status = true, coreauth.StatusDisabled
			add(disabled)
			send()
			if oldRequests.Load() != 1 || newRequests.Load() != 0 {
				t.Fatalf("before the change: old proxy %d requests, new proxy %d", oldRequests.Load(), newRequests.Load())
			}

			service.applyWatcherConfigUpdate(&config.Config{SDKConfig: config.SDKConfig{ProxyURL: newURL}})
			send()
			if oldRequests.Load() != 1 || newRequests.Load() != 1 {
				t.Fatalf("after the change: old proxy %d requests, new proxy %d", oldRequests.Load(), newRequests.Load())
			}

			service.coreManager.UnregisterExecutor(tt.executor)
			add(account("d"))
			send()
			if newRequests.Load() != 2 {
				t.Fatal("an account added after the executor was removed did not bring it back")
			}
		})
	}
}

// AI Studio reaches its accounts over the WebSocket gateway, not through a proxy.
func TestAIStudioExecutorIsReboundAfterConfigChange(t *testing.T) {
	service := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil), pluginHost: pluginhost.New()}
	t.Cleanup(func() {
		sdkAuth.RegisterPluginAuthParser(nil)
		sdktranslator.SetPluginHooks(nil)
		GlobalModelRegistry().UnregisterClient("follow-aistudio")
	})
	service.ensureWebsocketGateway()
	auth := &coreauth.Auth{ID: "follow-aistudio", Provider: "aistudio", Status: coreauth.StatusActive}
	service.handleAuthUpdate(context.Background(), watcher.AuthUpdate{Action: watcher.AuthUpdateActionAdd, ID: auth.ID, Auth: auth})
	before, found := service.coreManager.Executor("aistudio")
	if !found {
		t.Fatal("no aistudio executor")
	}
	service.applyWatcherConfigUpdate(&config.Config{})
	if after, stillFound := service.coreManager.Executor("aistudio"); !stillFound || after == before {
		t.Fatal("aistudio kept the executor of the old config")
	}
}
