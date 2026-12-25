package helps

import (
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"sync"
	"time"

	tls "github.com/refraction-networking/utls"
	"github.com/rune-oai/t3code-proxy/internal/config"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/http2"
)

// chromeConn is an HTTP/2 connection of one Codex login. It serves one request at a time:
// if it dies under a request, the login's other requests are on other connections.
type chromeConn struct {
	key    proxyPoolKey
	addr   string
	http2  *http2.ClientConn
	socket keepAliveSocket
	parked time.Time
	expiry *time.Timer
}

func (c *chromeConn) close() {
	if errClose := c.http2.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
		log.Debugf("utls: close connection: %v", errClose)
	}
}

func closeChromeConns(conns []*chromeConn) {
	for _, conn := range conns {
		conn.close()
	}
}

// chromeIdlePool holds the connections that wait for a login's next request.
type chromeIdlePool struct {
	mu   sync.Mutex
	idle map[proxyPoolKey][]*chromeConn // most recently used last
	size int
}

var chromeIdleConns = &chromeIdlePool{idle: map[proxyPoolKey][]*chromeConn{}}

func (p *chromeIdlePool) take(key proxyPoolKey, addr string) *chromeConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, conn := range slices.Backward(p.idle[key]) {
		if conn.addr == addr {
			p.removeLocked(conn)
			return conn
		}
	}
	return nil
}

func (p *chromeIdlePool) removeLocked(conn *chromeConn) bool {
	conns := p.idle[conn.key]
	i := slices.Index(conns, conn)
	if i < 0 {
		return false
	}
	conn.expiry.Stop()
	p.size--
	if len(conns) == 1 {
		delete(p.idle, conn.key)
	} else {
		p.idle[conn.key] = slices.Delete(conns, i, i+1)
	}
	return true
}

// park keeps conn for the login's next request and returns the connections that no longer
// fit the bounds: the login's own, then the longest idle one of all logins.
func (p *chromeIdlePool) park(conn *chromeConn) (surplus []*chromeConn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	conn.parked = time.Now()
	conn.expiry = time.AfterFunc(conn.key.idle, func() {
		p.mu.Lock()
		expired := p.removeLocked(conn)
		p.mu.Unlock()
		if expired {
			conn.close()
		}
	})
	p.idle[conn.key] = append(p.idle[conn.key], conn)
	p.size++
	if conns := p.idle[conn.key]; len(conns) > conn.key.max {
		surplus = append(surplus, conns[0])
		p.removeLocked(conns[0])
	}
	if p.size > proxyPoolCapacity {
		oldest := conn
		for _, conns := range p.idle {
			if conns[0].parked.Before(oldest.parked) {
				oldest = conns[0]
			}
		}
		surplus = append(surplus, oldest)
		p.removeLocked(oldest)
	}
	return surplus
}

func (p *chromeIdlePool) detachMatching(predicate func(proxyPoolKey) bool) (detached []*chromeConn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, conns := range p.idle {
		if !predicate(key) {
			continue
		}
		for _, conn := range conns {
			conn.expiry.Stop()
		}
		p.size -= len(conns)
		detached = append(detached, conns...)
		delete(p.idle, key)
	}
	return detached
}

// chromeRoundTripper returns the ChatGPT transport of one credential: a connection per
// request, unless it is a login that opted into reuse.
func chromeRoundTripper(proxyURL string, cfg *config.Config, auth *cliproxyauth.Auth) http.RoundTripper {
	if isLogin(auth) {
		key, _, pooled := proxyPoolKeyFor(proxyPoolKindChrome, proxyURL, cfg, auth)
		if pooled && key.idle > 0 && key.max > 0 {
			if key.invalidIdle != "" {
				log.Warnf("proxy connection pool: invalid idle-conn-timeout %q, using %s", key.invalidIdle, key.idle)
			}
			return &chromeReuseRoundTripper{
				dedicated: &utlsRoundTripper{dialer: upstreamDialer("utls", proxyURL, socketDialer{})},
				key:       key,
				cfg:       cfg,
			}
		}
	}
	return newUtlsRoundTripper(proxyURL)
}

type chromeReuseRoundTripper struct {
	dedicated *utlsRoundTripper
	key       proxyPoolKey
	cfg       *config.Config
}

func (t *chromeReuseRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	port := req.URL.Port()
	if port == "" {
		port = "443"
	}
	addr := net.JoinHostPort(req.URL.Hostname(), port)

	for conn := t.takeIdle(addr); conn != nil; conn = t.takeIdle(addr) {
		if !conn.http2.CanTakeNewRequest() {
			conn.close()
			continue
		}
		setKeepAlive(conn.socket, busyKeepAlive)
		resp, errRoundTrip := t.send(req, conn)
		if errRoundTrip == nil {
			return resp, nil
		}
		if streamErr, ok := errors.AsType[http2.StreamError](errRoundTrip); ok && streamErr.Code != http2.ErrCodeRefusedStream {
			// The upstream ended this one request. Reuse has no part in that.
			return nil, errRoundTrip
		}
		// As for Claude: the login's other idle connections are probably dead too.
		closeChromeConns(chromeIdleConns.detachMatching(func(key proxyPoolKey) bool { return key == t.key }))
		if req.Context().Err() != nil {
			return nil, errRoundTrip
		}
		if !http2NeverProcessed(errRoundTrip) {
			return nil, cliproxyexecutor.NewReusedConnectionError(errRoundTrip)
		}
		again := rewindRequest(req)
		if again == nil {
			return nil, cliproxyexecutor.NewReusedConnectionError(errRoundTrip)
		}
		req = again
	}

	ctx, socket := withDialedSocket(req.Context())
	tlsConn, errDial := t.dedicated.createConnection(ctx, req.URL.Hostname(), addr)
	if errDial != nil {
		return nil, errDial
	}
	if tlsConn.ConnectionState().NegotiatedProtocol != "h2" {
		return roundTripUtlsConnection(req, tlsConn)
	}
	clientConn, errClientConn := newChromeHTTP2Conn(tlsConn)
	if errClientConn != nil {
		return nil, errClientConn
	}
	return t.send(req, &chromeConn{key: t.key, addr: addr, http2: clientConn, socket: *socket})
}

func (t *chromeReuseRoundTripper) takeIdle(addr string) *chromeConn {
	current, release := holdProxyPoolSnapshot(t.cfg)
	defer release()
	if !current {
		return nil
	}
	return chromeIdleConns.take(t.key, addr)
}

func (t *chromeReuseRoundTripper) park(conn *chromeConn) {
	surplus := []*chromeConn{conn}
	if conn.http2.CanTakeNewRequest() {
		current, release := holdProxyPoolSnapshot(t.cfg)
		if current {
			setKeepAlive(conn.socket, idleKeepAlive)
			surplus = chromeIdleConns.park(conn)
		}
		release()
	}
	closeChromeConns(surplus)
}

// send runs one request on conn, which the caller owns. The connection is kept only after
// an answer that arrived in full or that the executor stopped reading by itself. A client
// that gave up may have done so because the connection is dead, so its retry must not get
// the same one.
func (t *chromeReuseRoundTripper) send(req *http.Request, conn *chromeConn) (*http.Response, error) {
	resp, errRoundTrip := conn.http2.RoundTrip(req)
	if errRoundTrip != nil {
		conn.close()
		return nil, errRoundTrip
	}
	resp.Body = &reusedBody{ReadCloser: resp.Body, finish: func(complete bool) {
		if complete || req.Context().Err() == nil {
			t.park(conn)
		} else {
			conn.close()
		}
	}}
	return resp, nil
}

// reusedBody calls finish once, when the response was read to its end (complete) or closed.
type reusedBody struct {
	io.ReadCloser
	once   sync.Once
	finish func(complete bool)
}

func (b *reusedBody) Read(p []byte) (int, error) {
	n, errRead := b.ReadCloser.Read(p)
	if errRead == io.EOF {
		b.once.Do(func() { b.finish(true) })
	}
	return n, errRead
}

func (b *reusedBody) Close() error {
	errClose := b.ReadCloser.Close()
	b.once.Do(func() { b.finish(false) })
	return errClose
}

// newChromeHTTP2Conn starts HTTP/2 the way roundTripUtlsConnection does, plus the liveness
// pings the process configured on its default transport (cmd/server/http2_liveness.go).
func newChromeHTTP2Conn(tlsConn *tls.UConn) (*http2.ClientConn, error) {
	transport := &http2.Transport{}
	if base, ok := http.DefaultTransport.(*http.Transport); ok && base.HTTP2 != nil {
		transport.ReadIdleTimeout = base.HTTP2.SendPingTimeout
		transport.PingTimeout = base.HTTP2.PingTimeout
	}
	conn, errClientConn := transport.NewClientConn(tlsConn)
	if errClientConn != nil {
		return nil, errors.Join(errClientConn, tlsConn.Close())
	}
	return conn, nil
}

// http2NeverProcessed reports the failures after which RFC 9113 (sections 6.8 and 8.7)
// guarantees that the server did not act on the request, so sending it again is safe: the
// connection refused it before sending, a GOAWAY excluded its stream, or REFUSED_STREAM.
// The first two errors are not exported, so their exact text is compared.
func http2NeverProcessed(err error) bool {
	if streamErr, ok := errors.AsType[http2.StreamError](err); ok {
		return streamErr.Code == http2.ErrCodeRefusedStream
	}
	switch err.Error() {
	case "http2: client conn not usable", "http2: Transport received Server's graceful shutdown GOAWAY":
		return true
	}
	return false
}
