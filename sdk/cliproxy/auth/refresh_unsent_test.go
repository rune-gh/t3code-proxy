package auth

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	baseauth "github.com/rune-oai/t3code-proxy/internal/auth"
)

// unsentRefreshExecutor refreshes over an in-memory network on the virtual clock.
type unsentRefreshExecutor struct {
	issue8543AuthExecutor
	mu       sync.Mutex
	online   func() bool // may the refresh connect?
	lose     bool        // the provider takes the token and hangs up
	attempts []time.Time
}

func (e *unsentRefreshExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.attempts = append(e.attempts, time.Now())
	e.mu.Unlock()
	req, errReq := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodPost, "http://auth.example.invalid/token", strings.NewReader("grant"))
	if errReq != nil {
		return nil, errReq
	}
	resp, errDo := baseauth.DoRefresh(&http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: e.dial}}, req)
	if errDo != nil {
		return nil, errDo
	}
	_ = resp.Body.Close()
	auth.Metadata["access_token"] = "access-new"
	auth.Metadata["expires_at"] = time.Now().Add(8 * time.Hour).Format(time.RFC3339)
	return auth, nil
}

func (e *unsentRefreshExecutor) dial(context.Context, string, string) (net.Conn, error) {
	if !e.online() {
		return nil, errors.New("network is unreachable")
	}
	client, server := net.Pipe()
	go func() {
		defer func() { _ = server.Close() }()
		if _, errRead := http.ReadRequest(bufio.NewReader(server)); errRead == nil && !e.lose {
			_, _ = server.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"))
		}
	}()
	return client, nil
}

// startUnsentRefreshes starts a hub with logins whose access token ends expiresIn from now.
func startUnsentRefreshes(t *testing.T, exec *unsentRefreshExecutor, logins int, expiresIn time.Duration) *Manager {
	t.Helper()
	m := NewManager(nil, nil, nil)
	m.RegisterExecutor(exec)
	for i := range logins {
		if _, errRegister := m.Register(context.Background(), &Auth{
			ID: fmt.Sprintf("login-%d", i), Provider: exec.Identifier(), Status: StatusActive,
			LastRefreshedAt: time.Now().Add(expiresIn - 8*time.Hour),
			Metadata: map[string]any{
				"access_token": "access-old", "refresh_token": fmt.Sprintf("grant-%d", i),
				"expires_at":               time.Now().Add(expiresIn).Format(time.RFC3339),
				"refresh_interval_seconds": int((4 * time.Hour).Seconds()),
			},
		}); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	m.StartAutoRefresh(context.Background(), 15*time.Minute) // as Service.Run does
	return m
}

func (e *unsentRefreshExecutor) since(start time.Time) []time.Duration {
	var out []time.Duration
	for _, at := range e.attempts {
		out = append(out, at.Sub(start))
	}
	return out
}

// passTime moves the bubble's virtual clock and lets the hub settle.
func passTime(d time.Duration) {
	<-time.After(d)
	synctest.Wait()
}

func usable(m *Manager) bool {
	auth, _ := m.GetByID("login-0")
	blocked, _, _ := isAuthBlockedForModel(auth, "model", time.Now())
	return !blocked
}

func TestExpiredLoginComesBackSoonAfterTheNetwork(t *testing.T) {
	for _, outage := range []time.Duration{time.Second, 3 * time.Second, 10 * time.Second, time.Minute, 4 * time.Minute, 12 * time.Hour} {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			exec := &unsentRefreshExecutor{online: func() bool { return time.Since(start) >= outage }}
			m := startUnsentRefreshes(t, exec, 1, -time.Hour)
			defer m.StopAutoRefresh()
			for !usable(m) {
				passTime(100 * time.Millisecond)
			}
			waited := time.Since(start) - outage
			t.Logf("offline %v, usable %v after the network", outage, waited)
			if limit := min(max(outage, refreshCheckInterval), refreshFailureBackoff) + time.Second; waited > limit {
				t.Fatalf("offline %v: usable %v after the network, want at most %v", outage, waited, limit)
			}
		})
	}
}

// Once a token may have left, only the old pause is safe.
func TestSentRefreshKeepsTheLongPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		exec := &unsentRefreshExecutor{lose: true, online: func() bool { return time.Since(start) > 10*time.Second }}
		m := startUnsentRefreshes(t, exec, 1, -time.Hour)
		defer m.StopAutoRefresh()
		passTime(20 * time.Minute)
		// 0, 5 and 10 s without a network, 20 s with the answer lost.
		want := []time.Duration{0, 5 * time.Second, 10 * time.Second, 20 * time.Second, 320 * time.Second, 620 * time.Second, 920 * time.Second}
		if got := exec.since(start); !slices.Equal(got, want) {
			t.Fatalf("attempts after %v, want %v", got, want)
		}
	})
}

func TestUnexpiredLoginKeepsTheLongPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		exec := &unsentRefreshExecutor{online: func() bool { return false }}
		m := startUnsentRefreshes(t, exec, 1, 22*time.Minute)
		defer m.StopAutoRefresh()
		passTime(22*time.Minute + 4*time.Second)
		want := []time.Duration{0, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 20 * time.Minute, 22 * time.Minute}
		if got := exec.since(start); !slices.Equal(got, want) {
			t.Fatalf("attempts after %v, want %v", got, want)
		}
	})
}

// The hub blocks a login whose token the provider rejected exactly like an expired one.
func TestRejectedLoginIsTriedAgainSoon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		exec := &unsentRefreshExecutor{online: func() bool { return false }}
		m := startUnsentRefreshes(t, exec, 1, 7*time.Hour)
		defer m.StopAutoRefresh()
		if _, errRefresh := m.refreshAuthForRequest(context.Background(), "login-0", "access-old"); errRefresh == nil || usable(m) {
			t.Fatalf("refresh error = %v, usable = %v", errRefresh, usable(m))
		}
		auth, _ := m.GetByID("login-0")
		if wait := time.Until(auth.NextRefreshAfter); wait != refreshCheckInterval {
			t.Fatalf("next try in %v, want %v", wait, refreshCheckInterval)
		}
	})
}

func TestLongOutageCostsAboutAsMuchAsTheLongPause(t *testing.T) {
	for logins, hours := range map[int]int{1: 12, 8: 12, 500: 1} {
		synctest.Test(t, func(t *testing.T) {
			exec := &unsentRefreshExecutor{online: func() bool { return false }}
			m := startUnsentRefreshes(t, exec, logins, -time.Hour)
			defer m.StopAutoRefresh()
			passTime(time.Duration(hours) * time.Hour)
			perLogin := float64(len(exec.attempts)) / float64(logins)
			t.Logf("%d logins, %d h: %.1f attempts each", logins, hours, perLogin)
			// The long pause alone makes 12 an hour and one at the start.
			if limit := float64(12*hours + 1 + 7); perLogin > limit {
				t.Fatalf("%d logins: %.1f attempts each, want at most %.0f", logins, perLogin, limit)
			}
		})
	}
}

func TestShortPausesStartOverAfterASuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		exec := &unsentRefreshExecutor{online: func() bool {
			since := time.Since(start)
			return since >= 10*time.Minute && since < time.Hour
		}}
		m := startUnsentRefreshes(t, exec, 1, -time.Hour)
		defer m.StopAutoRefresh()
		passTime(30 * time.Minute)
		auth, _ := m.GetByID("login-0")
		expiry, _ := auth.ExpirationTime()
		if !usable(m) {
			t.Fatal("the login did not come back after the first outage")
		}
		passTime(time.Until(expiry) + time.Minute)
		after := slices.DeleteFunc(exec.since(expiry), func(at time.Duration) bool { return at < 0 })
		want := []time.Duration{0, 5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second}
		if !slices.Equal(after, want) {
			t.Fatalf("attempts after the second expiry = %v, want %v", after, want)
		}
	})
}
