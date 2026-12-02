package auth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/registry"
)

// A Codex account that hit usage_limit_reached stays in cooldown until the
// reset time from the rejection. When the provider renews the allowance early,
// a usage poll showing headroom must clear that cooldown, also after a restart.
func TestRecoverQuotaFromUsageClearsEarlyRenewedCodexCooldown(t *testing.T) {
	withQuotaCooldownEnabled(t)
	ctx := context.Background()
	dir := t.TempDir()
	m := NewManager(nil, nil, nil)
	m.SetCooldownStateStore(NewFileCooldownStateStore(dir))
	r := registry.GetGlobalRegistry()
	authID := "recover-usage-codex"
	models := []*registry.ModelInfo{{ID: "recover-astra"}, {ID: "recover-luna"}, {ID: "recover-rejected"}, {ID: "recover-challenged"}}
	if _, err := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); err != nil {
		t.Fatal(err)
	}
	r.RegisterClient(authID, "codex", models)
	t.Cleanup(func() { r.UnregisterClient(authID) })
	for _, model := range models {
		m.MarkResult(ctx, Result{AuthID: authID, Provider: "codex", Model: model.ID, Success: true})
	}
	// The account does not serve this model; that cooldown is not about quota.
	m.MarkResult(ctx, Result{AuthID: authID, Provider: "codex", Model: "recover-rejected",
		Error: &Error{HTTPStatus: http.StatusNotFound, Code: "model_not_found", Message: "model not found"}})
	// A Cloudflare challenge also sets Quota.Exceeded but is not a usage quota.
	m.MarkResult(ctx, Result{AuthID: authID, Provider: "codex", Model: "recover-challenged",
		Error: &Error{HTTPStatus: http.StatusForbidden, Message: "cloudflare challenge"}})
	rejectedAuth, _ := m.GetByID(authID)
	rejectedBefore := rejectedAuth.ModelStates["recover-rejected"].Clone()
	challengedBefore := rejectedAuth.ModelStates["recover-challenged"].Clone()
	if !challengedBefore.Quota.Exceeded || challengedBefore.Quota.Reason != "cloudflare challenge" || !challengedBefore.Unavailable {
		t.Fatalf("setup: want a Cloudflare challenge cooldown, got %+v", challengedBefore)
	}
	retry := 39 * time.Hour
	m.MarkResult(ctx, Result{AuthID: authID, Provider: "codex", Model: "recover-astra",
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: "The usage limit has been reached"},
		RetryAfter: &retry, CredentialScope: true})

	before, _ := m.GetByID(authID)
	for _, id := range []string{"recover-astra", "recover-luna"} {
		if state := before.ModelStates[id]; state == nil || !state.Quota.Exceeded || !isModelStateActiveCooldown(state, time.Now()) {
			t.Fatalf("model %s: want active quota cooldown before recovery, got %+v", id, state)
		}
	}
	if !rejectedBefore.Unavailable {
		t.Fatalf("rejected model: want an active cooldown before recovery, got %+v", rejectedBefore)
	}

	// A poll that started before the cooldown cannot have seen the rejection.
	if updated, _, err := m.RecoverQuotaFromUsage(ctx, authID, time.Now().Add(-time.Hour)); err != nil || updated != nil {
		t.Fatalf("stale poll: got updated=%v err=%v, want no recovery", updated != nil, err)
	}

	updated, recovered, err := m.RecoverQuotaFromUsage(ctx, authID, time.Now().Add(time.Second))
	if err != nil || updated == nil {
		t.Fatalf("RecoverQuotaFromUsage: updated=%v err=%v", updated != nil, err)
	}
	if len(recovered) != 2 {
		t.Fatalf("recovered models = %v, want the two quota-cooled models", recovered)
	}
	check := func(label string, auth *Auth) {
		t.Helper()
		now := time.Now()
		for _, id := range []string{"recover-astra", "recover-luna"} {
			if state := auth.ModelStates[id]; state == nil || state.Quota.Exceeded || isModelStateActiveCooldown(state, now) {
				t.Fatalf("%s: model %s still cooling down: %+v", label, id, state)
			}
		}
		// The kept short Cloudflare cooldown may still aggregate onto the
		// account; the 39-hour usage quota must not.
		if (auth.Quota.Exceeded && auth.Quota.NextRecoverAt.After(now.Add(time.Hour))) || (auth.Unavailable && auth.NextRetryAfter.After(now.Add(time.Hour))) {
			t.Fatalf("%s: account still blocked: unavailable=%v next=%v quota=%+v", label, auth.Unavailable, auth.NextRetryAfter, auth.Quota)
		}
		rejected := auth.ModelStates["recover-rejected"]
		if rejected == nil || !rejected.Unavailable || !rejected.NextRetryAfter.Equal(rejectedBefore.NextRetryAfter) {
			t.Fatalf("%s: rejected model cooldown changed: %+v, want %+v", label, rejected, rejectedBefore)
		}
		challenged := auth.ModelStates["recover-challenged"]
		if challenged == nil || !challenged.Unavailable || !challenged.NextRetryAfter.Equal(challengedBefore.NextRetryAfter) || challenged.Quota.Reason != "cloudflare challenge" {
			t.Fatalf("%s: Cloudflare challenge cooldown changed: %+v, want %+v", label, challenged, challengedBefore)
		}
	}
	check("live", updated)
	if count := r.GetModelCount("recover-astra"); count != 1 {
		t.Fatalf("registry count for recover-astra = %d, want 1", count)
	}

	// The persisted cooldown must not bring the block back after a restart.
	restarted := NewManager(nil, nil, nil)
	restarted.SetCooldownStateStore(NewFileCooldownStateStore(dir))
	if _, err := restarted.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); err != nil {
		t.Fatal(err)
	}
	if err := restarted.RestoreCooldownStates(ctx); err != nil {
		t.Fatal(err)
	}
	restored, _ := restarted.GetByID(authID)
	for _, id := range []string{"recover-astra", "recover-luna"} {
		if state := restored.ModelStates[id]; state != nil && isModelStateActiveCooldown(state, time.Now()) {
			t.Fatalf("restart: model %s cooldown came back: %+v", id, state)
		}
	}
}

func TestRecoverQuotaFromUsageIgnoresAccountWithoutQuotaCooldown(t *testing.T) {
	ctx := context.Background()
	m := NewManager(nil, nil, nil)
	authID := "recover-usage-idle"
	if _, err := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); err != nil {
		t.Fatal(err)
	}
	if updated, _, err := m.RecoverQuotaFromUsage(ctx, authID, time.Now()); err != nil || updated != nil {
		t.Fatalf("got updated=%v err=%v, want no change", updated != nil, err)
	}
}

// A model's own live failure kept beneath a propagated credential quota is
// reinstated even when it still carries the fields of an earlier, lapsed 429.
func TestRecoverQuotaFromUsageKeepsLiveFailureUnderLapsedQuotaFields(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	failureUntil := now.Add(12 * time.Hour)
	quotaUntil := now.Add(39 * time.Hour)
	credentialQuota := QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: quotaUntil}
	m := NewManager(nil, nil, nil)
	authID := "recover-usage-lapsed-shadow"
	if _, err := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusError, Unavailable: true, NextRetryAfter: quotaUntil, Quota: credentialQuota,
		ModelStates: map[string]*ModelState{"recover-rejected": {
			Status: StatusError, Unavailable: true, NextRetryAfter: quotaUntil, Quota: credentialQuota, UpdatedAt: now.Add(-time.Minute),
			credentialQuotaPropagated: true,
			credentialQuotaShadow: &ModelState{Status: StatusError, Unavailable: true, NextRetryAfter: failureUntil,
				LastError: &Error{HTTPStatus: http.StatusNotFound, Code: "model_not_found", Message: "model not found"},
				Quota:     QuotaState{Exceeded: true, Reason: "quota", NextRecoverAt: now.Add(-time.Hour)}},
		}}}); err != nil {
		t.Fatal(err)
	}
	updated, _, err := m.RecoverQuotaFromUsage(ctx, authID, time.Now().Add(time.Second))
	if err != nil || updated == nil {
		t.Fatalf("RecoverQuotaFromUsage: updated=%v err=%v", updated != nil, err)
	}
	state := updated.ModelStates["recover-rejected"]
	if state == nil || !state.Unavailable || !state.NextRetryAfter.Equal(failureUntil) || state.LastError == nil {
		t.Fatalf("live 404 cooldown not reinstated: %+v", state)
	}
	// The next poll finds no quota left to recover and keeps the 404.
	if again, _, errAgain := m.RecoverQuotaFromUsage(ctx, authID, now.Add(10*time.Minute)); errAgain != nil || again != nil {
		t.Fatalf("second poll: updated=%v err=%v, want no change", again != nil, errAgain)
	}
	after, _ := m.GetByID(authID)
	if state := after.ModelStates["recover-rejected"]; state == nil || !state.NextRetryAfter.Equal(failureUntil) {
		t.Fatalf("second poll cleared the live 404: %+v", state)
	}
}

// Traffic on another model after the poll started must not hold back the
// recovery of an older model quota.
func TestRecoverQuotaFromUsageIgnoresLaterTrafficOnOtherModels(t *testing.T) {
	withQuotaCooldownEnabled(t)
	ctx := context.Background()
	m := NewManager(nil, nil, nil)
	authID := "recover-usage-busy"
	if _, err := m.Register(ctx, &Auth{ID: authID, Provider: "codex", Status: StatusActive}); err != nil {
		t.Fatal(err)
	}
	retry := 39 * time.Hour
	m.MarkResult(ctx, Result{AuthID: authID, Provider: "codex", Model: "recover-spent",
		Error:      &Error{HTTPStatus: http.StatusTooManyRequests, Code: "usage_limit_reached", Message: "The usage limit has been reached"},
		RetryAfter: &retry})
	// The poll starts between the rejection and the later success.
	pollAt := time.Now()
	m.MarkResult(ctx, Result{AuthID: authID, Provider: "codex", Model: "recover-busy", Success: true})
	updated, _, err := m.RecoverQuotaFromUsage(ctx, authID, pollAt)
	if err != nil || updated == nil {
		t.Fatalf("RecoverQuotaFromUsage: updated=%v err=%v, want recovery", updated != nil, err)
	}
	if state := updated.ModelStates["recover-spent"]; state == nil || state.Quota.Exceeded || state.Unavailable {
		t.Fatalf("model quota not cleared: %+v", state)
	}
}
