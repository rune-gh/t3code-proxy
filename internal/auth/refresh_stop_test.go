package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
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

func TestRefreshStopLetsNoTokenOutAfterStop(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer server.Close()
	stop := NewRefreshStop()
	ctx, finish := stop.Track(context.Background())
	defer finish()
	if saved := stop.Stop(); !closed(saved) {
		t.Fatal("a refresh that sent nothing held up shutdown")
	}
	_, errDo := DoRefresh(server.Client(), refreshRequest(t, ctx, server.URL))
	if !errors.Is(errDo, ErrRefreshAbandoned) || !errors.Is(errDo, context.Canceled) {
		t.Fatalf("error = %v, want an abandoned refresh that counts as a cancellation", errDo)
	}
	if calls.Load() != 0 {
		t.Fatal("the request went out after the stop")
	}
}

func TestDoRefreshIsAPlainRequestWithoutTracking(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) { _, _ = io.Copy(w, req.Body) }))
	defer server.Close()
	resp, errDo := DoRefresh(server.Client(), refreshRequest(t, context.Background(), server.URL))
	if errDo != nil {
		t.Fatal(errDo)
	}
	defer func() { _ = resp.Body.Close() }()
	if body, _ := io.ReadAll(resp.Body); string(body) != "refresh_token=grant" {
		t.Fatalf("body = %q", body)
	}
}

// A 307 makes net/http send the body again through GetBody.
func TestStopDuringRedirectKeepsASentRefresh(t *testing.T) {
	stop := NewRefreshStop()
	mux := http.NewServeMux()
	mux.HandleFunc("/first", func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		stop.Stop()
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
	if !closed(stop.Stop()) {
		t.Fatal("shutdown still waits after the save")
	}
}

func TestStopDuringProxyConnectAbandonsTheRefresh(t *testing.T) {
	stop := NewRefreshStop()
	release := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if body, _ := io.ReadAll(req.Body); req.Method != http.MethodConnect || len(body) != 0 {
			t.Errorf("proxy got %s with body %q", req.Method, body)
		}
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

// An answer to the headers alone says nothing about the token, so it must not reach
// the caller, who could record the login as rejected.
func TestStopDiscardsAnAnswerToAnUnsentToken(t *testing.T) {
	stop := NewRefreshStop()
	ctx, finish := stop.Track(context.Background())
	defer finish()
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		stop.Stop()
		if _, errRead := io.ReadAll(req.Body); !errors.Is(errRead, ErrRefreshAbandoned) {
			t.Errorf("body read = %v, want ErrRefreshAbandoned", errRead)
		}
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("invalid_grant")), Request: req}, nil
	})}
	if resp, errDo := DoRefresh(client, refreshRequest(t, ctx, "http://auth.example.invalid")); resp != nil || !errors.Is(errDo, ErrRefreshAbandoned) {
		t.Fatalf("response = %v, error = %v", resp, errDo)
	}
}

// A transport may still hold the body after the caller gave up on the request.
func TestFinishedRefreshCannotSendOrHoldShutdown(t *testing.T) {
	stop := NewRefreshStop()
	ctx, finish := stop.Track(context.Background())
	var body io.Reader
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body = req.Body
		return nil, errors.New("gave up")
	})}
	if _, errDo := DoRefresh(client, refreshRequest(t, ctx, "http://auth.example.invalid")); errDo == nil || errors.Is(errDo, ErrRefreshAbandoned) {
		t.Fatalf("error = %v, want the transport's", errDo)
	}
	finish()
	if n, errRead := body.Read(make([]byte, 64)); n != 0 || errRead == nil {
		t.Fatalf("late read = %d, %v; the token left after the refresh had ended", n, errRead)
	}
	if !closed(stop.Stop()) {
		t.Fatal("a finished refresh held up shutdown")
	}
}
