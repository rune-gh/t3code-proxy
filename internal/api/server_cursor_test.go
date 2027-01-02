package api

import (
	"bufio"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

const cursorTestKey = "synthetic-cursor-key"

// cursorUpstream stands in for Cursor. It numbers the session tokens it issues.
type cursorUpstream struct {
	*httptest.Server
	exchanges atomic.Int32
	calls     atomic.Int32
}

func cursorTestToken(n int32) string {
	claims := fmt.Sprintf(`{"exp":%d,"n":%d}`, time.Now().Add(time.Hour).Unix(), n)
	return "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".sig"
}

func newCursorUpstream(t *testing.T, handle http.HandlerFunc) *cursorUpstream {
	t.Helper()
	up := &cursorUpstream{}
	up.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/exchange_user_api_key" {
			if r.Header.Get("Authorization") != "Bearer "+cursorTestKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = fmt.Fprintf(w, `{"accessToken":%q}`, cursorTestToken(up.exchanges.Add(1)))
			return
		}
		up.calls.Add(1)
		handle(w, r)
	}))
	t.Cleanup(up.Close)
	return up
}

func newCursorHub(t *testing.T, upstreamURL string) (*Server, *httptest.Server) {
	t.Helper()
	server := newTestServer(t)
	if _, err := server.handlers.AuthManager.Register(t.Context(), &auth.Auth{
		ID: "cursor-test", Provider: "cursor", Status: auth.StatusActive,
		Metadata: map[string]any{"type": "cursor", "api_key": cursorTestKey, "base_url": upstreamURL},
	}); err != nil {
		t.Fatalf("register credential: %v", err)
	}
	hub := httptest.NewServer(server.Handler())
	t.Cleanup(hub.Close)
	return server, hub
}

func cursorCall(t *testing.T, hub *httptest.Server, method, path, key string, header http.Header) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, hub.URL+"/provider/cursor"+path, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	for name, values := range header {
		req.Header[name] = values
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := hub.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return resp, string(body)
}

func TestCursorRelayKeepsTheCredentialOnTheHub(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]http.Header{}
	up := newCursorUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path] = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Set-Cookie", "upstream=1")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	_, hub := newCursorHub(t, up.URL)

	resp, body := cursorCall(t, hub, http.MethodPost, "/auth/exchange_user_api_key", "test-key", nil)
	if resp.StatusCode != http.StatusOK || ojson.Parse(body).Get("accessToken").String() != "test-key" {
		t.Fatalf("exchange = %d %s, want the caller's own hub key", resp.StatusCode, body)
	}

	const usage = "/aiserver.v1.DashboardService/GetCurrentPeriodUsage"
	for _, call := range []struct{ method, path, wantToken string }{
		{http.MethodGet, "/v1/me", cursorTestKey},
		{http.MethodGet, "/v1/models", cursorTestKey},
		{http.MethodPost, usage, cursorTestToken(1)},
	} {
		resp, body := cursorCall(t, hub, call.method, call.path, "test-key", http.Header{
			"X-Cursor-Client-Type": {"sdk"}, "Cookie": {"hub=1"},
			"Tailscale-User-Login": {"person@example.com"}, "X-Forwarded-For": {"192.0.2.1"},
		})
		if resp.StatusCode != http.StatusOK || body != `{"ok":true}` || resp.Header.Get("Set-Cookie") != "" {
			t.Fatalf("%s = %d %q %v", call.path, resp.StatusCode, body, resp.Header)
		}
		mu.Lock()
		got := seen[call.path]
		mu.Unlock()
		if call.path == usage {
			// The claims carry the clock, so compare the part that identifies the token.
			if !strings.HasPrefix(got.Get("Authorization"), "Bearer e30.") {
				t.Errorf("%s was not sent with a session token", call.path)
			}
		} else if got.Get("Authorization") != "Bearer "+call.wantToken {
			t.Errorf("%s was not sent with the API key", call.path)
		}
		if got.Get("X-Cursor-Client-Type") != "sdk" {
			t.Errorf("%s lost the SDK's headers: %v", call.path, got)
		}
		for _, name := range []string{"Cookie", "Tailscale-User-Login", "X-Forwarded-For"} {
			if got.Get(name) != "" {
				t.Errorf("%s forwarded %s", call.path, name)
			}
		}
	}
	if n := up.exchanges.Load(); n != 1 {
		t.Errorf("exchanges = %d, want one shared session", n)
	}
}

func TestCursorRelayRefusesOtherCalls(t *testing.T) {
	up := newCursorUpstream(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	_, hub := newCursorHub(t, up.URL)
	for _, call := range []struct {
		method, path, key string
		want              int
	}{
		{http.MethodPost, "/aiserver.v1.DashboardService/CreateUserApiKey", "test-key", http.StatusNotFound},
		{http.MethodPost, "/v1/models", "test-key", http.StatusNotFound},
		{http.MethodGet, "/v1/agents", "test-key", http.StatusNotFound},
		{http.MethodGet, "/v1/me/../agents", "test-key", http.StatusNotFound},
		{http.MethodGet, "/v1/me", "wrong-key", http.StatusUnauthorized},
		{http.MethodPost, "/auth/exchange_user_api_key", "", http.StatusUnauthorized},
	} {
		if resp, body := cursorCall(t, hub, call.method, call.path, call.key, nil); resp.StatusCode != call.want {
			t.Errorf("%s %s = %d %s, want %d", call.method, call.path, resp.StatusCode, body, call.want)
		}
	}
	if up.calls.Load() != 0 || up.exchanges.Load() != 0 {
		t.Errorf("refused calls reached Cursor")
	}
}

// An agent run sends tool results while the answer is still streaming.
func TestCursorRelayStreamsBothWaysAtOnce(t *testing.T) {
	up := newCursorUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
			t.Errorf("full duplex: %v", err)
		}
		w.Header().Set("Content-Type", "application/connect+proto")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		lines := bufio.NewScanner(r.Body)
		for lines.Scan() {
			_, _ = io.WriteString(w, "echo "+lines.Text()+"\n")
			w.(http.Flusher).Flush()
		}
	})
	_, hub := newCursorHub(t, up.URL)

	for _, encoding := range []string{"", "gzip"} {
		t.Run("accept-encoding="+encoding, func(t *testing.T) {
			reader, writer := io.Pipe()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, hub.URL+"/provider/cursor/agent.v1.AgentService/Run", reader)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer test-key")
			req.Header.Set("Content-Type", "application/connect+proto")
			if encoding != "" {
				req.Header.Set("Accept-Encoding", encoding)
			}
			resp, err := (&http.Client{Transport: &http.Transport{DisableCompression: true}}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if got := resp.Header.Get("Content-Encoding"); got != "" {
				t.Fatalf("stream was re-encoded as %q", got)
			}
			answer := bufio.NewReader(resp.Body)
			for _, line := range []string{"one", "two", "three"} {
				if _, err = io.WriteString(writer, line+"\n"); err != nil {
					t.Fatal(err)
				}
				// Blocks unless this line came back while the request is still open.
				if got, errRead := answer.ReadString('\n'); errRead != nil || got != "echo "+line+"\n" {
					t.Fatalf("answer = %q, %v", got, errRead)
				}
			}
			_ = writer.Close()
			if rest, errRead := io.ReadAll(answer); errRead != nil || len(rest) != 0 {
				t.Fatalf("end of stream = %q, %v", rest, errRead)
			}
		})
	}
}

func TestCursorRelayReportsABrokenStream(t *testing.T) {
	up := newCursorUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	_, hub := newCursorHub(t, up.URL)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, hub.URL+"/provider/cursor/agent.v1.AgentService/RunSSE", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer test-key")
	resp, err := hub.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if body, errRead := io.ReadAll(resp.Body); errRead == nil {
		t.Fatalf("a cut stream looked complete: %q", body)
	}
}

func TestCursorRelayReplacesARefusedToken(t *testing.T) {
	var refuse atomic.Bool
	refuse.Store(true)
	up := newCursorUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		if refuse.Swap(false) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	_, hub := newCursorHub(t, up.URL)
	const path = "/aiserver.v1.BidiService/BidiAppend"
	if resp, _ := cursorCall(t, hub, http.MethodPost, path, "test-key", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("first call = %d, want the refusal passed on", resp.StatusCode)
	}
	if resp, _ := cursorCall(t, hub, http.MethodPost, path, "test-key", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("second call = %d", resp.StatusCode)
	}
	if n := up.exchanges.Load(); n != 2 {
		t.Fatalf("exchanges = %d, want a new token after the refusal", n)
	}
}

func TestCursorRelayWithoutAUsableCredential(t *testing.T) {
	hub := httptest.NewServer(newTestServer(t).Handler())
	t.Cleanup(hub.Close)
	if resp, _ := cursorCall(t, hub, http.MethodGet, "/v1/me", "test-key", nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("no credential = %d, want 503", resp.StatusCode)
	}

	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"key revoked"}}`)
	}))
	t.Cleanup(refusing.Close)
	_, hub = newCursorHub(t, refusing.URL)
	resp, body := cursorCall(t, hub, http.MethodPost, "/auth/exchange_user_api_key", "test-key", nil)
	if resp.StatusCode != http.StatusUnauthorized || ojson.Parse(body).Get("message").String() != "key revoked" {
		t.Errorf("refused key = %d %s, want Cursor's own reason", resp.StatusCode, body)
	}
}
