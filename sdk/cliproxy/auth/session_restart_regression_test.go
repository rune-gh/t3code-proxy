package auth

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/rune-oai/t3code-proxy/internal/kvstore"
	cliproxyexecutor "github.com/rune-oai/t3code-proxy/sdk/cliproxy/executor"
)

// This public-entry regression also runs against the audit baseline using a Go
// source overlay. It needs no persistence implementation details.
func TestSessionAffinityPublicRestartRegression(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kv.db")
	if err := kvstore.ConfigureLocal(true, path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := kvstore.ShutdownLocal(); err != nil {
			t.Error(err)
		}
	})
	opts := cliproxyexecutor.Options{Headers: http.Header{"X-Claude-Code-Session-Id": {"restart-regression"}}}
	cfg := SessionAffinityConfig{TTL: time.Hour, Fallback: &FillFirstSelector{}}
	first := NewSessionAffinitySelectorWithConfig(cfg)
	a, b := &Auth{ID: "a"}, &Auth{ID: "b"}
	got, err := first.Pick(context.Background(), "claude", "model", opts, []*Auth{b})
	if err != nil || got == nil || got.ID != b.ID {
		t.Fatalf("first Pick = %v, %v", got, err)
	}
	first.Stop()
	if err := kvstore.ShutdownLocal(); err != nil {
		t.Fatal(err)
	}
	if err := kvstore.ConfigureLocal(true, path); err != nil {
		t.Fatal(err)
	}
	restarted := NewSessionAffinitySelectorWithConfig(cfg)
	t.Cleanup(restarted.Stop)
	got, err = restarted.Pick(context.Background(), "claude", "model", opts, []*Auth{a, b})
	if err != nil || got == nil || got.ID != b.ID {
		t.Fatalf("restart changed warm account: Pick = %v, %v, want b", got, err)
	}
}
