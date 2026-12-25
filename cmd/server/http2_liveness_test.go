package main

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rune-oai/t3code-proxy/sdk/proxyutil"
)

// droppableConn can start losing every byte in both directions while staying open, which
// is what a dead VPN, Wi-Fi or NAT path looks like from both ends.
type droppableConn struct {
	net.Conn
	dropped *atomic.Bool
}

func (c droppableConn) Write(p []byte) (int, error) {
	if c.dropped.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error   { close(l.closed); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// livenessUpstream is an HTTP/2 server on in-memory connections, reached through a clone of
// the hub's default transport.
type livenessUpstream struct {
	client  *http.Client
	dials   atomic.Int32
	hits    atomic.Int32
	dropped atomic.Pointer[atomic.Bool] // of the latest connection
}

func newLivenessUpstream(t *testing.T, certificate tls.Certificate, handler http.HandlerFunc) *livenessUpstream {
	t.Helper()
	upstream := &livenessUpstream{}
	listener := &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	server := &http.Server{
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{certificate}, NextProtos: []string{"h2"}},
		ErrorLog:  log.New(io.Discard, "", 0),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstream.hits.Add(1)
			handler(w, r)
		}),
	}
	served := make(chan error, 1)
	go func() { served <- server.ServeTLS(listener, "", "") }()

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
		upstream.dials.Add(1)
		dropped := &atomic.Bool{}
		upstream.dropped.Store(dropped)
		clientSide, serverSide := net.Pipe()
		listener.conns <- droppableConn{serverSide, dropped}
		return droppableConn{clientSide, dropped}, nil
	}
	upstream.client = &http.Client{Transport: transport}
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		if errClose := server.Close(); errClose != nil {
			t.Errorf("close server: %v", errClose)
		}
		if errServe := <-served; !errors.Is(errServe, http.ErrServerClosed) {
			t.Errorf("serve: %v", errServe)
		}
	})
	return upstream
}

func (u *livenessUpstream) post() (string, error) {
	resp, errPost := u.client.Post("https://upstream.invalid/v1/responses", "application/json", strings.NewReader("{}"))
	if errPost != nil {
		return "", errPost
	}
	body, errRead := io.ReadAll(resp.Body)
	return string(body), errors.Join(errRead, resp.Body.Close())
}

func livenessTestCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	return server.TLS.Certificates[0]
}

func TestHTTP2SilentPeerFailsStuckRequestsAndNextOneReconnects(t *testing.T) {
	certificate := livenessTestCertificate(t)
	for _, firstByteSent := range []bool{false, true} {
		name := "before first byte"
		if firstByteSent {
			name = "after first byte"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var stuck atomic.Bool
				stuck.Store(true)
				upstream := newLivenessUpstream(t, certificate, func(w http.ResponseWriter, r *http.Request) {
					if stuck.Load() {
						if firstByteSent {
							_, _ = io.WriteString(w, "partial")
							w.(http.Flusher).Flush()
						}
						<-r.Context().Done()
						return
					}
					_, _ = io.WriteString(w, "ok")
				})

				const requests = 3
				type result struct {
					body string
					err  error
				}
				results := make(chan result, requests)
				for range requests {
					go func() {
						body, errPost := upstream.post()
						results <- result{body, errPost}
					}()
					synctest.Wait()
				}
				if hits, dials := upstream.hits.Load(), upstream.dials.Load(); hits != requests || dials != 1 {
					t.Fatalf("setup: %d requests on %d connections, want %d on 1", hits, dials, requests)
				}
				upstream.dropped.Load().Store(true)
				stuck.Store(false)
				dropped := time.Now()

				for range requests {
					got := <-results
					if got.err == nil || !strings.Contains(got.err.Error(), "http2: client connection lost") {
						t.Fatalf("stuck request = %q, %v; want a lost connection", got.body, got.err)
					}
				}
				if waited, limit := time.Since(dropped), http2PingAfterSilence+http2PingAnswerWithin; waited > limit {
					t.Fatalf("stuck requests failed after %s, want at most %s", waited, limit)
				}
				if hits := upstream.hits.Load(); hits != requests {
					t.Fatalf("upstream saw %d requests, want %d: a stuck request was replayed", hits, requests)
				}
				if body, errPost := upstream.post(); errPost != nil || body != "ok" {
					t.Fatalf("next request = %q, %v", body, errPost)
				}
				if dials := upstream.dials.Load(); dials != 2 {
					t.Fatalf("dials = %d, want a second connection", dials)
				}
			})
		})
	}
}

func TestHTTP2SlowHealthyPeerIsNeverCutOff(t *testing.T) {
	certificate := livenessTestCertificate(t)
	synctest.Test(t, func(t *testing.T) {
		upstream := newLivenessUpstream(t, certificate, func(w http.ResponseWriter, _ *http.Request) {
			<-time.After(time.Hour) // thinking before the first byte
			_, _ = io.WriteString(w, "slow ")
			w.(http.Flusher).Flush()
			<-time.After(time.Hour) // and in the middle of the answer
			_, _ = io.WriteString(w, "answer")
		})
		started := time.Now()
		if body, errPost := upstream.post(); errPost != nil || body != "slow answer" {
			t.Fatalf("post = %q, %v", body, errPost)
		}
		if waited := time.Since(started); waited < 2*time.Hour {
			t.Fatalf("answered after %s, want the full two hours of silence", waited)
		}
		if dials := upstream.dials.Load(); dials != 1 {
			t.Fatalf("dials = %d, want 1", dials)
		}
	})
}

// Every transport the hub derives from the default one must inherit the pings, whatever
// the route to the upstream is.
func TestHTTP2LivenessPingsReachDerivedTransports(t *testing.T) {
	transports := map[string]*http.Transport{
		"default": http.DefaultTransport.(*http.Transport),
		"direct":  proxyutil.NewDirectTransport(),
	}
	for _, proxyURL := range []string{"http://proxy.invalid:3128", "https://proxy.invalid:3129", "socks5://proxy.invalid:1080"} {
		transport, _, errBuild := proxyutil.BuildHTTPTransport(proxyURL)
		if errBuild != nil {
			t.Fatalf("build %s: %v", proxyURL, errBuild)
		}
		transports[proxyURL] = transport
	}
	for name, transport := range transports {
		if config := transport.HTTP2; config == nil || config.SendPingTimeout != http2PingAfterSilence || config.PingTimeout != http2PingAnswerWithin {
			t.Errorf("%s: HTTP2 = %+v, want liveness pings", name, config)
		}
	}
}
