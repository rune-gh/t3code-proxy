package executor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/registry"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	sdktranslator "github.com/rune-oai/t3code-proxy/sdk/translator"
)

func TestCodexHTTPQuotaEventsReachCredentialWithoutHeaderPassthrough(t *testing.T) {
	for _, mode := range []string{"buffered", "stream", "bootstrap-stream"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("X-Codex-Turn-State", "opaque-continuation")
				for _, event := range []string{
					codexCreatedEvent,
					`{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":42,"window_minutes":300,"reset_at":1893456000}},"metered_limit_name":"codex","headers":{"X-Codex-Turn-State":"opaque-event"}}`,
					codexCompletedEventBody,
				} {
					_, _ = fmt.Fprint(w, "data: "+event+"\n\n")
				}
			}))
			defer server.Close()
			cfg := codexBufferingConfig(mode == "bootstrap-stream")
			cfg.PassthroughHeaders = false
			cfg.RequestLog = false
			manager := cliproxyauth.NewManager(nil, nil, nil)
			manager.SetConfig(cfg)
			manager.RegisterExecutor(NewCodexExecutor(cfg))
			auth := codexAPIKeyTestAuth(server.URL)
			auth.ID = "http-quota-" + mode
			auth.Status = cliproxyauth.StatusActive
			const model = "gpt-5.6-terra"
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			ctx := context.Background()
			if _, err := manager.Register(ctx, auth); err != nil {
				t.Fatal(err)
			}
			req := cliproxyexecutor.Request{Model: model, Payload: []byte(`{"model":"gpt-5.6-terra","input":"hello"}`)}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response"), Stream: mode != "buffered"}
			if opts.Stream {
				result, err := manager.ExecuteStream(ctx, []string{"codex"}, req, opts)
				if err != nil {
					t.Fatal(err)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatal(chunk.Err)
					}
				}
			} else if _, err := manager.Execute(ctx, []string{"codex"}, req, opts); err != nil {
				t.Fatal(err)
			}
			updated, ok := manager.GetByID(auth.ID)
			if !ok {
				t.Fatal("selected credential missing")
			}
			if updated.Quota.Signals["X-Codex-Primary-Used-Percent"] != "42" || updated.Quota.Signals["X-Codex-Active-Limit"] != "codex" {
				t.Fatalf("SSE quota event did not reach selected credential: %+v", updated.Quota.Signals)
			}
			if _, exists := updated.Quota.Signals["X-Codex-Turn-State"]; exists {
				t.Fatal("opaque continuation state reached quota diagnostics")
			}
		})
	}
}
