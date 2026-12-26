package auth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"sync"
)

// ErrRefreshAbandoned reports a refresh that shutdown ended before its token was
// sent. It is a cancellation, so callers neither retry it nor blame the login.
var ErrRefreshAbandoned = fmt.Errorf("token refresh abandoned before its token was sent: %w", context.Canceled)

// RefreshStop lets shutdown end token refreshes that are stuck connecting. Providers
// rotate refresh tokens, so a login survives only if every token that was sent gets
// its answer saved. The rule: shutdown may end a refresh only while its request has
// no connection; from then on the refresh runs to its end and shutdown waits for it.
//
// Until Stop is called it only takes notes and cannot change a refresh.
type RefreshStop struct {
	mu      sync.Mutex
	stopped bool
	waiting map[*trackedRefresh]context.CancelFunc // requests without a connection
	unsaved int                                    // refreshes that got a connection and are not saved yet
	idle    chan struct{}                          // set by Stop, closed once unsaved is zero
}

type trackedRefreshKey struct{}

type trackedRefresh struct {
	stop                   *RefreshStop
	asked, sent, abandoned bool // guarded by stop.mu
}

// Stop ends the refreshes that wait for a connection and lets no new one start. The
// returned channel closes once every refresh that got a connection has been saved.
func (s *RefreshStop) Stop() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	for r, cancel := range s.waiting {
		r.abandoned = true
		cancel()
	}
	if s.idle == nil {
		s.idle = make(chan struct{})
		if s.unsaved == 0 {
			close(s.idle)
		}
	}
	return s.idle
}

// Track puts one refresh under s. The returned function must run once the outcome is
// saved or the refresh has failed; running it again does nothing.
func (s *RefreshStop) Track(ctx context.Context) (context.Context, func()) {
	if s == nil {
		return ctx, func() {}
	}
	r := &trackedRefresh{stop: s}
	return context.WithValue(ctx, trackedRefreshKey{}, r), r.finish
}

func (r *trackedRefresh) finish() {
	s := r.stop
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.waiting, r)
	if !r.sent {
		return
	}
	r.sent = false
	s.unsaved--
	if s.unsaved == 0 && s.idle != nil {
		close(s.idle)
	}
}

// isAbandoned reports whether shutdown ended the refresh.
func (r *trackedRefresh) isAbandoned() bool {
	r.stop.mu.Lock()
	defer r.stop.mu.Unlock()
	return r.abandoned
}

// begin reports whether a request may start.
func (r *trackedRefresh) begin() bool {
	r.stop.mu.Lock()
	defer r.stop.mu.Unlock()
	r.abandoned = r.abandoned || r.stop.stopped && !r.sent
	return !r.abandoned
}

// awaitConn notes that the request asks for a connection. A transport that never
// says so is never canceled: shutdown then waits for the refresh.
func (r *trackedRefresh) awaitConn(cancel context.CancelFunc) {
	s := r.stop
	s.mu.Lock()
	defer s.mu.Unlock()
	r.asked = true
	switch {
	case r.sent:
	case s.stopped:
		r.abandoned = true
		cancel()
	default:
		if s.waiting == nil {
			s.waiting = make(map[*trackedRefresh]context.CancelFunc)
		}
		s.waiting[r] = cancel
	}
}

// gotConn is the point of no return. It reports whether the request may be written.
func (r *trackedRefresh) gotConn() bool {
	s := r.stop
	s.mu.Lock()
	defer s.mu.Unlock()
	if !r.abandoned && !r.sent {
		r.sent = true
		s.unsaved++
		delete(s.waiting, r)
	}
	return !r.abandoned
}

// RefreshNeverSent reports that the token of the refresh tracked by ctx cannot have left:
// the refresh asked for a connection, and none of its requests got one. A proxy that
// refuses the tunnel and a failed TLS handshake count as no connection. It is false when
// nobody knows, and must be asked before the function returned by Track runs.
func RefreshNeverSent(ctx context.Context) bool {
	r, _ := ctx.Value(trackedRefreshKey{}).(*trackedRefresh)
	if r == nil {
		return false
	}
	r.stop.mu.Lock()
	defer r.stop.mu.Unlock()
	return r.asked && !r.sent
}

// DoRefresh sends a request that carries a refresh token. It is client.Do, plus two
// trace hooks that tell the tracking RefreshStop when the token can start to leave.
func DoRefresh(client *http.Client, req *http.Request) (*http.Response, error) {
	r, _ := req.Context().Value(trackedRefreshKey{}).(*trackedRefresh)
	if r == nil {
		return client.Do(req)
	}
	if !r.begin() {
		return nil, ErrRefreshAbandoned
	}
	ctx, cancel := context.WithCancel(req.Context())
	resp, errDo := client.Do(req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { r.awaitConn(cancel) },
		// net/http calls this before it writes the request, and may do so although the
		// request was just canceled. Only a closed connection keeps the token in then.
		GotConn: func(info httptrace.GotConnInfo) {
			if !r.gotConn() {
				_ = info.Conn.Close()
			}
		},
	})))
	if r.isAbandoned() {
		if resp != nil {
			_ = resp.Body.Close()
		}
		return nil, ErrRefreshAbandoned
	}
	return resp, errDo
}
