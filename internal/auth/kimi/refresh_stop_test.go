package kimi

import (
	"context"
	"net/http"
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/auth/refreshtest"
)

func TestShutdownNeverLosesRotatedToken(t *testing.T) {
	resetKimiRefreshGroupForTest()
	t.Cleanup(resetKimiRefreshGroupForTest)
	refreshtest.Run(t, func(ctx context.Context, client *http.Client, token string) (string, error) {
		data, err := (&DeviceFlowClient{httpClient: client}).RefreshToken(ctx, token)
		if err != nil {
			return "", err
		}
		return data.RefreshToken, nil
	})
}
