package xai

import (
	"context"
	"net/http"
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/auth/refreshtest"
)

func TestShutdownNeverLosesRotatedToken(t *testing.T) {
	refreshtest.Run(t, func(ctx context.Context, client *http.Client, token string) (string, error) {
		data, err := (&XAIAuth{httpClient: client}).RefreshTokens(ctx, token, "https://auth.example.invalid/token")
		if err != nil {
			return "", err
		}
		return data.RefreshToken, nil
	})
}
