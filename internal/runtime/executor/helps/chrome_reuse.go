package helps

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tls "github.com/refraction-networking/utls"
	"github.com/rune-oai/t3code-proxy/internal/config"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	"github.com/rune-oai/t3code-proxy/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/http2"
)

// Connection reuse for Codex logins that set proxy_connection_pool.
//
// Without it every request opens its own connection. With it a finished request leaves its
// connection open, and the next one pings the upstream over it first. Nothing of a request
// is sent before the pong, so when there is none the request takes a new connection, as it
// does without reuse, and the upstream cannot see it twice.

// Bounds for how long the ping may take. In between it gets as long as opening this
// connection took, because then a new one is the better choice.
const (
	chromeMinPingWait = 250 * time.Millisecond
	chromeMaxPingWait = 3 * time.Second
)

// chromePoolKey separates everything that must not share a connection. The generation
// retires all pools when the config changes; what they held expires unused.
type chromePoolKey struct {
	generation uint64
	login      string
	proxy      string
	addr       string
	idle       time.Duration
	max        int
}

// chromeRoundTripper returns the ChatGPT transport of one credential: a connection per
// request, unless it is a login that opted into reuse.
func chromeRoundTripper(proxyURL string, cfg *config.Config, auth *cliproxyauth.Auth) http.RoundTripper {
	dedicated := newUtlsRoundTripper(proxyURL)
	settings, enabled := resolveProxyPoolSettings(auth)
	setting, errParse := proxyutil.Parse(proxyURL)
	if !enabled || errParse != nil || auth.AuthKind() != cliproxyauth.AuthKindOAuth {
		return dedicated
	}
	key := chromePoolKey{login: proxyPoolScope(auth), idle: proxyPoolDefaultIdleConnTimeout, max: proxyPoolDefaultMaxIdleConnsPerHost}
	key.proxy, _ = proxyPoolCacheTarget(setting)
	if cfg != nil {
		key.generation = cfg.ProxyPoolGeneration
	}
	if idle, errDuration := time.ParseDuration(strings.TrimSpace(settings.IdleConnTimeout)); errDuration == nil {
		key.idle = idle
	}
	if settings.MaxIdleConnsPerHost != nil {
		key.max = *settings.MaxIdleConnsPerHost
	}
	if key.idle <= 0 || key.max <= 0 {
		return dedicated
	}
	return &chromeReuseRoundTripper{key: key, dial: dedicated.createConnection}
}

type chromeReuseRoundTripper struct {
	key  chromePoolKey
	dial func(ctx context.Context, host, addr string) (*tls.UConn, error)
}

func (t *chromeReuseRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	port := req.URL.Port()
	if port == "" {
		port = "443"
	}
	key := t.key
	key.addr = net.JoinHostPort(req.URL.Hostname(), port)

	if conn := chromeIdle.take(key); conn != nil {
		if conn.answersPing(req.Context()) {
			resp, errRoundTrip := conn.send(req)
			again := unprocessedRequest(req, errRoundTrip)
			if again == nil {
				return resp, errRoundTrip
			}
			req = again
		} else {
			conn.close()
		}
	}

	started := time.Now()
	tlsConn, errDial := t.dial(req.Context(), req.URL.Hostname(), key.addr)
	if errDial != nil {
		return nil, errDial
	}
	if tlsConn.ConnectionState().NegotiatedProtocol != "h2" {
		return roundTripUtlsConnection(req, tlsConn)
	}
	pingWait := min(max(time.Since(started), chromeMinPingWait), chromeMaxPingWait)
	clientConn, errClientConn := (&http2.Transport{}).NewClientConn(tlsConn)
	if errClientConn != nil {
		return nil, errors.Join(errClientConn, tlsConn.Close())
	}
	conn := &chromeConn{key: key, http2: clientConn, pingWait: pingWait}
	return conn.send(req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		WroteHeaders: func() { go conn.learnPing() },
	})))
}

// chromeConn is an HTTP/2 connection of one login. It serves one request at a time.
type chromeConn struct {
	key      chromePoolKey
	http2    *http2.ClientConn
	pingWait time.Duration
	pings    atomic.Bool // the upstream has answered a ping
	expiry   *time.Timer
}

// learnPing pings once beside the first request. An upstream that does not answer by the
// end of it never has a connection kept, so no request waits for a pong that cannot come.
func (c *chromeConn) learnPing() {
	if errPing := c.http2.Ping(context.Background()); errPing == nil {
		c.pings.Store(true)
	}
}

func (c *chromeConn) answersPing(ctx context.Context) bool {
	if !c.http2.CanTakeNewRequest() {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, c.pingWait)
	defer cancel()
	return c.http2.Ping(ctx) == nil
}

func (c *chromeConn) send(req *http.Request) (*http.Response, error) {
	resp, errRoundTrip := c.http2.RoundTrip(req)
	if errRoundTrip != nil {
		c.close()
		return nil, errRoundTrip
	}
	resp.Body = &chromeBody{ReadCloser: resp.Body, conn: c, ctx: req.Context()}
	return resp, nil
}

// chromeBody returns the connection to the pool, or closes it, with the response.
type chromeBody struct {
	io.ReadCloser
	conn *chromeConn
	ctx  context.Context
	once sync.Once
}

func (b *chromeBody) Close() (errClose error) {
	b.once.Do(func() {
		errClose = b.ReadCloser.Close()
		// A client that gave up may have done so because the connection is dead.
		if b.ctx.Err() == nil && b.conn.pings.Load() && b.conn.http2.CanTakeNewRequest() {
			chromeIdle.park(b.conn)
		} else {
			b.conn.close()
		}
	})
	return errClose
}

func (c *chromeConn) close() {
	if errClose := c.http2.Close(); errClose != nil && !errors.Is(errClose, net.ErrClosed) {
		log.Debugf("utls: close connection: %v", errClose)
	}
}

// chromeIdlePool holds the connections that wait for a login's next request.
type chromeIdlePool struct {
	mu    sync.Mutex
	conns map[chromePoolKey][]*chromeConn // most recently used last
}

var chromeIdle = &chromeIdlePool{conns: map[chromePoolKey][]*chromeConn{}}

func (p *chromeIdlePool) take(key chromePoolKey) *chromeConn {
	p.mu.Lock()
	defer p.mu.Unlock()
	conns := p.conns[key]
	if len(conns) == 0 {
		return nil
	}
	conn := conns[len(conns)-1]
	p.removeLocked(conn)
	return conn
}

func (p *chromeIdlePool) park(conn *chromeConn) {
	p.mu.Lock()
	conn.expiry = time.AfterFunc(conn.key.idle, func() { p.drop(conn) })
	p.conns[conn.key] = append(p.conns[conn.key], conn)
	var surplus *chromeConn
	if conns := p.conns[conn.key]; len(conns) > conn.key.max {
		surplus = conns[0]
		p.removeLocked(surplus)
	}
	p.mu.Unlock()
	if surplus != nil {
		surplus.close()
	}
}

// drop closes conn unless a request has taken it.
func (p *chromeIdlePool) drop(conn *chromeConn) {
	p.mu.Lock()
	idle := p.removeLocked(conn)
	p.mu.Unlock()
	if idle {
		conn.close()
	}
}

func (p *chromeIdlePool) removeLocked(conn *chromeConn) bool {
	conns := p.conns[conn.key]
	i := slices.Index(conns, conn)
	if i < 0 {
		return false
	}
	conn.expiry.Stop()
	if conns = slices.Delete(conns, i, i+1); len(conns) == 0 {
		delete(p.conns, conn.key)
	} else {
		p.conns[conn.key] = conns
	}
	return true
}

// unprocessedRequest returns req, ready to be sent again, if err is one after which
// RFC 9113 (sections 6.8 and 8.7) guarantees that the upstream did not act on it: the
// connection refused it before sending, a GOAWAY excluded it, or REFUSED_STREAM. The first
// two errors are not exported, so their exact text is compared.
func unprocessedRequest(req *http.Request, err error) *http.Request {
	if err == nil || req.Context().Err() != nil {
		return nil
	}
	switch streamErr, ok := errors.AsType[http2.StreamError](err); {
	case ok && streamErr.Code == http2.ErrCodeRefusedStream,
		err.Error() == "http2: client conn not usable",
		err.Error() == "http2: Transport received Server's graceful shutdown GOAWAY":
	default:
		return nil
	}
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
