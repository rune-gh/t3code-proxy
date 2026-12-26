package auth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	cliproxyauth "github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

// An account whose file was deleted is still registered for a moment. A request that
// ends then must not bring the file back; a login or a token refresh still writes it.
func TestFinishedRequestDoesNotRestoreADeletedFile(t *testing.T) {
	for _, provider := range []string{"kimi", "claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "account.json")
			store := NewFileTokenStore()
			store.SetBaseDir(dir)
			manager := cliproxyauth.NewManager(store, nil, nil)
			token := func() any {
				t.Helper()
				raw, errRead := os.ReadFile(path)
				if os.IsNotExist(errRead) {
					return nil
				}
				var content map[string]any
				if errParse := json.Unmarshal(raw, &content); errRead != nil || errParse != nil {
					t.Fatal(errRead, errParse)
				}
				return content["access_token"]
			}
			finishRequest := func(success bool) {
				manager.MarkResult(t.Context(), cliproxyauth.Result{AuthID: "account.json", Provider: provider, Model: "model", Success: success})
			}

			account, errRegister := manager.Register(t.Context(), &cliproxyauth.Auth{ID: "account.json", FileName: "account.json", Provider: provider,
				Metadata: map[string]any{"type": provider, "access_token": "first", "refresh_token": "fake"}})
			if errRegister != nil {
				t.Fatal(errRegister)
			}
			if got := token(); got != "first" {
				t.Fatalf("token after the first save = %v", got)
			}
			if errRemove := os.Remove(path); errRemove != nil {
				t.Fatal(errRemove)
			}
			finishRequest(true)
			finishRequest(false)
			if got := token(); got != nil {
				t.Fatalf("a finished request restored the deleted file with token %v", got)
			}

			account.Metadata["access_token"] = "refreshed"
			if _, errUpdate := manager.Update(t.Context(), account); errUpdate != nil {
				t.Fatal(errUpdate)
			}
			if got := token(); got != "refreshed" {
				t.Fatalf("token after a refresh = %v, want it saved", got)
			}
		})
	}
}
