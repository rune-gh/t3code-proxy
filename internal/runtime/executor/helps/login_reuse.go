package helps

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/proxy"
)

// Connection reuse for Claude and Codex logins that set proxy_connection_pool.
//
// A kept connection can die without a packet, and the next request on it would hang until
// the operating system gives up. While a connection carries no request, frequent keepalive
// probes find that out within idleKeepAlive's 8 seconds and close the socket. Being wrong
// there costs one reconnect. While a request is running, the probes are at least as patient
// as without reuse, so a short outage does not end a long answer.
var (
	idleKeepAlive = net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: time.Second, Count: 3}
	busyKeepAlive = net.KeepAliveConfig{Enable: true, Idle: proxyPoolKeepAlivePeriod, Interval: proxyPoolKeepAlivePeriod, Count: 9}
)

// isLogin separates OAuth logins from API keys, whose connection-pool block keeps its own
// defaults and transports.
func isLogin(auth *cliproxyauth.Auth) bool {
	return auth != nil && auth.AuthKind() == cliproxyauth.AuthKindOAuth
}

// keepAliveSocket is the part of *net.TCPConn that connection reuse needs.
type keepAliveSocket interface {
	SetKeepAliveConfig(net.KeepAliveConfig) error
}

func setKeepAlive(socket keepAliveSocket, config net.KeepAliveConfig) {
	if socket == nil {
		return
	}
	if errSet := socket.SetKeepAliveConfig(config); errSet != nil && !errors.Is(errSet, net.ErrClosed) {
		log.Debugf("connection reuse: set keepalive: %v", errSet)
	}
}

type dialedSocketKey struct{}

// socketDialer opens TCP connections and hands the socket to the caller through the
// context: SOCKS and TLS wrappers hide it, and only the socket has keepalive settings.
type socketDialer struct{}

func (d socketDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, addr)
}

func (socketDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, errDial := proxy.Direct.DialContext(ctx, network, addr)
	if errDial != nil {
		return nil, errDial
	}
	if socket, ok := ctx.Value(dialedSocketKey{}).(*keepAliveSocket); ok {
		*socket, _ = conn.(keepAliveSocket)
	}
	return conn, nil
}

func withDialedSocket(ctx context.Context) (context.Context, *keepAliveSocket) {
	socket := new(keepAliveSocket)
	return context.WithValue(ctx, dialedSocketKey{}, socket), socket
}

// claudeLoginConn is one connection in a Claude login's pool.
type claudeLoginConn struct {
	net.Conn
	socket keepAliveSocket
	writes atomic.Int64

	mu    sync.Mutex
	users int
}

func (c *claudeLoginConn) Write(p []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(p)
}

// use counts the requests on the connection. net/http can hand the connection to the next
// request before the previous one has closed its response body.
func (c *claudeLoginConn) use(delta int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	wasIdle := c.users == 0
	c.users += delta
	if isIdle := c.users == 0; isIdle && !wasIdle {
		setKeepAlive(c.socket, idleKeepAlive)
	} else if wasIdle && !isIdle {
		setKeepAlive(c.socket, busyKeepAlive)
	}
}

func newClaudeLoginTransport(dialer proxy.Dialer, roots *x509.CertPool) *http.Transport {
	transport := newClaudeCodeRoundTripperForDialerAndRoots(dialer, roots)
	dialTLS := transport.DialTLSContext
	transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		ctx, socket := withDialedSocket(ctx)
		conn, errDial := dialTLS(ctx, network, addr)
		if errDial != nil {
			return nil, errDial
		}
		// A request that was canceled during the dial leaves the connection idle.
		setKeepAlive(*socket, idleKeepAlive)
		return &claudeLoginConn{Conn: conn, socket: *socket}, nil
	}
	return transport
}

func claudeRoundTripper(transport *http.Transport, auth *cliproxyauth.Auth) http.RoundTripper {
	if !isLogin(auth) || transport.DisableKeepAlives {
		return transport
	}
	return claudeReuseRoundTripper{transport}
}

// claudeReuseRoundTripper sends requests through a Claude login's pool.
type claudeReuseRoundTripper struct {
	transport *http.Transport
}

func (t claudeReuseRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	for {
		var conn *claudeLoginConn
		var reused bool
		var writesBefore int64
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			if conn != nil {
				conn.use(-1) // net/http moved the request to another connection
			}
			conn, _ = info.Conn.(*claudeLoginConn)
			reused = info.Reused
			if conn != nil {
				conn.use(1)
				writesBefore = conn.writes.Load()
			}
		}}
		// The end of the response may be read after the caller's context is gone.
		ctx, cancel := context.WithCancelCause(context.WithoutCancel(req.Context()))
		detach := context.AfterFunc(req.Context(), func() { cancel(context.Cause(req.Context())) })
		resp, errRoundTrip := t.transport.RoundTrip(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
		if errRoundTrip == nil {
			resp.Request = req
			resp.Body = &claudeBody{ReadCloser: resp.Body, conn: conn, detach: detach, cancel: cancel, endWithin: t.transport.IdleConnTimeout}
			return resp, nil
		}
		detach()
		cancel(nil)
		if conn == nil {
			return nil, errRoundTrip
		}
		conn.use(-1)
		if !reused {
			return nil, errRoundTrip
		}
		// Whatever ended this connection, or made the client give up on it, probably took
		// the login's other idle connections too. The next request must not find out.
		t.transport.CloseIdleConnections()
		if req.Context().Err() != nil {
			return nil, errRoundTrip
		}
		// Nothing was written, so the server cannot have seen the request. net/http does
		// not retry a POST whose connection the server closed just before the first write.
		if conn.writes.Load() == writesBefore {
			if again := rewindRequest(req); again != nil {
				req = again
				continue
			}
		}
		return nil, cliproxyexecutor.NewReusedConnectionError(errRoundTrip)
	}
}

// claudeBody keeps the connection when the executor stops at the last event of an answer.
// The few bytes that end the HTTP response can arrive a moment after that event. Once a
// response body is closed, net/http waits at most 50ms for them (before Go 1.27, not at
// all) and then closes the connection.
type claudeBody struct {
	io.ReadCloser
	conn      *claudeLoginConn
	detach    func() bool // stops following the caller's context; false if that has ended
	cancel    context.CancelCauseFunc
	endWithin time.Duration
	once      sync.Once
}

// maxResponseEnd is far more than a chunked response needs to end. An answer with more
// than this left was abandoned, not finished.
const maxResponseEnd = 16 << 10

func (b *claudeBody) Read(p []byte) (int, error) {
	n, errRead := b.ReadCloser.Read(p)
	if errRead != nil {
		b.once.Do(b.release)
	}
	return n, errRead
}

func (b *claudeBody) Close() error {
	var errClose error
	closed := false
	b.once.Do(func() {
		if b.detach() {
			closed = true
			b.idle()
			go b.readEnd()
			return
		}
		errClose, closed = b.ReadCloser.Close(), true
		b.release()
	})
	if closed {
		return errClose
	}
	return b.ReadCloser.Close()
}

// readEnd reads what is left of a finished answer. The connection is idle by then, so it
// gets the idle time for that and no more.
func (b *claudeBody) readEnd() {
	expiry := time.AfterFunc(b.endWithin, func() { b.cancel(nil) })
	defer expiry.Stop()
	defer b.cancel(nil)
	if _, errRead := io.CopyN(io.Discard, b.ReadCloser, maxResponseEnd); errRead != nil && errRead != io.EOF {
		log.Debugf("claude tls: read end of response: %v", errRead)
	}
	if errClose := b.ReadCloser.Close(); errClose != nil {
		log.Debugf("claude tls: close response body: %v", errClose)
	}
}

func (b *claudeBody) release() {
	b.detach()
	b.cancel(nil)
	b.idle()
}

func (b *claudeBody) idle() {
	if b.conn != nil {
		b.conn.use(-1)
	}
}

// rewindRequest returns req with a fresh body, or nil when the body cannot be sent again.
func rewindRequest(req *http.Request) *http.Request {
	if req.Body == nil || req.Body == http.NoBody {
		return req
	}
	if req.GetBody == nil {
		return nil
	}
	body, errBody := req.GetBody()
	if errBody != nil {
		return nil
	}
	again := req.Clone(req.Context())
	again.Body = body
	return again
}
