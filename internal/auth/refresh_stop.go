package auth

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
)

// ErrRefreshAbandoned reports a refresh that shutdown ended before its token was
// sent. It is a cancellation, so callers neither retry it nor blame the login.
var ErrRefreshAbandoned = fmt.Errorf("token refresh abandoned before its token was sent: %w", context.Canceled)

// RefreshStop lets shutdown abandon token refreshes that have not sent their
// token, and wait for those that have. Providers rotate refresh tokens: once one
// is sent, the login survives only if the answer is received and saved.
type RefreshStop struct {
	stopping context.Context
	stop     context.CancelFunc

	mu      sync.Mutex
	unsaved int           // refreshes that sent their token and are not saved yet
	idle    chan struct{} // set by Stop, closed once unsaved is zero
}

func NewRefreshStop() *RefreshStop {
	s := &RefreshStop{}
	s.stopping, s.stop = context.WithCancel(context.Background())
	return s
}

// Stop abandons unsent refreshes and lets no further token out. The returned
// channel closes once every refresh that did send its token has been saved.
func (s *RefreshStop) Stop() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stop()
	if s.idle == nil {
		s.idle = make(chan struct{})
		if s.unsaved == 0 {
			close(s.idle)
		}
	}
	return s.idle
}

func (s *RefreshStop) Stopped() bool { return s.stopping.Err() != nil }

// Track puts one refresh under s. Its request must go through DoRefresh, and the
// returned function must run once the outcome is saved or the refresh has failed.
func (s *RefreshStop) Track(ctx context.Context) (context.Context, func()) {
	r := &trackedRefresh{RefreshStop: s}
	return context.WithValue(ctx, trackedRefreshKey{}, r), r.finish
}

type trackedRefreshKey struct{}

type trackedRefresh struct {
	*RefreshStop
	sent, finished bool // guarded by mu
}

// send reports whether the token may leave. The first call before Stop is the
// point of no return; a call after Stop only reports whether that happened.
func (r *trackedRefresh) send() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.sent && !r.finished && !r.Stopped() {
		r.sent = true
		r.unsaved++
	}
	return r.sent
}

func (r *trackedRefresh) finish() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished {
		return
	}
	r.finished = true
	if r.sent {
		r.unsaved--
		if r.unsaved == 0 && r.idle != nil {
			close(r.idle)
		}
	}
}

func (r *trackedRefresh) abandoned() bool { return r.Stopped() && !r.send() }

// DoRefresh sends a request whose body carries a refresh token. The token can only
// leave through a read of that body, so whatever the transport does (dial, proxy
// CONNECT, TLS, HTTP/2, redirect or replay), the first read settles the outcome:
// if shutdown came first the read fails, otherwise shutdown never cancels it.
func DoRefresh(client *http.Client, req *http.Request) (*http.Response, error) {
	r, _ := req.Context().Value(trackedRefreshKey{}).(*trackedRefresh)
	if r == nil || req.Body == nil {
		return client.Do(req)
	}
	if r.abandoned() {
		return nil, ErrRefreshAbandoned
	}
	ctx, cancel := context.WithCancel(req.Context())
	detach := context.AfterFunc(r.stopping, func() {
		if r.abandoned() {
			cancel()
		}
	})
	defer detach()
	req = req.WithContext(ctx)
	req.Body = &refreshBody{ReadCloser: req.Body, refresh: r}
	if getBody := req.GetBody; getBody != nil {
		req.GetBody = func() (io.ReadCloser, error) {
			body, errBody := getBody()
			if errBody != nil {
				return nil, errBody
			}
			return &refreshBody{ReadCloser: body, refresh: r}, nil
		}
	}
	resp, errDo := client.Do(req)
	if r.abandoned() {
		// A server can answer the headers alone; that says nothing about the token.
		if resp != nil {
			_ = resp.Body.Close()
		}
		return nil, ErrRefreshAbandoned
	}
	return resp, errDo
}

type refreshBody struct {
	io.ReadCloser
	refresh *trackedRefresh
}

func (b *refreshBody) Read(p []byte) (int, error) {
	if !b.refresh.send() {
		return 0, ErrRefreshAbandoned
	}
	return b.ReadCloser.Read(p)
}
