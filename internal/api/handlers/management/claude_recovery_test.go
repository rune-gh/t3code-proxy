package management

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	coreauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

func TestClaudeRecoveryIdentity(t *testing.T) {
	target := oauthRecoveryTarget{Provider: "claude", AuthID: "existing.json", Email: "old@example.test", AccountID: "account-a", OrganizationID: "organization-a"}
	for _, tc := range []struct {
		name, account, org, email, reason string
	}{
		{"updated email", "account-a", "organization-a", "new@example.test", ""},
		{"different organization", "account-a", "organization-b", target.Email, "organization"},
		{"different account", "account-b", "organization-a", target.Email, "account"},
		{"missing identity", "", "organization-a", target.Email, "incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := &coreauth.Auth{ID: "candidate.json", Provider: "claude", Metadata: map[string]any{"email": tc.email, "account_uuid": tc.account, "organization_uuid": tc.org}}
			if tc.reason == "" {
				if !applyOAuthRecoveryTargetToRecord(target, record) || record.ID != target.AuthID || record.Metadata["email"] != tc.email {
					t.Fatal("matching Claude account and organization should recover in place after an email change")
				}
				return
			}
			state := "test-claude-recovery-" + tc.reason
			RegisterOAuthSession(state, "anthropic")
			SetOAuthSessionTarget(state, target)
			t.Cleanup(func() { CompleteOAuthSession(state) })
			h := &Handler{}
			if _, saved := h.commitAndCompleteBuiltinOAuthSession(t.Context(), state, "anthropic", "", record, "save failed", false); saved || record.ID != "candidate.json" {
				t.Fatal("mismatched credential was adopted")
			}
			for _, v8 := range []bool{false, true} {
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Set(ConfigV8ContextKey, v8)
				c.Request = httptest.NewRequest(http.MethodGet, "/oauth/status?state="+state, nil)
				h.GetAuthStatus(c)
				body := w.Body.String()
				if ojson.GetBytes(w.Body.Bytes(), "status").String() != "error" || strings.Contains(body, tc.email) || strings.Contains(body, tc.org) {
					t.Fatalf("unexpected status: %s", body)
				}
				reason := ojson.GetBytes(w.Body.Bytes(), "target_mismatch").String()
				if (v8 && reason != tc.reason) || (!v8 && reason != "") {
					t.Fatalf("v8=%t, mismatch reason %q", v8, reason)
				}
			}
		})
	}
	target.OrganizationID = ""
	if matchesOAuthRecoveryTarget(target, "other@example.test", target.AccountID, "") {
		t.Fatal("missing organization must not allow email mismatch")
	}
}
