package executor

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const (
	// A create goes out at once on a link heard from this recently. An older link must answer a
	// ping first, because a create written to a dead link hangs until the read deadline.
	codexWebsocketFresh = 1500 * time.Millisecond
	// Pings after an answer keep the link fresh while the client runs its tools, so that the next
	// create does not wait for a round trip. They never judge the link and stop after a while.
	codexWebsocketPingEvery = time.Second
	codexWebsocketPings     = 30
	// The wait for a pong is the handshake time, within these limits.
	codexWebsocketMinProbe = 250 * time.Millisecond
	codexWebsocketMaxProbe = 3 * time.Second
	// A handshake that takes longer than this counts as failed.
	codexWebsocketOpenTimeout = 5 * time.Second
	// A link that dies while it still counts as fresh gets a create anyway. If the peer's network
	// stack has not acknowledged it after this long, it was not delivered and the turn is lost. A
	// provider that is only busy acknowledges at once.
	codexWebsocketDeliveryLimit = 15 * time.Second
)

var (
	// How long the first message of a connection may stay unanswered when it is a prewarm. A
	// prewarm generates nothing, so giving up on it costs nothing. A variable for tests.
	codexWebsocketPrewarmTimeout = 10 * time.Second
	// A variable so tests can point it at a local server.
	codexDefaultBaseURL = "https://chatgpt.com/backend-api/codex"
)

var errCodexWebsocketSilent = errors.New("codex websockets executor: upstream websocket did not answer a ping")

// codexWebsocketLink records when an upstream connection was last heard from.
type codexWebsocketLink struct {
	conn  *websocket.Conn
	probe time.Duration
	// heard is wall clock time in nanoseconds, so that time the computer slept counts.
	heard    atomic.Int64
	answered chan struct{}
	done     chan struct{}
	data     atomic.Bool // the provider has sent a message
	deaf     atomic.Bool // closed because a prewarm stayed unanswered
	limited  atomic.Bool // the delivery limit is on
}

// limitDelivery turns the delivery limit on for a create, and off when the provider has answered.
func (l *codexWebsocketLink) limitDelivery(on bool) {
	if l == nil || !l.limited.CompareAndSwap(!on, on) {
		return
	}
	limit := time.Duration(0)
	if on {
		limit = codexWebsocketDeliveryLimit
	}
	conn := l.conn.UnderlyingConn()
	if secured, ok := conn.(interface{ NetConn() net.Conn }); ok {
		conn = secured.NetConn()
	}
	if socket, ok := conn.(syscall.Conn); ok {
		if raw, errRaw := socket.SyscallConn(); errRaw == nil {
			_ = raw.Control(func(fd uintptr) {
				if errLimit := setUndeliveredLimit(fd, limit); errLimit != nil {
					log.Debugf("codex websockets: set delivery limit: %v", errLimit)
				}
			})
		}
	}
}

func newCodexWebsocketLink(conn *websocket.Conn) *codexWebsocketLink {
	return &codexWebsocketLink{
		conn:     conn,
		probe:    codexWebsocketMaxProbe,
		answered: make(chan struct{}, 1),
		done:     make(chan struct{}),
	}
}

func (l *codexWebsocketLink) hear() {
	if l == nil {
		return
	}
	l.heard.Store(time.Now().UnixNano())
	select {
	case l.answered <- struct{}{}:
	default:
	}
}

func (l *codexWebsocketLink) fresh() bool {
	age := time.Since(time.Unix(0, l.heard.Load()))
	return age >= 0 && age <= codexWebsocketFresh
}

// alive reports whether a create may be written: the link is fresh or answers a ping in time.
func (l *codexWebsocketLink) alive(ctx context.Context) bool {
	if l == nil || l.fresh() {
		return true
	}
	select {
	case <-l.answered:
	default:
	}
	if errPing := l.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(l.probe)); errPing != nil {
		return false
	}
	timer := time.NewTimer(l.probe)
	defer timer.Stop()
	select {
	case <-l.answered:
		return true
	case <-timer.C:
	case <-l.done:
	case <-ctx.Done():
	}
	return false
}

// expectData closes a connection on which pings are answered but messages are not, as behind a proxy
// that answers pings itself. The prewarm then runs again over HTTP.
func (l *codexWebsocketLink) expectData(closer *websocketConnectionCloser, timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-l.done:
	case <-timer.C:
		if !l.data.Load() {
			l.deaf.Store(true)
			_ = closer.Close()
		}
	}
}

// keepFresh pings between turns until the reader of the connection ends.
func (l *codexWebsocketLink) keepFresh(sess *codexWebsocketSession) {
	ticker := time.NewTicker(codexWebsocketPingEvery)
	defer ticker.Stop()
	for quiet := 0; ; {
		select {
		case <-l.done:
			return
		case <-ticker.C:
		}
		if sess.hasActiveTurn(l.conn) {
			quiet = 0
			continue
		}
		if quiet++; quiet <= codexWebsocketPings {
			_ = l.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(codexWebsocketMaxProbe))
		}
	}
}

func (s *codexWebsocketSession) linkFor(conn *websocket.Conn) *codexWebsocketLink {
	if s == nil || conn == nil {
		return nil
	}
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.link == nil || s.link.conn != conn {
		return nil
	}
	return s.link
}

// dropSilentConn closes a connection that did not answer between turns. Nothing was sent on it, so
// this ends no turn. The recorded loss makes a continuation answer "resend the full input".
func (e *CodexWebsocketsExecutor) dropSilentConn(sess *codexWebsocketSession, conn *websocket.Conn) {
	sess.markTerminalError(conn, &cliproxyexecutor.UpstreamWebsocketTurnError{Cause: errCodexWebsocketSilent})
	e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "ping_unanswered", errCodexWebsocketSilent)
}

// codexWebsocketFailures remembers the accounts on which websockets do not work at the moment.
type codexWebsocketFailures struct {
	mu     sync.Mutex
	until  map[string]time.Time
	losses map[string]time.Time
}

// lose records a connection that ended during a turn. The client sends such a turn again. The second
// loss in a short time puts the account on HTTP, so that a network that cuts websockets cannot
// stop the turn forever.
func (f *codexWebsocketFailures) lose(authID string) {
	if f == nil {
		return
	}
	now := time.Now()
	f.mu.Lock()
	last, ok := f.losses[authID]
	if f.losses == nil {
		f.losses = make(map[string]time.Time)
	}
	f.losses[authID] = now
	f.mu.Unlock()
	if ok && now.Sub(last) < cliproxyexecutor.UpstreamHTTPPeriod {
		f.add(authID)
	}
}

func (f *codexWebsocketFailures) add(authID string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.until == nil {
		f.until = make(map[string]time.Time)
	}
	f.until[authID] = time.Now().Add(cliproxyexecutor.UpstreamHTTPPeriod)
}

func (f *codexWebsocketFailures) active(authID string) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	until, ok := f.until[authID]
	if ok && !time.Now().Before(until) {
		delete(f.until, authID)
		ok = false
	}
	return ok
}

func (f *codexWebsocketFailures) forget(authID string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	delete(f.until, authID)
	delete(f.losses, authID)
	f.mu.Unlock()
}

// dropIfSilent closes the session's connection when it is dead, before a create is written to it.
func (e *CodexWebsocketsExecutor) dropIfSilent(ctx context.Context, sess *codexWebsocketSession) {
	sess.connMu.Lock()
	conn := sess.conn
	sess.connMu.Unlock()
	if conn != nil && !sess.linkFor(conn).alive(ctx) {
		e.dropSilentConn(sess, conn)
	}
}

// openTurnConn returns the connection for a self-contained create. When no working one can be
// opened, the error has Unavailable set: nothing was sent, and the handler runs the turn over HTTP.
func (e *CodexWebsocketsExecutor) openTurnConn(ctx context.Context, auth *cliproxyauth.Auth, sess *codexWebsocketSession, authID, wsURL string, headers http.Header, useSIWC bool) (*websocket.Conn, *websocketConnectionCloser, *http.Response, error) {
	sess.connMu.Lock()
	connected := sess.conn != nil
	sess.connMu.Unlock()
	if !connected && e.failures.active(authID) {
		return nil, nil, nil, &cliproxyexecutor.UpstreamWebsocketTurnError{NotSent: true, Unavailable: true}
	}
	openCtx, cancel := context.WithTimeout(ctx, codexWebsocketOpenTimeout)
	defer cancel()
	conn, closer, resp, errOpen := e.ensureUpstreamConnWithSIWC(openCtx, auth, sess, authID, wsURL, headers, useSIWC)
	if errOpen == nil {
		// Some networks accept the handshake and then pass nothing on.
		if sess.linkFor(conn).alive(ctx) {
			return conn, closer, resp, nil
		}
		e.dropSilentConn(sess, conn)
		errOpen = errCodexWebsocketSilent
	}
	if ctx.Err() != nil || cliproxyexecutor.IsUpstreamWebsocketTurnError(errOpen) {
		return nil, closer, resp, errOpen
	}
	e.failures.add(authID)
	return nil, closer, resp, &cliproxyexecutor.UpstreamWebsocketTurnError{Cause: errOpen, NotSent: true, Unavailable: true}
}
