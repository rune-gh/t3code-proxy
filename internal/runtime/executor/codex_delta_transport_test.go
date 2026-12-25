package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rune-oai/t3code-proxy/internal/config"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	sdktranslator "github.com/rune-oai/t3code-proxy/sdk/translator"
)

// deltaProvider answers like the Codex backend on both transports. It keeps each WebSocket's
// conversation, so a test can compare what the model would have seen with what the client meant.
type deltaProvider struct {
	t  *testing.T
	mu sync.Mutex

	runs       []deltaRun
	handshakes int
	writing    sync.Mutex // one writer per socket
	sockets    []*websocket.Conn

	handshake func(w http.ResponseWriter, r *http.Request) bool    // true: it was answered here
	onHTTP    func(w http.ResponseWriter, run deltaRun) bool       // true: it was answered here
	onSocket  func(c *websocket.Conn, run deltaRun) (handled bool) // true: it was answered here
	omitDone  int                                                  // leave out this many response.output_item.done events, first ones first
	extra     string                                               // one more event before the answer
	history   map[*websocket.Conn]map[string][]any
	relay     *freezableRelay
}

type deltaRun struct {
	transport string // "http" or "ws"
	delta     bool
	input     []any // the whole conversation this turn, as the model sees it
	sent      int   // items in the message
	token     string
	body      map[string]any
}

func plainDeltaItems(items []any) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			clean := map[string]any{}
			for key, value := range m {
				if key != "id" && key != "status" {
					clean[key] = value
				}
			}
			item = clean
		}
		out = append(out, item)
	}
	return out
}

func newDeltaProvider(t *testing.T) *deltaProvider {
	p := &deltaProvider{t: t, history: map[*websocket.Conn]map[string][]any{}}
	server := httptest.NewServer(http.HandlerFunc(p.serve))
	// Codex requests to the real endpoint open a connection each; plain test hosts would pool them.
	server.Config.SetKeepAlivesEnabled(false)
	p.relay = newFreezableRelay(t, server.Listener.Addr().String())
	previous := codexDefaultBaseURL
	codexDefaultBaseURL = "http://" + p.relay.addr()
	t.Cleanup(func() {
		codexDefaultBaseURL = previous
		globalCodexDeltaStore.closeMatching("", "")
		p.relay.close()
		server.CloseClientConnections()
		server.Close()
	})
	return p
}

func (p *deltaProvider) record(run deltaRun) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.runs = append(p.runs, run)
	return len(p.runs)
}

func (p *deltaProvider) snapshot() []deltaRun {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]deltaRun(nil), p.runs...)
}

func (p *deltaProvider) answer(n int, send func(event string)) (string, []any) {
	id := fmt.Sprintf("resp_%d", n)
	reasoning := fmt.Sprintf(`{"id":"rs_%d","type":"reasoning","summary":[],"content":null}`, n)
	call := fmt.Sprintf(`{"id":"fc_%d","type":"function_call","status":"completed","name":"read","call_id":"call_%d","arguments":"{}"}`, n, n)
	send(`{"type":"response.created","response":{"id":"` + id + `","status":"in_progress"}}`)
	if p.extra != "" {
		send(p.extra)
	}
	if p.omitDone < 1 {
		send(`{"type":"response.output_item.done","output_index":0,"item":` + reasoning + `}`)
	}
	if p.omitDone < 2 {
		send("{\"type\":\"response.output_item.done\",\n\"output_index\":1,\"item\":" + call + "}")
	}
	send(`{"type":"response.completed","response":{"id":"` + id + `","status":"completed","output":[` + reasoning + `,` + call + `],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`)
	var output []any
	if errUnmarshal := json.Unmarshal([]byte("["+reasoning+","+call+"]"), &output); errUnmarshal != nil {
		p.t.Error(errUnmarshal)
	}
	return id, plainDeltaItems(output)
}

func (p *deltaProvider) serve(w http.ResponseWriter, r *http.Request) {
	if !websocket.IsWebSocketUpgrade(r) {
		run := deltaRun{transport: "http", token: r.Header.Get("Authorization")}
		raw, _ := io.ReadAll(r.Body)
		if errUnmarshal := json.Unmarshal(raw, &run.body); errUnmarshal != nil {
			p.t.Errorf("HTTP body: %v", errUnmarshal)
		}
		input, _ := run.body["input"].([]any)
		run.input, run.sent = plainDeltaItems(input), len(input)
		n := p.record(run)
		if p.onHTTP != nil && p.onHTTP(w, run) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		p.answer(n, func(event string) {
			_, _ = io.WriteString(w, "data: "+strings.ReplaceAll(event, "\n", " ")+"\n\n")
			w.(http.Flusher).Flush()
		})
		return
	}
	p.mu.Lock()
	p.handshakes++
	p.mu.Unlock()
	if p.handshake != nil && p.handshake(w, r) {
		return
	}
	conn, errUpgrade := (&websocket.Upgrader{EnableCompression: true}).Upgrade(w, r, nil)
	if errUpgrade != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	p.mu.Lock()
	p.sockets = append(p.sockets, conn)
	p.mu.Unlock()
	history := map[string][]any{}
	for {
		_, raw, errRead := conn.ReadMessage()
		if errRead != nil {
			return
		}
		run := deltaRun{transport: "ws", token: r.Header.Get("Authorization")}
		if errUnmarshal := json.Unmarshal(raw, &run.body); errUnmarshal != nil {
			p.t.Errorf("WebSocket message: %v", errUnmarshal)
		}
		input, _ := run.body["input"].([]any)
		run.input, run.sent = plainDeltaItems(input), len(input)
		send := func(event string) {
			p.writing.Lock()
			defer p.writing.Unlock()
			_ = conn.WriteMessage(websocket.TextMessage, []byte(event))
		}
		if previous, _ := run.body["previous_response_id"].(string); previous != "" {
			known, ok := history[previous]
			if !ok {
				send(`{"type":"error","status":400,"error":{"code":"previous_response_not_found","message":"not found"}}`)
				continue
			}
			run.delta = true
			run.input = append(append([]any(nil), known...), run.input...)
		}
		n := p.record(run)
		if p.onSocket != nil && p.onSocket(conn, run) {
			continue
		}
		id, output := p.answer(n, send)
		history = map[string][]any{id: append(append([]any(nil), run.input...), output...)}
	}
}

// freezableRelay forwards TCP. freeze makes every open connection swallow bytes in silence, as a
// dropped NAT entry does, while new connections work.
type freezableRelay struct {
	listener net.Listener
	target   string
	mu       sync.Mutex
	conns    []net.Conn
	frozen   *atomic.Bool
}

func newFreezableRelay(t *testing.T, target string) *freezableRelay {
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatal(errListen)
	}
	r := &freezableRelay{listener: listener, target: target, frozen: &atomic.Bool{}}
	go func() {
		for {
			client, errAccept := listener.Accept()
			if errAccept != nil {
				return
			}
			server, errDial := net.Dial("tcp", target)
			if errDial != nil {
				_ = client.Close()
				continue
			}
			r.mu.Lock()
			frozen := r.frozen
			r.conns = append(r.conns, client, server)
			r.mu.Unlock()
			go relayUntilFrozen(server, client, frozen)
			go relayUntilFrozen(client, server, frozen)
		}
	}()
	return r
}

func relayUntilFrozen(dst, src net.Conn, frozen *atomic.Bool) {
	buffer := make([]byte, 32<<10)
	for {
		n, errRead := src.Read(buffer)
		if frozen.Load() {
			if errRead != nil {
				return
			}
			continue
		}
		if n > 0 {
			if _, errWrite := dst.Write(buffer[:n]); errWrite != nil {
				_ = src.Close()
				return
			}
		}
		if errRead != nil {
			_ = dst.Close()
			return
		}
	}
}

func (r *freezableRelay) addr() string { return r.listener.Addr().String() }

func (r *freezableRelay) freeze() {
	r.mu.Lock()
	r.frozen.Store(true)
	r.frozen = &atomic.Bool{}
	r.mu.Unlock()
}

// reset drops every open connection with a TCP reset.
func (r *freezableRelay) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, conn := range r.conns {
		_ = conn.(*net.TCPConn).SetLinger(0)
		_ = conn.Close()
	}
	r.conns = nil
}

func (r *freezableRelay) close() {
	_ = r.listener.Close()
	r.reset()
}

// deltaClient is one Codex client connection. Its handler sends the hub's rebuilt conversation.
type deltaClient struct {
	t       *testing.T
	exec    *CodexAutoExecutor
	auth    *cliproxyauth.Auth
	session string
	fields  map[string]any
	input   []any
	turns   int
}

func newDeltaClient(t *testing.T, cfg *config.Config) *deltaClient {
	if cfg == nil {
		cfg = &config.Config{}
	}
	return &deltaClient{
		t: t, exec: NewCodexAutoExecutor(cfg), auth: deltaAuth("a"), session: t.Name(),
		fields: map[string]any{"model": "gpt-5.6-sol", "stream": true, "store": false, "instructions": "be brief", "prompt_cache_key": "key"},
		input:  []any{map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "start " + strings.Repeat("history ", 50)}}}},
	}
}

func deltaAuth(id string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID: "codex-delta-" + id, Provider: "codex",
		Metadata: map[string]any{"type": "codex", "access_token": "token-" + id, "account_id": "acct-" + id},
	}
}

func (c *deltaClient) start(ctx context.Context) (*cliproxyexecutor.StreamResult, error) {
	c.t.Helper()
	c.turns++
	c.input = append(c.input, map[string]any{"type": "function_call_output", "call_id": fmt.Sprintf("call_x%d", c.turns), "output": fmt.Sprintf("result %d", c.turns)})
	body := map[string]any{"input": c.input, "client_metadata": map[string]any{"turn": fmt.Sprint(c.turns)}}
	for key, value := range c.fields {
		body[key] = value
	}
	payload, errMarshal := json.Marshal(body)
	if errMarshal != nil {
		c.t.Fatal(errMarshal)
	}
	return c.exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(ctx), c.auth,
		cliproxyexecutor.Request{Model: "gpt-5.6-sol", Payload: payload},
		cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: true, OriginalRequest: payload,
			Metadata: map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: c.session},
		})
}

// finish reads the answer and adds the provider's items to the conversation, as the hub does.
func (c *deltaClient) finish(result *cliproxyexecutor.StreamResult) error {
	completed := false
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			return chunk.Err
		}
		for _, line := range strings.Split(string(chunk.Payload), "\n") {
			data, isData := strings.CutPrefix(line, "data: ")
			var event struct {
				Type     string
				Response struct{ Output []any }
			}
			if !isData || json.Unmarshal([]byte(data), &event) != nil || event.Type != "response.completed" {
				continue
			}
			completed = true
			c.input = append(c.input, event.Response.Output...)
		}
	}
	if !completed {
		return errors.New("the stream ended without response.completed")
	}
	return nil
}

func (c *deltaClient) try() error {
	c.t.Helper()
	result, errStart := c.start(context.Background())
	if errStart != nil {
		return errStart
	}
	return c.finish(result)
}

// turn runs one turn and checks that the provider ran it exactly once with the whole conversation.
func (c *deltaClient) turn(p *deltaProvider, transport string, delta bool) {
	c.t.Helper()
	before := len(p.snapshot())
	if errTurn := c.try(); errTurn != nil {
		c.t.Fatalf("turn %d: %v", c.turns, errTurn)
	}
	runs := p.snapshot()[before:]
	if len(runs) != 1 {
		c.t.Fatalf("turn %d ran %d times, want once: %+v", c.turns, len(runs), runs)
	}
	want := c.input[:len(c.input)-2]
	encoded, _ := json.Marshal(want)
	var decoded []any
	_ = json.Unmarshal(encoded, &decoded)
	if !reflect.DeepEqual(runs[0].input, plainDeltaItems(decoded)) {
		c.t.Fatalf("turn %d: the model saw\n%v\nwant\n%v", c.turns, runs[0].input, want)
	}
	if runs[0].transport != transport || runs[0].delta != delta {
		c.t.Fatalf("turn %d went over %s (delta %v), want %s (delta %v)", c.turns, runs[0].transport, runs[0].delta, transport, delta)
	}
}

func waitForDelta(t *testing.T, what string, done func() bool) {
	t.Helper()
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	limit := time.After(20 * time.Second)
	for !done() {
		select {
		case <-tick.C:
		case <-limit:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func (c *deltaClient) state() *codexDeltaSession {
	return globalCodexDeltaStore.get(c.session, c.auth.ID)
}

func (c *deltaClient) waitSettled() {
	c.t.Helper()
	session := c.state()
	waitForDelta(c.t, "the background handshake", func() bool {
		session.mu.Lock()
		defer session.mu.Unlock()
		return !session.dialing
	})
}

// established returns a client whose last turn already went out as a delta.
func establishedDeltaClient(t *testing.T, p *deltaProvider) *deltaClient {
	t.Helper()
	c := newDeltaClient(t, nil)
	c.turn(p, "http", false)
	c.waitSettled()
	c.turn(p, "ws", false)
	c.turn(p, "ws", true)
	return c
}

func TestCodexDeltaSendsOnlyNewItems(t *testing.T) {
	p := newDeltaProvider(t)
	c := establishedDeltaClient(t, p)
	for range 5 {
		c.turn(p, "ws", true)
	}
	last := p.snapshot()[7]
	if last.sent != 1 || last.body["instructions"] != "be brief" || last.body["type"] != "response.create" {
		t.Fatalf("delta message = %+v", last.body)
	}
	if meta, _ := last.body["client_metadata"].(map[string]any); meta["turn"] != "8" {
		t.Fatalf("client_metadata = %v, want this turn's", last.body["client_metadata"])
	}
	if p.handshakes != 1 {
		t.Fatalf("handshakes = %d, want 1", p.handshakes)
	}
}

func TestCodexDeltaSendsEverythingWhenTheConversationIsNotAContinuation(t *testing.T) {
	for name, change := range map[string]func(c *deltaClient){
		"settings changed": func(c *deltaClient) { c.fields["instructions"] = "be thorough" },
		"history edited": func(c *deltaClient) {
			c.input[0] = map[string]any{"type": "message", "role": "user", "content": "a summary"}
		},
		"answer edited": func(c *deltaClient) {
			c.input[len(c.input)-1].(map[string]any)["arguments"] = `{"path":"other"}`
		},
		"history shortened": func(c *deltaClient) { c.input = c.input[:2] },
	} {
		t.Run(name, func(t *testing.T) {
			p := newDeltaProvider(t)
			c := establishedDeltaClient(t, p)
			change(c)
			c.turn(p, "ws", false)
			c.turn(p, "ws", true)
		})
	}
}

// The provider's own items must never be sent back to it as if they were new.
func TestCodexDeltaCountsEveryItemTheProviderMade(t *testing.T) {
	for name, omitted := range map[string]int{"one item only in the final event": 1, "all items only in the final event": 2} {
		t.Run(name, func(t *testing.T) {
			p := newDeltaProvider(t)
			p.omitDone = omitted
			c := newDeltaClient(t, nil)
			c.turn(p, "http", false)
			c.waitSettled()
			c.turn(p, "ws", false)
			for range 3 {
				c.turn(p, "ws", omitted == 2)
			}
		})
	}
}

// A provider or network without WebSockets costs nothing: no turn waits, fails or changes transport.
func TestCodexDeltaHandshakeFailureIsInvisible(t *testing.T) {
	for _, status := range []int{401, 403, 404, 426, 429, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			p := newDeltaProvider(t)
			p.handshake = func(w http.ResponseWriter, _ *http.Request) bool {
				http.Error(w, "no websockets here", status)
				return true
			}
			c := newDeltaClient(t, nil)
			for range 6 {
				c.turn(p, "http", false)
				c.waitSettled()
			}
			if p.handshakes != codexDeltaMaxFailures {
				t.Fatalf("handshakes = %d, want %d and then no more", p.handshakes, codexDeltaMaxFailures)
			}
		})
	}
}

func TestCodexDeltaDoesNotWaitForAStalledHandshake(t *testing.T) {
	p := newDeltaProvider(t)
	release := make(chan struct{})
	p.handshake = func(http.ResponseWriter, *http.Request) bool { <-release; return true }
	defer close(release)
	c := newDeltaClient(t, nil)
	for range 4 {
		c.turn(p, "http", false)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.handshakes > 1 {
		t.Fatalf("handshakes = %d while the first is pending, want at most 1", p.handshakes)
	}
}

// Every way a socket can end between turns: the next turn uses HTTP, runs once, and a new socket
// serves the turns after it.
func TestCodexDeltaSocketLostBetweenTurns(t *testing.T) {
	for name, lose := range map[string]func(p *deltaProvider){
		"link silently dead": func(p *deltaProvider) { p.relay.freeze() },
		"reset":              func(p *deltaProvider) { p.relay.reset() },
		"closed at the provider's time limit": func(p *deltaProvider) {
			p.writing.Lock()
			defer p.writing.Unlock()
			_ = p.sockets[0].WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":400,"error":{"code":"websocket_connection_limit_reached"}}`))
			_ = p.sockets[0].WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "limit"), time.Now().Add(time.Second))
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newDeltaProvider(t)
			c := establishedDeltaClient(t, p)
			p.mu.Lock()
			lose(p)
			p.mu.Unlock()
			started := time.Now()
			c.turn(p, "http", false)
			if waited := time.Since(started); waited > codexDeltaMaxProbe+2*time.Second {
				t.Fatalf("the turn waited %v for a dead socket", waited)
			}
			c.waitSettled()
			c.turn(p, "ws", false)
			c.turn(p, "ws", true)
		})
	}
}

// Refusals that prove the turn did not run go to HTTP, which returns the full status and headers.
func TestCodexDeltaRefusedTurnUsesHTTP(t *testing.T) {
	for name, refuse := range map[string]func(c *websocket.Conn){
		"forgotten response": func(c *websocket.Conn) {
			_ = c.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":400,"error":{"code":"previous_response_not_found"}}`))
		},
		"message too big": func(c *websocket.Conn) {
			_ = c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseMessageTooBig, ""), time.Now().Add(time.Second))
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newDeltaProvider(t)
			c := establishedDeltaClient(t, p)
			p.onSocket = func(conn *websocket.Conn, _ deltaRun) bool { refuse(conn); return true }
			before := len(p.snapshot())
			if errTurn := c.try(); errTurn != nil {
				t.Fatal(errTurn)
			}
			runs := p.snapshot()[before:]
			if len(runs) != 2 || runs[1].transport != "http" || !reflect.DeepEqual(runs[0].input, runs[1].input) {
				t.Fatalf("runs = %+v, want the refused message and then the same turn over HTTP", runs)
			}
		})
	}
}

func TestCodexDeltaUsageLimitKeepsTheHTTPError(t *testing.T) {
	p := newDeltaProvider(t)
	c := establishedDeltaClient(t, p)
	const limited = `{"error":{"type":"usage_limit_reached","message":"limit","resets_in_seconds":7200}}`
	p.onSocket = func(conn *websocket.Conn, _ deltaRun) bool {
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":429,`+limited[1:]))
		return true
	}
	p.onHTTP = func(w http.ResponseWriter, _ deltaRun) bool {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, limited)
		return true
	}
	errTurn := c.try()
	var status interface {
		StatusCode() int
		RetryAfter() *time.Duration
	}
	if !errors.As(errTurn, &status) || status.StatusCode() != http.StatusTooManyRequests || status.RetryAfter() == nil {
		t.Fatalf("error = %v, want HTTP's 429 with its reset time", errTurn)
	}
}

// A turn that may have started is never sent again, and this client does not risk another socket.
func TestCodexDeltaSocketLostDuringATurn(t *testing.T) {
	for name, begun := range map[string]bool{"before the first event": false, "after the first event": true} {
		t.Run(name, func(t *testing.T) {
			p := newDeltaProvider(t)
			c := establishedDeltaClient(t, p)
			p.onSocket = func(conn *websocket.Conn, _ deltaRun) bool {
				if begun {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp_x"}}`))
				}
				_ = conn.NetConn().(*net.TCPConn).SetLinger(0)
				_ = conn.Close()
				return true
			}
			before := len(p.snapshot())
			if errTurn := c.try(); errTurn == nil {
				t.Fatal("the lost turn reported success")
			}
			if runs := p.snapshot()[before:]; len(runs) != 1 {
				t.Fatalf("the lost turn ran %d times, want 1", len(runs))
			}
			for range 3 {
				c.turn(p, "http", false)
				c.waitSettled()
			}
		})
	}
}

// The HTTP path has no deadline during a turn, and neither has this one: only the client ends it.
func TestCodexDeltaSilentTurnEndsWithTheClient(t *testing.T) {
	p := newDeltaProvider(t)
	c := establishedDeltaClient(t, p)
	asked := make(chan struct{})
	p.onSocket = func(*websocket.Conn, deltaRun) bool { p.relay.freeze(); close(asked); return true }
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-asked; cancel() }()
	before := len(p.snapshot())
	if _, errStart := c.start(ctx); !errors.Is(errStart, context.Canceled) {
		t.Fatalf("error = %v, want the client's cancellation", errStart)
	}
	if runs := p.snapshot()[before:]; len(runs) != 1 {
		t.Fatalf("the abandoned turn ran %d times, want 1", len(runs))
	}
}

func TestCodexDeltaCancelledTurnClosesTheSocket(t *testing.T) {
	p := newDeltaProvider(t)
	c := establishedDeltaClient(t, p)
	closed := make(chan struct{})
	p.onSocket = func(conn *websocket.Conn, _ deltaRun) bool {
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"resp_x"}}`))
		if _, _, errRead := conn.ReadMessage(); errRead != nil {
			close(closed)
		}
		return true
	}
	ctx, cancel := context.WithCancel(context.Background())
	result, errStart := c.start(ctx)
	if errStart != nil {
		t.Fatal(errStart)
	}
	<-result.Chunks
	cancel()
	for range result.Chunks {
	}
	select {
	case <-closed:
	case <-time.After(20 * time.Second):
		t.Fatal("the provider keeps generating for a client that left")
	}
	p.onSocket = nil
	c.turn(p, "http", false)
	c.waitSettled()
	c.turn(p, "ws", false)
}

func TestCodexDeltaAccountChangeUsesThatAccountsSocket(t *testing.T) {
	p := newDeltaProvider(t)
	c := establishedDeltaClient(t, p)
	first, second := c.auth, deltaAuth("b")
	c.auth = second
	c.turn(p, "http", false)
	c.waitSettled()
	c.turn(p, "ws", false)
	c.turn(p, "ws", true)
	c.auth = first // its socket still holds everything up to its own last turn
	c.turn(p, "ws", true)
	for _, run := range p.snapshot()[3:6] {
		if run.token != "Bearer token-b" {
			t.Fatalf("token = %q, want the second account's", run.token)
		}
	}
	if last := p.snapshot()[6]; last.token != "Bearer token-a" {
		t.Fatalf("token = %q, want the first account's", last.token)
	}
}

func TestCodexDeltaRefreshedTokenOpensANewSocket(t *testing.T) {
	p := newDeltaProvider(t)
	c := establishedDeltaClient(t, p)
	c.auth = c.auth.Clone()
	c.auth.Metadata["access_token"] = "token-refreshed"
	c.turn(p, "http", false)
	c.waitSettled()
	c.turn(p, "ws", false)
	if last := p.snapshot()[4]; last.token != "Bearer token-refreshed" {
		t.Fatalf("token = %q, want the refreshed one", last.token)
	}
}

func TestCodexDeltaLeavesBeforeTheProvidersTimeLimit(t *testing.T) {
	p := newDeltaProvider(t)
	c := establishedDeltaClient(t, p)
	defer func() { codexDeltaNow = time.Now }()
	codexDeltaNow = func() time.Time { return time.Now().Add(codexDeltaMaxAge + time.Minute) }
	c.turn(p, "http", false)
	c.waitSettled()
	c.turn(p, "ws", false)
	c.turn(p, "ws", true)
}

func TestCodexDeltaKeepsQuotaUpdates(t *testing.T) {
	p := newDeltaProvider(t)
	p.extra = `{"type":"codex.rate_limits","plan_type":"pro","rate_limits":{"primary":{"used_percent":42,"window_minutes":300}}}`
	c := establishedDeltaClient(t, p)
	result, errStart := c.start(context.Background())
	if errStart != nil {
		t.Fatal(errStart)
	}
	seen := false
	for chunk := range result.Chunks {
		seen = seen || strings.Contains(string(chunk.Payload), `"used_percent":42`)
	}
	if !seen {
		t.Fatal("the quota event did not pass through the shared stream handling")
	}
}

func TestCodexDeltaSocketsCloseWithTheirOwner(t *testing.T) {
	for name, end := range map[string]func(c *deltaClient){
		"client left":     func(c *deltaClient) { c.exec.CloseExecutionSession(c.session) },
		"account removed": func(c *deltaClient) { c.exec.CloseAuthExecutionSessions(c.auth.ID) },
		"hub stopping":    func(c *deltaClient) { c.exec.CloseExecutionSession(cliproxyauth.CloseAllExecutionSessionsID) },
	} {
		t.Run(name, func(t *testing.T) {
			p := newDeltaProvider(t)
			c := establishedDeltaClient(t, p)
			conn := c.state().conn
			end(c)
			<-conn.dead
			globalCodexDeltaStore.mu.Lock()
			defer globalCodexDeltaStore.mu.Unlock()
			if len(globalCodexDeltaStore.sessions) != 0 {
				t.Fatalf("%d sessions left behind", len(globalCodexDeltaStore.sessions))
			}
		})
	}
}

func TestCodexDeltaAccountLimitPerClient(t *testing.T) {
	store := &codexDeltaStore{}
	for i := range codexDeltaMaxAccounts {
		if store.get("client", fmt.Sprint(i)) == nil {
			t.Fatalf("account %d refused", i)
		}
	}
	if store.get("client", "one more") != nil {
		t.Fatal("no limit on accounts per client")
	}
	if store.get("client", "0") == nil || store.get("other client", "one more") == nil {
		t.Fatal("the limit reached beyond new accounts of one client")
	}
}

// The account's own setting, and every kind of account the default is not for, stay as they were.
func TestCodexDeltaLeavesOtherAccountsAlone(t *testing.T) {
	for name, change := range map[string]func(auth *cliproxyauth.Auth){
		"websockets: true":            func(a *cliproxyauth.Auth) { a.Metadata["websockets"] = true },
		"websockets: false":           func(a *cliproxyauth.Auth) { a.Metadata["websockets"] = false },
		"websockets: \"false\"":       func(a *cliproxyauth.Auth) { a.Metadata["websockets"] = "false" },
		"websockets attribute":        func(a *cliproxyauth.Auth) { a.Attributes = map[string]string{"websockets": "false"} },
		"API key":                     func(a *cliproxyauth.Auth) { a.Attributes = map[string]string{"api_key": "sk-fake"} },
		"custom base URL":             func(a *cliproxyauth.Auth) { a.Attributes = map[string]string{"base_url": "https://gateway.example"} },
		"Sign in with ChatGPT (SIWC)": func(a *cliproxyauth.Auth) { a.Attributes = map[string]string{"use_siwc": "true"} },
	} {
		t.Run(name, func(t *testing.T) {
			auth := deltaAuth("a")
			if !codexDeltaEligible(context.Background(), auth, nil) {
				t.Fatal("a plain ChatGPT login is not eligible")
			}
			change(auth)
			if codexDeltaEligible(context.Background(), auth, nil) {
				t.Fatal("the default reached this account")
			}
		})
	}
	t.Run("Home", func(t *testing.T) {
		client := &http.Client{}
		opts := cliproxyexecutor.Options{
			Metadata: map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "s"},
			ExecutionLifecycle: struct {
				cliproxyexecutor.ExecutionLifecycle
			}{},
		}
		ctx := cliproxyexecutor.WithDownstreamWebsocket(context.Background())
		if NewCodexExecutor(&config.Config{}).withCodexDelta(ctx, client, deltaAuth("a"), "t", "m", true, nil, opts) != client {
			t.Fatal("the default reached a Home account")
		}
	})
	t.Run("HTTP client", func(t *testing.T) {
		exec, client := NewCodexExecutor(&config.Config{}), &http.Client{}
		opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "s"}}
		if exec.withCodexDelta(context.Background(), client, deltaAuth("a"), "t", "m", true, nil, opts) != client {
			t.Fatal("the default reached a client that is not on a WebSocket")
		}
	})
}
