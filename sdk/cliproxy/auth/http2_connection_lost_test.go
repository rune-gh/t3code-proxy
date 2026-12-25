package auth

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/rune-oai/t3code-proxy/internal/registry"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// http2PingFailure returns the error net/http really produces when an HTTP/2 upstream does
// not answer a liveness PING, or answers it with GOAWAY. The classification matches
// net/http's own text, so a Go release that rewords it fails here.
func http2PingFailure(t *testing.T, certificate tls.Certificate, firstByteSent, goAway bool) (failure error) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		clientSide, serverSide := net.Pipe()
		served := make(chan error, 1)
		go func() {
			served <- serveUntilPing(tls.Server(serverSide, &tls.Config{Certificates: []tls.Certificate{certificate}, NextProtos: []string{"h2"}}), firstByteSent, goAway)
		}()
		transport := &http.Transport{
			ForceAttemptHTTP2: true,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			HTTP2:             &http.HTTP2Config{SendPingTimeout: time.Second, PingTimeout: time.Second},
			DialContext:       func(context.Context, string, string) (net.Conn, error) { return clientSide, nil },
		}
		resp, errPost := (&http.Client{Transport: transport}).Post("https://upstream.invalid/v1", "application/json", strings.NewReader("{}"))
		if firstByteSent {
			if errPost != nil {
				t.Fatalf("response headers: %v", errPost)
			}
			_, errPost = io.ReadAll(resp.Body)
			if errClose := resp.Body.Close(); errClose != nil {
				t.Errorf("close body: %v", errClose)
			}
		}
		if errPost == nil {
			t.Fatal("request succeeded on a dead connection")
		}
		failure = errPost
		if errServe := <-served; errServe != nil && !errors.Is(errServe, io.EOF) && !errors.Is(errServe, io.ErrClosedPipe) {
			t.Errorf("serve: %v", errServe)
		}
	})
	return failure
}

func serveUntilPing(conn *tls.Conn, firstByteSent, goAway bool) (err error) {
	defer func() { _ = conn.Close() }()
	if _, errPreface := io.ReadFull(conn, make([]byte, len(http2.ClientPreface))); errPreface != nil {
		return errPreface
	}
	framer := http2.NewFramer(conn, conn)
	if errSettings := framer.WriteSettings(); errSettings != nil {
		return errSettings
	}
	for {
		frame, errRead := framer.ReadFrame()
		if errRead != nil {
			return errRead
		}
		switch frame := frame.(type) {
		case *http2.HeadersFrame:
			if !firstByteSent {
				continue
			}
			var block strings.Builder
			if errEncode := hpack.NewEncoder(&block).WriteField(hpack.HeaderField{Name: ":status", Value: "200"}); errEncode != nil {
				return errEncode
			}
			// net.Pipe has no buffer, so keep reading while this is written.
			param := http2.HeadersFrameParam{StreamID: frame.StreamID, BlockFragment: []byte(block.String()), EndHeaders: true}
			headersWritten := make(chan error, 1)
			go func() { headersWritten <- framer.WriteHeaders(param) }()
			defer func() { err = errors.Join(err, <-headersWritten) }()
		case *http2.PingFrame:
			if goAway {
				return framer.WriteGoAway(1, http2.ErrCodeEnhanceYourCalm, []byte("too_many_pings"))
			}
		}
	}
}

func TestHTTP2ConnectionLostKeepsAccountsHealthyAndIsNotReplayed(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })

	server := httptest.NewTLSServer(http.NotFoundHandler())
	certificate := server.TLS.Certificates[0]
	server.Close()

	for _, goAway := range []bool{false, true} {
		for _, firstByteSent := range []bool{false, true} {
			t.Run(fmt.Sprintf("goaway=%t/first byte sent=%t", goAway, firstByteSent), func(t *testing.T) {
				failure := http2PingFailure(t, certificate, firstByteSent, goAway)
				assertFailureKeepsAccountsHealthyAndIsNotReplayed(t, failure)
			})
		}
	}
}

func TestReusedConnectionFailureKeepsAccountsHealthyAndIsNotReplayed(t *testing.T) {
	previous := quotaCooldownDisabled.Load()
	quotaCooldownDisabled.Store(false)
	t.Cleanup(func() { quotaCooldownDisabled.Store(previous) })
	// What net/http reports when the upstream closes a kept-alive connection under a request.
	cause := &url.Error{Op: "Post", URL: "https://upstream.invalid", Err: errors.New("http: server closed idle connection")}
	assertFailureKeepsAccountsHealthyAndIsNotReplayed(t, cliproxyexecutor.NewReusedConnectionError(cause))
}

func assertFailureKeepsAccountsHealthyAndIsNotReplayed(t *testing.T, failure error) {
	t.Helper()
	for _, kind := range []string{"execute", "stream", "count"} {
		t.Run(kind, func(t *testing.T) {
			// Spare accounts and retry rounds are available, and must stay unused.
			manager := NewManager(nil, nil, nil)
			manager.SetRetryConfig(3, 0, 0)
			executor := &transportThenSuccessExecutor{identifier: "xai", fail: failure}
			manager.RegisterExecutor(executor)
			model := "http2-lost-" + uuid.NewString()
			authIDs := []string{"http2-lost-a-" + uuid.NewString(), "http2-lost-b-" + uuid.NewString()}
			for _, authID := range authIDs {
				registry.GetGlobalRegistry().RegisterClient(authID, "xai", []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
				if _, errRegister := manager.Register(context.Background(), &Auth{ID: authID, Provider: "xai"}); errRegister != nil {
					t.Fatalf("register auth: %v", errRegister)
				}
			}
			call := func() (err error) {
				req := cliproxyexecutor.Request{Model: model}
				switch kind {
				case "execute":
					_, err = manager.Execute(context.Background(), []string{"xai"}, req, cliproxyexecutor.Options{})
				case "stream":
					_, err = manager.ExecuteStream(context.Background(), []string{"xai"}, req, cliproxyexecutor.Options{})
				default:
					_, err = manager.ExecuteCount(context.Background(), []string{"xai"}, req, cliproxyexecutor.Options{})
				}
				return err
			}
			if errCall := call(); !errors.Is(errCall, failure) {
				t.Fatalf("error = %v, want %v", errCall, failure)
			}
			if calls := executor.callCount(); calls != 1 {
				t.Fatalf("executor calls = %d, want 1: the request may have reached the upstream", calls)
			}
			for _, authID := range authIDs {
				assertNoCooldown(t, manager, authID, model)
			}
			if errNext := call(); errNext != nil {
				t.Fatalf("next request: %v", errNext)
			}
		})
	}
}

func TestHTTP2ConnectionLostIgnoresLookalikes(t *testing.T) {
	for name, err := range map[string]error{
		"nil":                   nil,
		"upstream body quote":   &Error{HTTPStatus: http.StatusBadGateway, Message: "http2: client connection lost"},
		"quoted in other error": errors.New("upstream said: http2: client connection lost"),
		"graceful goaway":       &url.Error{Op: "Post", URL: "https://upstream.invalid", Err: errors.New(`http2: server sent GOAWAY and closed the connection; LastStreamID=1, ErrCode=NO_ERROR, debug=""`)},
	} {
		if isHTTP2ConnectionLostError(err) {
			t.Errorf("%s: classified as a lost connection", name)
		}
	}
}
