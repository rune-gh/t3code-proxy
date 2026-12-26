package executor

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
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

// codexWebsocketFailures remembers the accounts whose last handshake failed.
type codexWebsocketFailures struct {
	mu    sync.Mutex
	until map[string]time.Time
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
