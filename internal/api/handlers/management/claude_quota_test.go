package management

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/quotahistory"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

func TestClaudeQuotaRenewal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		manual bool
		status int
	}{
		{"recorder", false, 401},
		{"panel", true, 401},
		{"rate limited", true, 429},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get("Authorization") == "Bearer refreshed-token" {
					_, _ = io.WriteString(w, `{"seven_day":{"utilization":10}}`)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"error":{"message":"OAuth access token has expired. Re-authenticate to continue."}}`)
			}))
			defer server.Close()
			transport := server.Client().Transport.(*http.Transport).Clone()
			transport.TLSClientConfig.ServerName = "example.com"
			transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			old := http.DefaultTransport
			http.DefaultTransport = transport
			defer func() { http.DefaultTransport = old }()
			manager := coreauth.NewManager(nil, nil, nil)
			exec := &refreshRecordExecutor{provider: "claude"}
			manager.RegisterExecutor(exec)
			auth, err := manager.Register(t.Context(), &coreauth.Auth{
				ID: "quota.json", Provider: "claude", Status: coreauth.StatusActive,
				Metadata: map[string]any{"access_token": "old", "refresh_token": "grant", "expired": time.Now().Add(time.Hour).Format(time.RFC3339)},
			})
			if err != nil {
				t.Fatal(err)
			}
			h := NewHandler(&config.Config{}, "", manager)
			var status int
			if tc.manual {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v8/management/requests/api-call", strings.NewReader(
					`{"auth_index":"`+auth.Index+`","method":"GET","url":"https://api.anthropic.com/api/oauth/usage","header":{"Authorization":"Bearer $TOKEN$"}}`))
				h.APICall(c)
				if w.Code != http.StatusOK {
					t.Fatalf("API call: %d %s", w.Code, w.Body.String())
				}
				status = int(ojson.GetBytes(w.Body.Bytes(), "status_code").Int())
			} else {
				status, _, err = h.quotaHistoryDo(t.Context(), auth, http.MethodGet, quotahistory.ClaudeUsageURL, map[string]string{"Authorization": "Bearer $TOKEN$"})
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.status == 429 {
				if status != 429 || calls.Load() != 1 || exec.refreshCnt.Load() != 0 {
					t.Fatal("rate limit retried")
				}
				return
			}
			if status != 200 || calls.Load() != 2 || exec.refreshCnt.Load() != 1 {
				t.Fatalf("status=%d requests=%d renewals=%d, want 200, 2, 1", status, calls.Load(), exec.refreshCnt.Load())
			}
			// The recorder also asks for a profile using its original snapshot.
			status, _, err = h.quotaHistoryDo(t.Context(), auth, http.MethodGet, quotahistory.ClaudeProfileURL, map[string]string{"Authorization": "Bearer $TOKEN$"})
			if err != nil || status != 200 || calls.Load() != 3 || exec.refreshCnt.Load() != 1 {
				t.Fatalf("profile did not reuse the rotated token: status=%d calls=%d renewals=%d err=%v", status, calls.Load(), exec.refreshCnt.Load(), err)
			}
			current, _ := manager.GetByID(auth.ID)
			if tokenValueForAuth(current) != "refreshed-token" {
				t.Fatal("manager did not adopt refreshed credential")
			}
		})
	}
}

func TestClaudeQuotaReadScope(t *testing.T) {
	auth := &coreauth.Auth{Provider: "claude", Metadata: map[string]any{"access_token": "fixture"}}
	for _, tc := range []struct{ method, url, host string }{
		{http.MethodPost, quotahistory.ClaudeUsageURL, ""},
		{http.MethodGet, "https://api.anthropic.com/v1/messages", ""},
		{http.MethodGet, "https://example.com/api/oauth/usage", ""},
		{http.MethodGet, quotahistory.ClaudeUsageURL, "example.com"},
	} {
		req, err := http.NewRequest(tc.method, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.host != "" {
			req.Host = tc.host
		}
		req.Header.Set("Authorization", "Bearer fixture")
		if isClaudeQuotaRead(req, auth, "fixture") {
			t.Errorf("unexpected retry for %+v", tc)
		}
	}
}

type transientClaudeRefresh struct{ refreshRecordExecutor }

func (e *transientClaudeRefresh) Refresh(context.Context, *coreauth.Auth) (*coreauth.Auth, error) {
	e.refreshCnt.Add(1)
	return nil, &coreauth.Error{HTTPStatus: http.StatusServiceUnavailable, Message: "temporarily unavailable"}
}

func TestClaudeQuotaConcurrentUnauthorizedSharesBackoff(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	exec := &transientClaudeRefresh{refreshRecordExecutor: refreshRecordExecutor{provider: "claude"}}
	manager.RegisterExecutor(exec)
	auth, err := manager.Register(t.Context(), &coreauth.Auth{
		ID: "claude.json", Provider: "claude", Status: coreauth.StatusActive,
		Metadata: map[string]any{"access_token": "old", "refresh_token": "grant"},
	})
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{authManager: manager}
	// Both requests have obtained the old credential before either returns a 401.
	var arrived sync.WaitGroup
	arrived.Add(2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived.Done()
		arrived.Wait()
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"OAuth access token has expired"}}`)
	}))
	defer server.Close()
	client := server.Client()
	transport := client.Transport.(*http.Transport)
	transport.TLSClientConfig.ServerName = "example.com"
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	var reads sync.WaitGroup
	for _, endpoint := range []string{quotahistory.ClaudeUsageURL, quotahistory.ClaudeProfileURL} {
		reads.Go(func() {
			req, errReq := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, nil)
			if errReq != nil {
				t.Error(errReq)
				return
			}
			req.Header.Set("Authorization", "Bearer old")
			resp, errRead := h.doManagementRequest(client, req, auth, "old")
			if errRead != nil {
				t.Error(errRead)
				return
			}
			if errClose := resp.Body.Close(); errClose != nil {
				t.Error(errClose)
			}
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("status = %d", resp.StatusCode)
			}
		})
	}
	reads.Wait()
	if got := exec.refreshCnt.Load(); got != 1 {
		t.Fatalf("got %d grant submissions, want 1", got)
	}
}
