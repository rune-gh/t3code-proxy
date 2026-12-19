package cliproxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/registry"
	"github.com/rune-oai/t3code-proxy/internal/runtime/executor/helps"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
	"github.com/rune-oai/t3code-proxy/sdk/config"
)

// accountModelsExecutor answers model list requests with a status and body per credential.
type accountModelsExecutor struct {
	provider string
	mu       sync.Mutex
	status   int
	bodies   map[string]string
	reqs     []*http.Request
	// during runs while a read is in flight, before it answers.
	during func()
}

func (e *accountModelsExecutor) Identifier() string { return e.provider }
func (e *accountModelsExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}
func (e *accountModelsExecutor) Execute(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}
func (e *accountModelsExecutor) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}
func (e *accountModelsExecutor) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *accountModelsExecutor) HttpRequest(_ context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error) {
	if e.during != nil {
		e.during()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reqs = append(e.reqs, req)
	status := e.status
	if status == 0 {
		status = http.StatusOK
	}
	header := http.Header{}
	if status == http.StatusTooManyRequests {
		header.Set("Retry-After", "1200")
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader([]byte(e.bodies[auth.ID])))}, nil
}

func (e *accountModelsExecutor) set(status int, bodies map[string]string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.status, e.bodies = status, bodies
}

const (
	claudeListFable6 = `{"data":[{"type":"model","id":"claude-fable-6","display_name":"Claude Fable 6","line":"fable","lifecycle":"active"}]}`
	claudeListBoth   = `{"data":[{"type":"model","id":"claude-fable-6","display_name":"Claude Fable 6","line":"fable","lifecycle":"active"},` +
		`{"type":"model","id":"claude-mythos-6","display_name":"Claude Mythos 6","line":"mythos","lifecycle":"active"}]}`
)

// readAccountModels runs one read through the fake executor. Re-registration
// binds the real Claude executor, so the fake is bound again before each read.
func readAccountModels(svc *Service, exec *accountModelsExecutor, authID string) error {
	svc.coreManager.RegisterExecutor(exec)
	return svc.refreshAccountModels(context.Background(), authID)
}

func newAccountModelsTestService(t *testing.T, cfg *config.Config, auths ...*coreauth.Auth) (*Service, *accountModelsExecutor) {
	t.Helper()
	registry.ResetAccountModels()
	exec := &accountModelsExecutor{provider: "claude"}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(exec)
	svc := &Service{cfg: cfg, coreManager: manager}
	for _, auth := range auths {
		if _, err := manager.Register(context.Background(), auth); err != nil {
			t.Fatalf("register %s: %v", auth.ID, err)
		}
		svc.registerModelsForAuth(context.Background(), auth)
	}
	t.Cleanup(func() {
		registry.ResetAccountModels()
		for _, auth := range auths {
			GlobalModelRegistry().UnregisterClient(auth.ID)
		}
	})
	return svc, exec
}

func claudeOAuthTestAuth(id, account string) *coreauth.Auth {
	return &coreauth.Auth{ID: id, Provider: "claude", Metadata: map[string]any{
		"type": "claude", "access_token": "sk-ant-oat01-" + id, "account_uuid": account,
	}}
}

func TestAccountModelsAreScopedToTheirCredential(t *testing.T) {
	a, b := claudeOAuthTestAuth("claude-account-a", "acct-a"), claudeOAuthTestAuth("claude-account-b", "acct-b")
	svc, exec := newAccountModelsTestService(t, &config.Config{}, a, b)
	exec.set(http.StatusOK, map[string]string{a.ID: claudeListBoth, b.ID: claudeListFable6})
	for _, id := range []string{a.ID, b.ID} {
		if err := readAccountModels(svc, exec, id); err != nil {
			t.Fatalf("refresh %s: %v", id, err)
		}
	}
	if ids := registeredModelIDs(a.ID); !ids["claude-mythos-6"] || !ids["claude-fable-6"] || !ids["claude-fable-5-2"] {
		t.Fatalf("account A models: %v", ids)
	}
	if ids := registeredModelIDs(b.ID); ids["claude-mythos-6"] || !ids["claude-fable-6"] {
		t.Fatalf("account B must not list account A's model: %v", ids)
	}
	// Claude Code's own model discovery request, before the executor adds the
	// credential: none of the Messages identity headers.
	req := exec.reqs[0]
	want := http.Header{
		"User-Agent":        {"claude-code/" + helps.DefaultClaudeVersion(nil)},
		"anthropic-version": {"2023-06-01"},
		"anthropic-beta":    {"oauth-2025-04-20"},
		"Accept":            {"*/*"},
		"Accept-Encoding":   {"gzip, deflate, br, zstd"},
		"Connection":        {"keep-alive"},
	}
	if req.URL.String() != "https://api.anthropic.com/v1/models?limit=1000" || !reflect.DeepEqual(req.Header, want) {
		t.Fatalf("request %s headers %v", req.URL, req.Header)
	}
}

func TestAccountModelsEligibilityFollowsTheResolvedEndpoint(t *testing.T) {
	xaiOAuth := func(attrs map[string]string) *coreauth.Auth {
		attributes := map[string]string{"auth_kind": "oauth", "base_url": "https://api.x.ai/v1"}
		maps.Copy(attributes, attrs)
		return &coreauth.Auth{ID: "xai-login", Provider: "xai", Attributes: attributes, Metadata: map[string]any{
			"type": "xai", "access_token": "token", "refresh_token": "refresh", "auth_kind": "oauth",
			"base_url": "https://api.x.ai/v1", "email": "user@example.com", "sub": "user-1",
		}}
	}
	for _, tc := range []struct {
		name string
		auth *coreauth.Auth
		want bool
	}{
		{"xai login on the default API base URL chats through the CLI proxy", xaiOAuth(nil), true},
		{"xai login with using_api chats through the official API", xaiOAuth(map[string]string{"using_api": "true"}), false},
		{"xai login with a custom base URL", xaiOAuth(map[string]string{"base_url": "https://grok.example.com/v1"}), false},
		{"claude login on api.anthropic.com", claudeOAuthTestAuth("claude-default", "acct"), true},
		{"claude login with a custom base URL", func() *coreauth.Auth {
			a := claudeOAuthTestAuth("claude-gateway", "acct")
			a.Attributes = map[string]string{"base_url": "https://gateway.example.com"}
			return a
		}(), false},
	} {
		if got := accountModelsEligible(tc.auth); got != tc.want {
			t.Errorf("%s: eligible = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestAccountModelsReadOutcomes(t *testing.T) {
	auth := claudeOAuthTestAuth("claude-account-lifecycle", "acct-a")
	svc, exec := newAccountModelsTestService(t, &config.Config{}, auth)

	exec.set(http.StatusOK, map[string]string{auth.ID: claudeListBoth})
	if err := readAccountModels(svc, exec, auth.ID); err != nil {
		t.Fatal(err)
	}
	if ids := registeredModelIDs(auth.ID); !ids["claude-mythos-6"] || !ids["claude-fable-6"] {
		t.Fatalf("after first read: %v", ids)
	}

	exec.set(http.StatusServiceUnavailable, nil)
	if err := readAccountModels(svc, exec, auth.ID); err == nil {
		t.Fatal("a 503 must fail the read")
	}
	if ids := registeredModelIDs(auth.ID); !ids["claude-mythos-6"] {
		t.Fatalf("a failed read dropped the last good list: %v", ids)
	}

	exec.set(http.StatusOK, map[string]string{auth.ID: claudeListFable6})
	if err := readAccountModels(svc, exec, auth.ID); err != nil {
		t.Fatal(err)
	}
	if ids := registeredModelIDs(auth.ID); ids["claude-mythos-6"] || !ids["claude-fable-6"] {
		t.Fatalf("a model the account lost is still listed: %v", ids)
	}

	// Signing the credential in to another account discards the old list,
	// even when the new account's first read fails.
	moved := auth.Clone()
	moved.Metadata["account_uuid"] = "acct-b"
	if _, err := svc.coreManager.Update(context.Background(), moved); err != nil {
		t.Fatal(err)
	}
	svc.registerModelsForAuth(context.Background(), moved)
	if ids := registeredModelIDs(auth.ID); ids["claude-fable-6"] {
		t.Fatalf("the previous account's models survived the identity change: %v", ids)
	}
	exec.set(http.StatusServiceUnavailable, nil)
	_ = readAccountModels(svc, exec, auth.ID)
	if _, recorded := registry.AccountModelsIdentity(auth.ID); recorded {
		t.Fatal("the previous account's list is still recorded")
	}
}

// Signing a credential in to another account must not wait out the old
// account's schedule: registration clears it, so the next claim reads at once.
func TestAccountModelsIdentityChangeReadsPromptly(t *testing.T) {
	auth := claudeOAuthTestAuth("claude-account-switch", "acct-a")
	svc, exec := newAccountModelsTestService(t, &config.Config{}, auth)
	exec.set(http.StatusOK, map[string]string{auth.ID: claudeListBoth})
	if !svc.accountModels.claim(auth.ID) {
		t.Fatal("the first read must be due")
	}
	errRead := readAccountModels(svc, exec, auth.ID)
	svc.accountModels.finish(auth.ID, errRead, false)
	if errRead != nil || svc.accountModels.claim(auth.ID) {
		t.Fatalf("after a good read (err %v) the next read must wait for the interval", errRead)
	}

	moved := auth.Clone()
	moved.Metadata["account_uuid"] = "acct-b"
	if _, err := svc.coreManager.Update(context.Background(), moved); err != nil {
		t.Fatal(err)
	}
	svc.registerModelsForAuth(context.Background(), moved)
	if !svc.accountModels.claim(auth.ID) {
		t.Fatal("an identity change must make the next read due at once")
	}
	if ids := registeredModelIDs(auth.ID); ids["claude-mythos-6"] {
		t.Fatalf("the previous account's models survived the identity change: %v", ids)
	}

	// The login filling in the account UUID of the same email is not a change.
	sameEmail := claudeOAuthTestAuth("claude-account-email", "")
	sameEmail.Metadata["email"] = "user@example.com"
	if accountModelsIdentity(sameEmail) != "user@example.com" {
		t.Fatal("identity must not depend on the lazily filled account UUID")
	}
	sameEmail.Metadata["account_uuid"] = "acct-c"
	if accountModelsIdentity(sameEmail) != "user@example.com" {
		t.Fatal("filling in the account UUID changed the identity")
	}
}

// A credential removed or moved to another account while its list is read
// must not get that list recorded.
func TestAccountModelsFenceTheReadResult(t *testing.T) {
	auth := claudeOAuthTestAuth("claude-account-fenced", "acct-a")
	svc, exec := newAccountModelsTestService(t, &config.Config{}, auth)
	exec.set(http.StatusOK, map[string]string{auth.ID: claudeListBoth})

	exec.during = func() {
		moved := auth.Clone()
		moved.Metadata["account_uuid"] = "acct-b"
		if _, err := svc.coreManager.Update(context.Background(), moved); err != nil {
			t.Error(err)
		}
	}
	if err := readAccountModels(svc, exec, auth.ID); !errors.Is(err, errAccountModelsStale) {
		t.Fatalf("read across an account change = %v, want stale", err)
	}
	if _, recorded := registry.AccountModelsIdentity(auth.ID); recorded {
		t.Fatal("the previous account's list was recorded")
	}

	exec.during = func() { svc.applyCoreAuthRemoval(context.Background(), auth.ID) }
	if err := readAccountModels(svc, exec, auth.ID); !errors.Is(err, errAccountModelsGone) {
		t.Fatalf("read across a removal = %v, want gone", err)
	}
	if _, recorded := registry.AccountModelsIdentity(auth.ID); recorded {
		t.Fatal("a removed credential's list was recorded")
	}
}

func TestAccountModelsHonorExclusions(t *testing.T) {
	auth := claudeOAuthTestAuth("claude-account-excluded", "acct-a")
	cfg := &config.Config{}
	cfg.OAuthExcludedModels = map[string][]string{"claude": {"claude-mythos-*"}}
	svc, exec := newAccountModelsTestService(t, cfg, auth)
	exec.set(http.StatusOK, map[string]string{auth.ID: claudeListBoth})
	if err := readAccountModels(svc, exec, auth.ID); err != nil {
		t.Fatal(err)
	}
	if ids := registeredModelIDs(auth.ID); ids["claude-mythos-6"] || !ids["claude-fable-6"] {
		t.Fatalf("excluded-models must apply to discovered models: %v", ids)
	}
}

func TestAccountModelsSchedule(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	st := accountModelsState{now: func() time.Time { return now }, random: func(n int64) int64 { return n - 1 }}
	due := func() time.Duration { return st.next["a"].Sub(now) }

	st.claim("a")
	st.finish("a", nil, false)
	if due() != accountModelsInterval*6/5 {
		t.Fatalf("success wait %s, want the interval plus at most 20%%", due())
	}
	for i, want := range []time.Duration{5, 10, 20, 40, 60, 60} {
		st.claim("a")
		st.finish("a", &accountModelsHTTPError{status: http.StatusServiceUnavailable}, false)
		if due() != want*time.Minute {
			t.Fatalf("failure %d waits %s, want %s", i+1, due(), want*time.Minute)
		}
	}
	st.finish("a", nil, false)
	st.finish("a", &accountModelsHTTPError{status: http.StatusTooManyRequests, retryAfter: 2 * time.Hour}, false)
	if due() != 2*time.Hour {
		t.Fatalf("Retry-After ignored: waits %s", due())
	}
}
