package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/registry"
	runtimeexecutor "github.com/rune-oai/t3code-proxy/internal/runtime/executor"
	"github.com/rune-oai/t3code-proxy/sdk/api/handlers"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

// A login with websockets: true whose upstream refuses, drops or stalls the handshake must behave
// like an HTTP login: no error reaches the client, the prewarm runs no generation, every turn
// carries the full input, and the account is not blamed.
func TestResponsesWebsocketFailedUpstreamHandshakeUsesHTTP(t *testing.T) {
	hang := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	drop := func(w http.ResponseWriter, _ *http.Request) {
		conn, _, errHijack := http.NewResponseController(w).Hijack()
		if errHijack == nil {
			_ = conn.Close()
		}
	}
	mute := func(w http.ResponseWriter, r *http.Request) {
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade == nil {
			defer func() { _ = conn.Close() }()
			<-r.Context().Done() // accepts the bytes, reads and answers nothing
		}
	}
	refuse := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no websocket here", status) }
	}
	for name, handshake := range map[string]http.HandlerFunc{
		"401": refuse(401), "403": refuse(403), "404": refuse(404), "426": refuse(426), "429": refuse(429), "500": refuse(500),
		"dropped": drop, "stalled": hang, "mute": mute,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testFailedUpstreamHandshakeUsesHTTP(t, handshake)
		})
	}
}

func testFailedUpstreamHandshakeUsesHTTP(t *testing.T, handshake http.HandlerFunc) {
	var handshakes atomic.Int32
	bodies := make(chan []byte, 8)
	stop, cancel := context.WithCancel(context.Background())
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if websocket.IsWebSocketUpgrade(r) {
			handshakes.Add(1)
			handshake(w, r.WithContext(stop))
			return
		}
		body, _ := io.ReadAll(r.Body)
		bodies <- body
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp-http","status":"completed","output":[{"type":"function_call","id":"fc-1","call_id":"call-1","name":"shell","arguments":"{}"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`+"\n\n")
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(cancel)

	cfg := &config.Config{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
	authID, model := "unavailable-"+strings.ReplaceAll(t.Name(), "/", "-"), "unavailable-model-"+strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-"))
	if _, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID: authID, Provider: "codex", Status: coreauth.StatusActive,
		Attributes: map[string]string{"api_key": "key", "base_url": upstream.URL, "websockets": "true"},
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	router := gin.New()
	router.GET("/v1/responses", NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)).ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	t.Cleanup(downstream.Close)
	client, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstream.URL, "http")+"/v1/responses", nil)
	if errDial != nil {
		t.Fatal(errDial)
	}
	t.Cleanup(func() { _ = client.Close() })

	turn := func(rest string) string {
		t.Helper()
		if errWrite := client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"`+model+`",`+rest+`}`)); errWrite != nil {
			t.Fatal(errWrite)
		}
		_ = client.SetReadDeadline(time.Now().Add(20 * time.Second))
		for {
			_, event, errRead := client.ReadMessage()
			if errRead != nil {
				t.Fatal(errRead)
			}
			switch ojson.GetBytes(event, "type").String() {
			case "error", "response.failed":
				t.Fatalf("the client got an error: %s", event)
			case "response.completed":
				return ojson.GetBytes(event, "response.id").String()
			}
		}
	}
	const user = `{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}`
	prewarm := turn(`"generate":false,"input":[` + user + `]`)
	first := turn(`"previous_response_id":"` + prewarm + `","input":[]`)
	turn(`"previous_response_id":"` + first + `","input":[{"type":"function_call_output","call_id":"call-1","output":"ok"}]`)

	if got := len(bodies); got != 2 {
		t.Fatalf("HTTP requests = %d, want 2: one per turn and none for the prewarm", got)
	}
	for i, want := range []string{"message", "message,function_call,function_call_output"} {
		body := <-bodies
		var types []string
		for _, item := range ojson.GetBytes(body, "input").Array() {
			types = append(types, item.Get("type").String())
		}
		if got := strings.Join(types, ","); got != want {
			t.Errorf("input of turn %d = %q, want %q", i+1, got, want)
		}
		if ojson.GetBytes(body, "previous_response_id").Exists() || ojson.GetBytes(body, "generate").Exists() {
			t.Errorf("turn %d kept a websocket field: %s", i+1, body)
		}
	}
	if got := handshakes.Load(); got != 1 {
		t.Errorf("handshakes = %d, want 1", got)
	}
	// The last result is recorded just after the client has its answer.
	deadline := time.After(10 * time.Second)
	for {
		auth, ok := manager.GetByID(authID)
		if !ok || auth.Failed != 0 {
			t.Fatalf("the account was blamed: %+v", auth)
		}
		if auth.Success == 2 {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("successes = %d, want 2", auth.Success)
		case <-time.After(5 * time.Millisecond):
		}
	}
}
