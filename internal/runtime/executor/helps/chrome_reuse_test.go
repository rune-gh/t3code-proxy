package helps

import (
	"bytes"
	"context"
	gotls "crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	tls "github.com/refraction-networking/utls"
	"github.com/rune-oai/t3code-proxy/internal/config"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// These tests use the process-wide pool and must not run in parallel. They run on in-memory
// connections and a virtual clock (testing/synctest).

const chromeTestThink = time.Second

// chromeUpstream is an HTTP/2 upstream that thinks for chromeTestThink and answers "ok".
type chromeUpstream struct {
	t           *testing.T
	certificate gotls.Certificate
	ignorePings bool
	// second handles the second request of a connection instead, unless it is nil.
	second func(framer *http2.Framer, streamID uint32, hangUp func())

	dials, open, processed atomic.Int32
	mu                     sync.Mutex
	links                  []*atomic.Bool // set: the link of that connection is dead
}

func newChromeUpstream(t *testing.T) *chromeUpstream {
	t.Helper()
	upstream := &chromeUpstream{t: t, certificate: newResumptionTestCertificateAt(t, time.Now())}
	// Runs in the test's bubble, so a connection that nobody closes fails the test.
	t.Cleanup(func() {
		chromeIdle.mu.Lock()
		pools := chromeIdle.conns
		chromeIdle.conns = map[chromePoolKey][]*chromeConn{}
		chromeIdle.mu.Unlock()
		for _, conns := range pools {
			for _, conn := range conns {
				conn.expiry.Stop()
				conn.close()
			}
		}
	})
	return upstream
}

// client is what NewUtlsHTTPClient uses for auth, with only the network replaced.
func (u *chromeUpstream) client(proxyURL string, cfg *config.Config, auth *cliproxyauth.Auth) http.RoundTripper {
	transport := chromeRoundTripper(proxyURL, cfg, auth)
	if reuse, ok := transport.(*chromeReuseRoundTripper); ok {
		reuse.dial = u.dial
	}
	return transport
}

func (u *chromeUpstream) dial(ctx context.Context, host, _ string) (*tls.UConn, error) {
	u.dials.Add(1)
	u.open.Add(1)
	dead := &atomic.Bool{}
	client, server := newBufferedPipe()
	u.mu.Lock()
	u.links = append(u.links, dead)
	u.mu.Unlock()
	go func() {
		defer u.open.Add(-1)
		conn := gotls.Server(droppingConn{server, dead}, &gotls.Config{Certificates: []gotls.Certificate{u.certificate}, NextProtos: []string{"h2"}})
		u.serve(conn)
		_ = conn.Close()
	}()
	conn := tls.UClient(droppingConn{client, dead}, &tls.Config{ServerName: host, InsecureSkipVerify: true}, tls.HelloChrome_Auto)
	return conn, conn.HandshakeContext(ctx)
}

func (u *chromeUpstream) serve(conn net.Conn) {
	if _, errPreface := io.ReadFull(conn, make([]byte, len(http2.ClientPreface))); errPreface != nil {
		return
	}
	framer := http2.NewFramer(conn, conn)
	var writing sync.Mutex
	write := func(frames func()) {
		writing.Lock()
		defer writing.Unlock()
		frames()
	}
	write(func() { _ = framer.WriteSettings() })
	requests := 0
	for {
		frame, errRead := framer.ReadFrame()
		if errRead != nil {
			return
		}
		switch frame := frame.(type) {
		case *http2.PingFrame:
			if !frame.IsAck() && !u.ignorePings {
				write(func() { _ = framer.WritePing(true, frame.Data) })
			}
		case *http2.DataFrame:
			if !frame.StreamEnded() {
				continue
			}
			streamID := frame.StreamID
			if requests++; requests == 2 && u.second != nil {
				write(func() { u.second(framer, streamID, func() { _ = conn.Close() }) })
				continue
			}
			u.processed.Add(1)
			time.AfterFunc(chromeTestThink, func() {
				write(func() {
					var block bytes.Buffer
					_ = hpack.NewEncoder(&block).WriteField(hpack.HeaderField{Name: ":status", Value: "200"})
					_ = framer.WriteHeaders(http2.HeadersFrameParam{StreamID: streamID, BlockFragment: block.Bytes(), EndHeaders: true})
					_ = framer.WriteData(streamID, true, []byte("ok"))
				})
			})
		}
	}
}

func (u *chromeUpstream) killLinks() {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, dead := range u.links {
		dead.Store(true)
	}
}

func chromePost(ctx context.Context, transport http.RoundTripper) (string, error) {
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", strings.NewReader("{}"))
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

// post sends a request that must succeed and returns how long it took beyond the thinking.
func (u *chromeUpstream) post(transport http.RoundTripper) time.Duration {
	u.t.Helper()
	started := time.Now()
	if body, errPost := chromePost(context.Background(), transport); errPost != nil || body != "ok" {
		u.t.Fatalf("post = %q, %v", body, errPost)
	}
	extra := time.Since(started) - chromeTestThink
	synctest.Wait()
	return extra
}

func (u *chromeUpstream) want(dials, open, processed int32) {
	u.t.Helper()
	synctest.Wait()
	if d, o, p := u.dials.Load(), u.open.Load(), u.processed.Load(); d != dials || o != open || p != processed {
		u.t.Fatalf("connections made %d, open %d, requests processed %d; want %d, %d, %d", d, o, p, dials, open, processed)
	}
}

// droppingConn loses every byte once dead is set, and neither side is told.
type droppingConn struct {
	net.Conn
	dead *atomic.Bool
}

func (c droppingConn) Write(p []byte) (int, error) {
	if c.dead.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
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

func codexLogin(id string, override *cliproxyauth.ProxyConnectionPoolOverride) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:                  id,
		Metadata:            map[string]any{"auth_kind": "oauth", "access_token": "access-" + id, "refresh_token": "refresh-" + id},
		ProxyConnectionPool: override,
	}
}

func TestCodexReuseIsOptIn(t *testing.T) {
	off, zero := false, 0
	apiKey := codexLogin("key", poolBlock())
	apiKey.Metadata["auth_kind"] = "apikey"
	for name, auth := range map[string]*cliproxyauth.Auth{
		"no credential":      nil,
		"not opted in":       codexLogin("a", nil),
		"enabled false":      codexLogin("a", &cliproxyauth.ProxyConnectionPoolOverride{Enabled: &off}),
		"zero idle time":     codexLogin("a", &cliproxyauth.ProxyConnectionPoolOverride{IdleConnTimeout: "0s"}),
		"negative idle time": codexLogin("a", &cliproxyauth.ProxyConnectionPoolOverride{IdleConnTimeout: "-1s"}),
		"zero connections":   codexLogin("a", &cliproxyauth.ProxyConnectionPoolOverride{MaxIdleConnsPerHost: &zero}),
		"API key":            apiKey,
	} {
		client := NewUtlsHTTPClient(context.Background(), testConfig(), auth, 0)
		if transport := client.Transport.(*fallbackRoundTripper).chrome; fmt.Sprintf("%T", transport) != "*helps.utlsRoundTripper" {
			t.Errorf("%s: transport = %T, want a connection per request", name, transport)
		}
	}
	client := NewUtlsHTTPClient(context.Background(), testConfig(), codexLogin("a", poolBlock()), 0)
	if _, reuse := client.Transport.(*fallbackRoundTripper).chrome.(*chromeReuseRoundTripper); !reuse {
		t.Error("an opted-in login does not reuse connections")
	}
}

func TestCodexReuseNeverSharesConnections(t *testing.T) {
	type request struct {
		proxy string
		cfg   *config.Config
		auth  *cliproxyauth.Auth
	}
	refreshed, signedInAgain := codexLogin("a", poolBlock()), codexLogin("a", poolBlock())
	refreshed.Metadata["access_token"] = "access-after-refresh"
	signedInAgain.Metadata["refresh_token"] = "another-refresh-token"
	first := request{"", &config.Config{ProxyPoolGeneration: 1}, codexLogin("a", poolBlock())}
	for name, test := range map[string]struct {
		second request
		dials  int32
	}{
		"same login":          {first, 1},
		"access token change": {request{first.proxy, first.cfg, refreshed}, 1},
		"new sign-in":         {request{first.proxy, first.cfg, signedInAgain}, 2},
		"another login":       {request{first.proxy, first.cfg, codexLogin("b", poolBlock())}, 2},
		"another proxy":       {request{"direct", first.cfg, first.auth}, 2},
		"config reload":       {request{first.proxy, &config.Config{ProxyPoolGeneration: 2}, first.auth}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := newChromeUpstream(t)
				upstream.post(upstream.client(first.proxy, first.cfg, first.auth))
				upstream.post(upstream.client(test.second.proxy, test.second.cfg, test.second.auth))
				upstream.want(test.dials, test.dials, 2)
			})
		})
	}
}

func TestCodexReuseBoundsIdleConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := newChromeUpstream(t)
		login := upstream.client("", testConfig(), codexLogin("a", poolBlock()))
		var requests sync.WaitGroup
		for range 5 {
			requests.Go(func() {
				if _, errPost := chromePost(context.Background(), login); errPost != nil {
					t.Error(errPost)
				}
			})
		}
		requests.Wait()
		upstream.want(5, 2, 5)
		<-time.After(proxyPoolDefaultIdleConnTimeout + time.Second)
		upstream.want(5, 0, 5)
	})
}

// The link dies while the login's connections are idle.
func TestCodexReuseSurvivesDeadLink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := newChromeUpstream(t)
		login := upstream.client("", testConfig(), codexLogin("a", poolBlock()))
		var requests sync.WaitGroup
		for range 2 {
			requests.Go(func() { _, _ = chromePost(context.Background(), login) })
		}
		requests.Wait()
		upstream.want(2, 2, 2)
		upstream.killLinks()
		if extra := upstream.post(login); extra != chromeMinPingWait {
			t.Fatalf("request after the link died took %s longer, want the ping's %s", extra, chromeMinPingWait)
		}
		if extra := upstream.post(login); extra != 0 {
			t.Fatalf("the one after that took %s longer: it did not take the new connection", extra)
		}
		if dials, processed := upstream.dials.Load(), upstream.processed.Load(); dials != 3 || processed != 4 {
			t.Fatalf("%d connections and %d requests processed, want 3 and 4", dials, processed)
		}
	})
}

// An upstream that ignores pings must not cost each request the ping's time.
func TestCodexReuseNeedsUpstreamThatAnswersPings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := newChromeUpstream(t)
		upstream.ignorePings = true
		login := upstream.client("", testConfig(), codexLogin("a", poolBlock()))
		for range 3 {
			if extra := upstream.post(login); extra != 0 {
				t.Fatalf("request took %s longer", extra)
			}
		}
		upstream.want(3, 0, 3)
	})
}

func TestCodexReuseAfterEarlyClose(t *testing.T) {
	for name, test := range map[string]struct {
		cancel bool
		dials  int32
	}{
		"answer finished": {false, 1}, // executors stop reading at the last event
		"client gave up":  {true, 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := newChromeUpstream(t)
				login := upstream.client("", testConfig(), codexLogin("a", poolBlock()))
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				req, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, "https://chatgpt.com/", strings.NewReader("{}"))
				if errRequest != nil {
					t.Fatal(errRequest)
				}
				resp, errRoundTrip := login.RoundTrip(req)
				if errRoundTrip != nil {
					t.Fatal(errRoundTrip)
				}
				if test.cancel {
					cancel()
				}
				if errClose := resp.Body.Close(); errClose != nil && !test.cancel {
					t.Fatal(errClose)
				}
				upstream.post(login)
				if dials := upstream.dials.Load(); dials != test.dials {
					t.Fatalf("connections = %d, want %d", dials, test.dials)
				}
			})
		})
	}
}

// The upstream ends the connection just as the second request arrives.
func TestCodexReuseRepeatsOnlyUnprocessedRequests(t *testing.T) {
	for name, test := range map[string]struct {
		second func(framer *http2.Framer, streamID uint32, hangUp func())
		moves  bool
	}{
		"goaway": {func(framer *http2.Framer, streamID uint32, hangUp func()) {
			_ = framer.WriteGoAway(streamID-2, http2.ErrCodeNo, nil)
			hangUp()
		}, true},
		"refused stream": {func(framer *http2.Framer, streamID uint32, _ func()) {
			_ = framer.WriteRSTStream(streamID, http2.ErrCodeRefusedStream)
		}, true},
		"internal error": {func(framer *http2.Framer, streamID uint32, _ func()) {
			_ = framer.WriteRSTStream(streamID, http2.ErrCodeInternal)
		}, false},
		"hang up": {func(_ *http2.Framer, _ uint32, hangUp func()) { hangUp() }, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := newChromeUpstream(t)
				upstream.second = test.second
				login := upstream.client("", testConfig(), codexLogin("a", poolBlock()))
				upstream.post(login)
				if test.moves {
					upstream.post(login)
					upstream.want(2, 1, 2)
					return
				}
				if _, errPost := chromePost(context.Background(), login); errPost == nil {
					t.Fatal("a request the upstream may have processed succeeded")
				}
				upstream.want(1, 0, 1)
			})
		})
	}
}
