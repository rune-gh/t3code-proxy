package auth

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/net/http2"
)

// http2Failure returns the error of a request whose HTTP/2 answer ends in the way end describes.
// The connection closes afterwards unless end only resets the stream.
func http2Failure(t *testing.T, answerFirst bool, end func(*http2.Framer, uint32) (keepOpen bool)) error {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	server.TLS = &tls.Config{NextProtos: []string{"h2"}}
	server.Config.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){"h2": func(_ *http.Server, conn *tls.Conn, _ http.Handler) {
		preface := make([]byte, len(http2.ClientPreface))
		if _, errRead := io.ReadFull(conn, preface); errRead != nil {
			return
		}
		framer := http2.NewFramer(conn, conn)
		_ = framer.WriteSettings()
		for {
			frame, errRead := framer.ReadFrame()
			if errRead != nil {
				return
			}
			if headers, ok := frame.(*http2.HeadersFrame); ok {
				if answerFirst {
					_ = framer.WriteHeaders(http2.HeadersFrameParam{StreamID: headers.StreamID, BlockFragment: []byte{0x88}, EndHeaders: true})
					_ = framer.WriteData(headers.StreamID, false, []byte("half"))
				}
				if !end(framer, headers.StreamID) {
					return
				}
			}
		}
	}}
	server.StartTLS()
	defer server.Close()
	return getFailure(t, &http.Client{Transport: &http2.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}, server.URL)
}

// rawFailure returns the error of a request to a server that sends answer and hangs up.
func rawFailure(t *testing.T, answer string, client func(address string) (*http.Client, string)) error {
	t.Helper()
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatal(errListen)
	}
	defer func() { _ = listener.Close() }()
	go func() {
		for {
			conn, errAccept := listener.Accept()
			if errAccept != nil {
				return
			}
			_, _ = http.ReadRequest(bufio.NewReader(conn))
			_, _ = io.WriteString(conn, answer)
			_ = conn.Close()
		}
	}()
	c, address := client(listener.Addr().String())
	return getFailure(t, c, address)
}

func getFailure(t *testing.T, client *http.Client, address string) error {
	t.Helper()
	response, errGet := client.Post(address, "application/json", strings.NewReader("{}"))
	if errGet != nil {
		return errGet
	}
	defer func() { _ = response.Body.Close() }()
	if _, errRead := io.ReadAll(response.Body); errRead != nil {
		return errRead
	}
	t.Fatal("the request did not fail")
	return nil
}

// A transport failure says nothing about the account, so it must not lock out the only one
// for a minute, whatever its text. The errors are real ones, from local servers.
func TestTransportFailureDoesNotLockOutTheOnlyAccount(t *testing.T) {
	withQuotaCooldownEnabled(t)
	setTransientCooldownForTest(t, 0)
	reset := func(code http2.ErrCode) func(*http2.Framer, uint32) bool {
		return func(f *http2.Framer, stream uint32) bool { return f.WriteRSTStream(stream, code) == nil }
	}
	goAway := func(f *http2.Framer, stream uint32) bool {
		_ = f.WriteGoAway(stream, http2.ErrCodeInternal, nil)
		return false
	}
	direct := func(address string) (*http.Client, string) { return &http.Client{}, "http://" + address }
	proxied := func(address string) (*http.Client, string) {
		return &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: address})}}, "https://provider.invalid"
	}
	untrusted := httptest.NewUnstartedServer(http.NotFoundHandler())
	untrusted.Config.ErrorLog = nil
	untrusted.StartTLS()
	defer untrusted.Close()

	failures := map[string]error{
		"goaway before the answer": http2Failure(t, false, goAway),
		"goaway mid-answer":        http2Failure(t, true, goAway),
		"truncated body":           rawFailure(t, "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\nhalf", direct),
		"no answer":                rawFailure(t, "", direct),
		"malformed answer":         rawFailure(t, "nonsense\r\n\r\n", direct),
		"proxy refuses":            rawFailure(t, "HTTP/1.1 403 Forbidden\r\n\r\n", proxied),
		"proxy cannot connect":     rawFailure(t, "HTTP/1.1 502 Bad Gateway\r\n\r\n", proxied),
		"certificate not trusted":  getFailure(t, &http.Client{}, untrusted.URL),
		"dns":                      &url.Error{Op: "Post", URL: "https://provider.invalid", Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "provider.invalid", IsNotFound: true}}},
		"timeout":                  &url.Error{Op: "Post", URL: "https://provider.invalid", Err: context.DeadlineExceeded},
		"client went away":         &url.Error{Op: "Post", URL: "https://provider.invalid", Err: context.Canceled},
		"unknown":                  errors.New("upstream exploded"),
	}
	for _, code := range []http2.ErrCode{http2.ErrCodeProtocol, http2.ErrCodeInternal, http2.ErrCodeCancel, http2.ErrCodeEnhanceYourCalm} {
		failures["reset before the answer "+code.String()] = http2Failure(t, false, reset(code))
		failures["reset mid-answer "+code.String()] = http2Failure(t, true, reset(code))
	}
	for name, failure := range failures {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := newTransientHoldManager(t, 1, &flakyUpstream{})
				m.MarkResult(context.Background(), Result{AuthID: "transient-hold-0", Provider: "gemini", Model: transientHoldModel, Error: resultErrorFromError(failure), ExecutionSeq: m.nextExecutionSeq()})
				auth, _ := m.GetByID("transient-hold-0")
				var hold time.Duration
				if state := auth.ModelStates[transientHoldModel]; state != nil && !state.NextRetryAfter.IsZero() {
					hold = time.Until(state.NextRetryAfter)
				}
				t.Logf("hold %v after %v", hold, failure)
				if hold > transientHoldSteps[0] {
					t.Fatalf("hold = %v, want at most %v", hold, transientHoldSteps[0])
				}
			})
		})
	}
}
