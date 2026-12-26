package executor

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/runtime/executor/helps"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"golang.org/x/sync/singleflight"
)

const (
	// vertexTokenMargin is how long before its end a kept token is replaced.
	vertexTokenMargin = 5 * time.Minute
	// vertexTokenExchangeTimeout bounds an exchange, which outlives the request that started it.
	vertexTokenExchangeTimeout = 30 * time.Second
)

// vertexTokens keeps service account access tokens in memory, so that not every request starts
// with a token exchange. It lives as long as its executor: a config or login reload empties it.
type vertexTokens struct {
	mu        sync.Mutex
	kept      map[vertexTokenKey]vertexToken
	exchanges singleflight.Group
}

// vertexTokenKey covers all that a token depends on: a changed login, key or proxy gets its own.
type vertexTokenKey [sha256.Size]byte

type vertexToken struct {
	value  string
	expiry time.Time
	// The same span on the wall clock: the other one may stand still while the computer sleeps.
	wallObtained, wallExpiry time.Time
}

func newVertexToken(value string, obtained, expiry time.Time) vertexToken {
	return vertexToken{value: value, expiry: expiry, wallObtained: obtained.Round(0), wallExpiry: expiry.Round(0)}
}

// usable reports whether the token is good for more than the margin on both clocks. A wall
// clock from before the exchange was set back and says nothing.
func (t vertexToken) usable(now time.Time) bool {
	wall := now.Round(0)
	return t.value != "" && t.expiry.Sub(now) > vertexTokenMargin &&
		t.wallExpiry.Sub(wall) > vertexTokenMargin && !wall.Before(t.wallObtained)
}

func (s *vertexTokens) lookup(key vertexTokenKey) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token := s.kept[key]
	return token.value, token.usable(time.Now())
}

func (s *vertexTokens) keep(key vertexTokenKey, token vertexToken) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for old, other := range s.kept {
		if !other.usable(now) {
			delete(s.kept, old)
		}
	}
	if token.usable(now) {
		s.kept[key] = token
	}
}

// drop forgets a rejected token, but not one that has replaced it already.
func (s *vertexTokens) drop(key vertexTokenKey, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kept[key].value == value {
		delete(s.kept, key)
	}
}

// get returns the kept token, or a new one from an exchange that requests waiting at the same
// time share. A request that leaves stops waiting; the exchange goes on for the others.
func (s *vertexTokens) get(ctx context.Context, key vertexTokenKey, exchange func(context.Context) (*oauth2.Token, error)) (value string, kept bool, err error) {
	if value, kept = s.lookup(key); kept {
		return value, true, nil
	}
	done := s.exchanges.DoChan(string(key[:]), func() (any, error) {
		if fresh, ok := s.lookup(key); ok {
			return fresh, nil
		}
		obtained := time.Now()
		token, errExchange := exchange(context.WithoutCancel(ctx))
		if errExchange != nil {
			return "", errExchange
		}
		s.keep(key, newVertexToken(token.AccessToken, obtained, token.Expiry))
		return token.AccessToken, nil
	})
	select {
	case <-ctx.Done():
		return "", false, ctx.Err()
	case result := <-done:
		value, _ = result.Val.(string)
		return value, false, result.Err
	}
}

type vertexTokenUseKey struct{}

// vertexTokenUse remembers which token a request was sent with, to judge a 401.
type vertexTokenUse struct {
	tokens *vertexTokens
	key    vertexTokenKey
	value  string
	kept   bool
}

// trackVertexToken lets the requests under the returned context use kept tokens. The caller has
// to pass their outcome to rejected.
func (e *GeminiVertexExecutor) trackVertexToken(ctx context.Context) (context.Context, *vertexTokenUse) {
	use := &vertexTokenUse{tokens: e.tokens}
	return context.WithValue(ctx, vertexTokenUseKey{}, use), use
}

func (u *vertexTokenUse) drop() { u.tokens.drop(u.key, u.value) }

// rejected drops the token after a 401, so the next request gets a new one. If the token was a
// kept one, the login itself may be fine: the error then counts against this request only.
func (u *vertexTokenUse) rejected(err error) error {
	var status interface{ StatusCode() int }
	if u.value == "" || !errors.As(err, &status) || status.StatusCode() != http.StatusUnauthorized {
		return err
	}
	u.drop()
	if !u.kept {
		return err
	}
	return vertexKeptTokenRejectedError{err}
}

type vertexKeptTokenRejectedError struct{ error }

func (e vertexKeptTokenRejectedError) Unwrap() error       { return e.error }
func (vertexKeptTokenRejectedError) StatusCode() int       { return http.StatusUnauthorized }
func (vertexKeptTokenRejectedError) IsRequestScoped() bool { return true }

func (e *GeminiVertexExecutor) vertexAccessToken(ctx context.Context, auth *cliproxyauth.Auth, saJSON []byte) (string, error) {
	// Token exchange stays on the credential or global proxy. The execution proxy
	// applies only to the model request that follows.
	tokenCtx := cliproxyexecutor.WithoutRequestProxyURL(ctx)
	exchange := func(ctx context.Context) (*oauth2.Token, error) {
		return exchangeVertexToken(ctx, e.cfg, auth, saJSON)
	}
	use, tracked := ctx.Value(vertexTokenUseKey{}).(*vertexTokenUse)
	if !tracked {
		token, errExchange := exchange(tokenCtx)
		if errExchange != nil {
			return "", errExchange
		}
		return token.AccessToken, nil
	}
	use.key = sha256.Sum256(fmt.Appendf(nil, "%q %d %q %s", auth.ID, auth.RegistrationEpoch, antigravityProxyURL(tokenCtx, e.cfg, auth), saJSON))
	value, kept, errGet := use.tokens.get(tokenCtx, use.key, exchange)
	use.value, use.kept = value, kept
	return value, errGet
}

func exchangeVertexToken(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, saJSON []byte) (*oauth2.Token, error) {
	// The oauth2 package does not pass ctx to its request, so only the client can end it.
	if httpClient := helps.NewProxyAwareHTTPClient(ctx, cfg, auth, vertexTokenExchangeTimeout); httpClient != nil {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, httpClient)
	}
	// Use cloud-platform scope for Vertex AI.
	creds, errCreds := google.CredentialsFromJSON(ctx, saJSON, "https://www.googleapis.com/auth/cloud-platform")
	if errCreds != nil {
		return nil, fmt.Errorf("vertex executor: parse service account json failed: %w", errCreds)
	}
	tok, errTok := creds.TokenSource.Token()
	if errTok != nil {
		return nil, fmt.Errorf("vertex executor: get access token failed: %w", errTok)
	}
	return tok, nil
}
