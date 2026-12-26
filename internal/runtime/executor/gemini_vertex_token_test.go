package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/config"
	"github.com/rune-oai/t3code-proxy/internal/registry"
	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	sdktranslator "github.com/rune-oai/t3code-proxy/sdk/translator"
)

// vertexTokenUpstream answers token exchanges and model requests, and records the tokens used.
type vertexTokenUpstream struct {
	mu        sync.Mutex
	exchanges int
	used      []string
	// lifetime of the next tokens, one hour if zero.
	lifetime time.Duration
	// exchange runs before a token exchange is answered. Its error is the answer.
	exchange func(ctx context.Context) error
	// rejects are the tokens the model endpoint refuses.
	rejects map[string]bool
}

func (u *vertexTokenUpstream) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
	}
	answer := func(status int, contentType, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
	if req.URL.Host == "oauth2.googleapis.com" {
		if u.exchange != nil {
			if err := u.exchange(req.Context()); err != nil {
				return nil, err
			}
		}
		u.mu.Lock()
		defer u.mu.Unlock()
		u.exchanges++
		lifetime := u.lifetime
		if lifetime == 0 {
			lifetime = time.Hour
		}
		return answer(http.StatusOK, "application/json", fmt.Sprintf(`{"access_token":"token-%d","token_type":"Bearer","expires_in":%d}`, u.exchanges, int(lifetime.Seconds())))
	}
	token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	u.mu.Lock()
	u.used = append(u.used, token)
	rejected := u.rejects[token]
	u.mu.Unlock()
	if rejected {
		return answer(http.StatusUnauthorized, "application/json", `{"error":{"code":401,"status":"UNAUTHENTICATED"}}`)
	}
	switch {
	case strings.Contains(req.URL.Path, ":countTokens"):
		return answer(http.StatusOK, "application/json", `{"totalTokens":3}`)
	case strings.Contains(req.URL.Path, "/openapi/"):
		return answer(http.StatusOK, "application/json", `{"id":"c","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
	}
	content := `{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`
	if strings.Contains(req.URL.Path, ":streamGenerateContent") {
		return answer(http.StatusOK, "text/event-stream", "data: "+content+"\n\n")
	}
	return answer(http.StatusOK, "application/json", content)
}

func (u *vertexTokenUpstream) wantExchanges(t *testing.T, want int) {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.exchanges != want {
		t.Fatalf("%d token exchanges, want %d (tokens used: %q)", u.exchanges, want, u.used)
	}
}

func (u *vertexTokenUpstream) context(ctx context.Context) context.Context {
	return context.WithValue(ctx, "cliproxy.roundtripper", http.RoundTripper(u))
}

func vertexTokenTestAuth(t *testing.T, id string) *cliproxyauth.Auth {
	t.Helper()
	var serviceAccount map[string]any
	if errUnmarshal := json.Unmarshal(testVertexServiceAccountJSON(t, "https://oauth2.googleapis.com/token"), &serviceAccount); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	return &cliproxyauth.Auth{ID: id, Provider: "vertex", Metadata: map[string]any{"project_id": "p", "location": "global", "service_account": serviceAccount}}
}

const vertexTokenTestModel = "gemini-3.7-flash"

func vertexTokenTestRequest() (cliproxyexecutor.Request, cliproxyexecutor.Options) {
	body := []byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	return cliproxyexecutor.Request{Model: vertexTokenTestModel, Payload: body}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini, OriginalRequest: body}
}

func vertexTokenTestSend(ctx context.Context, exec *GeminiVertexExecutor, auth *cliproxyauth.Auth) error {
	req, opts := vertexTokenTestRequest()
	_, err := exec.Execute(ctx, auth, req, opts)
	return err
}

func vertexTokenTestStream(ctx context.Context, exec *GeminiVertexExecutor, auth *cliproxyauth.Auth) error {
	req, opts := vertexTokenTestRequest()
	opts.Stream = true
	result, err := exec.ExecuteStream(ctx, auth, req, opts)
	if err != nil {
		return err
	}
	for chunk := range result.Chunks {
		err = errors.Join(err, chunk.Err)
	}
	return err
}

func TestVertexServiceAccountReusesItsToken(t *testing.T) {
	t.Parallel()
	upstream := &vertexTokenUpstream{}
	ctx := upstream.context(t.Context())
	exec := NewGeminiVertexExecutor(&config.Config{})
	auth := vertexTokenTestAuth(t, "a")
	for name, send := range map[string]func() error{
		"non-streaming": func() error { return vertexTokenTestSend(ctx, exec, auth) },
		"streaming":     func() error { return vertexTokenTestStream(ctx, exec, auth) },
		"count tokens": func() error {
			req, opts := vertexTokenTestRequest()
			_, err := exec.CountTokens(ctx, auth, req, opts)
			return err
		},
		"partner model": func() error {
			body := []byte(`{"model":"publisher/model-maas","messages":[{"role":"user","content":"hi"}]}`)
			_, err := exec.Execute(ctx, auth, cliproxyexecutor.Request{Model: "publisher/model-maas", Payload: body}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAI})
			return err
		},
		"plain HTTP request": func() error {
			req, _ := http.NewRequest(http.MethodGet, "https://aiplatform.googleapis.com/v1/models", nil)
			_, err := exec.HttpRequest(ctx, auth, req)
			return err
		},
	} {
		if err := send(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	upstream.wantExchanges(t, 1)
	for _, token := range upstream.used {
		if token != "token-1" {
			t.Fatalf("tokens used = %q, want token-1 everywhere", upstream.used)
		}
	}
}

// Nobody tells the executor about a 401 to a request that it only prepared, so such a request
// must not use a kept token.
func TestVertexPreparedRequestGetsItsOwnToken(t *testing.T) {
	t.Parallel()
	upstream := &vertexTokenUpstream{}
	ctx := upstream.context(t.Context())
	exec := NewGeminiVertexExecutor(&config.Config{})
	auth := vertexTokenTestAuth(t, "a")
	if err := vertexTokenTestSend(ctx, exec, auth); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://aiplatform.googleapis.com/", nil)
	if err := exec.PrepareRequest(req, auth); err != nil {
		t.Fatal(err)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer token-2" {
		t.Fatalf("Authorization = %q, want a token of its own", got)
	}
}

func TestVertexTokenIsReplacedBeforeItExpires(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		upstream := &vertexTokenUpstream{}
		ctx := upstream.context(t.Context())
		exec := NewGeminiVertexExecutor(&config.Config{})
		auth := vertexTokenTestAuth(t, "a")
		send := func(wantExchanges int) {
			t.Helper()
			if err := vertexTokenTestSend(ctx, exec, auth); err != nil {
				t.Fatal(err)
			}
			upstream.wantExchanges(t, wantExchanges)
		}
		send(1)
		<-time.After(54 * time.Minute)
		send(1)
		<-time.After(2 * time.Minute)
		send(2)

		// A token that lives shorter than the margin serves one request.
		upstream.lifetime = time.Minute
		<-time.After(time.Hour)
		send(3)
		send(4)
	})
}

func TestVertexTokenBelongsToOneLoginKeyAndProxy(t *testing.T) {
	t.Parallel()
	upstream := &vertexTokenUpstream{}
	ctx := upstream.context(t.Context())
	exec := NewGeminiVertexExecutor(&config.Config{})
	auth := vertexTokenTestAuth(t, "a")
	other := *auth
	other.ID = "b"
	readded := *auth
	readded.RegistrationEpoch++
	newKey := vertexTokenTestAuth(t, "a")
	for i, login := range []*cliproxyauth.Auth{auth, &other, &readded, newKey} {
		for range 2 {
			if err := vertexTokenTestSend(ctx, exec, login); err != nil {
				t.Fatal(err)
			}
		}
		upstream.wantExchanges(t, i+1)
	}
	// The proxy cannot be reached, so a request that gets through used the kept token.
	proxied := *auth
	proxied.ProxyURL = "http://127.0.0.1:1"
	if err := vertexTokenTestSend(ctx, exec, &proxied); err == nil {
		t.Fatal("a login with a new proxy used the token of the old one")
	}
	upstream.wantExchanges(t, 4)
}

func TestVertexRejectedTokenIsReplaced(t *testing.T) {
	t.Parallel()
	for name, send := range map[string]func(context.Context, *GeminiVertexExecutor, *cliproxyauth.Auth) error{
		"non-streaming": vertexTokenTestSend,
		"streaming":     vertexTokenTestStream,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			upstream := &vertexTokenUpstream{}
			ctx := upstream.context(t.Context())
			exec := NewGeminiVertexExecutor(&config.Config{})
			auth := vertexTokenTestAuth(t, "a")
			if err := send(ctx, exec, auth); err != nil {
				t.Fatal(err)
			}
			upstream.rejects = map[string]bool{"token-1": true}
			err := send(ctx, exec, auth)
			var status interface{ StatusCode() int }
			if !errors.As(err, &status) || status.StatusCode() != http.StatusUnauthorized || !strings.Contains(err.Error(), "UNAUTHENTICATED") {
				t.Fatalf("error = %v, want the provider's 401", err)
			}
			if len(upstream.used) != 2 {
				t.Fatalf("tokens used = %q, want the refused request sent once", upstream.used)
			}
			if err = send(ctx, exec, auth); err != nil {
				t.Fatal(err)
			}
			upstream.wantExchanges(t, 2)
		})
	}
}

// A 401 to a fresh token holds the login, as always. One to a kept token may be the token's
// fault, so the login has to stay in service.
func TestVertexRejectedKeptTokenDoesNotHoldTheLogin(t *testing.T) {
	t.Parallel()
	for _, fresh := range []bool{false, true} {
		t.Run(fmt.Sprintf("fresh=%t", fresh), func(t *testing.T) {
			t.Parallel()
			upstream := &vertexTokenUpstream{}
			ctx := upstream.context(t.Context())
			auth := vertexTokenTestAuth(t, "vertex-token-"+strings.ReplaceAll(t.Name(), "/", "-"))
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "vertex", []*registry.ModelInfo{{ID: vertexTokenTestModel}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			manager := cliproxyauth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(NewGeminiVertexExecutor(&config.Config{}))
			if _, err := manager.Register(ctx, auth); err != nil {
				t.Fatal(err)
			}
			send := func() error {
				req, opts := vertexTokenTestRequest()
				_, err := manager.Execute(ctx, []string{"vertex"}, req, opts)
				return err
			}
			upstream.rejects = map[string]bool{"token-1": true}
			if !fresh {
				upstream.rejects = nil
				if err := send(); err != nil {
					t.Fatal(err)
				}
				upstream.rejects = map[string]bool{"token-1": true}
			}
			if err := send(); err == nil {
				t.Fatal("the refused request succeeded")
			}
			err := send()
			if fresh {
				if err == nil || len(upstream.used) != 1 {
					t.Fatalf("error = %v, tokens used = %q, want the login held after its fresh token was refused", err, upstream.used)
				}
				return
			}
			if err != nil {
				t.Fatalf("the login is held after a kept token was refused: %v", err)
			}
			if got := upstream.used[len(upstream.used)-1]; got != "token-2" {
				t.Fatalf("last token = %q, want a new one", got)
			}
		})
	}
}

func TestVertexRequestsShareOneExchange(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		upstream := &vertexTokenUpstream{exchange: func(ctx context.Context) error {
			select {
			case <-time.After(10 * time.Second):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
		exec := NewGeminiVertexExecutor(&config.Config{})
		auth := vertexTokenTestAuth(t, "a")
		started := time.Now()
		first, leave := context.WithCancel(t.Context())
		firstDone := make(chan error, 1)
		// The hub gives every request its own copy of the login.
		go func() { firstDone <- vertexTokenTestSend(upstream.context(first), exec, auth.Clone()) }()
		synctest.Wait()

		var others sync.WaitGroup
		for range 20 {
			login := auth.Clone()
			others.Go(func() {
				if err := vertexTokenTestSend(upstream.context(t.Context()), exec, login); err != nil {
					t.Errorf("request waiting for the same exchange: %v", err)
				}
			})
		}
		<-time.After(time.Second)
		leave()
		if err := <-firstDone; err == nil || time.Since(started) != time.Second {
			t.Errorf("the request that left ended after %v with %v, want at once with an error", time.Since(started), err)
		}
		others.Wait()
		if waited := time.Since(started); waited != 10*time.Second {
			t.Errorf("the others waited %v, want the 10s of the first exchange", waited)
		}
		upstream.wantExchanges(t, 1)
	})
}

func TestVertexFailedExchangeIsNotKept(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		upstream := &vertexTokenUpstream{exchange: func(context.Context) error { return errors.New("connection refused") }}
		ctx := upstream.context(t.Context())
		exec := NewGeminiVertexExecutor(&config.Config{})
		auth := vertexTokenTestAuth(t, "a")
		if err := vertexTokenTestSend(ctx, exec, auth); err == nil {
			t.Fatal("request succeeded without a token")
		}
		// An exchange that never answers must not keep later requests waiting for good.
		upstream.exchange = func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}
		started := time.Now()
		if err := vertexTokenTestSend(ctx, exec, auth); err == nil || time.Since(started) != 30*time.Second {
			t.Fatalf("ended after %v with %v, want an error after 30s", time.Since(started), err)
		}
		upstream.exchange = nil
		if err := vertexTokenTestSend(ctx, exec, auth); err != nil {
			t.Fatal(err)
		}
		upstream.wantExchanges(t, 1)
	})
}

func TestVertexTokenNeedsBothClocks(t *testing.T) {
	t.Parallel()
	now := time.Now()
	hour := newVertexToken("token", now, now.Add(time.Hour))
	slept := hour
	slept.wallObtained, slept.wallExpiry = now.Add(-2*time.Hour).Round(0), now.Add(-time.Hour).Round(0)
	setBack := hour
	setBack.wallObtained, setBack.wallExpiry = now.Add(3*time.Hour).Round(0), now.Add(4*time.Hour).Round(0)
	setForward := hour
	setForward.expiry = now.Add(-time.Minute)
	for name, tt := range map[string]struct {
		token vertexToken
		want  bool
	}{
		"both good":                    {hour, true},
		"slept for two hours":          {slept, false},
		"clock set back":               {setBack, false},
		"only the wall clock is early": {setForward, false},
		"no expiry":                    {newVertexToken("token", now, time.Time{}), false},
		"no token":                     {newVertexToken("", now, now.Add(time.Hour)), false},
	} {
		if got := tt.token.usable(now); got != tt.want {
			t.Errorf("%s: usable = %t, want %t", name, got, tt.want)
		}
	}
}
