package quotahistory

import (
	"context"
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
	for _, tc := range []struct {
		name        string
		usedPercent string
		wantCleared bool
	}{
		{name: "renewed early", usedPercent: "0", wantCleared: true},
		{name: "still spent", usedPercent: "100", wantCleared: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &coreauth.Auth{ID: "qh-recover-" + tc.usedPercent, Index: "qh-recover-" + tc.usedPercent, Provider: "codex", Status: coreauth.StatusActive, Metadata: map[string]any{"access_token": "a"}}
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

			usage := `{"plan_type":"pro","rate_limit":{"primary_window":{"used_percent":` + tc.usedPercent + `,"limit_window_seconds":18000,"reset_after_seconds":3600},"secondary_window":{"used_percent":` + tc.usedPercent + `,"limit_window_seconds":604800,"reset_after_seconds":140000}}}`
			request := func(_ context.Context, _ *coreauth.Auth, _, url string, _ map[string]string, _ []byte) (int, []byte, error) {
				if url == CodexUsageURL {
					return 200, []byte(usage), nil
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
