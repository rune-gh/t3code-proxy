package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/registry"
	"github.com/rune-oai/t3code-proxy/sdk/api/handlers"
	"github.com/rune-oai/t3code-proxy/sdk/api/handlers/openai"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

const defaultWebsocketUserItem = `{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}`

// defaultWebsocketFixture runs the real handler, manager and executor for ChatGPT logins on the
// default endpoint, which is a local server here.
type defaultWebsocketFixture struct {
	t       *testing.T
	manager *cliproxyauth.Manager
	client  *websocket.Conn
	model   string

	mu         sync.Mutex
	frames     []string // creates received over websockets
	posts      []string // bodies received over HTTP
	handshakes atomic.Int32
	// onFrame, when set, handles a create instead of answering it. It returns false to answer.
	onFrame func(conn *websocket.Conn, index int) bool
}

// logins maps a login name to its websockets setting; nil means that it has none.
func newDefaultWebsocketFixture(t *testing.T, userAgent string, refuse bool, logins map[string]any) *defaultWebsocketFixture {
	t.Helper()
	f := &defaultWebsocketFixture{t: t, model: "default-ws-" + strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-"))}
	const completed = `{"type":"response.completed","response":{"id":"resp-1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			f.posts = append(f.posts, string(body))
			f.mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+completed+"\n\n")
			return
		}
		f.handshakes.Add(1)
		if refuse {
			http.Error(w, "no websocket here", http.StatusForbidden)
			return
		}
		conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			_, body, errRead := conn.ReadMessage()
			if errRead != nil {
				return
			}
			f.mu.Lock()
			f.frames = append(f.frames, string(body))
			index := len(f.frames)
			f.mu.Unlock()
			if f.onFrame == nil || !f.onFrame(conn, index) {
				_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-1"}}`))
				_ = conn.WriteMessage(websocket.TextMessage, []byte(completed))
			}
		}
	}))
	t.Cleanup(upstream.Close)
	previous := codexDefaultBaseURL
	codexDefaultBaseURL = upstream.URL
	t.Cleanup(func() { codexDefaultBaseURL = previous })

	cfg := &config.Config{}
	cfg.CodexDefaultWebsocket = true
	f.manager = cliproxyauth.NewManager(nil, nil, nil)
	f.manager.SetConfig(cfg)
	executor := NewCodexAutoExecutor(cfg)
	f.manager.RegisterExecutor(executor)
	for name, setting := range logins {
		metadata := map[string]any{"type": "codex", "access_token": "token-" + name, "account_id": name}
		if setting != nil {
			metadata["websockets"] = setting
		}
		id := f.model + "-" + name
		if _, errRegister := f.manager.Register(context.Background(), &cliproxyauth.Auth{ID: id, Provider: "codex", Status: cliproxyauth.StatusActive, Metadata: metadata}); errRegister != nil {
			t.Fatal(errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: f.model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	}
	router := gin.New()
	router.GET("/v1/responses", openai.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, f.manager)).ResponsesWebsocket)
	downstream := httptest.NewServer(router)
	t.Cleanup(downstream.Close)
	client, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(downstream.URL, "http")+"/v1/responses", http.Header{"User-Agent": {userAgent}})
	if errDial != nil {
		t.Fatal(errDial)
	}
	t.Cleanup(func() { _ = client.Close() })
	f.client = client
	return f
}

// turn sends a create and returns the event that ended it.
func (f *defaultWebsocketFixture) turn(fields string) ojson.Result {
	f.t.Helper()
	if errWrite := f.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"`+f.model+`",`+fields+`}`)); errWrite != nil {
		f.t.Fatal(errWrite)
	}
	_ = f.client.SetReadDeadline(time.Now().Add(20 * time.Second))
	for {
		_, event, errRead := f.client.ReadMessage()
		if errRead != nil {
			f.t.Fatal(errRead)
		}
		if kind := ojson.GetBytes(event, "type").String(); kind == "error" || kind == "response.completed" {
			return ojson.ParseBytes(event)
		}
	}
}

// conversation runs a prewarm and two turns, as the official client does, and fails on an error.
func (f *defaultWebsocketFixture) conversation() {
	f.t.Helper()
	id := ""
	for _, fields := range []string{`"generate":false,"input":[` + defaultWebsocketUserItem + `]`, `"input":[]`, `"input":[` + defaultWebsocketUserItem + `]`} {
		if id != "" {
			fields = `"previous_response_id":"` + id + `",` + fields
		}
		event := f.turn(fields)
		if event.Get("type").String() == "error" {
			f.t.Fatalf("the client got an error: %s", event.Raw)
		}
		id = event.Get("response.id").String()
	}
}

func (f *defaultWebsocketFixture) received() (frames, posts []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.frames...), append([]string(nil), f.posts...)
}

const codexTestUserAgent = "codex_cli_rs/0.180.0 (Linux; x86_64)"

func TestCodexDefaultWebsocketSendsOnlyWhatIsNew(t *testing.T) {
	f := newDefaultWebsocketFixture(t, codexTestUserAgent, false, map[string]any{"a": nil})
	f.conversation()
	frames, posts := f.received()
	if len(frames) != 3 || len(posts) != 0 || f.handshakes.Load() != 1 {
		t.Fatalf("frames = %d, HTTP requests = %d, handshakes = %d, want 3, 0 and 1", len(frames), len(posts), f.handshakes.Load())
	}
	if got := ojson.Get(frames[0], "generate").Raw; got != "false" {
		t.Errorf("the prewarm reached the provider with generate = %q and would run a generation", got)
	}
	if ojson.Get(frames[2], "previous_response_id").String() != "resp-1" || len(ojson.Get(frames[2], "input").Array()) != 1 {
		t.Errorf("the second turn was not sent as a delta: %s", frames[2])
	}
}

func TestCodexDefaultWebsocketStaysOnHTTP(t *testing.T) {
	for name, tc := range map[string]struct {
		userAgent string
		logins    map[string]any
	}{
		"other client":   {"some-client/1.0", map[string]any{"a": nil}},
		"switched off":   {codexTestUserAgent, map[string]any{"a": false}},
		"off as text":    {codexTestUserAgent, map[string]any{"a": "false"}},
		"all logins off": {codexTestUserAgent, map[string]any{"a": false, "b": false}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDefaultWebsocketFixture(t, tc.userAgent, false, tc.logins)
			f.conversation()
			if _, posts := f.received(); len(posts) != 2 || f.handshakes.Load() != 0 {
				t.Fatalf("HTTP requests = %d, handshakes = %d, want 2 and 0", len(posts), f.handshakes.Load())
			}
		})
	}
}

// Whichever login a mixed pool picks, the conversation works and a login set to false gets no websocket.
func TestCodexDefaultWebsocketMixedPool(t *testing.T) {
	f := newDefaultWebsocketFixture(t, codexTestUserAgent, false, map[string]any{"a": nil, "b": false})
	f.conversation()
	frames, posts := f.received()
	if len(frames)+len(posts) != 2 {
		t.Fatalf("frames = %d, HTTP requests = %d, want 2 turns in total", len(frames), len(posts))
	}
}

func TestCodexDefaultWebsocketRefusedUsesHTTP(t *testing.T) {
	f := newDefaultWebsocketFixture(t, codexTestUserAgent, true, map[string]any{"a": nil})
	f.conversation()
	if _, posts := f.received(); len(posts) != 2 || f.handshakes.Load() != 1 {
		t.Fatalf("HTTP requests = %d, handshakes = %d, want 2 and 1", len(posts), f.handshakes.Load())
	}
}

// A proxy can answer pings itself and drop everything else. The prewarm shows it before a turn runs.
func TestCodexDefaultWebsocketUnansweredPrewarmUsesHTTP(t *testing.T) {
	previous := codexWebsocketPrewarmTimeout
	codexWebsocketPrewarmTimeout = 200 * time.Millisecond
	t.Cleanup(func() { codexWebsocketPrewarmTimeout = previous })
	f := newDefaultWebsocketFixture(t, codexTestUserAgent, false, map[string]any{"a": nil})
	f.onFrame = func(*websocket.Conn, int) bool { return true }
	f.conversation()
	frames, posts := f.received()
	if len(frames) != 1 || len(posts) != 2 || f.handshakes.Load() != 1 {
		t.Fatalf("frames = %d, HTTP requests = %d, handshakes = %d, want 1, 2 and 1", len(frames), len(posts), f.handshakes.Load())
	}
	for _, auth := range f.manager.List() {
		if auth.Failed != 0 {
			t.Errorf("the login was blamed %d times", auth.Failed)
		}
	}
}

// A connection cut during a turn costs the client one repeat. When it happens again, HTTP takes over.
func TestCodexDefaultWebsocketCutDuringTurnsUsesHTTP(t *testing.T) {
	f := newDefaultWebsocketFixture(t, codexTestUserAgent, false, map[string]any{"a": nil})
	f.onFrame = func(conn *websocket.Conn, _ int) bool {
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp-1"}}`))
		_ = conn.UnderlyingConn().Close()
		return true
	}
	full := `"input":[` + defaultWebsocketUserItem + `]`
	for i := range 2 {
		if event := f.turn(full); event.Get("type").String() != "error" {
			t.Fatalf("cut turn %d ended with %s, want an error and no repeat by the hub", i+1, event.Raw)
		}
	}
	if event := f.turn(full); event.Get("type").String() != "response.completed" {
		t.Fatalf("third try = %s, want an answer over HTTP", event.Raw)
	}
	if frames, posts := f.received(); len(frames) != 2 || len(posts) != 1 {
		t.Fatalf("frames = %d, HTTP requests = %d, want 2 and 1", len(frames), len(posts))
	}
}
