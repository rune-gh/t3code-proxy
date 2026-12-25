package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/rune-oai/t3code-proxy/internal/util"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// A Codex client on a WebSocket sends only what is new, and the hub rebuilds the whole
// conversation for every turn. codexDeltaTransport keeps that request as it is, and sends just the
// new part when a WebSocket to the provider already holds the rest. It sits below everything that
// shapes a request, so payload rules, account selection and error handling do not know about it.
//
// The rule that keeps it safe: whenever the provider cannot have started the turn, the unchanged
// HTTP request goes out instead. No turn waits for a WebSocket to open, and this transport never
// repeats a turn that may have started: it returns the error, as a lost HTTP connection would.

const (
	// The provider closes a connection after 60 minutes. Leaving at 30 lets a long turn finish.
	codexDeltaMaxAge = 30 * time.Minute
	// Accounts one client connection may hold a socket to. Others keep using HTTP.
	codexDeltaMaxAccounts = 4
	// Bounds for how long an idle socket may take to answer a ping before HTTP is used.
	codexDeltaMinProbe = 250 * time.Millisecond
	codexDeltaMaxProbe = 3 * time.Second
	// Connections in a row that ended before they saved an upload: this client stays on HTTP.
	codexDeltaMaxFailures = 2
)

// codexDefaultBaseURL is a variable so tests can point it at a local server.
var codexDefaultBaseURL = "https://chatgpt.com/backend-api/codex"

var codexDeltaNow = time.Now

// codexDeltaStore holds the sockets of every client connection, by execution session and account.
type codexDeltaStore struct {
	mu       sync.Mutex
	sessions map[string]map[string]*codexDeltaSession
}

var globalCodexDeltaStore = &codexDeltaStore{}

func (s *codexDeltaStore) get(sessionID, authID string) *codexDeltaSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	accounts := s.sessions[sessionID]
	if session := accounts[authID]; session != nil || len(accounts) >= codexDeltaMaxAccounts {
		return session
	}
	if accounts == nil {
		if s.sessions == nil {
			s.sessions = make(map[string]map[string]*codexDeltaSession)
		}
		accounts = make(map[string]*codexDeltaSession)
		s.sessions[sessionID] = accounts
	}
	session := &codexDeltaSession{}
	accounts[authID] = session
	return session
}

// closeMatching closes and forgets the sockets of one session, one account, or both when empty.
func (s *codexDeltaStore) closeMatching(sessionID, authID string) {
	var closing []*codexDeltaSession
	s.mu.Lock()
	for id, accounts := range s.sessions {
		if sessionID != "" && id != sessionID {
			continue
		}
		for account, session := range accounts {
			if authID == "" || account == authID {
				closing = append(closing, session)
				delete(accounts, account)
			}
		}
		if len(accounts) == 0 {
			delete(s.sessions, id)
		}
	}
	s.mu.Unlock()
	for _, session := range closing {
		session.close()
	}
}

// codexDeltaSession is one client connection's socket to one account.
type codexDeltaSession struct {
	mu       sync.Mutex
	conn     *codexDeltaConn
	dialing  bool
	off      bool // closed, or WebSockets did not work here
	failures int
}

func (s *codexDeltaSession) close() {
	s.mu.Lock()
	conn := s.conn
	s.conn, s.off = nil, true
	s.mu.Unlock()
	if conn != nil {
		conn.close()
	}
}

// take returns a socket that has just proved it is alive, or nil.
func (s *codexDeltaSession) take(ctx context.Context, identity string) *codexDeltaConn {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	if conn == nil || !conn.busy.CompareAndSwap(false, true) {
		return nil
	}
	if conn.identity != identity || codexDeltaNow().Sub(conn.opened) > codexDeltaMaxAge {
		s.drop(conn, false)
		return nil
	}
	if !conn.alive(ctx) {
		s.drop(conn, ctx.Err() == nil)
		return nil
	}
	return conn
}

// drop closes a socket. failed says it ended by itself; ones that saved nothing count against
// opening another, so a network that breaks WebSockets cannot make turns alternate forever.
func (s *codexDeltaSession) drop(conn *codexDeltaConn, failed bool) {
	s.mu.Lock()
	if s.conn == conn {
		s.conn = nil
		if failed {
			s.failed(conn.turns.Load() > 1)
		}
	}
	s.mu.Unlock()
	conn.close()
}

func (s *codexDeltaSession) failed(useful bool) {
	if useful {
		s.failures = 0
		return
	}
	if s.failures++; s.failures >= codexDeltaMaxFailures {
		s.off = true
	}
}

// connect opens a socket for later turns. It never delays the current one.
func (s *codexDeltaSession) connect(identity string, dial codexDeltaDial) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.off || s.dialing || s.conn != nil {
		return
	}
	s.dialing = true
	go func() {
		started := time.Now()
		ws, closer, errDial := dial()
		took := time.Since(started)
		s.mu.Lock()
		s.dialing = false
		if errDial != nil {
			s.failed(false)
			s.mu.Unlock()
			log.Debugf("codex delta: websocket not available, staying on HTTP: %v", errDial)
			return
		}
		conn := newCodexDeltaConn(ws, closer, identity, took)
		off := s.off
		if !off {
			s.conn = conn
		}
		s.mu.Unlock()
		if off {
			conn.close()
		}
	}()
}

type codexDeltaDial func() (*websocket.Conn, *websocketConnectionCloser, error)

type codexDeltaConn struct {
	ws       *websocket.Conn
	closer   *websocketConnectionCloser
	identity string
	opened   time.Time
	probe    time.Duration

	busy    atomic.Bool // a turn owns the socket
	running atomic.Bool // a create was sent and has not ended
	turns   atomic.Int64
	pings   int
	pongs   chan string
	frames  chan []byte
	dead    chan struct{} // closed by the reader, after err is set
	err     error
	quit    chan struct{}
	once    sync.Once

	// What the provider remembers on this socket. Only the turn that owns it reads or writes these.
	responseID string
	settings   [sha256.Size]byte
	items      [][sha256.Size]byte
}

func newCodexDeltaConn(ws *websocket.Conn, closer *websocketConnectionCloser, identity string, handshake time.Duration) *codexDeltaConn {
	c := &codexDeltaConn{
		ws: ws, closer: closer, identity: identity, opened: codexDeltaNow(),
		// A new connection takes about as long as this one did, so waiting longer for a ping
		// than that would cost more than it saves.
		probe:  min(max(handshake, codexDeltaMinProbe), codexDeltaMaxProbe),
		pongs:  make(chan string, 1),
		frames: make(chan []byte),
		dead:   make(chan struct{}),
		quit:   make(chan struct{}),
	}
	ws.SetPongHandler(func(data string) error {
		select {
		case c.pongs <- data:
		default:
		}
		return nil
	})
	go c.read()
	return c
}

func (c *codexDeltaConn) close() {
	c.once.Do(func() {
		close(c.quit)
		if errClose := c.closer.Close(); errClose != nil {
			log.Debugf("codex delta: close websocket: %v", errClose)
		}
	})
}

// read is the socket's only reader. Between turns it answers pings and notices a close.
func (c *codexDeltaConn) read() {
	for {
		_, frame, errRead := c.ws.ReadMessage()
		if errRead != nil {
			c.err = errRead
			close(c.dead)
			return
		}
		eventType := ojson.GetBytesNoCopy(frame, "type").String()
		if !c.running.Load() {
			if eventType == "error" {
				c.close() // the provider is giving up on this socket; the next read ends the loop
			}
			continue
		}
		if isTerminalEvent(eventType) {
			c.running.Store(false)
		}
		select {
		case c.frames <- frame:
		case <-c.quit:
		}
	}
}

// alive asks the provider for a pong. A silently dead link looks like a working one until then.
func (c *codexDeltaConn) alive(ctx context.Context) bool {
	select {
	case <-c.dead:
		return false
	case <-c.pongs:
	default:
	}
	c.pings++
	ping := strconv.Itoa(c.pings)
	if errPing := c.ws.WriteControl(websocket.PingMessage, []byte(ping), time.Now().Add(c.probe)); errPing != nil {
		return false
	}
	timer := time.NewTimer(c.probe)
	defer timer.Stop()
	for {
		select {
		case pong := <-c.pongs:
			if pong == ping {
				return true
			}
		case <-c.dead:
			return false
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

func (c *codexDeltaConn) next(ctx context.Context) ([]byte, error) {
	select {
	case frame := <-c.frames:
		return frame, nil
	case <-c.dead:
		if errCtx := ctx.Err(); errCtx != nil {
			return nil, errCtx // leaving closed the socket
		}
		return nil, c.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// codexDeltaTurn is a finished request body, split into the conversation and everything else.
type codexDeltaTurn struct {
	body     []byte
	settings [sha256.Size]byte
	items    []string
	hashes   [][sha256.Size]byte
}

func parseCodexDeltaTurn(body []byte) (*codexDeltaTurn, bool) {
	turn := &codexDeltaTurn{body: body}
	settings := sha256.New()
	valid := true
	util.ParseGJSONBytesNoCopy(body).ForEach(func(key, value ojson.Result) bool {
		switch key.String() {
		case "input":
			valid = value.IsArray()
			value.ForEach(func(_, item ojson.Result) bool {
				if item.Get("type").String() == "compaction_trigger" {
					valid = false
				}
				turn.items = append(turn.items, item.Raw)
				turn.hashes = append(turn.hashes, sha256.Sum256([]byte(item.Raw)))
				return valid
			})
		case "client_metadata", "stream_options", "access_programs", "request_country":
			// They describe this turn only. The official client continues across changes too.
		default:
			_, _ = fmt.Fprintf(settings, "%s:%s,", key.Raw, value.Raw)
		}
		return valid
	})
	settings.Sum(turn.settings[:0])
	return turn, valid && len(turn.items) > 0
}

// frame returns the message for this turn: only the new items if the provider has all others.
func (c *codexDeltaConn) frame(turn *codexDeltaTurn) []byte {
	doc := ojson.NewDoc(turn.body)
	_ = doc.Set("type", "response.create")
	known := len(c.items)
	if c.responseID != "" && c.settings == turn.settings && known < len(turn.items) {
		matches := true
		for i := range c.items {
			// The provider's own items come back with other ids, so those compare by meaning.
			if c.items[i] != turn.hashes[i] && c.items[i] != codexDeltaMeaning(turn.items[i]) {
				matches = false
				break
			}
		}
		if matches {
			_ = doc.SetRawBytes("input", []byte("["+strings.Join(turn.items[known:], ",")+"]"))
			_ = doc.Set("previous_response_id", c.responseID)
		}
	}
	return doc.Bytes()
}

// codexDeltaMeaning hashes an item without the fields that do not change what the model sees.
func codexDeltaMeaning(raw string) (sum [sha256.Size]byte) {
	var item map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal([]byte(raw), &item); errUnmarshal != nil {
		return sha256.Sum256([]byte(raw))
	}
	for _, key := range []string{"id", "status", "internal_chat_message_metadata_passthrough"} {
		delete(item, key)
	}
	canonical, errMarshal := json.Marshal(item)
	if errMarshal != nil {
		return sha256.Sum256([]byte(raw))
	}
	return sha256.Sum256(canonical)
}

// start sends the turn. It returns a response once the provider has begun, an error if the socket
// was lost after sending, and neither if the provider certainly did not start the turn.
func (s *codexDeltaSession) start(ctx context.Context, c *codexDeltaConn, turn *codexDeltaTurn) (*codexDeltaBody, error) {
	frame := c.frame(turn)
	c.running.Store(true)
	stopWatching := context.AfterFunc(ctx, c.close) // a large message can block on a slow link
	errWrite := c.ws.WriteMessage(websocket.TextMessage, frame)
	stopWatching()
	if errWrite != nil {
		s.drop(c, ctx.Err() == nil) // an incomplete message cannot be acted on
		return nil, nil
	}
	body := &codexDeltaBody{ctx: ctx, session: s, conn: c, turn: turn, output: make(map[int64]string)}
	for {
		event, errNext := c.next(ctx)
		if errNext != nil {
			if websocket.IsCloseError(errNext, websocket.CloseUnsupportedData, websocket.CloseInvalidFramePayloadData, websocket.ClosePolicyViolation, websocket.CloseMessageTooBig) {
				s.drop(c, true) // the message itself was refused
				return nil, nil
			}
			body.lost(errNext)
			return nil, errNext
		}
		eventType := ojson.GetBytesNoCopy(event, "type").String()
		if eventType == "error" {
			s.drop(c, true) // refused; HTTP gives the full status and headers
			return nil, nil
		}
		body.accept(eventType, event)
		if !strings.HasPrefix(eventType, "codex.") {
			log.Debugf("codex delta: sent %d of %d bytes", len(frame), len(turn.body))
			return body, nil
		}
	}
}

// codexDeltaBody presents a turn's events as the event stream the HTTP endpoint would send.
type codexDeltaBody struct {
	ctx     context.Context
	session *codexDeltaSession
	conn    *codexDeltaConn
	turn    *codexDeltaTurn
	output  map[int64]string
	pending []byte
	done    bool
}

func (b *codexDeltaBody) Read(p []byte) (int, error) {
	for len(b.pending) == 0 {
		if b.done {
			return 0, io.EOF
		}
		event, errNext := b.conn.next(b.ctx)
		if errNext != nil {
			b.lost(errNext)
			return 0, errNext
		}
		b.accept(ojson.GetBytesNoCopy(event, "type").String(), event)
	}
	n := copy(p, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}

// Close before the end abandons the turn, which only closing the socket tells the provider.
func (b *codexDeltaBody) Close() error {
	if !b.done {
		b.done = true
		b.session.drop(b.conn, false)
	}
	return nil
}

// lost ends a turn whose socket died. The client sees it, so this session does not risk another.
func (b *codexDeltaBody) lost(err error) {
	b.done = true
	if b.ctx.Err() == nil {
		b.session.mu.Lock()
		b.session.off = true
		b.session.mu.Unlock()
		log.Debugf("codex delta: websocket lost during a turn, staying on HTTP: %v", err)
	}
	b.session.drop(b.conn, false)
}

func (b *codexDeltaBody) accept(eventType string, event []byte) {
	b.pending = append(b.pending, "event: "+eventType+"\ndata: "...)
	// Line breaks can only stand between JSON tokens, where a space means the same.
	event = bytes.ReplaceAll(bytes.ReplaceAll(event, []byte("\n"), []byte(" ")), []byte("\r"), []byte(" "))
	b.pending = append(b.pending, event...)
	b.pending = append(b.pending, "\n\n"...)
	switch {
	case eventType == "response.output_item.done":
		b.output[ojson.GetBytesNoCopy(event, "output_index").Int()] = strings.Clone(ojson.GetBytesNoCopy(event, "item").Raw)
	case !isTerminalEvent(eventType):
	case eventType == "response.completed":
		b.done = true
		b.conn.remember(b.turn, ojson.GetBytesNoCopy(event, "response"), b.output)
		b.conn.turns.Add(1)
		b.conn.busy.Store(false)
	default:
		b.done = true
		b.session.drop(b.conn, false)
	}
}

// remember records what the provider now has. Items it named only in the final event count too, and
// if the two lists disagree nothing is recorded, so the next turn sends everything.
func (c *codexDeltaConn) remember(turn *codexDeltaTurn, response ojson.Result, output map[int64]string) {
	c.responseID = ""
	final := response.Get("output").Array()
	if len(output) == 0 {
		for index, item := range final {
			output[int64(index)] = item.Raw
		}
	} else if len(final) > 0 && len(final) != len(output) {
		return
	}
	indexes := make([]int64, 0, len(output))
	for index := range output {
		indexes = append(indexes, index)
	}
	sort.Slice(indexes, func(i, j int) bool { return indexes[i] < indexes[j] })
	c.responseID, c.settings, c.items = strings.Clone(response.Get("id").String()), turn.settings, turn.hashes
	for _, index := range indexes {
		c.items = append(c.items, codexDeltaMeaning(output[index]))
	}
}

type codexDeltaTransport struct {
	base     http.RoundTripper
	session  *codexDeltaSession
	identity string
	body     []byte
	dial     codexDeltaDial
}

func (t *codexDeltaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	turn, ok := parseCodexDeltaTurn(t.body)
	if !ok {
		return t.base.RoundTrip(req)
	}
	if conn := t.session.take(req.Context(), t.identity); conn != nil {
		body, errStart := t.session.start(req.Context(), conn, turn)
		if body != nil || errStart != nil {
			if req.Body != nil {
				if errClose := req.Body.Close(); errClose != nil {
					log.Debugf("codex delta: close unused request body: %v", errClose)
				}
			}
			if errStart != nil {
				return nil, errStart
			}
			return &http.Response{
				Status: "200 OK", StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
				Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body, ContentLength: -1, Request: req,
			}, nil
		}
	}
	resp, errDo := t.base.RoundTrip(req)
	if errDo == nil && resp.StatusCode == http.StatusOK {
		t.session.connect(t.identity, t.dial)
	}
	return resp, errDo
}

// withCodexDelta adds the transport for WebSocket clients of ChatGPT accounts that use the default
// endpoint and have no websockets setting of their own. body is the final request body.
func (e *CodexExecutor) withCodexDelta(ctx context.Context, client *http.Client, auth *cliproxyauth.Auth, token, model string, native bool, body []byte, opts cliproxyexecutor.Options) *http.Client {
	sessionID := executionSessionIDFromOptions(opts)
	if client == nil || sessionID == "" || !cliproxyexecutor.DownstreamWebsocket(ctx) || opts.ExecutionLifecycle != nil || !codexDeltaEligible(ctx, auth, opts.Headers) {
		return client
	}
	session := globalCodexDeltaStore.get(sessionID, auth.ID)
	wsURL, errURL := buildCodexResponsesWebsocketURL(codexDefaultBaseURL + "/responses")
	if session == nil || errURL != nil {
		return client
	}
	headers := applyCodexWebsocketHeaders(ctx, nil, auth, token, e.cfg, native, opts.Headers)
	applyCodexRoutingHint(ctx, headers, auth, model, body, opts.Headers)
	applyModelHeaderOverrides(headers, model)
	identity := codexDeltaIdentity(headers, executionProxyURL(ctx, e.cfg, auth))
	dialCtx := context.WithoutCancel(ctx)
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	wrapped := *client
	wrapped.Transport = &codexDeltaTransport{
		base: base, session: session, identity: identity, body: body,
		dial: func() (*websocket.Conn, *websocketConnectionCloser, error) {
			return e.dialCodexDelta(dialCtx, auth, wsURL, headers)
		},
	}
	return &wrapped
}

func (e *CodexExecutor) dialCodexDelta(ctx context.Context, auth *cliproxyauth.Auth, wsURL string, headers http.Header) (*websocket.Conn, *websocketConnectionCloser, error) {
	conn, closer, resp, errDial := (&CodexWebsocketsExecutor{CodexExecutor: e}).dialCodexWebsocket(ctx, auth, wsURL, headers)
	if errDial != nil && resp != nil {
		errDial = fmt.Errorf("status %d: %w", resp.StatusCode, errDial)
		closeHTTPResponseBody(resp, "codex delta: close handshake response body error")
	}
	return conn, closer, errDial
}

// codexDeltaIdentity names what a socket was opened as. A turn that differs opens its own.
func codexDeltaIdentity(headers http.Header, proxyURL string) string {
	names := make([]string, 0, len(headers))
	for name := range headers {
		// Both may be generated per request.
		if !strings.EqualFold(name, "session_id") && !strings.EqualFold(name, "x-client-request-id") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	sum := sha256.New()
	_, _ = io.WriteString(sum, proxyURL)
	for _, name := range names {
		_, _ = fmt.Fprintf(sum, "\n%s:%q", strings.ToLower(name), headers[name])
	}
	return string(sum.Sum(nil))
}

func codexDeltaEligible(ctx context.Context, auth *cliproxyauth.Auth, clientHeaders http.Header) bool {
	if auth == nil || auth.ID == "" || codexAuthUsesAPIKey(auth) || strings.TrimSpace(auth.Attributes["base_url"]) != "" ||
		codexUseSIWCForRequest(ctx, auth, clientHeaders) {
		return false
	}
	_, explicit := codexWebsocketsSetting(auth)
	return !explicit
}
