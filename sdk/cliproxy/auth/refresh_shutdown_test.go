package auth

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	baseauth "github.com/rune-oai/t3code-proxy/internal/auth"
)

// shutdownRefreshExecutor refreshes over a fake network: it announces each request on
// started, then waits for the network before it reads the body, which sends the token.
type shutdownRefreshExecutor struct {
	issue8543AuthExecutor
	started chan struct{}
	network chan struct{} // closed: connected
	sent    chan struct{}
	answer  chan struct{} // closed: provider answers
}

func newShutdownRefreshExecutor() *shutdownRefreshExecutor {
	return &shutdownRefreshExecutor{started: make(chan struct{}, 8), network: make(chan struct{}), sent: make(chan struct{}, 8), answer: make(chan struct{})}
}

func (e *shutdownRefreshExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	// Like the providers: the caller's cancellation never reaches the request.
	req, errReq := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodPost, "http://auth.example.invalid", strings.NewReader("grant"))
	if errReq != nil {
		return nil, errReq
	}
	resp, errDo := baseauth.DoRefresh(&http.Client{Transport: e}, req)
	if errDo != nil {
		return nil, errDo
	}
	_ = resp.Body.Close()
	return e.issue8543AuthExecutor.Refresh(ctx, auth)
}

func (e *shutdownRefreshExecutor) RoundTrip(req *http.Request) (*http.Response, error) {
	e.started <- struct{}{}
	select {
	case <-e.network:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	if _, errRead := io.ReadAll(req.Body); errRead != nil {
		return nil, errRead
	}
	e.sent <- struct{}{}
	select {
	case <-e.answer:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: req}, nil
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

func stopAsync(m *Manager) <-chan error {
	done := make(chan error, 1)
	go func() { done <- m.StopAutoRefreshContext(context.Background()) }()
	return done
}

func TestShutdownAbandonsUnsentRefresh(t *testing.T) {
	for _, background := range []bool{true, false} {
		exec := newShutdownRefreshExecutor()
		m, store := newShutdownRefreshManager(t, exec, nil)
		requestErr := make(chan error, 2)
		request := func() {
			_, errRefresh := m.ForceRefreshAuth(context.Background(), "cred")
			requestErr <- errRefresh
		}
		if background {
			m.StartAutoRefresh(context.Background(), time.Millisecond)
		} else {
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
		exec := newShutdownRefreshExecutor()
		close(exec.network)
		m, store := newShutdownRefreshManager(t, exec, nil)
		if background {
			m.StartAutoRefresh(context.Background(), time.Millisecond)
		} else {
			callerCtx, leave := context.WithCancel(context.Background())
			go func() { _, _ = m.ForceRefreshAuth(callerCtx, "cred") }()
			defer leave()
		}
		receive(t, exec.sent, "the token to be sent")
		stopped := stopAsync(m)
		for !m.refreshStop.Stopped() {
			runtime.Gosched()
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

func TestRestartedLoopKeepsUnsentRefreshAndAllowsNewOnes(t *testing.T) {
	exec := newShutdownRefreshExecutor()
	m, store := newShutdownRefreshManager(t, exec, nil)
	m.StartAutoRefresh(context.Background(), time.Millisecond)
	receive(t, exec.started, "the refresh to start")
	m.StartAutoRefresh(context.Background(), time.Hour) // replacing the loop is not a shutdown
	close(exec.network)
	receive(t, exec.sent, "the token to be sent")
	close(exec.answer)
	if errStop := receive(t, stopAsync(m), "shutdown"); errStop != nil {
		t.Fatal(errStop)
	}
	if got := store.savedToken("cred"); got != "rt-rotated" {
		t.Fatalf("saved refresh_token = %q, want the rotated one", got)
	}

	if _, errRefresh := m.ForceRefreshAuth(context.Background(), "cred"); !errors.Is(errRefresh, baseauth.ErrRefreshAbandoned) {
		t.Fatalf("refresh after shutdown = %v, want ErrRefreshAbandoned", errRefresh)
	}
	m.StartAutoRefresh(context.Background(), time.Hour)
	if _, errRefresh := m.ForceRefreshAuth(context.Background(), "cred"); errRefresh != nil {
		t.Fatalf("refresh after a restart: %v", errRefresh)
	}
	_ = m.StopAutoRefreshContext(context.Background())
}

func TestHookOfAClientRefreshCanStopTheManager(t *testing.T) {
	exec := newShutdownRefreshExecutor()
	close(exec.network)
	close(exec.answer)
	var m *Manager
	stopped := make(chan error, 1)
	hook := &issue8543AuthHook{matchID: "cred", onMatch: func() { stopped <- m.StopAutoRefreshContext(context.Background()) }}
	m, _ = newShutdownRefreshManager(t, exec, hook)
	go func() { _, _ = m.ForceRefreshAuth(context.Background(), "cred") }()
	if errStop := receive(t, stopped, "the hook to stop the manager"); errStop != nil {
		t.Fatal(errStop)
	}
}
