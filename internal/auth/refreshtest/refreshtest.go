// Package refreshtest checks that neither a failure nor shutdown loses a provider's rotated token.
package refreshtest

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	baseauth "github.com/rune-oai/t3code-proxy/internal/auth"
)

// raceRounds stops per protocol; run with -count to repeat the race more often.
const raceRounds = 300

// Refresh performs one provider refresh over client and returns the new refresh token.
type Refresh func(ctx context.Context, client *http.Client, token string) (string, error)

var tokenPattern = regexp.MustCompile(`old-[a-z0-9-]+`)

type provider struct {
	*httptest.Server
	received chan string   // unbuffered when set: announces each token before answering
	answer   chan struct{} // when set, holds the answer until closed
	lose     bool          // hang up instead of answering

	mu   sync.Mutex
	seen map[string]bool
}

func newProvider(t *testing.T, http2 bool) *provider {
	t.Helper()
	p := &provider{seen: make(map[string]bool)}
	p.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		token := tokenPattern.FindString(string(body))
		if token != "" {
			p.mu.Lock()
			p.seen[token] = true
			p.mu.Unlock()
			if p.received != nil {
				p.received <- token
			}
			if p.answer != nil {
				<-p.answer
			}
		}
		if p.lose {
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"access","refresh_token":"new-%s","token_type":"Bearer","expires_in":3600}`, strings.TrimPrefix(token, "old-"))
	}))
	p.EnableHTTP2 = http2
	p.StartTLS()
	t.Cleanup(p.Close)
	return p
}

func (p *provider) sawToken(token string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seen[token]
}

// client reaches the provider whatever host the request names.
func (p *provider) client(http2 bool) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, p.Listener.Addr().String())
		},
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		ForceAttemptHTTP2: http2,
		DisableKeepAlives: true,
	}}
}

type outcome struct {
	token string
	err   error
}

// RunFailures checks that a failed refresh knows whether its token can have left.
func RunFailures(t *testing.T, refresh Refresh) {
	hangUp := func(conn net.Conn) { _ = conn.Close() }
	for name, test := range map[string]struct {
		dial  func(context.Context, *provider) (net.Conn, error)
		never bool
	}{
		"no network": {func(context.Context, *provider) (net.Conn, error) { return nil, errors.New("network is unreachable") }, true},
		"handshake cut": {func(context.Context, *provider) (net.Conn, error) {
			client, server := net.Pipe()
			go hangUp(server)
			return client, nil
		}, true},
		"answer lost": {func(ctx context.Context, p *provider) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", p.Listener.Addr().String())
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			p := newProvider(t, false)
			p.lose = true
			client := &http.Client{Transport: &http.Transport{
				DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return test.dial(ctx, p) },
				TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
				DisableKeepAlives: true,
			}}
			token := "old-fail-" + strings.ReplaceAll(name, " ", "-")
			ctx, finish := new(baseauth.RefreshStop).Track(context.Background())
			defer finish()
			if _, err := refresh(ctx, client, token); err == nil {
				t.Fatal("the refresh succeeded")
			}
			if got := baseauth.RefreshNeverSent(ctx); got != test.never || p.sawToken(token) == test.never {
				t.Fatalf("never sent = %v, want %v; provider saw the token = %v", got, test.never, p.sawToken(token))
			}
		})
	}
}

// Run checks a refresh that is stopped before, after and while its token is sent.
func Run(t *testing.T, refresh Refresh) {
	t.Run("stop before send", func(t *testing.T) {
		stop := new(baseauth.RefreshStop)
		dialing := make(chan struct{})
		client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			close(dialing)
			<-ctx.Done() // a network that drops packets
			return nil, ctx.Err()
		}}}
		ctx, finish := stop.Track(context.Background())
		done := make(chan outcome, 1)
		go func() {
			token, err := refresh(ctx, client, "old-before")
			finish()
			done <- outcome{token, err}
		}()
		<-dialing
		<-stop.Stop()
		if got := <-done; !errors.Is(got.err, baseauth.ErrRefreshAbandoned) {
			t.Fatalf("refresh error = %v, want ErrRefreshAbandoned", got.err)
		}
	})
	for _, http2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop after send/http2=%v", http2), func(t *testing.T) {
			p := newProvider(t, http2)
			p.received, p.answer = make(chan string), make(chan struct{})
			stop := new(baseauth.RefreshStop)
			ctx, finish := stop.Track(context.Background())
			done := make(chan outcome, 1)
			go func() {
				token, err := refresh(ctx, p.client(http2), "old-after")
				done <- outcome{token, err}
			}()
			<-p.received
			saved := stop.Stop()
			close(p.answer)
			if got := <-done; got.err != nil || got.token != "new-after" {
				t.Fatalf("refresh = %q, %v; a sent refresh must finish", got.token, got.err)
			}
			select {
			case <-saved:
				t.Fatal("shutdown did not wait for the rotated token to be saved")
			default:
			}
			finish()
			<-saved
		})
		t.Run(fmt.Sprintf("stop racing send/http2=%v", http2), func(t *testing.T) {
			p := newProvider(t, http2)
			kept := 0
			var abandoned []string
			aim := time.Millisecond // homes in on the moment the token is sent
			for i := range raceRounds {
				stop := new(baseauth.RefreshStop)
				ctx, finish := stop.Track(context.Background())
				token := fmt.Sprintf("old-race-%d-%d", i, rand.Int63())
				delay := time.Duration(float64(aim) * (0.8 + 0.4*rand.Float64()))
				timer := time.AfterFunc(delay, func() { stop.Stop() })
				got, err := refresh(ctx, p.client(http2), token)
				finish()
				timer.Stop()
				switch {
				case err == nil && got == "new-"+strings.TrimPrefix(token, "old-"):
					kept++
					aim = aim * 9 / 10
				case errors.Is(err, baseauth.ErrRefreshAbandoned):
					aim = aim * 10 / 9
					abandoned = append(abandoned, token)
				default:
					t.Fatalf("round %d: refresh = %q, %v", i, got, err)
				}
			}
			p.Close() // waits for requests that are still being read
			lost := 0
			for _, token := range abandoned {
				if p.sawToken(token) {
					lost++
				}
			}
			t.Logf("kept=%d abandoned=%d lost=%d", kept, len(abandoned), lost)
			if lost > 0 {
				t.Fatalf("%d of %d abandoned refreshes had sent their token", lost, len(abandoned))
			}
			if kept == 0 || len(abandoned) == 0 {
				t.Fatal("no stop landed on each side of the send, so nothing was raced")
			}
		})
	}
}
