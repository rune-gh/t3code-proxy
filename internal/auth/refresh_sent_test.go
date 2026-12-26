package auth

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
)

// wire keeps everything the client wrote to a proxy or provider.
type wire struct {
	mu  sync.Mutex
	got bytes.Buffer
}

func (w *wire) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.got.Write(p)
}

func (w *wire) sawToken() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return bytes.Contains(w.got.Bytes(), []byte("grant"))
}

// listen passes each accepted connection to serve and closes it afterwards. serve's
// reader has read the request head up to the blank line.
func listen(t *testing.T, seen *wire, serve func(net.Conn, io.Reader)) string {
	t.Helper()
	listener, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatal(errListen)
	}
	var running sync.WaitGroup
	t.Cleanup(func() { _ = listener.Close(); running.Wait() })
	running.Go(func() {
		for {
			conn, errAccept := listener.Accept()
			if errAccept != nil {
				return
			}
			in := io.TeeReader(conn, seen)
			for head := []byte{}; !bytes.HasSuffix(head, []byte("\r\n\r\n")); {
				var one [1]byte
				if _, errRead := in.Read(one[:]); errRead != nil {
					break
				}
				head = append(head, one[0])
			}
			serve(conn, in)
			_ = conn.Close()
		}
	})
	return "http://" + listener.Addr().String()
}

func answer(status string) func(net.Conn, io.Reader) {
	return func(conn net.Conn, _ io.Reader) {
		_, _ = io.WriteString(conn, "HTTP/1.1 "+status+"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
	}
}

func TestRefreshNeverSentThroughAProxy(t *testing.T) {
	for name, proxy := range map[string]func(net.Conn, io.Reader){
		"hangs up on CONNECT":  func(net.Conn, io.Reader) {},
		"refuses CONNECT":      answer("502 Bad Gateway"),
		"wants a password":     answer("407 Proxy Authentication Required"),
		"breaks the handshake": func(conn net.Conn, in io.Reader) { answer("200 OK")(conn, in); _, _ = in.Read(make([]byte, 4096)) },
	} {
		t.Run(name, func(t *testing.T) {
			var seen wire
			proxyURL, errParse := url.Parse(listen(t, &seen, proxy))
			if errParse != nil {
				t.Fatal(errParse)
			}
			ctx, finish := new(RefreshStop).Track(context.Background())
			defer finish()
			client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
			if _, errDo := DoRefresh(client, refreshRequest(t, ctx, "https://auth.example.invalid/token")); errDo == nil {
				t.Fatal("the refresh succeeded")
			}
			if seen.sawToken() || !RefreshNeverSent(ctx) {
				t.Fatalf("proxy saw the token = %v, never sent = %v", seen.sawToken(), RefreshNeverSent(ctx))
			}
		})
	}
	t.Run("proxied without a tunnel", func(t *testing.T) {
		var seen wire
		proxyURL, errParse := url.Parse(listen(t, &seen, answer("502 Bad Gateway")))
		if errParse != nil {
			t.Fatal(errParse)
		}
		ctx, finish := new(RefreshStop).Track(context.Background())
		defer finish()
		client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
		if resp, errDo := DoRefresh(client, refreshRequest(t, ctx, "http://auth.example.invalid/token")); errDo == nil {
			_ = resp.Body.Close()
		}
		if RefreshNeverSent(ctx) {
			t.Fatal("a proxy that got the whole request counts as never sent")
		}
	})
}

func TestRefreshNeverSentWithoutProxy(t *testing.T) {
	refused := httptest.NewServer(nil)
	refused.Close()
	redirect := func(conn net.Conn, _ io.Reader) {
		_, _ = io.WriteString(conn, "HTTP/1.1 307 Temporary Redirect\r\nLocation: "+refused.URL+"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
	}
	for name, test := range map[string]struct {
		serve func(net.Conn, io.Reader) // nil: connection refused
		never bool
	}{
		"connection refused":            {nil, true},
		"answer lost":                   {func(net.Conn, io.Reader) {}, false},
		"refused by the provider":       {answer("503 Service Unavailable"), false},
		"redirected to a dead endpoint": {redirect, false},
	} {
		t.Run(name, func(t *testing.T) {
			target := refused.URL
			if test.serve != nil {
				target = listen(t, new(wire), test.serve)
			}
			ctx, finish := new(RefreshStop).Track(context.Background())
			defer finish()
			client := &http.Client{Transport: &http.Transport{}}
			if resp, errDo := DoRefresh(client, refreshRequest(t, ctx, target)); errDo == nil {
				_ = resp.Body.Close()
			}
			if got := RefreshNeverSent(ctx); got != test.never {
				t.Fatalf("never sent = %v, want %v", got, test.never)
			}
		})
	}
}

// A refresh may send several requests. One that got through settles it, whatever the
// others did, and an unknown must never read as "not sent".
func TestRefreshNeverSentCoversEveryRequest(t *testing.T) {
	refused := httptest.NewServer(nil)
	refused.Close()
	send := func(ctx context.Context, target string) {
		if resp, errDo := DoRefresh(&http.Client{Transport: &http.Transport{}}, refreshRequest(t, ctx, target)); errDo == nil {
			_ = resp.Body.Close()
		}
	}
	ctx, finish := new(RefreshStop).Track(context.Background())
	defer finish()
	if RefreshNeverSent(ctx) || RefreshNeverSent(context.Background()) {
		t.Fatal("a refresh that sent no tracked request counts as never sent")
	}
	send(ctx, refused.URL)
	if !RefreshNeverSent(ctx) {
		t.Fatal("a refused connection counts as sent")
	}
	send(ctx, listen(t, new(wire), func(net.Conn, io.Reader) {}))
	send(ctx, refused.URL)
	if RefreshNeverSent(ctx) {
		t.Fatal("the request that got through was forgotten")
	}

	silent, finishSilent := new(RefreshStop).Track(context.Background())
	defer finishSilent()
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF })}
	_, _ = DoRefresh(client, refreshRequest(t, silent, "http://auth.example.invalid"))
	if RefreshNeverSent(silent) {
		t.Fatal("a transport that reports no connections counts as never sent")
	}
}
