package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/runtime/executor/helps"
	_ "github.com/rune-oai/t3code-proxy/internal/translator"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	sdktranslator "github.com/rune-oai/t3code-proxy/sdk/translator"
)

// TestCodexPayloadRulesRunOnceAndLastOnEveryPath pins the executor invariant from AGENTS.md:
// on every Codex request path, user payload rules are evaluated exactly once and nothing
// after them rewrites a configured field. Add a case here when you add a request path.
// Not parallel: it reads the package-global payload evaluation counter.
func TestCodexPayloadRulesRunOnceAndLastOnEveryPath(t *testing.T) {
	const marker = "payload-rule-marker"
	completed := `{"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","model":"gpt-5.6-sol","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hi"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`
	cases := []struct {
		name      string
		websocket bool
		stream    bool
		httpOnly  bool
		alt       string
	}{
		{name: "http"},
		{name: "http stream", stream: true},
		{name: "http compact", alt: "responses/compact"},
		{name: "websocket", websocket: true},
		{name: "websocket stream", websocket: true, stream: true},
		{name: "downstream websocket over HTTP", stream: true, httpOnly: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bodies := make(chan []byte, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.websocket {
					upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
					conn, errUpgrade := upgrader.Upgrade(w, r, nil)
					if errUpgrade != nil {
						return
					}
					defer func() { _ = conn.Close() }()
					_, body, errRead := conn.ReadMessage()
					if errRead != nil {
						return
					}
					bodies <- body
					_ = conn.WriteMessage(websocket.TextMessage, []byte(completed))
					return
				}
				body, _ := io.ReadAll(r.Body)
				bodies <- body
				if tc.alt != "" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"resp_1","object":"response.compaction","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: "+completed+"\n\n")
			}))
			t.Cleanup(server.Close)

			// No protocol: compaction matches rules as "openai-response", the other paths as "codex".
			rule := []config.PayloadModelRule{{Name: "gpt-5.6-sol"}}
			cfg := &config.Config{Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{Models: rule, Params: map[string]any{"prompt_cache_key": marker}}},
			}}
			var exec cliproxyauth.ProviderExecutor = NewCodexExecutor(cfg)
			if tc.websocket {
				exec = NewCodexWebsocketsExecutor(cfg)
			}
			ctx := context.Background()
			if tc.httpOnly {
				exec = NewCodexAutoExecutor(cfg)
				ctx = cliproxyexecutor.WithUpstreamHTTPOnly(cliproxyexecutor.WithDownstreamWebsocket(ctx))
			}
			auth := &cliproxyauth.Auth{
				ID:         "codex-payload-every-path",
				Provider:   "codex",
				Attributes: map[string]string{"base_url": server.URL},
				Metadata:   map[string]any{"type": "codex", "access_token": "oauth-token", "account_id": "acct", "websockets": tc.httpOnly},
			}
			payload := `{"model":"gpt-5.6-sol","prompt_cache_key":"client-key","input":"Hi"}`
			if tc.alt != "" {
				payload = `{"model":"gpt-5.6-sol","prompt_cache_key":"client-key","input":[{"type":"message","role":"user","content":"history"},{"type":"compaction_trigger"}]}`
			}
			req := cliproxyexecutor.Request{Model: "gpt-5.6-sol", Payload: []byte(payload)}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: tc.stream, Alt: tc.alt}

			before := helps.PayloadConfigEvaluationCount()
			if tc.stream {
				result, errStream := exec.ExecuteStream(ctx, auth, req, opts)
				if errStream != nil {
					t.Fatalf("ExecuteStream: %v", errStream)
				}
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk: %v", chunk.Err)
					}
				}
			} else if _, errExecute := exec.Execute(context.Background(), auth, req, opts); errExecute != nil {
				t.Fatalf("Execute: %v", errExecute)
			}
			if got := helps.PayloadConfigEvaluationCount() - before; got != 1 {
				t.Fatalf("payload rules evaluated %d times, want exactly 1", got)
			}
			body := <-bodies
			if got := ojson.GetBytes(body, "prompt_cache_key").String(); got != marker {
				t.Fatalf("upstream prompt_cache_key = %q, want the payload rule value %q; body=%s", got, marker, body)
			}
		})
	}
}

// The delta transport sends the already finished HTTP body, so its messages carry the configured
// fields too, and a rule that rewrites the conversation is never undone by a delta.
// Not parallel: it reads the package-global payload evaluation counter.
func TestCodexPayloadRulesRunOnceAndLastOnDeltaPath(t *testing.T) {
	const marker = "payload-rule-marker"
	p := newDeltaProvider(t)
	rule := []config.PayloadModelRule{{Name: "gpt-5.6-sol"}}
	c := newDeltaClient(t, &config.Config{Payload: config.PayloadConfig{
		Override: []config.PayloadRule{{Models: rule, Params: map[string]any{"prompt_cache_key": marker}}},
	}})
	for i, want := range []struct {
		transport string
		delta     bool
	}{{"http", false}, {"ws", false}, {"ws", true}} {
		before := helps.PayloadConfigEvaluationCount()
		c.turn(p, want.transport, want.delta)
		c.waitSettled()
		if got := helps.PayloadConfigEvaluationCount() - before; got != 1 {
			t.Fatalf("turn %d: payload rules evaluated %d times, want exactly 1", i+1, got)
		}
		if got := p.snapshot()[i].body["prompt_cache_key"]; got != marker {
			t.Fatalf("turn %d: upstream prompt_cache_key = %v, want the payload rule value %q", i+1, got, marker)
		}
	}
}
