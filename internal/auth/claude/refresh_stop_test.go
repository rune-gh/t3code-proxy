package claude

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	baseauth "github.com/rune-oai/t3code-proxy/internal/auth"
	"github.com/rune-oai/t3code-proxy/internal/auth/refreshtest"
	"github.com/rune-oai/t3code-proxy/internal/config"
)

func testRefresh(ctx context.Context, client *http.Client, token string) (string, error) {
	data, err := (&ClaudeAuth{httpClient: client}).RefreshTokensWithRetry(ctx, token, 3)
	if err != nil {
		return "", err
	}
	return data.RefreshToken, nil
}

func TestShutdownNeverLosesRotatedToken(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	refreshtest.Run(t, testRefresh)
}

func TestFailedRefreshKnowsWhetherItsTokenLeft(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	refreshtest.RunFailures(t, testRefresh)
}

// The Claude transport dials the proxy and does TLS itself, out of sight of net/http.
func TestProxyRefusingTheTunnelNeverSeesTheToken(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	for _, status := range []int{http.StatusBadGateway, http.StatusOK} { // 200, then no TLS
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method != http.MethodConnect {
				t.Errorf("proxy got %s %s", req.Method, req.URL)
			}
			w.Header().Set("Connection", "close")
			w.WriteHeader(status)
		}))
		ctx, finish := new(baseauth.RefreshStop).Track(context.Background())
		_, err := NewClaudeAuthWithProxyURL(&config.Config{}, proxy.URL).RefreshTokens(ctx, "old-proxy")
		if err == nil || !baseauth.RefreshNeverSent(ctx) {
			t.Errorf("status %d: error = %v, never sent = %v", status, err, baseauth.RefreshNeverSent(ctx))
		}
		finish()
		proxy.Close()
	}
}
