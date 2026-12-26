package auth

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	baseauth "github.com/rune-oai/t3code-proxy/internal/auth"
)

// shutdownRefreshExecutor refreshes over HTTP. It announces each dial on started and
// connects once network is closed; the provider announces each token on sent and
// answers once answer is closed.
type shutdownRefreshExecutor struct {
	issue8543AuthExecutor
	server  *httptest.Server
	started chan struct{}
	network chan struct{}
	sent    chan struct{}
	answer  chan struct{}
}

func newShutdownRefreshExecutor(t *testing.T) *shutdownRefreshExecutor {
	t.Helper()
	e := &shutdownRefreshExecutor{started: make(chan struct{}, 8), network: make(chan struct{}), sent: make(chan struct{}, 8), answer: make(chan struct{})}
	e.server = httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		e.sent <- struct{}{}
		<-e.answer
	}))
	t.Cleanup(e.server.Close)
	return e
}

func (e *shutdownRefreshExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	// Like the providers: the caller's cancellation never reaches the request.
	req, errReq := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodPost, e.server.URL, strings.NewReader("grant"))
	if errReq != nil {
		return nil, errReq
	}
	resp, errDo := baseauth.DoRefresh(&http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: e.dial}}, req)
	if errDo != nil {
		return nil, errDo
	}
	_ = resp.Body.Close()
	return e.issue8543AuthExecutor.Refresh(ctx, auth)
}

func (e *shutdownRefreshExecutor) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	e.started <- struct{}{}
	select {
	case <-e.network:
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func newShutdownRefreshManager(t *testing.T, exec *shutdownRefreshExecutor, hook Hook) (*Manager, *issue8543AuthStore) {
	t.Helper()
	store := newIssue8543AuthStore()
	m := NewManager(store, nil, hook)
	m.RegisterExecutor(exec)
	if _, errRegister := m.Register(context.Background(), &Auth{
		ID: "cred", Provider: "issue8543-auth", Status: StatusActive, Runtime: issue8543AuthEvaluator{},
		Metadata: map[string]any{"access_token": "at-old", "refresh_token": "rt-old"},
	}); errRegister != nil {
		t.Fatal(errRegister)
	}
	return m, store
}

func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// refreshInterval makes the loop pick the login up at once, or leave it to the client.
func refreshInterval(background bool) time.Duration {
	if background {
		return time.Millisecond
	}
	return time.Hour
}

func stopAsync(m *Manager) <-chan error {
	done := make(chan error, 1)
	go func() { done <- m.ShutdownRefreshes(context.Background()) }()
	return done
}

func TestShutdownAbandonsUnsentRefresh(t *testing.T) {
	for _, background := range []bool{true, false} {
		exec := newShutdownRefreshExecutor(t)
		m, store := newShutdownRefreshManager(t, exec, nil)
		requestErr := make(chan error, 2)
		request := func() {
			_, errRefresh := m.ForceRefreshAuth(context.Background(), "cred")
			requestErr <- errRefresh
		}
		m.StartAutoRefresh(context.Background(), refreshInterval(background))
		if !background {
			go request()
		}
		receive(t, exec.started, "the refresh to start")
		go request() // joins the refresh in progress

		if errStop := receive(t, stopAsync(m), "shutdown"); errStop != nil {
			t.Fatal(errStop)
		}
		if errRefresh := receive(t, requestErr, "the client request"); !errors.Is(errRefresh, baseauth.ErrRefreshAbandoned) {
			t.Fatalf("background=%v: client refresh error = %v, want ErrRefreshAbandoned", background, errRefresh)
		}
		if got := store.savedToken("cred"); got != "rt-old" {
			t.Fatalf("saved refresh_token = %q, want the unspent one", got)
		}
		if auth, _ := m.GetByID("cred"); auth.LastError != nil || auth.RefreshError != nil || auth.RequiresSignIn || auth.Unavailable {
			t.Fatalf("an abandoned refresh marked the login as bad: %+v", auth)
		}
	}
}

func TestShutdownWaitsForSentRefreshToBeSaved(t *testing.T) {
	for _, background := range []bool{true, false} {
		exec := newShutdownRefreshExecutor(t)
		close(exec.network)
		m, store := newShutdownRefreshManager(t, exec, nil)
		m.StartAutoRefresh(context.Background(), refreshInterval(background))
		if !background {
			go func() { _, _ = m.ForceRefreshAuth(context.Background(), "cred") }()
		}
		receive(t, exec.sent, "the token to be sent")
		stopped := stopAsync(m)
		stopping, cancel := context.WithCancel(context.Background())
		cancel()
		if errStop := m.ShutdownRefreshes(stopping); !errors.Is(errStop, context.Canceled) {
			t.Fatalf("background=%v: shutdown = %v, want it to wait for the save", background, errStop)
		}
		select {
		case errStop := <-stopped:
			t.Fatalf("background=%v: shutdown returned %v before the rotated token was saved", background, errStop)
		default:
		}
		close(exec.answer)
		if errStop := receive(t, stopped, "shutdown"); errStop != nil {
			t.Fatal(errStop)
		}
		if got := store.savedToken("cred"); got != "rt-rotated" {
			t.Fatalf("background=%v: saved refresh_token = %q, want the rotated one", background, got)
		}
	}
}

// StopAutoRefreshContext is for SDK users who only want the loop to pause.
func TestStoppingTheLoopKeepsClientRefreshes(t *testing.T) {
	exec := newShutdownRefreshExecutor(t)
	close(exec.network)
	close(exec.answer)
	m, _ := newShutdownRefreshManager(t, exec, nil)
	refresh := func() error {
		_, errRefresh := m.ForceRefreshAuth(context.Background(), "cred")
		return errRefresh
	}
	m.StartAutoRefresh(context.Background(), time.Hour)
	if errStop := m.StopAutoRefreshContext(context.Background()); errStop != nil {
		t.Fatal(errStop)
	}
	if errRefresh := refresh(); errRefresh != nil {
		t.Fatalf("client refresh with the loop stopped: %v", errRefresh)
	}
	if errStop := m.ShutdownRefreshes(context.Background()); errStop != nil {
		t.Fatal(errStop)
	}
	if errRefresh := refresh(); !errors.Is(errRefresh, baseauth.ErrRefreshAbandoned) {
		t.Fatalf("client refresh after shutdown = %v, want ErrRefreshAbandoned", errRefresh)
	}
	m.StartAutoRefresh(context.Background(), time.Hour)
	defer m.StopAutoRefresh()
	if errRefresh := refresh(); errRefresh != nil {
		t.Fatalf("client refresh after a restart: %v", errRefresh)
	}
}

func TestHookCanShutDownTheManager(t *testing.T) {
	for _, background := range []bool{true, false} {
		exec := newShutdownRefreshExecutor(t)
		close(exec.network)
		close(exec.answer)
		var m *Manager
		stopped := make(chan error, 1)
		m, _ = newShutdownRefreshManager(t, exec, &issue8543AuthHook{matchID: "cred", onMatch: func() { stopped <- m.ShutdownRefreshes(context.Background()) }})
		m.StartAutoRefresh(context.Background(), refreshInterval(background))
		if !background {
			go func() { _, _ = m.ForceRefreshAuth(context.Background(), "cred") }()
		}
		if errStop := receive(t, stopped, "the hook to stop the manager"); errStop != nil {
			t.Fatal(errStop)
		}
	}
}
