package codex

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	baseauth "github.com/rune-oai/t3code-proxy/internal/auth"
	"github.com/rune-oai/t3code-proxy/internal/auth/refreshtest"
)

// stopTestRefreshes are the two journaled grants: the Codex login and SIWC.
var stopTestRefreshes = map[string]func(context.Context, *CodexAuth, string) (string, error){
	"codex": func(ctx context.Context, auth *CodexAuth, token string) (string, error) {
		data, err := auth.RefreshTokensWithRetry(ctx, token, 3)
		if err != nil {
			return "", err
		}
		return data.RefreshToken, nil
	},
	"siwc": func(ctx context.Context, auth *CodexAuth, token string) (string, error) {
		data, err := auth.RefreshSIWCTokensWithRetry(ctx, token, "test-client", "", 3)
		if err != nil {
			return "", err
		}
		return data.RefreshToken, nil
	},
}

func TestShutdownNeverLosesRotatedToken(t *testing.T) {
	for name, refresh := range stopTestRefreshes {
		t.Run(name, func(t *testing.T) {
			resetCodexRefreshGroupForTest()
			t.Cleanup(resetCodexRefreshGroupForTest)
			refreshtest.Run(t, func(ctx context.Context, client *http.Client, token string) (string, error) {
				journal := &memoryRefreshJournal{}
				got, err := refresh(ctx, &CodexAuth{httpClient: client, refreshJournal: journal}, token)
				held := len(journal.receipts) != 0
				if abandoned := errors.Is(err, baseauth.ErrRefreshAbandoned); held == abandoned {
					t.Errorf("abandoned = %v but claim held = %v (error %v)", abandoned, held, err)
				}
				if errors.Is(err, baseauth.ErrRefreshAbandoned) && !IsRefreshPreSendError(err) {
					t.Errorf("abandoned refresh is not reported as unsent: %v", err)
				}
				return got, err
			})
		})
	}
}

// stoppedDuringClaim stops the hub while the claim is being written. A claim whose
// write is cut short may exist in a remote store, which would strand the login.
type stoppedDuringClaim struct {
	memoryRefreshJournal
	stop *baseauth.RefreshStop
	t    *testing.T
}

func (j *stoppedDuringClaim) RefreshClaim(ctx context.Context, key string) (bool, error) {
	j.stop.Stop()
	if ctx.Err() != nil {
		j.t.Error("shutdown canceled the claim")
	}
	return j.memoryRefreshJournal.RefreshClaim(ctx, key)
}

func TestShutdownDuringClaimReleasesItForTheNextStart(t *testing.T) {
	for name, refresh := range stopTestRefreshes {
		t.Run(name, func(t *testing.T) {
			resetCodexRefreshGroupForTest()
			t.Cleanup(resetCodexRefreshGroupForTest)
			calls := 0
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if _, errRead := io.ReadAll(req.Body); errRead != nil {
					return nil, errRead
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Request: req, Body: io.NopCloser(strings.NewReader(`{"access_token":"access","refresh_token":"rotated","expires_in":3600}`))}, nil
			})}
			stop := new(baseauth.RefreshStop)
			journal := &stoppedDuringClaim{stop: stop, t: t}
			ctx, finish := stop.Track(context.Background())
			_, err := refresh(ctx, &CodexAuth{httpClient: client, refreshJournal: journal}, "grant")
			finish()
			if !errors.Is(err, baseauth.ErrRefreshAbandoned) || calls != 0 {
				t.Fatalf("refresh error = %v after %d requests, want an abandoned refresh and no request", err, calls)
			}
			got, err := refresh(context.Background(), &CodexAuth{httpClient: client, refreshJournal: &journal.memoryRefreshJournal}, "grant")
			if err != nil || got != "rotated" {
				t.Fatalf("refresh after restart = %q, %v", got, err)
			}
		})
	}
}

func TestFailedRefreshKnowsWhetherItsTokenLeft(t *testing.T) {
	for name, refresh := range map[string]func(context.Context, *CodexAuth, string) error{
		"codex": func(ctx context.Context, auth *CodexAuth, token string) error {
			_, err := auth.RefreshTokensWithRetry(ctx, token, 1)
			return err
		},
		"siwc": func(ctx context.Context, auth *CodexAuth, token string) error {
			_, err := auth.RefreshSIWCTokensWithRetry(ctx, token, "test-client", "", 1)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			resetCodexRefreshGroupForTest()
			t.Cleanup(resetCodexRefreshGroupForTest)
			refreshtest.RunFailures(t, func(ctx context.Context, client *http.Client, token string) (string, error) {
				journal := &memoryRefreshJournal{}
				err := refresh(ctx, &CodexAuth{httpClient: client, refreshJournal: journal}, token)
				if held := len(journal.receipts) != 0; held == baseauth.RefreshNeverSent(ctx) {
					t.Errorf("claim held = %v, but never sent = %v", held, !held)
				}
				return "", err
			})
		})
	}
}
