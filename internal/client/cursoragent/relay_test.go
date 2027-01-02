package cursoragent

import (
	"fmt"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/rune-oai/t3code-proxy/sdk/cliproxy/auth"
)

func TestBackendURL(t *testing.T) {
	plain := &auth.Auth{}
	if got := backendURL(plain, true); got != "https://api.cursor.com" {
		t.Errorf("public API = %s", got)
	}
	if got := backendURL(plain, false); got != "https://api2.cursor.sh" {
		t.Errorf("backend = %s", got)
	}
	custom := &auth.Auth{Metadata: map[string]any{"base_url": "https://cursor.example/ "}}
	if got := backendURL(custom, true); got != "https://cursor.example" {
		t.Errorf("override = %s", got)
	}
}

func TestRenewAt(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	token := func(life time.Duration) string {
		return "e30." + base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"exp":%d}`, now.Add(life).Unix())) + ".sig"
	}
	for _, tc := range []struct {
		name, token string
		want        time.Duration
	}{
		{"long life keeps a margin", token(time.Hour), 55 * time.Minute},
		{"short life renews halfway", token(4 * time.Minute), 2 * time.Minute},
		{"unknown life", "opaque", 25 * time.Minute},
	} {
		if got := renewAt(tc.token, now).Sub(now); got != tc.want {
			t.Errorf("%s: renews after %s, want %s", tc.name, got, tc.want)
		}
	}
	if renewAt(token(-time.Minute), now).After(now) {
		t.Error("an expired token must not be reused")
	}
}
