package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/rune-oai/t3code-proxy/internal/runtime/executor/helps"
	"github.com/rune-oai/t3code-proxy/internal/util"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// An HTTP client sends its whole conversation in every request. For logins that opt in,
// codexDeltaTransport takes the finished HTTP request and uploads only what the provider does not
// hold yet, over a WebSocket of its own. Everything above it, such as payload rules, account
// selection, usage and errors, works on the same request and the same event stream as before.
//
// Two rules keep it safe. Until a turn has been sent, any doubt sends the unchanged HTTP request.
// Once it has been sent, the hub never sends it again.

const (
	codexDeltaSessionPrefix = "http-delta:"
	// Open connections, to one login and in total. Conversations above that use HTTP, unless
	// another one has been quiet for codexDeltaMinQuiet and gives its connection up.
	codexDeltaPerLogin = 16
	codexDeltaTotal    = 64
	codexDeltaMinQuiet = time.Minute
	// Conversations not seen for this long are forgotten. Their connection ends by itself then.
	codexDeltaForget = codexResponsesWebsocketIdleTimeout
	// The provider ends a connection after 60 minutes. Leaving earlier lets a long turn finish.
	codexDeltaMaxAge = 30 * time.Minute
	// The slowest upload for which an unanswered warmup still counts as slow and not as lost.
	codexDeltaMinUploadRate = 100_000 // bytes per second
	// A client whose history never matches gains nothing. After this many warmups in vain it uses HTTP.
	codexDeltaMaxWarmups = 3
)

// codexDeltaState is what the provider holds on one connection. The session's reqMu guards it,
// except for the first three fields.
type codexDeltaState struct {
	login string
	used  atomic.Int64 // unix nanoseconds
	// opening counts for the limits until the connection exists.
	opening atomic.Bool

	conn       *websocket.Conn
	opened     time.Time
	responseID string
	items      []codexDeltaItem
	warmups    int       // in a row that no turn has continued from
	retryAt    time.Time // the conversation uses HTTP until then
}

// codexDeltaItem identifies one item of the conversation. The provider wrote an output item itself
// and gets it back from the client in another form, so that one is compared by meaning.
type codexDeltaItem struct {
	sum    [sha256.Size]byte
	output bool
}

type codexDeltaTurn struct {
	body     []byte
	settings [sha256.Size]byte
	raw      []string
	items    []codexDeltaItem
}

// parseCodexDeltaTurn splits a request into its conversation and its settings. It refuses requests
// for which a continuation could mean something else than the full request.
func parseCodexDeltaTurn(body []byte) (*codexDeltaTurn, bool) {
	turn := &codexDeltaTurn{body: body}
	settings := sha256.New()
	valid := true
	util.ParseGJSONBytesNoCopy(body).ForEach(func(key, value ojson.Result) bool {
		switch key.String() {
		case "input":
			valid = value.IsArray()
			value.ForEach(func(_, item ojson.Result) bool {
				turn.raw = append(turn.raw, item.Raw)
				turn.items = append(turn.items, codexDeltaItem{sum: sha256.Sum256([]byte(item.Raw))})
				// Compaction replaces the conversation. Images may be scaled differently over a WebSocket:
				// https://developers.openai.com/api/docs/guides/websocket-mode
				if strings.HasPrefix(item.Get("type").String(), "compaction") || strings.Contains(item.Raw, `"input_image"`) {
					valid = false
				}
				return valid
			})
		case "context_management", "previous_response_id", "conversation", "generate":
			valid = false
		case "client_metadata":
			// It describes this request, and every message carries it.
		default:
			_, _ = fmt.Fprintf(settings, "%s:%s,", key.Raw, value.Raw)
		}
		return valid
	})
	settings.Sum(turn.settings[:0])
	return turn, valid && len(turn.items) > 0
}

// codexDeltaMeaning hashes an item without what cannot change its meaning: the order of its keys, its
// id and status, and lists that are empty. The readable summary of a reasoning item goes too when the
// item has its encrypted content: the summary is a copy for people, and the official client counts only
// the encrypted content as visible to the model (codex-rs/core/src/context_manager/history.rs).
func codexDeltaMeaning(raw string) [sha256.Size]byte {
	exact := sha256.Sum256([]byte(raw))
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var item map[string]any
	if errDecode := decoder.Decode(&item); errDecode != nil {
		return exact
	}
	delete(item, "id")
	delete(item, "status")
	if encrypted, _ := item["encrypted_content"].(string); encrypted != "" && item["type"] == "reasoning" {
		delete(item, "summary")
		if item["content"] == nil {
			delete(item, "content")
		}
	}
	if parts, ok := item["content"].([]any); ok {
		for _, part := range parts {
			fields, _ := part.(map[string]any)
			for _, key := range []string{"annotations", "logprobs"} {
				if list, okList := fields[key].([]any); okList && len(list) == 0 {
					delete(fields, key)
				}
			}
		}
	}
	canonical, errMarshal := json.Marshal(item)
	if errMarshal != nil || bytes.Contains(canonical, []byte("\ufffd")) {
		return exact // text that is not valid Unicode would compare equal to other such text
	}
	return sha256.Sum256(canonical)
}

// continues reports whether the turn is exactly what the provider holds plus new items.
func (s *codexDeltaState) continues(turn *codexDeltaTurn) bool {
	if s.responseID == "" || len(s.items) >= len(turn.items) {
		return false
	}
	for i, held := range s.items {
		if held.output {
			if held.sum != codexDeltaMeaning(turn.raw[i]) {
				return false
			}
		} else if held.sum != turn.items[i].sum {
			return false
		}
	}
	return true
}

// hold records what the provider has after a completed answer. When the hub cannot tell exactly, it
// records nothing, and the next turn sends everything.
func (s *codexDeltaState) hold(turn *codexDeltaTurn, response ojson.Result, output map[int64]string) {
	s.responseID = ""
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
	items := turn.items
	for _, index := range indexes {
		raw := output[index]
		switch ojson.Get(raw, "type").String() {
		case "message", "reasoning", "function_call", "custom_tool_call":
			items = append(items, codexDeltaItem{sum: codexDeltaMeaning(raw), output: true})
		default:
			return
		}
	}
	s.responseID, s.items = strings.Clone(response.Get("id").String()), items
}

// codexDeltaFrame turns a request into a message. With a parent it carries only the items from known on.
func codexDeltaFrame(turn *codexDeltaTurn, parent string, known int, generate bool) []byte {
	doc := ojson.NewDoc(turn.body)
	_ = doc.Set("type", "response.create")
	if parent != "" {
		_ = doc.SetRawBytes("input", []byte("["+strings.Join(turn.raw[known:], ",")+"]"))
		_ = doc.Set("previous_response_id", parent)
	}
	if !generate {
		_ = doc.Set("generate", false)
	}
	return doc.Bytes()
}

// deltaSession returns the session of a conversation, or nil when this request must use HTTP: it is
// the conversation's first, or no connection is free.
func (e *CodexWebsocketsExecutor) deltaSession(key, login string) *codexWebsocketSession {
	now := time.Now()
	store := e.sessionStore()
	var closing []*codexWebsocketSession
	defer func() {
		for _, sess := range closing {
			closeCodexWebsocketSession(sess, "conversation_idle")
		}
	}()
	store.mu.Lock()
	defer store.mu.Unlock()
	var quietest *codexWebsocketSession
	var quietestID string
	total, own := 0, 0
	for id, sess := range store.sessions {
		if !strings.HasPrefix(id, codexDeltaSessionPrefix) || id == key {
			continue
		}
		quiet := now.Sub(time.Unix(0, sess.delta.used.Load()))
		if quiet > codexDeltaForget && sess.reqMu.TryLock() {
			delete(store.sessions, id)
			sess.reqMu.Unlock()
			closing = append(closing, sess)
			continue
		}
		if !sess.deltaOpen() {
			continue
		}
		total++
		if sess.delta.login == login {
			own++
		}
	}
	sess := store.sessions[key]
	if sess == nil {
		sess = &codexWebsocketSession{sessionID: key, upstreamDisconnectCh: make(chan error, 1), recoverTransport: true}
		sess.delta.login = login
		sess.delta.used.Store(now.UnixNano())
		if store.sessions == nil {
			store.sessions = make(map[string]*codexWebsocketSession)
		}
		store.sessions[key] = sess
		return nil
	}
	sess.delta.used.Store(now.UnixNano())
	if sess.deltaOpen() {
		return sess
	}
	if total < codexDeltaTotal && own < codexDeltaPerLogin {
		sess.delta.opening.Store(true)
		return sess
	}
	for id, other := range store.sessions {
		if !strings.HasPrefix(id, codexDeltaSessionPrefix) || id == key || !other.deltaOpen() || own >= codexDeltaPerLogin && other.delta.login != login {
			continue
		}
		if quietest == nil || other.delta.used.Load() < quietest.delta.used.Load() {
			quietest, quietestID = other, id
		}
	}
	if quietest == nil || now.Sub(time.Unix(0, quietest.delta.used.Load())) < codexDeltaMinQuiet || !quietest.reqMu.TryLock() {
		return nil
	}
	delete(store.sessions, quietestID)
	quietest.reqMu.Unlock()
	closing = append(closing, quietest)
	sess.delta.opening.Store(true)
	return sess
}

func (s *codexWebsocketSession) deltaOpen() bool {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	return s.conn != nil || s.delta.opening.Load()
}

type codexDeltaTransport struct {
	base    http.RoundTripper
	exec    *CodexWebsocketsExecutor
	auth    *cliproxyauth.Auth
	wsURL   string
	headers http.Header
	body    []byte
}

// withDeltas puts the transport under the client for logins that opted in.
func (e *CodexExecutor) withDeltas(ctx context.Context, client *http.Client, auth *cliproxyauth.Auth, token, model, httpURL string, native bool, body []byte, opts cliproxyexecutor.Options) *http.Client {
	if e.deltas == nil || client == nil || opts.ExecutionLifecycle != nil || cliproxyexecutor.DownstreamWebsocket(ctx) || !cliproxyauth.UsesWebsocketForHTTPClients(auth) {
		return client
	}
	wsURL, errURL := buildCodexResponsesWebsocketURL(httpURL)
	if errURL != nil {
		return client
	}
	headers := http.Header{}
	if cacheKey := ojson.GetBytesNoCopy(body, "prompt_cache_key").String(); cacheKey != "" {
		setHeaderCasePreserved(headers, "session_id", strings.Clone(cacheKey))
		headers.Set("Conversation_id", strings.Clone(cacheKey))
	}
	headers = applyCodexWebsocketHeaders(ctx, headers, auth, token, e.cfg, native, opts.Headers)
	applyCodexRoutingHint(ctx, headers, auth, model, body, opts.Headers)
	applyModelHeaderOverrides(headers, model)
	wrapped := *client
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	wrapped.Transport = &codexDeltaTransport{base: base, exec: e.deltas, auth: auth, wsURL: wsURL, headers: headers, body: body}
	return &wrapped
}

// key names a conversation by its login and by everything a request says besides its items. Requests
// that share it are still compared item by item.
func (t *codexDeltaTransport) key(turn *codexDeltaTurn) string {
	names := make([]string, 0, len(t.headers))
	for name := range t.headers {
		// Generated for every request in some setups.
		if !strings.EqualFold(name, "session_id") && !strings.EqualFold(name, "x-client-request-id") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	sum := sha256.New()
	_, _ = fmt.Fprintf(sum, "%q\n%s\n", t.auth.ID, turn.settings[:])
	for _, name := range names {
		_, _ = fmt.Fprintf(sum, "%s:%q\n", strings.ToLower(name), t.headers[name])
	}
	return codexDeltaSessionPrefix + hex.EncodeToString(sum.Sum(nil))
}

func (t *codexDeltaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, errSent := t.exchange(req.Context())
	if resp == nil && errSent == nil {
		return t.base.RoundTrip(req)
	}
	if req.Body != nil {
		if errClose := req.Body.Close(); errClose != nil {
			log.Debugf("codex deltas: close unused request body: %v", errClose)
		}
	}
	if errSent != nil {
		return nil, errSent
	}
	resp.Request = req
	return resp, nil
}

// exchange runs the turn over the conversation's WebSocket. It returns neither a response nor an error
// when the provider certainly did not start the turn, so the HTTP request can go out.
func (t *codexDeltaTransport) exchange(ctx context.Context) (*http.Response, error) {
	turn, ok := parseCodexDeltaTurn(t.body)
	if !ok {
		return nil, nil
	}
	sess := t.exec.deltaSession(t.key(turn), t.auth.ID)
	if sess == nil || !sess.reqMu.TryLock() { // a parallel request of the same conversation
		return nil, nil
	}
	defer sess.delta.opening.Store(false)
	handedOver := false // to the body, which unlocks when the turn ends in any way
	defer func() {
		if !handedOver {
			sess.reqMu.Unlock()
		}
	}()
	state := &sess.delta
	if time.Now().Before(state.retryAt) {
		return nil, nil
	}
	if state.conn != nil && time.Since(state.opened) > codexDeltaMaxAge {
		t.exec.invalidateUpstreamConnWithoutDisconnectNotify(sess, state.conn, "connection_age", nil)
	}
	t.exec.dropIfSilent(ctx, sess)
	conn, _, resp, errOpen := t.exec.openTurnConn(ctx, t.auth, sess, t.auth.ID, t.wsURL, t.headers, false)
	if errOpen != nil {
		closeHTTPResponseBody(resp, "codex deltas: close handshake response body error")
		log.Debugf("codex deltas: no websocket, using HTTP: %v", errOpen)
		return nil, nil
	}
	if state.conn != conn {
		state.conn, state.opened, state.responseID = conn, time.Now(), ""
	}
	known := len(state.items)
	if state.continues(turn) {
		state.warmups = 0
	} else {
		if state.warmups >= codexDeltaMaxWarmups {
			state.warmups, state.retryAt = 0, time.Now().Add(cliproxyexecutor.UpstreamHTTPPeriod)
			return nil, nil
		}
		state.warmups++
		if errWarm := t.warm(ctx, sess, conn, turn); errWarm != nil {
			log.Debugf("codex deltas: warmup failed, using HTTP: %v", errWarm)
			return nil, nil
		}
		known = len(turn.raw)
	}
	frame := codexDeltaFrame(turn, state.responseID, known, true)
	state.responseID = ""
	body := &codexDeltaBody{ctx: ctx, exec: t.exec, sess: sess, conn: conn, turn: turn, output: make(map[int64]string), header: http.Header{"Content-Type": {"text/event-stream"}}}
	handedOver = true
	log.Debugf("codex deltas: sending %d of %d bytes", len(frame), len(turn.body))
	return body.start(frame)
}

// warm uploads the whole request without running it, as the official client does before a turn. It
// proves that messages get through, so whatever goes wrong here ends in the HTTP request.
func (t *codexDeltaTransport) warm(ctx context.Context, sess *codexWebsocketSession, conn *websocket.Conn, turn *codexDeltaTurn) (err error) {
	frame := codexDeltaFrame(turn, "", 0, false)
	limit := codexWebsocketPrewarmTimeout + time.Duration(len(frame)/codexDeltaMinUploadRate)*time.Second
	warmCtx, cancel := context.WithTimeout(ctx, limit)
	readCh := sess.activate(conn)
	defer func() {
		sess.clearActive(conn, readCh)
		if err != nil {
			t.exec.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "warmup_failed", err)
			if ctx.Err() == nil && warmCtx.Err() != nil {
				t.exec.failures.add(t.auth.ID)
			}
		}
		cancel()
	}()
	stopWatching := context.AfterFunc(warmCtx, func() { _ = conn.UnderlyingConn().Close() }) // a large write can block
	errWrite := writeCodexWebsocketMessage(sess, conn, frame)
	if !stopWatching() && errWrite == nil {
		errWrite = warmCtx.Err()
	}
	if errWrite != nil {
		return errWrite
	}
	for {
		_, event, errRead := readCodexWebsocketMessage(warmCtx, sess, conn, readCh)
		if errRead != nil {
			return errRead
		}
		switch eventType := ojson.GetBytesNoCopy(event, "type").String(); {
		case eventType == "response.completed":
			id := strings.Clone(ojson.GetBytesNoCopy(event, "response.id").String())
			if id == "" {
				return errors.New("warmup answered without a response id")
			}
			sess.delta.responseID, sess.delta.items = id, turn.items
			return nil
		case isTerminalEvent(eventType):
			sess.delta.retryAt = time.Now().Add(cliproxyexecutor.UpstreamHTTPPeriod)
			return fmt.Errorf("warmup ended with %s, status %d", eventType, codexWebsocketErrorStatus(event))
		}
	}
}

// codexDeltaBody presents a turn's messages as the event stream the HTTP endpoint would send.
type codexDeltaBody struct {
	ctx     context.Context
	exec    *CodexWebsocketsExecutor
	sess    *codexWebsocketSession
	conn    *websocket.Conn
	readCh  chan codexWebsocketRead
	turn    *codexDeltaTurn
	header  http.Header
	output  map[int64]string
	pending []byte
	done    bool
	release sync.Once
}

// codexDeltaLost is the error for a turn that may have run. Nothing above the transport repeats it.
func codexDeltaLost(cause error) error {
	log.Debugf("codex deltas: turn lost after it was sent: %v", cause)
	return statusErr{
		code: http.StatusBadGateway, streamTruncated: true,
		msg: "the connection to the provider was lost after the request had been sent; it was not sent again because it may have run",
	}
}

// start sends the turn and waits until the provider has begun or refused it.
func (b *codexDeltaBody) start(frame []byte) (*http.Response, error) {
	b.readCh = b.sess.activate(b.conn)
	b.sess.linkFor(b.conn).limitDelivery(true)
	if errWrite := writeCodexWebsocketMessage(b.sess, b.conn, frame); errWrite != nil {
		return nil, b.end(errWrite) // it may still have been delivered
	}
	for {
		event, eventType, errNext := b.next()
		if errNext != nil {
			return nil, errNext
		}
		if eventType != "error" {
			b.accept(eventType, event)
			return &http.Response{
				Status: "200 OK", StatusCode: http.StatusOK, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
				Header: b.header, Body: b, ContentLength: -1,
			}, nil
		}
		status := codexWebsocketErrorStatusWithHeaders(event, parseCodexWebsocketErrorHeaders(event))
		_ = b.end(errors.New("refused"))
		if status >= 400 && status < 500 {
			log.Debugf("codex deltas: turn refused with %d, using HTTP", status)
			return nil, nil // nothing ran, and HTTP gives the full answer
		}
		if status == 0 {
			status = http.StatusBadGateway
		}
		payload := buildCodexWebsocketErrorPayload(event, status)
		return &http.Response{
			Status: fmt.Sprintf("%d %s", status, http.StatusText(status)), StatusCode: status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(payload)), ContentLength: int64(len(payload)),
		}, nil
	}
}

// next returns the turn's next event. Quota events have no HTTP counterpart: there, the same numbers
// are response headers.
func (b *codexDeltaBody) next() ([]byte, string, error) {
	for {
		_, event, errRead := readCodexWebsocketMessage(b.ctx, b.sess, b.conn, b.readCh)
		if errRead != nil {
			return nil, "", b.end(errRead)
		}
		eventType := ojson.GetBytesNoCopy(event, "type").String()
		if !strings.HasPrefix(eventType, "codex.") {
			return event, eventType, nil
		}
		for name, values := range helps.ParseCodexQuotaEventHeaders(event) {
			b.header[name] = values
		}
		helps.ObserveCodexQuotaEvent(b.ctx, event)
	}
}

// end gives the connection up, which is also how the provider learns that nobody waits any more.
func (b *codexDeltaBody) end(cause error) error {
	b.done = true
	b.release.Do(func() {
		b.exec.invalidateUpstreamConnWithoutDisconnectNotify(b.sess, b.conn, "turn_ended", cause)
		b.sess.clearActive(b.conn, b.readCh)
		b.sess.delta.used.Store(time.Now().UnixNano())
		b.sess.reqMu.Unlock()
	})
	if errCtx := b.ctx.Err(); errCtx != nil {
		return errCtx
	}
	return codexDeltaLost(cause)
}

func (b *codexDeltaBody) accept(eventType string, event []byte) {
	b.pending = append(b.pending, "event: "+eventType+"\ndata: "...)
	// Line breaks can only stand between JSON tokens, where a space means the same.
	b.pending = append(b.pending, bytes.ReplaceAll(bytes.ReplaceAll(event, []byte("\n"), []byte(" ")), []byte("\r"), []byte(" "))...)
	b.pending = append(b.pending, "\n\n"...)
	switch {
	case eventType == "response.output_item.done":
		b.output[ojson.GetBytesNoCopy(event, "output_index").Int()] = strings.Clone(ojson.GetBytesNoCopy(event, "item").Raw)
	case eventType == "response.completed":
		b.done = true
		b.release.Do(func() {
			b.sess.delta.hold(b.turn, ojson.GetBytesNoCopy(event, "response"), b.output)
			b.sess.clearActive(b.conn, b.readCh)
			b.sess.delta.used.Store(time.Now().UnixNano())
			b.sess.reqMu.Unlock()
		})
	case isTerminalEvent(eventType):
		_ = b.end(errors.New(eventType))
	}
}

func (b *codexDeltaBody) Read(p []byte) (int, error) {
	for len(b.pending) == 0 {
		if b.done {
			return 0, io.EOF
		}
		event, eventType, errNext := b.next()
		if errNext != nil {
			return 0, errNext
		}
		b.accept(eventType, event)
	}
	n := copy(p, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}

// Close before the end abandons the turn.
func (b *codexDeltaBody) Close() error {
	if !b.done {
		_ = b.end(context.Canceled)
	}
	return nil
}
