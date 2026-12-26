package auth

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func refreshRequest(t *testing.T, ctx context.Context, target string) *http.Request {
	t.Helper()
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader("refresh_token=grant"))
	if errReq != nil {
		t.Fatal(errReq)
	}
	return req
}

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// writeLog records what a request puts on the wire, one entry per write.
type writeLog struct {
	net.Conn
	mu     *sync.Mutex
	writes *[][]byte
}

func (c writeLog) Write(p []byte) (int, error) {
	c.mu.Lock()
	*c.writes = append(*c.writes, bytes.Clone(p))
	c.mu.Unlock()
	return c.Conn.Write(p)
}

func TestTrackedRefreshIsAPlainRequestOnTheWire(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { _, _ = io.Copy(w, req.Body) }))
	defer server.Close()
	send := func(do func(*http.Client, *http.Request) (*http.Response, error), ctx context.Context) [][]byte {
		var mu sync.Mutex
		var writes [][]byte
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, errDial := (&net.Dialer{}).DialContext(ctx, network, addr)
			return writeLog{conn, &mu, &writes}, errDial
		}}}
		resp, errDo := do(client, refreshRequest(t, ctx, server.URL))
		if errDo != nil {
			t.Fatal(errDo)
		}
		if body, errRead := io.ReadAll(resp.Body); errRead != nil || string(body) != "refresh_token=grant" {
			t.Fatalf("body = %q, %v", body, errRead)
		}
		_ = resp.Body.Close()
		mu.Lock()
		defer mu.Unlock()
		return writes
	}
	plain := send((*http.Client).Do, context.Background())
	ctx, finish := new(RefreshStop).Track(context.Background())
	defer finish()
	tracked := send(DoRefresh, ctx)
	if len(plain) != 1 || len(tracked) != 1 || !bytes.Equal(plain[0], tracked[0]) {
		t.Fatalf("writes differ:\nplain   %q\ntracked %q", plain, tracked)
	}
}

func TestStopLetsNoRefreshStart(t *testing.T) {
	stop := new(RefreshStop)
	ctx, finish := stop.Track(context.Background())
	defer finish()
	if !closed(stop.Stop()) {
		t.Fatal("a refresh that sent nothing held up shutdown")
	}
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("the request started after the stop")
		return nil, errors.New("unexpected")
	})}
	if _, errDo := DoRefresh(client, refreshRequest(t, ctx, "http://auth.example.invalid")); !errors.Is(errDo, ErrRefreshAbandoned) || !errors.Is(errDo, context.Canceled) {
		t.Fatalf("error = %v, want an abandoned refresh that counts as a cancellation", errDo)
	}
}

// slowClose gives a request that is under way a head start over Close. It sits on top of
// TLS, whose own Close writes too.
type slowClose struct {
	*tls.Conn
	wrote chan struct{}
}

func (c slowClose) Write(p []byte) (int, error) {
	n, errWrite := c.Conn.Write(p)
	select {
	case c.wrote <- struct{}{}:
	default:
	}
	return n, errWrite
}

func (c slowClose) Close() error {
	select {
	case <-c.wrote:
	case <-time.After(5 * time.Millisecond):
	}
	return c.Conn.Close()
}

// With an idle connection at hand, the connection and the cancellation are ready at the
// same moment. net/http picks one at random and may write although it was canceled.
func TestStopAsTheConnectionArrivesKeepsTheTokenIn(t *testing.T) {
	var tokens atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		if body, _ := io.ReadAll(req.Body); len(body) > 0 {
			tokens.Add(1)
		}
	}))
	var conn slowClose
	client := &http.Client{Transport: &http.Transport{
		DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			raw, errDial := (&tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true}}).DialContext(ctx, network, addr)
			if errDial != nil {
				return nil, errDial
			}
			conn = slowClose{raw.(*tls.Conn), make(chan struct{}, 1)}
			return conn, nil
		},
	}}
	for range 50 {
		warm, errWarm := client.Get(server.URL)
		if errWarm != nil {
			t.Fatal(errWarm)
		}
		_ = warm.Body.Close()
		stop := new(RefreshStop)
		ctx, finish := stop.Track(httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
			GetConn: func(string) {
				select {
				case <-conn.wrote: // the warm-up request's
				default:
				}
				stop.Stop()
			},
		}))
		_, errDo := DoRefresh(client, refreshRequest(t, ctx, server.URL))
		finish()
		if !errors.Is(errDo, ErrRefreshAbandoned) {
			t.Fatalf("error = %v, want ErrRefreshAbandoned", errDo)
		}
	}
	client.CloseIdleConnections()
	server.Close()
	if tokens.Load() > 0 {
		t.Fatalf("%d of 50 abandoned refreshes had sent their token", tokens.Load())
	}
}

// A 307 makes net/http ask for a connection again and repeat the body.
func TestStopDuringRedirectKeepsASentRefresh(t *testing.T) {
	stop := new(RefreshStop)
	mux := http.NewServeMux()
	mux.HandleFunc("/first", func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		stop.Stop()
		w.Header().Set("Connection", "close")
		http.Redirect(w, req, "/second", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/second", func(w http.ResponseWriter, req *http.Request) { _, _ = io.Copy(w, req.Body) })
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx, finish := stop.Track(context.Background())
	resp, errDo := DoRefresh(server.Client(), refreshRequest(t, ctx, server.URL+"/first"))
	if errDo != nil {
		t.Fatalf("a sent refresh was cut off at the redirect: %v", errDo)
	}
	defer func() { _ = resp.Body.Close() }()
	if body, errRead := io.ReadAll(resp.Body); errRead != nil || string(body) != "refresh_token=grant" {
		t.Fatalf("replayed body = %q, %v", body, errRead)
	}
	if closed(stop.Stop()) {
		t.Fatal("shutdown did not wait for the save")
	}
	finish()
	finish()
	if !closed(stop.Stop()) {
		t.Fatal("shutdown still waits after the save")
	}
}

func TestStopDuringProxyConnectAbandonsTheRefresh(t *testing.T) {
	stop := new(RefreshStop)
	release := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		stop.Stop()
		<-release // no answer to CONNECT while the refresh runs
	}))
	defer proxy.Close()
	defer close(release)
	proxyURL, errParse := url.Parse(proxy.URL)
	if errParse != nil {
		t.Fatal(errParse)
	}
	ctx, finish := stop.Track(context.Background())
	defer finish()
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	if _, errDo := DoRefresh(client, refreshRequest(t, ctx, "https://auth.example.invalid/token")); !errors.Is(errDo, ErrRefreshAbandoned) {
		t.Fatalf("error = %v, want ErrRefreshAbandoned", errDo)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// Without trace events nobody knows whether the token left, so the refresh must finish.
func TestStopKeepsRefreshOnATransportWithoutTraceEvents(t *testing.T) {
	stop := new(RefreshStop)
	ctx, finish := stop.Track(context.Background())
	defer finish()
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		stop.Stop()
		if errContext := req.Context().Err(); errContext != nil {
			return nil, errContext
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
	})}
	if resp, errDo := DoRefresh(client, refreshRequest(t, ctx, "http://auth.example.invalid")); errDo != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("response = %v, error = %v", resp, errDo)
	}
}
