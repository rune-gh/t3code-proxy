package helps

import (
	"bytes"
	"context"
	gotls "crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/config"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// These tests use the process-wide pools and must not run in parallel. They run on
// in-memory connections and a virtual clock (testing/synctest), which also fails a test
// that leaves a connection's goroutines behind.

var reuseProviders = map[string]string{
	"claude": "https://api.anthropic.com/v1/messages",
	"codex":  "https://chatgpt.com/backend-api/codex/responses",
}

// reuseUpstream is a TLS upstream that both providers' real dial paths reach.
type reuseUpstream struct {
	t     *testing.T
	roots *x509.CertPool
	tls   *gotls.Config
	serve func(net.Conn) // gets each accepted connection after its TLS handshake

	dials atomic.Int32
	open  atomic.Int32

	mu     sync.Mutex
	conns  []*reuseUpstreamConn
	hellos []string
}

// reuseUpstreamConn is the upstream's side of a connection. While dropped is set, bytes
// vanish in both directions and neither side is told: a dead link.
type reuseUpstreamConn struct {
	net.Conn
	dropped atomic.Bool
	closed  sync.Once
	onClose func()

	client    net.Conn
	mu        sync.Mutex
	keepAlive net.KeepAliveConfig
	probes    *time.Timer
}

// setLink cuts or restores the link. As the kernel does, the client's socket closes once
// all its keepalive probes went unanswered.
func (c *reuseUpstreamConn) setLink(up bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dropped.Store(!up)
	c.startProbesLocked()
}

func (c *reuseUpstreamConn) startProbesLocked() {
	if c.probes != nil {
		c.probes.Stop()
	}
	if config := c.keepAlive; config.Enable && c.dropped.Load() {
		c.probes = time.AfterFunc(config.Idle+time.Duration(config.Count)*config.Interval, func() { _ = c.client.Close() })
	}
}

func (c *reuseUpstreamConn) Write(p []byte) (int, error) {
	if c.dropped.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *reuseUpstreamConn) Close() error {
	c.closed.Do(c.onClose)
	return c.Conn.Close()
}

// bufferedPipe is one end of an in-memory connection. Unlike net.Pipe it buffers, as a
// socket does: writes return at once, and closing delivers what was written before.
type bufferedPipe struct {
	link     *sync.Mutex // shared by both ends
	changed  *sync.Cond
	peer     *bufferedPipe
	unread   []byte
	closed   bool
	deadline time.Time
}

func newBufferedPipe() (*bufferedPipe, *bufferedPipe) {
	link := &sync.Mutex{}
	a := &bufferedPipe{link: link, changed: sync.NewCond(link)}
	b := &bufferedPipe{link: link, changed: sync.NewCond(link), peer: a}
	a.peer = b
	return a, b
}

func (p *bufferedPipe) Read(b []byte) (int, error) {
	p.link.Lock()
	defer p.link.Unlock()
	for {
		switch {
		case p.closed:
			return 0, net.ErrClosed
		case !p.deadline.IsZero() && !time.Now().Before(p.deadline):
			return 0, os.ErrDeadlineExceeded
		case len(p.unread) > 0:
			n := copy(b, p.unread)
			p.unread = p.unread[n:]
			return n, nil
		case p.peer.closed:
			return 0, io.EOF
		}
		p.changed.Wait()
	}
}

func (p *bufferedPipe) Write(b []byte) (int, error) {
	p.link.Lock()
	defer p.link.Unlock()
	if p.closed {
		return 0, net.ErrClosed
	}
	p.peer.unread = append(p.peer.unread, b...)
	p.peer.changed.Broadcast()
	return len(b), nil
}

func (p *bufferedPipe) Close() error {
	p.link.Lock()
	defer p.link.Unlock()
	if p.closed {
		return net.ErrClosed
	}
	p.closed = true
	p.changed.Broadcast()
	p.peer.changed.Broadcast()
	return nil
}

func (p *bufferedPipe) SetReadDeadline(deadline time.Time) error {
	p.link.Lock()
	defer p.link.Unlock()
	p.deadline = deadline
	p.changed.Broadcast()
	if wait := time.Until(deadline); !deadline.IsZero() && wait > 0 {
		time.AfterFunc(wait, p.changed.Broadcast)
	}
	return nil
}

func (p *bufferedPipe) SetDeadline(deadline time.Time) error { return p.SetReadDeadline(deadline) }
func (p *bufferedPipe) SetWriteDeadline(time.Time) error     { return nil }
func (p *bufferedPipe) LocalAddr() net.Addr                  { return &net.TCPAddr{} }
func (p *bufferedPipe) RemoteAddr() net.Addr                 { return &net.TCPAddr{} }

type droppingClientConn struct {
	net.Conn
	peer *reuseUpstreamConn
}

func (c droppingClientConn) SetKeepAliveConfig(config net.KeepAliveConfig) error {
	c.peer.mu.Lock()
	defer c.peer.mu.Unlock()
	c.peer.keepAlive = config
	c.peer.startProbesLocked()
	return nil
}

func (c droppingClientConn) Write(p []byte) (int, error) {
	if c.peer.dropped.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func newReuseUpstream(t *testing.T, serve func(net.Conn)) *reuseUpstream {
	t.Helper()
	// The virtual clock starts in 2000.
	certificate := newResumptionTestCertificateAt(t, time.Now())
	upstream := &reuseUpstream{t: t, roots: x509.NewCertPool(), serve: serve}
	upstream.roots.AddCert(certificate.Leaf)
	upstream.tls = &gotls.Config{
		Certificates: []gotls.Certificate{certificate},
		NextProtos:   []string{"h2", "http/1.1"},
		GetConfigForClient: func(hello *gotls.ClientHelloInfo) (*gotls.Config, error) {
			upstream.mu.Lock()
			defer upstream.mu.Unlock()
			upstream.hellos = append(upstream.hellos, describeHello(hello))
			return nil, nil
		},
	}
	t.Cleanup(ResetProxyTransports)
	ResetProxyTransports()
	return upstream
}

// describeHello lists what a ClientHello offers without Chrome's random GREASE values and
// extension order.
func describeHello(hello *gotls.ClientHelloInfo) string {
	grease := func(v uint16) bool { return v&0x0f0f == 0x0a0a }
	extensions := slices.DeleteFunc(slices.Clone(hello.Extensions), grease)
	slices.Sort(extensions)
	return fmt.Sprint(hello.ServerName, slices.DeleteFunc(slices.Clone(hello.CipherSuites), grease), extensions, hello.SupportedProtos)
}

func (u *reuseUpstream) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	u.dials.Add(1)
	u.open.Add(1)
	client, server := newBufferedPipe()
	conn := &reuseUpstreamConn{Conn: server, client: client, onClose: func() { u.open.Add(-1) }}
	u.mu.Lock()
	u.conns = append(u.conns, conn)
	u.mu.Unlock()
	go func() {
		tlsConn := gotls.Server(conn, u.tls)
		if errHandshake := tlsConn.Handshake(); errHandshake == nil {
			u.serve(tlsConn)
		}
		_ = conn.Close()
	}()
	dialed := droppingClientConn{client, conn}
	if socket, ok := ctx.Value(dialedSocketKey{}).(*keepAliveSocket); ok {
		*socket = dialed
	}
	return dialed, nil
}

func (u *reuseUpstream) Dial(network, addr string) (net.Conn, error) {
	return u.DialContext(context.Background(), network, addr)
}

func (u *reuseUpstream) latest() *reuseUpstreamConn {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.conns[len(u.conns)-1]
}

// client returns what NewUtlsHTTPClient builds for auth, with only the network and the
// trusted roots replaced.
func (u *reuseUpstream) client(provider, proxyURL string, cfg *config.Config, auth *cliproxyauth.Auth) http.RoundTripper {
	u.t.Helper()
	if provider == "codex" {
		switch transport := chromeRoundTripper(proxyURL, cfg, auth).(type) {
		case *chromeReuseRoundTripper:
			transport.dedicated.dialer, transport.dedicated.roots = u, u.roots
			return transport
		case *utlsRoundTripper:
			transport.dialer, transport.roots = u, u.roots
			return transport
		default:
			u.t.Fatalf("unexpected transport %T", transport)
		}
	}
	pooled, ok := pooledTransport(proxyPoolKindClaudeCode, proxyURL, cfg, auth, func() (*http.Transport, error) {
		if isLogin(auth) {
			return newClaudeLoginTransport(u, u.roots), nil
		}
		return newClaudeCodeRoundTripperForDialerAndRoots(u, u.roots), nil
	})
	if ok {
		return claudeRoundTripper(pooled, auth)
	}
	return newClaudeCodeRoundTripperForDialerAndRoots(u, u.roots)
}

func reusePost(ctx context.Context, provider string, transport http.RoundTripper) (string, error) {
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, reuseProviders[provider], strings.NewReader("{}"))
	if errRequest != nil {
		return "", errRequest
	}
	resp, errDo := (&http.Client{Transport: transport}).Do(req)
	if errDo != nil {
		return "", errDo
	}
	body, errRead := io.ReadAll(resp.Body)
	return string(body), errors.Join(errRead, resp.Body.Close())
}

func (u *reuseUpstream) mustPost(provider string, transport http.RoundTripper) {
	u.t.Helper()
	if body, errPost := reusePost(context.Background(), provider, transport); errPost != nil || body != "ok" {
		u.t.Fatalf("post = %q, %v", body, errPost)
	}
	synctest.Wait()
}

type oneConnListener struct{ conn chan net.Conn }

func (l oneConnListener) Accept() (net.Conn, error) {
	conn, ok := <-l.conn
	if !ok {
		return nil, net.ErrClosed
	}
	return conn, nil
}
func (l oneConnListener) Close() error   { return nil }
func (l oneConnListener) Addr() net.Addr { return &net.TCPAddr{} }

type closeSignalConn struct {
	*gotls.Conn
	once   sync.Once
	closed chan struct{}
}

func (c *closeSignalConn) Close() error {
	defer c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// serveHTTP answers both protocols with handler until the connection closes.
func serveHTTP(handler http.HandlerFunc) func(net.Conn) {
	return func(conn net.Conn) {
		tlsConn := conn.(*gotls.Conn)
		if tlsConn.ConnectionState().NegotiatedProtocol == "h2" {
			base := &http.Server{ErrorLog: log.New(io.Discard, "", 0)}
			server := &http2.Server{}
			// Unconfigured servers share state across tests, which synctest forbids.
			if errConfigure := http2.ConfigureServer(base, server); errConfigure == nil {
				server.ServeConn(tlsConn, &http2.ServeConnOpts{Handler: handler, BaseConfig: base})
			}
			return
		}
		// Hide the TLS type, which http.Server would only accept through ServeTLS.
		signal := &closeSignalConn{Conn: tlsConn, closed: make(chan struct{})}
		listener := oneConnListener{conn: make(chan net.Conn, 1)}
		listener.conn <- struct{ net.Conn }{signal}
		close(listener.conn)
		_ = (&http.Server{Handler: handler, ErrorLog: log.New(io.Discard, "", 0)}).Serve(listener)
		<-signal.closed
	}
}

func answerOK(w http.ResponseWriter, r *http.Request) {
	_, _ = io.Copy(io.Discard, r.Body)
	_, _ = io.WriteString(w, "ok")
}

func reuseLogin(id string, override *cliproxyauth.ProxyConnectionPoolOverride) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:                  id,
		Metadata:            map[string]any{"auth_kind": "oauth", "access_token": "access-" + id, "refresh_token": "refresh-" + id},
		ProxyConnectionPool: override,
	}
}

func forEachReuseProvider(t *testing.T, test func(t *testing.T, provider string)) {
	for provider := range reuseProviders {
		t.Run(provider, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(t, provider) })
		})
	}
}

func TestLoginReuseIsOptInAndNeverShared(t *testing.T) {
	off, zero := false, 0
	type request struct {
		proxy string
		auth  *cliproxyauth.Auth
	}
	same := func(auth func() *cliproxyauth.Auth) []request { return []request{{"", auth()}, {"", auth()}} }
	refreshed := reuseLogin("a", poolBlock())
	refreshed.Metadata["access_token"] = "access-after-refresh"
	signedInAgain := reuseLogin("a", poolBlock())
	signedInAgain.Metadata["refresh_token"] = "another-refresh-token"

	for name, test := range map[string]struct {
		requests []request
		dials    int32
	}{
		"opted in":     {same(func() *cliproxyauth.Auth { return reuseLogin("a", poolBlock()) }), 1},
		"not opted in": {same(func() *cliproxyauth.Auth { return reuseLogin("a", nil) }), 2},
		"enabled false": {same(func() *cliproxyauth.Auth {
			return reuseLogin("a", &cliproxyauth.ProxyConnectionPoolOverride{Enabled: &off})
		}), 2},
		"zero idle time": {same(func() *cliproxyauth.Auth {
			return reuseLogin("a", &cliproxyauth.ProxyConnectionPoolOverride{IdleConnTimeout: "0s"})
		}), 2},
		"negative idle time": {same(func() *cliproxyauth.Auth {
			return reuseLogin("a", &cliproxyauth.ProxyConnectionPoolOverride{IdleConnTimeout: "-1s"})
		}), 2},
		"zero connections": {same(func() *cliproxyauth.Auth {
			return reuseLogin("a", &cliproxyauth.ProxyConnectionPoolOverride{MaxIdleConnsPerHost: &zero})
		}), 2},
		"access token change": {[]request{{"", reuseLogin("a", poolBlock())}, {"", refreshed}}, 1},
		"new sign-in":         {[]request{{"", reuseLogin("a", poolBlock())}, {"", signedInAgain}}, 2},
		"two logins":          {[]request{{"", reuseLogin("a", poolBlock())}, {"", reuseLogin("b", poolBlock())}}, 2},
		"two proxies":         {[]request{{"", reuseLogin("a", poolBlock())}, {"direct", reuseLogin("a", poolBlock())}}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			forEachReuseProvider(t, func(t *testing.T, provider string) {
				upstream := newReuseUpstream(t, serveHTTP(answerOK))
				for _, request := range test.requests {
					upstream.mustPost(provider, upstream.client(provider, request.proxy, testConfig(), request.auth))
				}
				if got := upstream.dials.Load(); got != test.dials {
					t.Fatalf("connections = %d, want %d", got, test.dials)
				}
				ResetProxyTransports()
				synctest.Wait()
				if open := upstream.open.Load(); open != 0 {
					t.Fatalf("%d connections still open", open)
				}
			})
		})
	}
}

func TestLoginReuseKeepsAPIKeyBehavior(t *testing.T) {
	key := &cliproxyauth.Auth{ID: "key", Attributes: map[string]string{cliproxyauth.AttributeAPIKey: "fake"}, ProxyConnectionPool: poolBlock()}
	if _, dedicated := chromeRoundTripper("", testConfig(), key).(*utlsRoundTripper); !dedicated {
		t.Error("an API key on the ChatGPT transport must keep one connection per request")
	}
	t.Cleanup(ResetProxyTransports)
	transport := pooledClaudeCodeTransport("", testConfig(), key)
	if transport.IdleConnTimeout != proxyPoolDefaultIdleConnTimeout {
		t.Errorf("API key idle time = %s, want %s", transport.IdleConnTimeout, proxyPoolDefaultIdleConnTimeout)
	}
	if got := claudeRoundTripper(transport, key); got != http.RoundTripper(transport) {
		t.Errorf("API key transport = %T, want the plain pool", got)
	}
}

func TestLoginReuseClosesIdleConnections(t *testing.T) {
	forEachReuseProvider(t, func(t *testing.T, provider string) {
		upstream := newReuseUpstream(t, serveHTTP(answerOK))
		transport := upstream.client(provider, "", testConfig(), reuseLogin("a", poolBlock()))
		upstream.mustPost(provider, transport)
		<-time.After(proxyPoolLoginIdleConnTimeout - time.Second)
		upstream.mustPost(provider, transport)
		if got := upstream.dials.Load(); got != 1 {
			t.Fatalf("connections = %d within the idle time, want 1", got)
		}
		<-time.After(proxyPoolLoginIdleConnTimeout + time.Second)
		synctest.Wait()
		if open := upstream.open.Load(); open != 0 {
			t.Fatalf("%d connections open after the idle time", open)
		}
		upstream.mustPost(provider, transport)
		if got := upstream.dials.Load(); got != 2 {
			t.Fatalf("connections = %d, want a second one after the idle time", got)
		}
	})
}

func TestLoginReuseIsBoundedPerLogin(t *testing.T) {
	forEachReuseProvider(t, func(t *testing.T, provider string) {
		release := make(chan struct{})
		upstream := newReuseUpstream(t, serveHTTP(func(w http.ResponseWriter, r *http.Request) {
			<-release
			answerOK(w, r)
		}))
		transport := upstream.client(provider, "", testConfig(), reuseLogin("a", poolBlock()))
		const requests = 5
		results := make(chan error, requests)
		for range requests {
			go func() {
				body, errPost := reusePost(context.Background(), provider, transport)
				if body != "ok" {
					errPost = errors.Join(errPost, fmt.Errorf("body = %q", body))
				}
				results <- errPost
			}()
		}
		synctest.Wait()
		if got := upstream.dials.Load(); got != requests {
			t.Fatalf("connections = %d, want one per simultaneous request", got)
		}
		close(release)
		for range requests {
			if errPost := <-results; errPost != nil {
				t.Fatal(errPost)
			}
		}
		synctest.Wait()
		if open := upstream.open.Load(); open != proxyPoolDefaultMaxIdleConnsPerHost {
			t.Fatalf("%d idle connections, want %d", open, proxyPoolDefaultMaxIdleConnsPerHost)
		}
	})
}

func TestCodexIdleConnectionsAreBoundedAcrossLogins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := newReuseUpstream(t, serveHTTP(answerOK))
		post := func(login int) {
			upstream.mustPost("codex", upstream.client("codex", "", testConfig(), reuseLogin(fmt.Sprint(login), poolBlock())))
		}
		for login := range proxyPoolCapacity + 3 {
			post(login)
			<-time.After(time.Millisecond)
		}
		if open := upstream.open.Load(); open != proxyPoolCapacity {
			t.Fatalf("%d idle connections, want %d", open, proxyPoolCapacity)
		}
		dials := upstream.dials.Load()
		post(proxyPoolCapacity) // recent: kept
		if got := upstream.dials.Load(); got != dials {
			t.Fatal("a recently used login lost its connection")
		}
		post(0) // the longest idle one: evicted
		if got := upstream.dials.Load(); got != dials+1 {
			t.Fatal("the longest idle login kept its connection")
		}
	})
}

func TestLoginReuseEndsWithConfigReloadAndShutdown(t *testing.T) {
	forEachReuseProvider(t, func(t *testing.T, provider string) {
		answer := make(chan struct{})
		upstream := newReuseUpstream(t, serveHTTP(func(w http.ResponseWriter, r *http.Request) {
			<-answer
			answerOK(w, r)
		}))
		publisher := RegisterProxyPoolPublisher()
		before := &config.Config{}
		AdvanceProxyPoolGeneration(publisher, before)
		login := reuseLogin("a", poolBlock())

		running := make(chan error, 1)
		stale := upstream.client(provider, "", before, login)
		go func() {
			_, errPost := reusePost(context.Background(), provider, stale)
			running <- errPost
		}()
		synctest.Wait()
		after := &config.Config{}
		AdvanceProxyPoolGeneration(publisher, after)
		close(answer)
		if errPost := <-running; errPost != nil {
			t.Fatalf("request that was running during the reload: %v", errPost)
		}
		synctest.Wait()
		if open := upstream.open.Load(); open != 0 {
			t.Fatalf("%d connections kept with the settings from before the reload", open)
		}

		for range 2 { // the second reload finds the connection idle
			upstream.mustPost(provider, upstream.client(provider, "", after, login))
			if open := upstream.open.Load(); open != 1 {
				t.Fatalf("%d open connections, want only the current settings' one", open)
			}
			after = after.CloneForRuntime()
			AdvanceProxyPoolGeneration(publisher, after)
			synctest.Wait()
			if open := upstream.open.Load(); open != 0 {
				t.Fatalf("%d idle connections survived a reload", open)
			}
		}
		upstream.mustPost(provider, upstream.client(provider, "", after, login))
		RetireProxyPoolPublisher(publisher)
		synctest.Wait()
		if open := upstream.open.Load(); open != 0 {
			t.Fatalf("%d connections open after shutdown", open)
		}
	})
}

// A client that gives up on a silent connection must get a new one when it retries.
func TestLoginReuseDropsConnectionOfCanceledRequest(t *testing.T) {
	for _, firstByteSent := range []bool{false, true} {
		t.Run(fmt.Sprintf("first byte sent=%t", firstByteSent), func(t *testing.T) {
			forEachReuseProvider(t, func(t *testing.T, provider string) {
				var stall atomic.Bool
				upstream := newReuseUpstream(t, serveHTTP(func(w http.ResponseWriter, r *http.Request) {
					if stall.Load() {
						_, _ = io.Copy(io.Discard, r.Body)
						_, _ = io.WriteString(w, "partial")
						_ = http.NewResponseController(w).Flush()
						<-r.Context().Done()
						return
					}
					answerOK(w, r)
				}))
				transport := upstream.client(provider, "", testConfig(), reuseLogin("a", poolBlock()))
				upstream.mustPost(provider, transport)

				dead := upstream.latest()
				if firstByteSent {
					stall.Store(true)
				} else {
					dead.dropped.Store(true)
				}
				ctx, cancel := context.WithCancel(context.Background())
				canceled := make(chan error, 1)
				go func() {
					_, errPost := reusePost(ctx, provider, transport)
					canceled <- errPost
				}()
				synctest.Wait()
				dead.dropped.Store(true)
				stall.Store(false)
				cancel()
				if errPost := <-canceled; !errors.Is(errPost, context.Canceled) || cliproxyexecutor.IsReusedConnectionError(errPost) {
					t.Fatalf("canceled request = %v", errPost)
				}
				upstream.mustPost(provider, transport)
				if got := upstream.dials.Load(); got != 2 {
					t.Fatalf("connections = %d, want a new one for the retry", got)
				}
			})
		})
	}
}

// Executors stop reading at the last event, before the bytes that end the HTTP response, and
// the client's request is over right after that.
func TestLoginReuseKeepsConnectionOfFinishedAnswer(t *testing.T) {
	for _, ends := range []bool{true, false} {
		t.Run(fmt.Sprintf("response ends=%t", ends), func(t *testing.T) {
			forEachReuseProvider(t, func(t *testing.T, provider string) {
				end := make(chan struct{})
				upstream := newReuseUpstream(t, serveHTTP(func(w http.ResponseWriter, r *http.Request) {
					answerOK(w, r)
					_ = http.NewResponseController(w).Flush()
					select {
					case <-end:
					case <-r.Context().Done():
					}
				}))
				transport := upstream.client(provider, "", testConfig(), reuseLogin("a", poolBlock()))
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				req, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, reuseProviders[provider], strings.NewReader("{}"))
				if errRequest != nil {
					t.Fatal(errRequest)
				}
				resp, errDo := transport.RoundTrip(req)
				if errDo != nil {
					t.Fatal(errDo)
				}
				if _, errRead := io.ReadFull(resp.Body, make([]byte, len("ok"))); errRead != nil {
					t.Fatal(errRead)
				}
				if errClose := resp.Body.Close(); errClose != nil {
					t.Fatal(errClose)
				}
				cancel()
				synctest.Wait()
				if !ends {
					<-time.After(proxyPoolLoginIdleConnTimeout + time.Second)
					synctest.Wait()
					if open := upstream.open.Load(); open != 0 {
						t.Fatalf("%d connections still wait for the end of a response", open)
					}
					return
				}
				<-time.After(time.Second)
				close(end)
				synctest.Wait()
				upstream.mustPost(provider, transport)
				if got := upstream.dials.Load(); got != 1 {
					t.Fatalf("connections = %d, want 1", got)
				}
			})
		})
	}
}

func TestLoginReuseNoticesDeadIdleConnection(t *testing.T) {
	forEachReuseProvider(t, func(t *testing.T, provider string) {
		upstream := newReuseUpstream(t, serveHTTP(answerOK))
		transport := upstream.client(provider, "", testConfig(), reuseLogin("a", poolBlock()))
		for want := int32(1); want <= 3; want++ { // a reused connection must become idle again
			upstream.mustPost(provider, transport)
			upstream.mustPost(provider, transport)
			if got := upstream.dials.Load(); got != want {
				t.Fatalf("connections = %d, want %d", got, want)
			}
			upstream.latest().setLink(false)
			<-time.After(9 * time.Second)
			synctest.Wait()
		}
	})
}

func TestLoginReuseKeepsRunningRequestThroughShortOutage(t *testing.T) {
	forEachReuseProvider(t, func(t *testing.T, provider string) {
		var answer chan struct{}
		upstream := newReuseUpstream(t, serveHTTP(func(w http.ResponseWriter, r *http.Request) {
			if answer != nil {
				<-answer
			}
			answerOK(w, r)
		}))
		transport := upstream.client(provider, "", testConfig(), reuseLogin("a", poolBlock()))
		upstream.mustPost(provider, transport)
		answer = make(chan struct{})
		result := make(chan error, 1)
		go func() {
			_, errPost := reusePost(context.Background(), provider, transport)
			result <- errPost
		}()
		synctest.Wait()
		upstream.latest().setLink(false)
		<-time.After(time.Minute)
		upstream.latest().setLink(true)
		close(answer)
		if errPost := <-result; errPost != nil {
			t.Fatal(errPost)
		}
	})
}

// A dead link takes all idle connections of a login. The retry of a client that gave up on
// one of them must not wait on the next.
func TestLoginReuseRetryAvoidsOtherDeadConnections(t *testing.T) {
	forEachReuseProvider(t, func(t *testing.T, provider string) {
		bothArrived := make(chan struct{})
		var arrived atomic.Int32
		upstream := newReuseUpstream(t, serveHTTP(func(w http.ResponseWriter, r *http.Request) {
			if arrived.Add(1) == 2 {
				close(bothArrived)
			}
			<-bothArrived
			answerOK(w, r)
		}))
		transport := upstream.client(provider, "", testConfig(), reuseLogin("a", poolBlock()))
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				if _, errPost := reusePost(context.Background(), provider, transport); errPost != nil {
					t.Error(errPost)
				}
			})
		}
		wg.Wait()
		synctest.Wait()
		if open := upstream.open.Load(); open != 2 {
			t.Fatalf("setup: %d idle connections, want 2", open)
		}
		for _, conn := range upstream.conns {
			conn.setLink(false)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, errPost := reusePost(ctx, provider, transport); !errors.Is(errPost, context.DeadlineExceeded) {
			t.Fatalf("request on a dead connection = %v", errPost)
		}
		retried := time.Now()
		upstream.mustPost(provider, transport)
		if waited := time.Since(retried); waited != 0 {
			t.Fatalf("retry waited %s on another dead connection", waited)
		}
	})
}

// The opted-in Codex connections answer to the pings the process sets for HTTP/2.
func TestCodexReusedConnectionFailsWhenPeerGoesSilent(t *testing.T) {
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	transport := previous.(*http.Transport).Clone()
	transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 60 * time.Second}
	http.DefaultTransport = transport

	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int32
		upstream := newReuseUpstream(t, serveHTTP(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			answerOK(w, r)
		}))
		login := upstream.client("codex", "", testConfig(), reuseLogin("a", poolBlock()))
		upstream.mustPost("codex", login)
		upstream.latest().dropped.Store(true)
		started := time.Now()
		_, errPost := reusePost(context.Background(), "codex", login)
		if waited := time.Since(started); !cliproxyexecutor.IsReusedConnectionError(errPost) || waited > 75*time.Second {
			t.Fatalf("request on a dead connection = %v after %s", errPost, waited)
		}
		upstream.mustPost("codex", login)
		if hits, dials := hits.Load(), upstream.dials.Load(); hits != 2 || dials != 2 {
			t.Fatalf("upstream saw %d requests on %d connections, want 2 on 2: nothing may be replayed", hits, dials)
		}
	})
}

// The upstream takes the request and hangs up without an answer. That looks like an idle
// connection closing at a bad moment, but the request may have been processed.
func TestLoginReuseNeverReplaysAmbiguousRequest(t *testing.T) {
	forEachReuseProvider(t, func(t *testing.T, provider string) {
		var hits atomic.Int32
		var upstream *reuseUpstream
		upstream = newReuseUpstream(t, serveHTTP(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if hits.Add(1) == 2 {
				_ = upstream.latest().Close()
				return
			}
			_, _ = io.WriteString(w, "ok")
		}))
		transport := upstream.client(provider, "", testConfig(), reuseLogin("a", poolBlock()))
		upstream.mustPost(provider, transport)
		_, errPost := reusePost(context.Background(), provider, transport)
		if !cliproxyexecutor.IsReusedConnectionError(errPost) {
			t.Fatalf("error = %v, want a reused-connection failure", errPost)
		}
		if got := hits.Load(); got != 2 {
			t.Fatalf("upstream saw %d requests, want 2: the request was replayed", got)
		}
		upstream.mustPost(provider, transport)
	})
}

// The upstream closes after net/http picked the connection and before the first byte.
func TestClaudeUnsentRequestMovesToNewConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int32
		upstream := newReuseUpstream(t, serveHTTP(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			answerOK(w, r)
		}))
		transport := upstream.client("claude", "", testConfig(), reuseLogin("a", poolBlock()))
		upstream.mustPost("claude", transport)
		ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
			if info.Reused {
				_ = upstream.latest().Close()
				synctest.Wait()
			}
		}})
		if body, errPost := reusePost(ctx, "claude", transport); errPost != nil || body != "ok" {
			t.Fatalf("post = %q, %v", body, errPost)
		}
		if hits, dials := hits.Load(), upstream.dials.Load(); hits != 2 || dials != 2 {
			t.Fatalf("upstream saw %d requests on %d connections, want 2 on 2", hits, dials)
		}
	})
}

// serveFrames answers HTTP/2 by hand. The second request on a connection goes to refuse,
// which returns false to stop serving it.
func serveFrames(processed *atomic.Int32, refuse func(framer *http2.Framer, streamID uint32) bool) func(net.Conn) {
	return func(conn net.Conn) {
		if _, errPreface := io.ReadFull(conn, make([]byte, len(http2.ClientPreface))); errPreface != nil {
			return
		}
		framer := http2.NewFramer(conn, conn)
		_ = framer.WriteSettings()
		requests := 0
		for {
			frame, errRead := framer.ReadFrame()
			if errRead != nil {
				return
			}
			switch frame := frame.(type) {
			case *http2.SettingsFrame:
				if !frame.IsAck() {
					_ = framer.WriteSettingsAck()
				}
			case *http2.PingFrame:
				if !frame.IsAck() {
					_ = framer.WritePing(true, frame.Data)
				}
			case *http2.DataFrame:
				if !frame.StreamEnded() {
					continue
				}
				if requests++; requests == 2 {
					if !refuse(framer, frame.StreamID) {
						return
					}
					continue
				}
				processed.Add(1)
				var block bytes.Buffer
				_ = hpack.NewEncoder(&block).WriteField(hpack.HeaderField{Name: ":status", Value: "200"})
				_ = framer.WriteHeaders(http2.HeadersFrameParam{StreamID: frame.StreamID, BlockFragment: block.Bytes(), EndHeaders: true})
				_ = framer.WriteData(frame.StreamID, true, []byte("ok"))
			}
		}
	}
}

// A reset of one request is an upstream error like any other, not a lost connection.
func TestCodexReuseKeepsUpstreamResetError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var processed atomic.Int32
		upstream := newReuseUpstream(t, serveFrames(&processed, func(framer *http2.Framer, streamID uint32) bool {
			return framer.WriteRSTStream(streamID, http2.ErrCodeInternal) == nil
		}))
		login := upstream.client("codex", "", testConfig(), reuseLogin("a", poolBlock()))
		upstream.mustPost("codex", login)
		_, errPost := reusePost(context.Background(), "codex", login)
		if streamErr, ok := errors.AsType[http2.StreamError](errPost); !ok || streamErr.Code != http2.ErrCodeInternal || cliproxyexecutor.IsReusedConnectionError(errPost) {
			t.Fatalf("error = %v, want the upstream's own reset", errPost)
		}
		if dials := upstream.dials.Load(); dials != 1 {
			t.Fatalf("connections = %d, want 1: the request was sent again", dials)
		}
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// The upstream says that it did not process the request, so it goes to a new connection.
func TestCodexRefusedRequestMovesToNewConnection(t *testing.T) {
	for name, refuse := range map[string]func(*http2.Framer, uint32) bool{
		"goaway": func(framer *http2.Framer, streamID uint32) bool {
			return framer.WriteGoAway(streamID-2, http2.ErrCodeNo, nil) != nil
		},
		"refused stream": func(framer *http2.Framer, streamID uint32) bool {
			return framer.WriteRSTStream(streamID, http2.ErrCodeRefusedStream) == nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var processed atomic.Int32
				upstream := newReuseUpstream(t, serveFrames(&processed, refuse))
				login := upstream.client("codex", "", testConfig(), reuseLogin("a", poolBlock()))
				upstream.mustPost("codex", login)
				upstream.mustPost("codex", login)
				if processed, dials := processed.Load(), upstream.dials.Load(); processed != 2 || dials != 2 {
					t.Fatalf("upstream processed %d requests on %d connections, want 2 on 2", processed, dials)
				}
			})
		})
	}
}

// Opting in must not change what the upstream can see of the first request.
func TestCodexReuseKeepsWireFormat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		streams := map[int][]byte{}
		connections := 0
		upstream := newReuseUpstream(t, nil)
		upstream.serve = func(conn net.Conn) {
			mu.Lock()
			id := connections
			connections++
			mu.Unlock()
			tap := writerFunc(func(p []byte) (int, error) {
				mu.Lock()
				defer mu.Unlock()
				streams[id] = append(streams[id], p...)
				return len(p), nil
			})
			var processed atomic.Int32
			serveFrames(&processed, nil)(tappedConn{conn, io.TeeReader(conn, tap)})
		}
		for _, override := range []*cliproxyauth.ProxyConnectionPoolOverride{nil, poolBlock()} {
			upstream.mustPost("codex", upstream.client("codex", "", testConfig(), reuseLogin("a", override)))
		}
		mu.Lock()
		defer mu.Unlock()
		if upstream.hellos[0] != upstream.hellos[1] {
			t.Errorf("ClientHello changed:\n%s\n%s", upstream.hellos[0], upstream.hellos[1])
		}
		// The first request ends with its body; what follows are acknowledgements.
		end := bytes.Index(streams[0], []byte("{}")) + 2
		if end < 2 || len(streams[1]) < end || !bytes.Equal(streams[0][:end], streams[1][:end]) {
			t.Errorf("HTTP/2 bytes changed:\n%q\n%q", streams[0], streams[1])
		}
	})
}

type tappedConn struct {
	net.Conn
	reader io.Reader
}

func (c tappedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
