package quotahistory

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

// A Codex account rejected with usage_limit_reached cools down until the reset
// time from the rejection. When the provider renews the allowance early, the
// next usage poll must clear that cooldown; a poll that still reads a spent
// window must not.
func TestPollWithAllowanceClearsEarlyRenewedCodexCooldown(t *testing.T) {
	coreauth.SetQuotaCooldownDisabled(false)
	ctx := context.Background()
	window := func(used string, seconds int) string {
		return fmt.Sprintf(`{"used_percent":%s,"limit_window_seconds":%d,"reset_after_seconds":3600}`, used, seconds)
	}
	for _, tc := range []struct {
		name        string
		usage       string
		wantCleared bool
	}{
		{name: "renewed early", usage: `{"rate_limit":{"primary_window":` + window("0", 18000) + `,"secondary_window":` + window("0", 604800) + `}}`, wantCleared: true},
		{name: "still spent", usage: `{"rate_limit":{"primary_window":` + window("100", 18000) + `,"secondary_window":` + window("100", 604800) + `}}`, wantCleared: false},
		// A spent window stated only through limit_reached still blocks.
		// limit_reached can come from a limit outside the parsed windows.
		{name: "limit reached with room in parsed windows", usage: `{"rate_limit":{"limit_reached":true,"primary_window":` + window("0", 18000) + `,"secondary_window":` + window("0", 604800) + `}}`, wantCleared: false},
		{name: "limit reached without percentage", usage: `{"rate_limit":{"limit_reached":true,"primary_window":{"limit_window_seconds":18000},"secondary_window":` + window("0", 604800) + `}}`, wantCleared: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &coreauth.Auth{ID: "qh-recover-" + tc.name, Index: "qh-recover-" + tc.name, Provider: "codex", Status: coreauth.StatusActive, Metadata: map[string]any{"access_token": "a"}}
			t.Cleanup(func() { coreauth.ForgetQuotaWindows(auth.ID) })
			manager := coreauth.NewManager(nil, nil, nil)
			if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
				t.Fatal(errRegister)
			}
			retry := 39 * time.Hour
			manager.MarkResult(ctx, coreauth.Result{AuthID: auth.ID, Provider: "codex", Model: "gpt-test",
				Error:      &coreauth.Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: "The usage limit has been reached"},
				RetryAfter: &retry, CredentialScope: true})
			if blocked, _ := manager.GetByID(auth.ID); !blocked.ModelStates["gpt-test"].Quota.Exceeded {
				t.Fatal("setup: want a quota cooldown")
			}

			request := func(_ context.Context, _ *coreauth.Auth, _, url string, _ map[string]string, _ []byte) (int, []byte, error) {
				if url == CodexUsageURL {
					return 200, []byte(tc.usage), nil
				}
				return 404, nil, nil
			}
			recover := func(ctx context.Context, auth *coreauth.Auth, observedAt time.Time) {
				if _, _, errRecover := manager.RecoverQuotaFromUsage(ctx, auth.ID, observedAt); errRecover != nil {
					t.Errorf("RecoverQuotaFromUsage: %v", errRecover)
				}
			}
			r := NewRecorder(Deps{DoRequest: request, RecoverQuota: recover, ListAuths: func() []*coreauth.Auth { return []*coreauth.Auth{auth} }})
			// The poll runs after the rejection.
			r.now = func() time.Time { return time.Now().Add(time.Second) }
			if rec := r.sample(ctx, auth); rec.Error != "" {
				t.Fatalf("sample: %s", rec.Error)
			}

			after, _ := manager.GetByID(auth.ID)
			state := after.ModelStates["gpt-test"]
			cleared := !state.Quota.Exceeded && !state.Unavailable && !after.Quota.Exceeded
			if cleared != tc.wantCleared {
				t.Fatalf("cooldown cleared = %v, want %v (model %+v, account quota %+v)", cleared, tc.wantCleared, state, after.Quota)
			}
		})
	}
}
