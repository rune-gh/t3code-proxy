package claude

import (
	"context"
	"net/http"
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/auth/refreshtest"
)

func TestShutdownNeverLosesRotatedToken(t *testing.T) {
	resetClaudeRefreshState()
	t.Cleanup(resetClaudeRefreshState)
	refreshtest.Run(t, func(ctx context.Context, client *http.Client, token string) (string, error) {
		data, err := (&ClaudeAuth{httpClient: client}).RefreshTokensWithRetry(ctx, token, 3)
		if err != nil {
			return "", err
		}
		return data.RefreshToken, nil
	})
}
