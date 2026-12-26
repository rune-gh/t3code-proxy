package executor

import (
	"context"
	"net/http"
	"testing"

	"github.com/rune-oai/t3code-proxy/internal/auth/refreshtest"
	"github.com/rune-oai/t3code-proxy/internal/config"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

func testAntigravityRefresh(ctx context.Context, client *http.Client, token string) (string, error) {
	ctx = context.WithValue(ctx, "cliproxy.roundtripper", client.Transport)
	auth := &cliproxyauth.Auth{ID: "stop", Metadata: map[string]any{"refresh_token": token, "project_id": "project"}}
	updated, err := NewAntigravityExecutor(&config.Config{}).refreshToken(ctx, auth)
	if err != nil {
		return "", err
	}
	return metaStringValue(updated.Metadata, "refresh_token"), nil
}

func TestAntigravityShutdownNeverLosesRotatedToken(t *testing.T) {
	refreshtest.Run(t, testAntigravityRefresh)
}

func TestAntigravityFailedRefreshKnowsWhetherItsTokenLeft(t *testing.T) {
	refreshtest.RunFailures(t, testAntigravityRefresh)
}
