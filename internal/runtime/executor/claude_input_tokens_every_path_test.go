package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/runtime/executor/helps"
	_ "github.com/rune-oai/t3code-proxy/internal/translator"
	"github.com/rune-oai/t3code-proxy/internal/wsrelay"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	sdktranslator "github.com/rune-oai/t3code-proxy/sdk/translator"
)

const (
	claudeCountResponsesStream = `data: {"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","model":"m","output":[]}}

data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"Hi"}

data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","model":"m","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"Hi"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}

`
	claudeCountChatStream = `data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Hi"},"finish_reason":null}]}

data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`
	claudeCountGeminiEvent        = `{"candidates":[{"content":{"role":"model","parts":[{"text":"Hi"}]},"finishReason":"STOP"}],"modelVersion":"m"}`
	claudeCountInteractionsStream = `data: {"event_type":"interaction.created","interaction":{"id":"i1","model":"m"}}

data: {"event_type":"step.start","index":0,"step":{"type":"model_output"}}

data: {"event_type":"step.delta","index":0,"delta":{"type":"text","text":"Hi"}}

data: {"event_type":"step.stop","index":0}

data: {"event_type":"interaction.completed","interaction":{"id":"i1","model":"m","status":"completed"}}

`
)

// claudeCountPayload is a Claude request large enough for its count to overlap translation.
func claudeCountPayload(model, name string) []byte {
	var messages strings.Builder
	for i := range 60 {
		fmt.Fprintf(&messages, `{"role":"user","content":[{"type":"text","text":"%s question %d: \"why\"?\n// 你好 %s"}]},`, name, i, strings.Repeat("some code here; ", 40))
		fmt.Fprintf(&messages, `{"role":"assistant","content":[{"type":"text","text":"Reading %d."},{"type":"tool_use","id":"toolu_%d","name":"Read","input":{"path":"/src/%d.go"}}]},`, i, i, i)
		fmt.Fprintf(&messages, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_%d","content":"/src/%d.go: %s"}]},`, i, i, strings.Repeat("return nil\\n", 40))
	}
	return fmt.Appendf(nil, `{"model":%q,"max_tokens":1024,"stream":true,"system":[{"type":"text","text":"You are %s."}],"messages":[%s{"role":"user","content":"Go on."}],"tools":[{"name":"Read","description":"Reads a file.","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]}`, model, name, messages.String())
}

// TestClaudeInputTokensOnEveryPath runs a Claude client over every stream path that counts input
// tokens locally. The first attempt fails and a second one follows, as in credential failover.
// The count reads the request while it is translated and sent, so run this with -race too.
func TestClaudeInputTokensOnEveryPath(t *testing.T) {
	cfg := &config.Config{}
	attributes := func(url string) map[string]string {
		return map[string]string{"base_url": url, "api_key": "test-key", "websockets": "true"}
	}
	token := map[string]any{"access_token": "test-token", "account_id": "acct", "project_id": "project-1", "expired": time.Now().Add(24 * time.Hour).Format(time.RFC3339)}
	cases := []struct {
		name, provider, model, stream string
		exec                          cliproxyauth.ProviderExecutor
		metadata                      map[string]any
	}{
		{name: "codex", provider: "codex", model: "gpt-5.6-sol", stream: claudeCountResponsesStream, exec: NewCodexExecutor(cfg)},
		{name: "codex websocket", provider: "codex", model: "gpt-5.6-sol", stream: claudeCountResponsesStream, exec: NewCodexWebsocketsExecutor(cfg)},
		{name: "openai compat", provider: "compat", model: "m", stream: claudeCountChatStream, exec: NewOpenAICompatExecutor("compat", cfg)},
		{name: "gemini", provider: "gemini", model: "gemini-3.7-flash", stream: "data: " + claudeCountGeminiEvent + "\n\n", exec: NewGeminiExecutor(cfg)},
		{name: "gemini interactions", provider: "gemini-interactions", model: "gemini-3.7-flash", stream: claudeCountInteractionsStream, exec: NewGeminiExecutor(cfg)},
		{name: "vertex", provider: "vertex", model: "gemini-3.7-flash", stream: "data: " + claudeCountGeminiEvent + "\n\n", exec: NewGeminiVertexExecutor(cfg)},
		{name: "antigravity", provider: "antigravity", model: "gemini-3.7-flash", stream: `data: {"response":` + claudeCountGeminiEvent + "}\n\n", exec: NewAntigravityExecutor(cfg), metadata: token},
		{name: "aistudio", provider: "aistudio", model: "gemini-3.7-flash", stream: "data: " + claudeCountGeminiEvent + "\n\n"},
		{name: "meta", provider: "meta", model: "muse-wonder-1.0", stream: claudeCountResponsesStream, exec: NewMetaExecutor(cfg)},
		{name: "xai", provider: "xai", model: "grok-4.5", stream: claudeCountResponsesStream, exec: NewXAIExecutor(cfg)},
		{name: "xai websocket", provider: "xai", model: "grok-4.5", stream: claudeCountResponsesStream, exec: NewXAIWebsocketsExecutor(cfg)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth := &cliproxyauth.Auth{ID: "claude-count-" + tc.name, Provider: tc.provider, Metadata: tc.metadata}
			exec := tc.exec
			if exec == nil {
				exec = newClaudeCountRelayExecutor(t, cfg, auth.ID, tc.stream)
			} else {
				server := newClaudeCountUpstream(t, tc.stream)
				auth.Attributes = attributes(server.URL)
			}
			payload := claudeCountPayload(tc.model, tc.name)
			sent := bytes.Clone(payload)
			req := cliproxyexecutor.Request{Model: tc.model, Payload: payload}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: payload, Stream: true}

			if _, errFirst := exec.ExecuteStream(context.Background(), auth, req, opts); errFirst == nil {
				t.Fatal("first attempt succeeded, want the upstream error")
			}
			result, errStream := exec.ExecuteStream(context.Background(), auth, req, opts)
			if errStream != nil {
				t.Fatalf("second attempt: %v", errStream)
			}
			var out bytes.Buffer
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatalf("stream chunk: %v", chunk.Err)
				}
				out.Write(chunk.Payload)
			}

			want, errCount := helps.CountClaudeInputTokens(context.Background(), sent)
			if errCount != nil || want == 0 {
				t.Fatalf("CountClaudeInputTokens() = %d, %v", want, errCount)
			}
			if got := claudeMessageStartInputTokens(out.String()); got != want {
				t.Errorf("message_start input_tokens = %d, want %d; output=%.600s", got, want, out.String())
			}
			if !bytes.Equal(payload, sent) {
				t.Error("the client request changed while it was in use")
			}
		})
	}
}

func claudeMessageStartInputTokens(sse string) int64 {
	for line := range strings.Lines(sse) {
		data, ok := strings.CutPrefix(line, "data:")
		if ok && ojson.Get(data, "type").String() == "message_start" {
			return ojson.Get(data, "message.usage.input_tokens").Int()
		}
	}
	return -1
}

// newClaudeCountUpstream rejects the first request and answers later ones with stream, over
// HTTP or as WebSocket messages.
func newClaudeCountUpstream(t *testing.T, stream string) *httptest.Server {
	t.Helper()
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			http.Error(w, `{"error":{"message":"try another account"}}`, http.StatusForbidden)
			return
		}
		if websocket.IsWebSocketUpgrade(r) {
			upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
			conn, errUpgrade := upgrader.Upgrade(w, r, nil)
			if errUpgrade != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			if _, _, errRead := conn.ReadMessage(); errRead != nil {
				return
			}
			for line := range strings.Lines(stream) {
				if data, ok := strings.CutPrefix(line, "data: "); ok {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(strings.TrimSpace(data)))
				}
			}
			_, _, _ = conn.ReadMessage() // Hold the socket until the client closes it.
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, stream)
	}))
	t.Cleanup(server.Close)
	return server
}

// newClaudeCountRelayExecutor is newClaudeCountUpstream for the AI Studio WebSocket relay.
func newClaudeCountRelayExecutor(t *testing.T, cfg *config.Config, authID, stream string) *AIStudioExecutor {
	t.Helper()
	connected := make(chan struct{})
	relay := wsrelay.NewManager(wsrelay.Options{
		ProviderFactory: func(*http.Request) (string, error) { return authID, nil },
		OnConnected:     func(string) { close(connected) },
	})
	server := httptest.NewServer(relay.Handler())
	t.Cleanup(server.Close)
	t.Cleanup(func() { _ = relay.Stop(context.Background()) })
	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+relay.Path(), nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	t.Cleanup(func() { _ = conn.Close() })
	<-connected
	go func() {
		for _, status := range []int{http.StatusForbidden, http.StatusOK} {
			var msg wsrelay.Message
			if errRead := conn.ReadJSON(&msg); errRead != nil {
				return
			}
			_ = conn.WriteJSON(wsrelay.Message{ID: msg.ID, Type: wsrelay.MessageTypeStreamStart, Payload: map[string]any{"status": status}})
			if status == http.StatusOK {
				_ = conn.WriteJSON(wsrelay.Message{ID: msg.ID, Type: wsrelay.MessageTypeStreamChunk, Payload: map[string]any{"data": stream}})
			}
			_ = conn.WriteJSON(wsrelay.Message{ID: msg.ID, Type: wsrelay.MessageTypeStreamEnd})
		}
	}()
	return NewAIStudioExecutor(cfg, "aistudio", relay)
}
